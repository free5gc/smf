package processor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"

	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func (e *modIndTestEnv) sendModifyResponse(
	t *testing.T, info *ngapie.UPTransportLayerInformation,
) *httptest.ResponseRecorder {
	t.Helper()
	buf, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceModifyResponseTransfer{DLNGUUPTNLInformation: info})
	require.NoError(t, err)
	return e.sendModifyResponseBytes(t, buf)
}

func (e *modIndTestEnv) sendModifyResponseBytes(t *testing.T, buf []byte) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	e.p.HandlePDUSessionSMContextUpdate(c, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "N2"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "N2", Content: buf},
	}, e.sm.Ref)
	return rec
}

// Seed the UPF state for the lightweight fixture, which bypasses establishment.
func newModifyResponseTestEnv(t *testing.T) *modIndTestEnv {
	e := newModIndTestEnv(t)
	e.sm.Tunnel.DataPathPool[1].FirstDPNode.DownLinkTunnel.PDR.FAR.Installed = true
	return e
}

func TestModifyResponseUpdatesDownlink(t *testing.T) {
	e := newModifyResponseTestEnv(t)
	tunnel := e.sm.Tunnel
	tunnel.DataPathPool[2] = modIndTestDataPath(e.upf, 3, 200, 2, smf_context.RULE_CREATE)
	tunnel.DataPathPool[3] = modIndTestDataPath(e.upf, 5, 100, 3, smf_context.RULE_CREATE)
	tunnel.DataPathPool[3].Activated = false
	tunnel.DataPathPool[2].FirstDPNode.DownLinkTunnel.PDR.FAR.Installed = true
	for _, endpoint := range []struct {
		ip   string
		teid byte
	}{{"10.100.0.6", 0x42}, {"10.100.0.6", 0x43}} {
		info := modIndGTPTunnel(endpoint.ip, endpoint.teid)
		require.Equal(t, http.StatusOK, e.sendModifyResponse(t, info).Code)
		require.Equal(t, smf_context.Active, e.sm.State())
		require.Equal(t, uint32(endpoint.teid), tunnel.ANInformation.TEID)
		require.True(t, tunnel.ANInformation.IPAddress.Equal(net.ParseIP(endpoint.ip)))
		require.Len(t, e.pfcp.requests, 1)
		req := <-e.pfcp.requests
		require.Equal(t, uint64(2), req.SEID())
		require.Empty(t, req.UpdatePDR)
		require.Empty(t, req.CreateFAR)
		for _, path := range tunnel.DataPathPool {
			far := path.FirstDPNode.DownLinkTunnel.PDR.FAR
			if !path.Activated {
				require.Nil(t, far.ForwardingParameters.OuterHeaderCreation)
				continue
			}
			require.Equal(t, smf_context.RULE_CREATE, far.State)
			require.Equal(t, uint32(endpoint.teid), far.ForwardingParameters.OuterHeaderCreation.Teid)
		}
		var ids []uint32
		for _, far := range req.UpdateFAR {
			id, err := far.FARID()
			require.NoError(t, err)
			ids = append(ids, id)
			children, err := far.UpdateFAR()
			require.NoError(t, err)
			require.Len(t, children, 2)
			for _, child := range children {
				if child.Type == ie.UpdateForwardingParameters {
					fields, fieldErr := child.UpdateForwardingParameters()
					require.NoError(t, fieldErr)
					require.Len(t, fields, 1)
					require.Equal(t, ie.OuterHeaderCreation, fields[0].Type)
				}
			}
			header := outerHeaderCreation(t, far)
			require.NotNil(t, header)
			require.Equal(t, uint32(endpoint.teid), header.TEID)
			require.True(t, header.IPv4Address.Equal(net.ParseIP(endpoint.ip)))
		}
		require.ElementsMatch(t, []uint32{2, 4}, ids)
		require.Equal(t, http.StatusOK, e.sendModifyResponse(t, info).Code)
		require.Empty(t, e.pfcp.requests)
	}
	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, nil).Code)
	require.Empty(t, e.pfcp.requests)
}

