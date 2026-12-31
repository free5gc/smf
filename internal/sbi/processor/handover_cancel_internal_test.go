package processor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"

	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

// The DL tunnels of the source NG-RAN and of the handover's target, as
// newHandoverTestEnv and sendHandoverRequestAcknowledge give them.
const (
	hoSourceTunnel = "10.100.0.5/0x42"
	hoTargetTunnel = "10.100.0.7/0x51"
)

const hoCanceled = models.Smf_PDUSess_HoState_CANCELLED //nolint:misspell // the TS 29.502 HoState value

// newHandoverTestEnv builds an active session whose downlink goes to the
// source NG-RAN, as after a PDU Session Resource Setup Response.
func newHandoverTestEnv(t *testing.T) (*modIndTestEnv, *choosingUPF) {
	t.Helper()
	e, upf := newFTEIDTestEnv(t, []byte{0x10, 0x00}, false)
	require.True(t, e.activate(t))
	e.sm.SetState(smf_context.Active)
	transfer, err := ngapie.MarshalBinary(&ngapie.PDUSessionResourceSetupResponseTransfer{
		DLQosFlowPerTNLInformation: &ngapie.QosFlowPerTNLInformation{
			UPTransportLayerInformation: modIndGTPTunnel("10.100.0.5", 0x42),
			AssociatedQosFlowList: &ngapie.AssociatedQosFlowList{List: []ngapie.AssociatedQosFlowItem{
				{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 1}},
				{QosFlowIdentifier: &ngapie.QosFlowIdentifier{Value: 2}},
			}},
		},
	})
	require.NoError(t, err)
	rec := ueQosModUpdateSMContext(t, e.p, e.sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_RSP,
			N2SmInfo:     &models.RefToBinaryData{ContentId: "SetupRsp"},
		},
		BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "SetupRsp", Content: transfer},
	})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, dlTunnels(t, upf.requests), hoSourceTunnel)
	upf.requests = nil
	return e, upf
}

// sendHandoverCancel sends the AMF's cancel of an N2 handover, with only the
// NGAP cause of the source's HANDOVER CANCEL, as the AMF sends it.
func (e *modIndTestEnv) sendHandoverCancel(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return ueQosModUpdateSMContext(t, e.p, e.sm, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{
			HoState:   hoCanceled,
			NgApCause: &models.NgApCause{Group: 0, Value: 5}, // radioNetwork: handover canceled (TS 38.413 9.3.1.2)
		},
	})
}

// sendHandoverCompleted sends the AMF's COMPLETED of an N2 handover, after the
// target's HANDOVER NOTIFY.
func (e *modIndTestEnv) sendHandoverCompleted(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	var rec *httptest.ResponseRecorder
	require.NotPanics(t, func() {
		rec = ueQosModUpdateSMContext(t, e.p, e.sm, models.UpdateSmContextRequestBody{
			JsonData: &models.Smf_PDUSess_SmContextUpdateData{HoState: models.Smf_PDUSess_HoState_COMPLETED},
		})
	})
	return rec
}

func requireHoState(t *testing.T, rec *httptest.ResponseRecorder, hoState models.Smf_PDUSess_HoState) {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var rsp models.UpdateSmContextResponse200
	require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
	require.NotNil(t, rsp.JsonData)
	require.Equal(t, hoState, rsp.JsonData.HoState)
}

// dlTunnels lists, as "address/TEID", the GTP-U tunnels that the Update FARs
// of the requests send to.
func dlTunnels(t *testing.T, requests []upfRequest) []string {
	t.Helper()
	var tunnels []string
	add := func(params *ie.IE) {
		ohc, err := params.OuterHeaderCreation()
		if err == nil {
			tunnels = append(tunnels, fmt.Sprintf("%s/%#x", ohc.IPv4Address, ohc.TEID))
		}
	}
	for _, request := range requests {
		for _, far := range request.updateFAR {
			children, err := far.UpdateFAR()
			require.NoError(t, err)
			for _, child := range children {
				if child.Type == ie.UpdateForwardingParameters {
					add(child)
				}
			}
		}
	}
	return tunnels
}

// anTunnel is the session's AN tunnel, as "address/TEID".
func anTunnel(sm *smf_context.SMContext) string {
	return fmt.Sprintf("%s/%#x", sm.Tunnel.ANInformation.IPAddress, sm.Tunnel.ANInformation.TEID)
}

