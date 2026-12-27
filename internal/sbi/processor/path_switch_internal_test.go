package processor

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/ngap/aper"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestPathSwitchRejectsUnusableSecondaryTunnel(t *testing.T) {
	// APER Path Switch Request Transfer. QFI 1 has a new master endpoint.
	// IE 155 assigns QFI 2 a UPTransportLayerInformation choice-extension
	// (ID 65535) that the NGAP decoder accepts but the encoder cannot emit.
	buf := []byte{
		0x10, 0x1f, 0x0a, 0x64, 0x00, 0x06, 0x00, 0x00, 0x00, 0x43, 0x00, 0x02,
		0x00, 0x00, 0x00, 0x9b, 0x40, 0x08, 0x02, 0xff, 0xff, 0x00, 0x01, 0x00, 0x00, 0x02,
	}
	var transfer ngapie.PathSwitchRequestTransfer
	require.NoError(t, ngapie.UnmarshalBinary(buf, &transfer))
	require.Equal(t, modIndGTPTunnel("10.100.0.6", 0x43), transfer.DLNGUUPTNLInformation)
	additional := transfer.IEExtensions.List[0].AdditionalDLQosFlowPerTNLInformation
	require.IsType(t, &ngapie.ProtocolIESingleContainerUPTransportLayerInformationExtIEs{},
		additional.List[0].QosFlowPerTNLInformation.UPTransportLayerInformation.Choice)

	requirePathSwitchRejected(t, buf, ngapie.CauseProtocolPresentSemanticError)
}

func TestPathSwitchRejectsTruncatedTransfer(t *testing.T) {
	requirePathSwitchRejected(t, []byte{0x10}, ngapie.CauseProtocolPresentTransferSyntaxError)
}

func TestPathSwitchRejectsMultipleSecondaryTunnels(t *testing.T) {
	request := masterPathSwitchRequest()
	additional := modIndSplitTransfer().AdditionalDLQosFlowPerTNLInformation
	additional.List = append(additional.List, ngapie.QosFlowPerTNLInformationItem{
		QosFlowPerTNLInformation: modIndQosFlowPerTNL("10.100.0.10", 0x78, 3),
	})
	request.IEExtensions = &ngapie.ProtocolExtensionContainerPathSwitchRequestTransferExtIEs{
		List: []ngapie.PathSwitchRequestTransferExtIEs{{
			Id: &ngapie.ProtocolExtensionID{
				Value: ngapie.ProtocolIEIDAdditionalDLQosFlowPerTNLInformation,
			},
			Criticality:                          &ngapie.Criticality{Value: ngapie.CriticalityPresentIgnore},
			AdditionalDLQosFlowPerTNLInformation: additional,
		}},
	}
	buf, err := ngapie.MarshalBinary(request)
	require.NoError(t, err)
	requirePathSwitchRejected(t, buf, ngapie.CauseProtocolPresentAbstractSyntaxErrorFalselyConstructedMessage)
}

func requirePathSwitchRejected(t *testing.T, buf []byte, cause aper.Enumerated) {
	t.Helper()
	e := newModIndSplitTestEnv(t)
	e.requireSplitConfirmed(t, e.sendModifyIndication(t, modIndSplitTransfer()))
	master, secondary := e.sm.Tunnel.ANInformation, e.sm.DCTunnel.ANInformation
	far := e.sm.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode.DownLinkTunnel.PDR.FAR
	before, state := *far.ForwardingParameters, far.State
	rec := e.sendN2SMInfo(t, models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ, buf)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Empty(t, e.pfcp.requests)
	require.Equal(t, smf_context.Active, e.sm.State())
	require.Equal(t, master, e.sm.Tunnel.ANInformation)
	require.Equal(t, secondary, e.sm.DCTunnel.ANInformation)
	require.Equal(t, before, *far.ForwardingParameters)
	require.Equal(t, state, far.State)
	require.False(t, e.sm.UpSecurityFromPathSwitchRequestSameAsLocalStored)

	var rsp models.UpdateSmContextResponse403
	require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
	require.NotNil(t, rsp.JsonData)
	require.Equal(t, "N2_SM_ERROR", rsp.JsonData.Error.Cause)
	require.Equal(t, models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ_FAIL, rsp.JsonData.N2SmInfoType)
	require.NotNil(t, rsp.BinaryDataN2SmInformation)
	require.Equal(t, rsp.JsonData.N2SmInfo.ContentId, rsp.BinaryDataN2SmInformation.ContentID)
	var failure ngapie.PathSwitchRequestUnsuccessfulTransfer
	require.NoError(t, ngapie.UnmarshalBinary(rsp.BinaryDataN2SmInformation.Content, &failure))
	require.Equal(t, &ngapie.CauseProtocol{Value: cause}, failure.Cause.Choice)
}

func masterPathSwitchRequest() *ngapie.PathSwitchRequestTransfer {
	return &ngapie.PathSwitchRequestTransfer{
		DLNGUUPTNLInformation: modIndGTPTunnel("10.100.0.6", 0x43),
		QosFlowAcceptedList: &ngapie.QosFlowAcceptedList{List: []ngapie.QosFlowAcceptedItem{
			{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 1}},
		}},
	}
}

func TestPathSwitchWithoutAdditionalTunnel(t *testing.T) {
	e := newModIndSplitTestEnv(t)
	e.requireSplitConfirmed(t, e.sendModifyIndication(t, modIndSplitTransfer()))
	secondary := e.sm.DCTunnel.ANInformation
	buf, err := ngapie.MarshalBinary(masterPathSwitchRequest())
	require.NoError(t, err)
	rec := e.sendN2SMInfo(t, models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ, buf)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rsp models.UpdateSmContextResponse200
	require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
	require.Equal(t, models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ_ACK, rsp.JsonData.N2SmInfoType)
	require.Equal(t, uint32(0x43), e.sm.Tunnel.ANInformation.TEID)
	require.Equal(t, secondary, e.sm.DCTunnel.ANInformation)
}
