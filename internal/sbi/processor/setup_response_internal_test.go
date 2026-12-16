package processor

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/ngap/aper"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func (e *releasedTestEnv) requireSetupResponseRejected(t *testing.T, data []byte) {
	t.Helper()
	sm := e.sm
	sm.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATING
	sm.Tunnel.ANInformation.TEID = 0x1234
	sm.DCTunnel.ANInformation.TEID = 0x5678
	pdr := sm.Tunnel.DataPathPool[1].FirstDPNode.DownLinkTunnel.PDR
	pdr.FAR.ApplyAction.Buff = true
	far := *pdr.FAR
	body := releasedTestSetupResponse(t)
	body.BinaryDataN2SmInformation.Content = data

	rec := e.update(t, body)
	require.Equal(t, http.StatusForbidden, rec.Code)
	var rsp models.Smf_PDUSess_SmContextUpdateError
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rsp))
	require.NotNil(t, rsp.Error)
	require.Equal(t, "N2_SM_ERROR", rsp.Error.Cause)
	require.Empty(t, e.pfcp.requests)
	require.Equal(t, smf_context.Active, sm.State())
	require.Equal(t, models.Smf_PDUSess_UpCnxState_ACTIVATING, sm.UpCnxState)
	require.Equal(t, uint32(0x1234), sm.Tunnel.ANInformation.TEID)
	require.Equal(t, uint32(0x5678), sm.DCTunnel.ANInformation.TEID)
	require.False(t, sm.NrdcIndicator)
	require.Equal(t, smf_context.RULE_CREATE, pdr.State)
	require.Equal(t, far, *pdr.FAR)
}

func TestSetupResponseDecodeFailure(t *testing.T) {
	e := newReleasedTestEnv(t)
	e.requireSetupResponseRejected(t, []byte{0xff, 0, 1})

	// A valid retry must install the new endpoint.
	rec := e.update(t, releasedTestSetupResponse(t))
	pdr := e.sm.Tunnel.DataPathPool[1].FirstDPNode.DownLinkTunnel.PDR
	require.Equal(t, http.StatusOK, rec.Code)
	require.Len(t, e.pfcp.requests, 1)
	require.Equal(t, uint32(0x42), pdr.FAR.ForwardingParameters.OuterHeaderCreation.Teid)
}

// The NGAP encoder has no registered extensions for this CHOICE. Encode an
// unknown extension so the decoder can reach the non-GTP tunnel check.
type setupTransportExtension struct {
	ngapie.ProtocolIESingleContainerUPTransportLayerInformationExtIEs
}

func (setupTransportExtension) Write(pd *aper.PerBitData) error {
	if err := (&ngapie.ProtocolIEID{Value: 65535}).Write(pd); err != nil {
		return err
	}
	if err := (&ngapie.Criticality{Value: ngapie.CriticalityPresentIgnore}).Write(pd); err != nil {
		return err
	}
	return pd.WriteOpenType([]byte{0})
}

func TestSetupResponseInvalidNRDCTunnel(t *testing.T) {
	split := modIndSplitTransfer()
	transfer := &ngapie.PDUSessionResourceSetupResponseTransfer{
		DLQosFlowPerTNLInformation:           split.DLQosFlowPerTNLInformation,
		AdditionalDLQosFlowPerTNLInformation: split.AdditionalDLQosFlowPerTNLInformation,
	}
	additional := transfer.AdditionalDLQosFlowPerTNLInformation.List[0].QosFlowPerTNLInformation
	valid, err := ngapie.MarshalBinary(transfer)
	require.NoError(t, err)
	_, err = smf_context.DecodeSetupResponse(valid)
	require.NoError(t, err)

	// Truncate only the secondary TEID, leaving the primary tunnel intact.
	teid := additional.UPTransportLayerInformation.Choice.(*ngapie.GTPTunnel).GTPTEID.Value
	offset := bytes.LastIndex(valid, teid)
	require.Positive(t, offset)
	truncated := valid[:offset+len(teid)-1]
	additional.UPTransportLayerInformation.Choice = &setupTransportExtension{}
	extension, err := ngapie.MarshalBinary(transfer)
	require.NoError(t, err)

	for _, tc := range []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{"truncated secondary TEID", truncated, "decode AdditionalDLQosFlowPerTNLInformation"},
		{"non-GTP secondary transport", extension, "missing GTP tunnel in additional DL QoS flow information"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, decodeErr := smf_context.DecodeSetupResponse(tc.data)
			require.ErrorContains(t, decodeErr, tc.wantErr)

			newReleasedTestEnv(t).requireSetupResponseRejected(t, tc.data)
		})
	}
}
