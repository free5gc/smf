package processor

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	nasie "github.com/free5gc/nas/ie"
	nasMessage "github.com/free5gc/nas/message"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smfcontext "github.com/free5gc/smf/internal/context"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/util/metrics/utils"
)

type issue1280Client struct {
	fakeActivePFCPClient
	mu               sync.Mutex
	requests         []*message.SessionModificationRequest
	rejection        *message.SessionModificationResponse
	outcome          string
	remotePrecedence uint32
}

func (c *issue1280Client) SendSessionModificationRequest(
	_ context.Context, r *message.SessionModificationRequest, _ *net.UDPAddr, localSEID uint64,
) (*message.SessionModificationResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wire, err := r.Marshal()
	if err != nil {
		return nil, err
	}
	parsed, err := message.ParseSessionModificationRequest(wire)
	if err != nil {
		return nil, err
	}
	c.requests = append(c.requests, parsed)
	first := len(c.requests) == 1
	if first && c.outcome == "send_error" {
		return nil, errors.New("in-process mock: request never sent")
	}
	// TS 29.244 V17.10.0 / V18.8.0, 6.3.3.3 and Table 7.5.5.1-1:
	// an explicit rule failure leaves the old context, and identifies the rule.
	if first && c.outcome == "reject" {
		response := message.NewSessionModificationResponse(0, 0, localSEID, r.Sequence(), 0,
			ie.NewCause(73), ie.NewFailedRuleID(0, 1))
		wire, err = response.Marshal()
		if err != nil {
			return nil, err
		}
		c.rejection, err = message.ParseSessionModificationResponse(wire)
		return c.rejection, err
	}
	if !first || c.outcome != "timeout_not_applied" {
		for _, pdr := range parsed.UpdatePDR {
			id, decodeErr := pdr.PDRID()
			if decodeErr != nil {
				return nil, decodeErr
			}
			if id != 1 {
				return nil, errors.New("unexpected PDR ID")
			}
			c.remotePrecedence, err = pdr.Precedence()
			if err != nil {
				return nil, err
			}
		}
	}
	// 6.4 does not let the application infer remote failure from a lost reply.
	if first && (c.outcome == "timeout_applied" || c.outcome == "timeout_not_applied") {
		return nil, context.DeadlineExceeded
	}
	return message.NewSessionModificationResponse(0, 0, localSEID, r.Sequence(), 0, ie.NewCause(1)), nil
}

func issue1280Env(t *testing.T, outcome string) (*Processor, *smfcontext.SMContext, *PFCPState, *issue1280Client) {
	t.Helper()
	require.NoError(t, smfcontext.InitSmfContext(&factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "issue1280 isolated mock"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}))
	nodeID := pfcptype.NodeID{NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: net.ParseIP("192.0.2.128").To4()}
	upf := smfcontext.NewUPF(&nodeID, nil)
	upf.EstablishAssociation(context.Background())
	t.Cleanup(func() { upf.CancelAssociation(); smfcontext.RemoveUPFNodeByNodeID(nodeID) })
	sm := smfcontext.NewSMContext("imsi-208930000000128", 10)
	t.Cleanup(func() { smfcontext.RemoveSMContext(sm.Ref) })
	far := &smfcontext.FAR{FARID: 1, State: smfcontext.RULE_CREATE, ApplyAction: pfcptype.ApplyAction{Drop: true}}
	pdr := &smfcontext.PDR{PDRID: 1, State: smfcontext.RULE_UPDATE, Precedence: 20, FAR: far}
	sm.PFCPContext[nodeID.IP.String()] = &smfcontext.PFCPSessionContext{
		NodeID: nodeID, UPF: upf, LocalSEID: 101, RemoteSEID: 202, PDRs: map[uint16]*smfcontext.PDR{1: pdr},
	}
	node := smfcontext.NewDataPathNode()
	node.UPF, node.UpLinkTunnel.PDR = upf, pdr
	sm.Tunnel.DataPathPool[1] = &smfcontext.DataPath{Activated: true, FirstDPNode: node}
	state := &PFCPState{upf: upf, pdrList: []*smfcontext.PDR{pdr}, farList: []*smfcontext.FAR{far}}
	client := &issue1280Client{outcome: outcome, remotePrecedence: 10}
	p := &Processor{}
	p.SetActivePFCPClient(client)
	return p, sm, state, client
}