func TestModifyResponseRejectedByUPF(t *testing.T) {
	e := newModifyResponseTestEnv(t)
	e.sm.Tunnel.UpdateANInformation(net.ParseIP("10.100.0.5").To4(), 0x42)
	e.sm.Tunnel.DataPathPool[1].FirstDPNode.DownLinkTunnel.PDR.FAR.State = smf_context.RULE_CREATE
	client := e.refuseN4()
	old := e.sm.Tunnel.ANInformation
	far := e.sm.Tunnel.DataPathPool[1].FirstDPNode.DownLinkTunnel.PDR.FAR
	rec := e.sendModifyResponse(t, modIndGTPTunnel("10.100.0.6", 0x43))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), "SYSTEM_FAILURE")
	require.Len(t, client.requests, 1)
	require.Equal(t, smf_context.Active, e.sm.State())
	require.Equal(t, old, e.sm.Tunnel.ANInformation)
	require.Equal(t, old.TEID, far.ForwardingParameters.OuterHeaderCreation.Teid)
	require.True(t, old.IPAddress.Equal(far.ForwardingParameters.OuterHeaderCreation.Ipv4Address))
	require.Equal(t, smf_context.RULE_CREATE, far.State)
	e.p.SetActivePFCPClient(e.pfcp)
	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, modIndGTPTunnel("10.100.0.6", 0x43)).Code)
	require.Len(t, e.pfcp.requests, 1)
	require.Equal(t, uint32(0x43), far.ForwardingParameters.OuterHeaderCreation.Teid)
}

func TestModifyResponseTimeout(t *testing.T) {
	e := newModifyResponseTestEnv(t)
	client := e.refuseN4()
	client.err = context.DeadlineExceeded
	old := e.sm.Tunnel.ANInformation
	rec := e.sendModifyResponse(t, modIndGTPTunnel("10.100.0.6", 0x43))
	require.Equal(t, http.StatusGatewayTimeout, rec.Code)
	require.Contains(t, rec.Body.String(), "UPF_NOT_RESPONDING")
	require.Equal(t, old, e.sm.Tunnel.ANInformation)
	require.ErrorIs(t, e.sm.PFCPContext["192.0.2.57"].RuleStateError, context.DeadlineExceeded)
}

func TestModifyResponseAddressFamilies(t *testing.T) {
	e := newModifyResponseTestEnv(t)
	info := modIndGTPTunnel("10.100.0.6", 0x43)
	addr := &info.Choice.(*ngapie.GTPTunnel).TransportLayerAddress.Value
	v6 := net.ParseIP("2001:db8::6")
	addr.BitLength, addr.Bytes = 160, append(addr.Bytes, v6...)
	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, info).Code)
	require.Len(t, e.pfcp.requests, 1)
	header := outerHeaderCreation(t, (<-e.pfcp.requests).UpdateFAR[0])
	require.True(t, header.IPv4Address.Equal(net.ParseIP("10.100.0.6")))
	addr.BitLength, addr.Bytes = 128, v6
	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, info).Code)
	require.Len(t, e.pfcp.requests, 1)
	header = outerHeaderCreation(t, (<-e.pfcp.requests).UpdateFAR[0])
	require.True(t, header.IPv6Address.Equal(v6))
}

func TestModifyResponseDecodeFailure(t *testing.T) {
	e := newModifyResponseTestEnv(t)
	old := e.sm.Tunnel.ANInformation
	rec := e.sendModifyResponseBytes(t, nil)
	require.Equal(t, http.StatusForbidden, rec.Code)
	require.Contains(t, rec.Body.String(), "N2_SM_ERROR")
	require.Equal(t, old, e.sm.Tunnel.ANInformation)
	require.Empty(t, e.pfcp.requests)
}