// prepareHandover sends the target's acknowledge of an N2 handover with
// indirect forwarding, and returns the IDs of the forwarding tunnel's PDR and
// FAR that the UPF was asked to create.
func prepareHandover(t *testing.T, e *modIndTestEnv, upf *choosingUPF) (uint16, uint32) {
	t.Helper()
	rec := e.sendHandoverRequestAcknowledge(t)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, upf.requests, 1)
	require.Len(t, upf.requests[0].createPDR, 1)
	pdrID, err := upf.requests[0].createPDR[0].PDRID()
	require.NoError(t, err)
	farID, err := upf.requests[0].createPDR[0].FARID()
	require.NoError(t, err)
	// The target's DL tunnel reaches the UPF at execution only (TS 23.502
	// 4.9.1.3.3 step 9a).
	require.NotContains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
	upf.requests = nil
	return pdrID, farID
}

func removedIDs(t *testing.T, requests []upfRequest) ([]uint16, []uint32) {
	t.Helper()
	var pdrs []uint16
	var fars []uint32
	for _, request := range requests {
		for _, pdr := range request.removePDR {
			id, err := pdr.PDRID()
			require.NoError(t, err)
			pdrs = append(pdrs, id)
		}
		for _, far := range request.removeFAR {
			id, err := far.FARID()
			require.NoError(t, err)
			fars = append(fars, id)
		}
	}
	return pdrs, fars
}

// A handover that the source NG-RAN cancels after the target's acknowledge
// (TS 23.502 4.9.1.4 and 4.11.1.2.3 step 4b, TS 29.502 5.2.2.3.4.4): the SMF
// confirms the cancel and removes the indirect forwarding tunnel at the UPF, and
// the downlink stays on the source NG-RAN.
func TestHandoverCanceledAfterPreparation(t *testing.T) {
	e, upf := newHandoverTestEnv(t)
	pdrID, farID := prepareHandover(t, e, upf)

	requireHoState(t, e.sendHandoverCancel(t), hoCanceled)
	pdrs, fars := removedIDs(t, upf.requests)
	require.Equal(t, []uint16{pdrID}, pdrs)
	require.Equal(t, []uint32{farID}, fars)
	require.NotContains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
	require.Equal(t, hoSourceTunnel, anTunnel(e.sm))

	// The next update of the session at the UPF, as for an SM policy update.
	upf.requests = nil
	require.True(t, e.activate(t))
	require.NotContains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
}

// A cancel with no handover in progress, as the AMF sends for every PDU
// session of the UE: the SMF confirms the cancel and asks nothing of the UPF.
func TestHandoverCanceledWithoutPreparation(t *testing.T) {
	e, upf := newHandoverTestEnv(t)
	requireHoState(t, e.sendHandoverCancel(t), hoCanceled)
	require.Empty(t, upf.requests)
}

// A completed handover moves the downlink to the target (TS 23.502 4.9.1.3.3
// step 9a) and removes the indirect forwarding tunnel. A COMPLETED that the AMF
// repeats, e.g. after a timeout, finds no tunnel left to remove.
func TestHandoverCompletedMovesTheDownlinkToTheTarget(t *testing.T) {
	e, upf := newHandoverTestEnv(t)
	pdrID, farID := prepareHandover(t, e, upf)

	requireHoState(t, e.sendHandoverCompleted(t), models.Smf_PDUSess_HoState_COMPLETED)
	require.Contains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
	require.NotContains(t, dlTunnels(t, upf.requests), hoSourceTunnel)
	pdrs, fars := removedIDs(t, upf.requests)
	require.Equal(t, []uint16{pdrID}, pdrs)
	require.Equal(t, []uint32{farID}, fars)

	upf.requests = nil
	requireHoState(t, e.sendHandoverCompleted(t), models.Smf_PDUSess_HoState_COMPLETED)
	pdrs, fars = removedIDs(t, upf.requests)
	require.Empty(t, pdrs)
	require.Empty(t, fars)
	require.Equal(t, hoTargetTunnel, anTunnel(e.sm))
}

// A COMPLETED that crosses the cancel (a HANDOVER NOTIFY after the source's
// HANDOVER CANCEL): the downlink stays on the source.
func TestHandoverCompletedAfterCancel(t *testing.T) {
	e, upf := newHandoverTestEnv(t)
	prepareHandover(t, e, upf)
	requireHoState(t, e.sendHandoverCancel(t), hoCanceled)
	upf.requests = nil

	requireHoState(t, e.sendHandoverCompleted(t), models.Smf_PDUSess_HoState_COMPLETED)
	require.NotContains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
	require.Equal(t, hoSourceTunnel, anTunnel(e.sm))
}