func issue1280CheckRejection(t *testing.T, client *issue1280Client) {
	t.Helper()
	if client.outcome != "reject" {
		return
	}
	require.NotNil(t, client.rejection)
	cause, err := client.rejection.Cause.Cause()
	require.NoError(t, err)
	require.Equal(t, uint8(73), cause)
	id, err := client.rejection.FailedRuleID.FailedRuleID()
	require.NoError(t, err)
	require.Equal(t, uint32(1), id)
	kind, err := client.rejection.FailedRuleID.RuleIDType()
	require.NoError(t, err)
	require.Equal(t, uint8(0), kind)
}

// These exercise real failure handling and subsequent caller behavior. Only
// the external PFCP client is replaced; production state/cleanup are untouched.
func TestIssue1280FailedUpdateRemainsDeliverable(t *testing.T) {
	for _, outcome := range []string{"reject", "send_error"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, state, client := issue1280Env(t, outcome)
			ch := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result := <-ch
			require.Equal(t, smfcontext.SessionUpdateFailed, result.Status)
			require.Error(t, result.Err)
			issue1280CheckRejection(t, client)
			require.Equal(t, uint32(10), client.remotePrecedence)
			require.Len(t, client.requests[0].UpdatePDR, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result = <-ch
			_, recovering := p.pfcpRecoveries.Load(sm)
			require.False(t, recovering, "known failures allow a later modification without releasing the session")
			t.Logf("second status=%v, UpdatePDR counts=%d/%d, local target=20 remote=%d",
				result.Status, len(client.requests[0].UpdatePDR), len(client.requests[1].UpdatePDR), client.remotePrecedence)
			require.Len(t, client.requests[1].UpdatePDR, 1, "pending PDR must reach the peer on the next opportunity")
			require.Equal(t, uint32(20), client.remotePrecedence)
		})
	}
}

func TestIssue1280ActivationRetriesPendingUpdate(t *testing.T) {
	for _, outcome := range []string{"reject", "send_error", "accept"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, _, client := issue1280Env(t, outcome)
			var callbacks []bool
			notify := func(_ *smfcontext.SMContext, success bool) { callbacks = append(callbacks, success) }
			p.ActivateUPFSession(sm, notify)
			issue1280CheckRejection(t, client)
			p.ActivateUPFSession(sm, notify)
			wantCount := 2
			wantCallbacks := []bool{false, true}
			if outcome == "accept" {
				wantCount, wantCallbacks = 1, []bool{true, true}
			}
			t.Logf("callbacks=%v client calls=%d remote=%d", callbacks, len(client.requests), client.remotePrecedence)
			require.Equal(t, wantCallbacks, callbacks)
			require.Len(t, client.requests, wantCount, "failed modification cannot become an unchanged-UPF skip")
			require.Equal(t, uint32(20), client.remotePrecedence)
		})
	}
}

func TestIssue1280TimeoutHasUnknownRemoteOutcome(t *testing.T) {
	for _, outcome := range []string{"timeout_applied", "timeout_not_applied"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, state, client := issue1280Env(t, outcome)
			ch := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result := <-ch
			require.Equal(t, smfcontext.SessionUpdateFailed, result.Status)
			require.ErrorIs(t, result.Err, context.DeadlineExceeded)
			wantRemote := uint32(10)
			if outcome == "timeout_applied" {
				wantRemote = 20
			}
			require.Equal(t, wantRemote, client.remotePrecedence)
			t.Logf("same local state=%d and timeout error, different remote precedence=%d",
				state.pdrList[0].State, client.remotePrecedence)
		})
	}
}