func TestModifyResponseAfterSplitUpdatesInstalledDownlinkFARs(t *testing.T) {
	e := newModIndSplitTestEnv(t)
	primary := e.sm.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode.DownLinkTunnel.PDR.FAR
	require.Equal(t, http.StatusOK, e.sendModifyIndication(t, modIndSplitTransfer()).Code)
	require.True(t, e.sm.NrdcIndicator)
	require.Len(t, e.pfcp.requests, 1)
	split := <-e.pfcp.requests
	require.Len(t, split.RemoveFAR, 1)
	removed, err := split.RemoveFAR[0].FARID()
	require.NoError(t, err)
	require.NotEqual(t, primary.FARID, removed)

	// Install a new QoS classifier on the primary tunnel while the split is active.
	const ruleID = "SplitPccRule-3"
	require.NoError(t, e.sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
			ruleID: fteidTestPccRule(ruleID, 90, "192.0.2.202"),
		},
	}))
	require.True(t, e.p.ActivateUPFSession(e.sm, nil))
	require.Len(t, e.pfcp.requests, 1)
	added := <-e.pfcp.requests
	require.Empty(t, added.RemoveFAR)

	expected := []uint32{primary.FARID}
	for _, path := range e.sm.Tunnel.DataPathPool {
		far := path.FirstDPNode.DownLinkTunnel.PDR.FAR
		for _, created := range added.CreateFAR {
			id, decodeErr := created.FARID()
			require.NoError(t, decodeErr)
			if id == far.FARID {
				expected = append(expected, id)
			}
		}
	}
	require.Len(t, expected, 2, "new primary downlink FAR installed")

	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, modIndGTPTunnel("10.100.0.5", 0x43)).Code)
	require.Len(t, e.pfcp.requests, 1)
	req := <-e.pfcp.requests
	require.Equal(t, split.SEID(), req.SEID())
	require.Equal(t, added.SEID(), req.SEID())
	var actual []uint32
	for _, update := range req.UpdateFAR {
		id, decodeErr := update.FARID()
		require.NoError(t, decodeErr)
		actual = append(actual, id)
		header := outerHeaderCreation(t, update)
		require.NotNil(t, header)
		require.Equal(t, uint32(0x43), header.TEID)
	}
	require.NotContains(t, actual, removed, "FAR removed in the split must not be updated")
	require.ElementsMatch(t, expected, actual)
	require.Equal(t, smf_context.Active, e.sm.State())
	require.Equal(t, uint32(0x77), e.sm.DCTunnel.ANInformation.TEID)
}

func TestModifyResponseSplitReleaseUsesLastAcceptedEndpoint(t *testing.T) {
	e := newModIndSplitTestEnv(t)
	require.Equal(t, http.StatusOK, e.sendModifyIndication(t, modIndSplitTransfer()).Code)
	require.True(t, e.sm.NrdcIndicator)
	require.Len(t, e.pfcp.requests, 1)
	split := <-e.pfcp.requests
	require.Len(t, split.RemoveFAR, 1)
	removed, err := split.RemoveFAR[0].FARID()
	require.NoError(t, err)

	const ip = "10.100.0.6"
	require.Equal(t, http.StatusOK, e.sendModifyResponse(t, modIndGTPTunnel(ip, 0x44)).Code)
	require.Len(t, e.pfcp.requests, 1)
	update := <-e.pfcp.requests
	require.Equal(t, split.SEID(), update.SEID())
	require.Len(t, update.UpdateFAR, 1)
	updated, err := update.UpdateFAR[0].FARID()
	require.NoError(t, err)
	require.NotEqual(t, removed, updated)

	// A later rejected change must not leak into the restored FAR.
	e.refuseN4()
	require.Equal(t, http.StatusInternalServerError, e.sendModifyResponse(t, modIndGTPTunnel(ip, 0x45)).Code)
	e.p.SetActivePFCPClient(e.pfcp)

	release := &ngapie.PDUSessionResourceModifyIndicationTransfer{
		DLQosFlowPerTNLInformation: modIndQosFlowPerTNL(ip, 0x44, 2),
	}
	require.Equal(t, http.StatusOK, e.sendModifyIndication(t, release).Code)
	require.False(t, e.sm.NrdcIndicator)
	require.Len(t, e.pfcp.requests, 1)
	restore := <-e.pfcp.requests
	require.Equal(t, split.SEID(), restore.SEID())
	require.Len(t, restore.CreateFAR, 1)
	restored, err := restore.CreateFAR[0].FARID()
	require.NoError(t, err)
	require.Equal(t, removed, restored)
	header := outerHeaderCreation(t, restore.CreateFAR[0])
	require.NotNil(t, header)
	require.Equal(t, uint32(0x44), header.TEID)
	require.True(t, header.IPv4Address.Equal(net.ParseIP(ip)))
}