// A PDU session that the target NG-RAN failed to set up (TS 29.502
// 5.2.2.3.4.2 steps 3 and 4b): the SMF ends the handover of the session and
// answers with a Handover Preparation Unsuccessful Transfer that carries the
// target's cause, or an unspecified one if the target's transfer does not
// decode. Nothing was set up at the UPF for the target.
func TestHandoverResourceAllocationFailure(t *testing.T) {
	noRadioResources := &ngapie.CauseRadioNetwork{
		Value: ngapie.CauseRadioNetworkPresentNoRadioResourcesAvailableInTargetCell,
	}
	failure, err := ngapie.MarshalBinary(&ngapie.HandoverResourceAllocationUnsuccessfulTransfer{
		Cause: &ngapie.Cause{Choice: noRadioResources},
	})
	require.NoError(t, err)
	required, err := ngapie.MarshalBinary(&ngapie.HandoverRequiredTransfer{})
	require.NoError(t, err)

	for _, tc := range []struct {
		name     string
		transfer []byte
		cause    ngapie.CauseAlt
	}{
		{"target's cause", failure, noRadioResources},
		{"undecodable transfer", []byte{0xff}, &ngapie.CauseMisc{Value: ngapie.CauseMiscPresentUnspecified}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, upf := newHandoverTestEnv(t)
			requireHoState(t, ueQosModUpdateSMContext(t, e.p, e.sm, models.UpdateSmContextRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextUpdateData{
					HoState:      models.Smf_PDUSess_HoState_PREPARING,
					N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_HANDOVER_REQUIRED,
					N2SmInfo:     &models.RefToBinaryData{ContentId: "HoRequired"},
				},
				BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "HoRequired", Content: required},
			}), models.Smf_PDUSess_HoState_PREPARING)

			rec := ueQosModUpdateSMContext(t, e.p, e.sm, models.UpdateSmContextRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextUpdateData{
					HoState:      models.Smf_PDUSess_HoState_PREPARED,
					N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_HANDOVER_RES_ALLOC_FAIL,
					N2SmInfo:     &models.RefToBinaryData{ContentId: "HoResAllocFail"},
				},
				BinaryDataN2SmInformation: &multipart.RelatedContent{ContentID: "HoResAllocFail", Content: tc.transfer},
			})

			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			var rsp models.UpdateSmContextResponse403
			require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
			require.NotNil(t, rsp.JsonData)
			require.Equal(t, "HANDOVER_RESOURCE_ALLOCATION_FAILURE", rsp.JsonData.Error.Cause)
			require.Equal(t, models.Smf_PDUSess_N2SmInfoType_HANDOVER_PREP_FAIL, rsp.JsonData.N2SmInfoType)
			require.NotNil(t, rsp.BinaryDataN2SmInformation)
			var unsuccessful ngapie.HandoverPreparationUnsuccessfulTransfer
			require.NoError(t, ngapie.UnmarshalBinary(rsp.BinaryDataN2SmInformation.Content, &unsuccessful))
			require.Equal(t, tc.cause, unsuccessful.Cause.Choice)
			require.Equal(t, models.Smf_PDUSess_HoState_NONE, e.sm.HoState)
			require.Equal(t, smf_context.Active, e.sm.State())
			require.Empty(t, upf.requests)
		})
	}
}

// A preparation that fails at the SMF, here because the AN UPF is releasing its
// association when the target's acknowledge comes: the session is not handed
// over, so a later COMPLETED leaves its downlink on the source.
func TestHandoverCompletedAfterFailedPreparation(t *testing.T) {
	e, upf := newHandoverTestEnv(t)
	anUPF := e.sm.Tunnel.DataPathPool.GetDefaultPath().FirstDPNode.UPF
	require.True(t, anUPF.BeginAssociationRelease())
	rec := e.sendHandoverRequestAcknowledge(t)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	anUPF.EstablishAssociation(context.Background())

	requireHoState(t, e.sendHandoverCompleted(t), models.Smf_PDUSess_HoState_COMPLETED)
	require.NotContains(t, dlTunnels(t, upf.requests), hoTargetTunnel)
	require.Equal(t, hoSourceTunnel, anTunnel(e.sm))
}