func TestIssue1280UncertainModificationReleasesPDUSession(t *testing.T) {
	business_metrics.GetPduSessionHandlerMetrics("free5gc", smfcontext.CountSMContextsByState)
	business_metrics.EnablePduSessionMetrics()
	utils.EnableBusinessMetrics()
	releaseSuccess := business_metrics.PduSessionReleaseCounter.WithLabelValues(
		business_metrics.RELEASE_TRIGGER_PFCP_OUTCOME_UNKNOWN, utils.SuccessMetric, business_metrics.PDU_SESSION_EMPTY_CAUSE)
	releaseFailure := business_metrics.PduSessionReleaseCounter.WithLabelValues(
		business_metrics.RELEASE_TRIGGER_PFCP_OUTCOME_UNKNOWN, utils.FailureMetric,
		business_metrics.RELEASE_PFCP_DELETION_FAILURE)

	for _, tc := range []struct {
		name        string
		upState     models.Smf_PDUSess_UpCnxState
		deleteCause uint8
	}{
		{"timeout_applied", models.Smf_PDUSess_UpCnxState_ACTIVATED, ie.CauseRequestAccepted},
		{"timeout_not_applied", models.Smf_PDUSess_UpCnxState_DEACTIVATED, ie.CauseSessionContextNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, sm, state, client := issue1280Env(t, tc.name)
			p := newEventExposureProcessor(t)
			p.SetActivePFCPClient(client)
			sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
				Supi: "imsi-208930000000128", PduSessionId: 10,
			}
			sm.UpCnxState = tc.upState
			sm.SetState(smfcontext.Active)
			if tc.upState == models.Smf_PDUSess_UpCnxState_ACTIVATED {
				sm.Tunnel.ANInformation.IPAddress = net.ParseIP("192.0.2.129")
			}
			session := sm.PFCPContext["192.0.2.128"]
			oldConfig := factory.SmfConfig
			factory.SmfConfig = &factory.Config{Configuration: &factory.Configuration{T3592: &factory.TimerValue{}}}
			t.Cleanup(func() { factory.SmfConfig = oldConfig })

			var deletes []uint64
			client.deleteCtx = func(
				_ context.Context, req *message.SessionDeletionRequest, _ *net.UDPAddr, localSEID uint64,
			) (*message.SessionDeletionResponse, error) {
				deletes = append(deletes, req.SEID())
				if len(deletes) == 1 {
					return nil, errors.New("UPF temporarily unavailable")
				}
				responseSEID := localSEID
				if tc.deleteCause == ie.CauseSessionContextNotFound {
					responseSEID = 0
				}
				return message.NewSessionDeletionResponse(0, 0, responseSEID, req.Sequence(), 0,
					ie.NewCause(tc.deleteCause)), nil
			}
			transfers := make(chan models.N1N2MessageTransferRequestBody, 3)
			notifications := make(chan struct{}, 1)
			deregistrations := make(chan string, 1)
			amf := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete {
					deregistrations <- r.URL.Path
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Path == "/status" {
					notifications <- struct{}{}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				payload, err := io.ReadAll(r.Body)
				if !assert.NoError(t, err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var request models.N1N2MessageTransferRequestBody
				if !assert.NoError(t, openapi.Deserialize(&request, payload, r.Header.Get("Content-Type"))) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				transfers <- request
				if len(transfers) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				cause := models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED
				if tc.upState == models.Smf_PDUSess_UpCnxState_ACTIVATED {
					cause = models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED
				}
				_, writeErr := io.WriteString(w, `{"cause":"`+string(cause)+`"}`)
				assert.NoError(t, writeErr)
			})
			sm.CommunicationClientApiPrefix = amf.URL
			sm.SmStatusNotifyUri = amf.URL + "/status"
			self := smfcontext.GetSelf()
			oldUDM := self.UDMProfile
			self.UDMProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NUDM_UECM, amf.URL)
			t.Cleanup(func() { self.UDMProfile = oldUDM })
			sm.UeCmRegistered = true

			successBefore := testutil.ToFloat64(releaseSuccess)
			failureBefore := testutil.ToFloat64(releaseFailure)
			result := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, result, "")
			require.ErrorIs(t, (<-result).Err, context.DeadlineExceeded)
			now := time.Now()
			p.retryPendingCharging(t.Context(), now)
			require.Equal(t, []uint64{202}, deletes, "recovery must initiate PFCP deletion")
			require.InDelta(t, failureBefore+1, testutil.ToFloat64(releaseFailure), 0)
			require.InDelta(t, successBefore, testutil.ToFloat64(releaseSuccess), 0)
			require.Equal(t, uint64(202), session.RemoteSEID)
			require.Empty(t, transfers)
			p.modifyExistingPfcpSession(sm, state, result, "")
			require.Error(t, (<-result).Err)
			require.Len(t, client.requests, 1, "do not replay the timed-out modification")

			p.retryPendingCharging(t.Context(), now.Add(time.Minute))
			require.Equal(t, []uint64{202, 202}, deletes)
			require.Zero(t, session.RemoteSEID)
			require.NoError(t, session.RuleStateError)
			require.Len(t, transfers, 1, "start AMF release after N4 is gone")
			p.retryPendingCharging(t.Context(), now.Add(2*time.Minute))
			require.Len(t, deletes, 2, "do not repeat N4 deletion after an AMF failure")
			require.InDelta(t, successBefore+1, testutil.ToFloat64(releaseSuccess), 0, "count the N4 release once")
			require.InDelta(t, failureBefore+1, testutil.ToFloat64(releaseFailure), 0, "count the N4 failure once")
			require.Len(t, transfers, 2)
			<-transfers
			request := <-transfers
			require.True(t, request.JsonData.SkipInd)
			require.Equal(t, int32(10), request.JsonData.PduSessionId)
			n1, err := nasMessage.ParseGSM(request.BinaryDataN1Message.Content)
			require.NoError(t, err)
			command, ok := n1.(*nasMessage.PDUSessRelCmd)
			require.True(t, ok)
			require.Zero(t, command.ProcedureTransactionID())
			require.Equal(t, nasie.Cause5GSM_NwFailure, command.Cause5GSM.Value)
			if tc.upState == models.Smf_PDUSess_UpCnxState_ACTIVATED {
				require.Equal(t, models.Amf_Comm_NgapIeType_PDU_RES_REL_CMD,
					request.JsonData.N2InfoContainer.SmInfo.N2InfoContent.NgapIeType)
				require.Equal(t, smfcontext.InActivePending, sm.State())
				env := &releasedTestEnv{p: p, sm: sm}
				require.Equal(t, http.StatusOK, env.update(t, models.UpdateSmContextRequestBody{
					JsonData: &models.Smf_PDUSess_SmContextUpdateData{
						N2SmInfoType: models.Smf_PDUSess_N2SmInfoType_PDU_RES_REL_RSP,
					},
				}).Code)
				complete, encodeErr := (&nasMessage.PDUSessRelComplete{PDUSessId: 10}).MarshalBinary()
				require.NoError(t, encodeErr)
				env.update(t, models.UpdateSmContextRequestBody{
					JsonData:              &models.Smf_PDUSess_SmContextUpdateData{},
					BinaryDataN1SmMessage: related("GSM_NAS", complete),
				})
			} else {
				require.Nil(t, request.JsonData.N2InfoContainer)
			}
			p.retryPendingCharging(t.Context(), now.Add(3*time.Minute))
			require.Eventually(t, func() bool { return smfcontext.GetSMContextByRef(sm.Ref) == nil },
				time.Second, time.Millisecond)
			require.Len(t, notifications, 1)
			require.Len(t, deregistrations, 1)
			require.Contains(t, <-deregistrations, "/registrations/smf-registrations/10")
			require.Nil(t, smfcontext.GetSMContextById(sm.Supi, sm.PDUSessionID))
		})
	}
}
