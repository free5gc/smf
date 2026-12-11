package processor

import (
	"context"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

const (
	policyAMFError      = "amf-error"
	policyPartialUpdate = "partial"
)

// Keep a remote rule table independently of SMF memory: an applied update can
// lose its reply. Only a confirmed deletion removes the simulated UPF session.
type policyOutcomeClient struct {
	*choosingUPF
	mu      sync.Mutex
	failure string
	rules   map[string]map[uint16]uint32
	deleted map[string]uint64
	applied bool
}

func (f *policyOutcomeClient) SendSessionModificationRequest(
	_ context.Context, req *message.SessionModificationRequest, addr *net.UDPAddr, seid uint64,
) (*message.SessionModificationResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ip := addr.IP.String()
	cause := ie.CauseRequestAccepted
	if f.failure == "rejected" || f.failure == policyPartialUpdate && ip == fteidTestPSA {
		cause = ie.CauseRequestRejected
	} else {
		for _, rule := range req.RemovePDR {
			id, err := rule.PDRID()
			if err != nil {
				panic(err)
			}
			delete(f.rules[ip], id)
		}
		for _, rule := range append(req.CreatePDR, req.UpdatePDR...) {
			id, err := rule.PDRID()
			if err != nil {
				panic(err)
			}
			precedence, err := rule.Precedence()
			if err != nil {
				panic(err)
			}
			f.rules[ip][id] = precedence
			if precedence == 200 {
				f.applied = true
			}
		}
	}
	if f.failure == "missing-session" {
		delete(f.rules, ip)
		cause = ie.CauseSessionContextNotFound
	}
	if f.failure == "lost-reply" || f.failure == "delete-timeout" || f.failure == policyAMFError {
		return nil, context.DeadlineExceeded
	}
	if f.failure == "malformed-reply" {
		return message.NewSessionModificationResponse(0, 0, seid, req.Sequence(), 0), nil
	}
	return message.NewSessionModificationResponse(0, 0, seid, req.Sequence(), 0, ie.NewCause(cause)), nil
}

func (f *policyOutcomeClient) SendSessionDeletionRequest(
	_ context.Context, req *message.SessionDeletionRequest, addr *net.UDPAddr, seid uint64,
) (*message.SessionDeletionResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ip := addr.IP.String()
	f.deleted[ip] = req.SEID()
	if f.failure == "delete-timeout" {
		return nil, context.DeadlineExceeded
	}
	cause := ie.CauseRequestAccepted
	if f.rules[ip] == nil {
		cause = ie.CauseSessionContextNotFound
	}
	delete(f.rules, ip)
	return message.NewSessionDeletionResponse(0, 0, seid, req.Sequence(), 0, ie.NewCause(cause)), nil
}

func TestSMPolicyUpdateNotifyRemoteOutcome(t *testing.T) {
	for _, failure := range []string{
		"rejected", "lost-reply", "malformed-reply", policyPartialUpdate, "delete-timeout", policyAMFError, "missing-session",
	} {
		t.Run(failure, func(t *testing.T) {
			e, initial := newFTEIDTestEnv(t, nil, failure == policyPartialUpdate)
			factory.SmfConfig.Configuration.T3592 = &factory.TimerValue{}
			require.True(t, e.activate(t))
			e.sm.SetState(smf_context.Active)
			e.sm.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATED
			client := &policyOutcomeClient{
				choosingUPF: initial, failure: failure,
				rules: map[string]map[uint16]uint32{}, deleted: map[string]uint64{},
			}
			old := map[string]map[uint16]uint32{}
			seids := map[string]uint64{}
			for ip, session := range e.sm.PFCPContext {
				client.rules[ip] = map[uint16]uint32{}
				for id, pdr := range session.PDRs {
					client.rules[ip][id] = pdr.Precedence
				}
				old[ip] = maps.Clone(client.rules[ip])
				seids[ip] = session.RemoteSEID
			}
			// This unrelated session must survive cleanup of the failed update.
			client.rules["unrelated-session"] = map[uint16]uint32{99: 77}
			e.p.SetActivePFCPClient(client)
			amfCalls := 0
			amf := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					http.Error(w, "method", http.StatusMethodNotAllowed)
					return
				}
				amfCalls++
				if failure == policyAMFError {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				require.NoError(t, json.NewEncoder(w).Encode(models.Amf_Comm_N1N2MessageTransferRspData{
					Cause: models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED,
				}))
			}))
			amf.Config.Protocols = new(http.Protocols)
			amf.Config.Protocols.SetUnencryptedHTTP2(true)
			amf.Start()
			t.Cleanup(amf.Close)
			e.sm.CommunicationClientApiPrefix = amf.URL
			update := models.Pcf_SMPolCtrl_SmPolicyNotification{SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{
				PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
					"FteidPccRule-2": fteidTestPccRule("FteidPccRule-2", 200, "192.0.2.201"),
				},
			}}
			invoke := func() *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
				e.p.HandleSMPolicyUpdateNotify(c, update, e.sm.Ref)
				c.Writer.WriteHeaderNow()
				return rec
			}
			rec := invoke()
			require.Equal(t, http.StatusInternalServerError, rec.Code, rec.Body.String())
			require.Equal(t, map[uint16]uint32{99: 77}, client.rules["unrelated-session"])
			if failure == "rejected" {
				require.Equal(t, smf_context.Active, e.sm.State())
				require.Empty(t, client.deleted)
				require.Zero(t, amfCalls)
				for ip, rules := range old {
					require.Equal(t, rules, client.rules[ip])
				}
				require.EqualValues(t, 100, e.sm.PCCRules["FteidPccRule-2"].Precedence)
				return
			}
			// TS 29.244 V17.10.0 6.4: timeout is not evidence of rejection. The
			// chosen fallback is session release (TS 23.502 V17.15.0 4.3.4.2).
			require.True(t, client.applied, "prove the UPF applied the new policy before losing the reply")
			require.NotEqual(t, smf_context.Active, e.sm.State(),
				"cannot advertise local rollback while the UPF may use the new rules")
			switch failure {
			case "lost-reply", "malformed-reply", "delete-timeout", policyAMFError:
				require.Equal(t, smf_context.PFCPModification, e.sm.State())
				require.Empty(t, client.deleted, "the background worker owns recovery")
				require.Zero(t, amfCalls)
				e.p.retryPendingCharging(t.Context(), time.Now())
			}
			require.Equal(t, seids, client.deleted, "release every UPF of this PDU session")
			wantAMFCalls := 1
			if failure == "delete-timeout" {
				wantAMFCalls = 0
				require.False(t, e.sm.PFCPReleaseDone)
				for ip, seid := range seids {
					require.Equal(t, seid, e.sm.PFCPContext[ip].RemoteSEID)
				}
			} else {
				require.True(t, e.sm.PFCPReleaseDone)
				for ip := range seids {
					require.NotContains(t, client.rules, ip)
					require.Zero(t, e.sm.PFCPContext[ip].RemoteSEID)
				}
			}
			if failure == policyAMFError {
				require.Equal(t, smf_context.InActivePending, e.sm.State())
			}
			require.Equal(t, wantAMFCalls, amfCalls)
			require.Equal(t, http.StatusInternalServerError, invoke().Code,
				"late policy retries must not revive a releasing session")
			require.Equal(t, wantAMFCalls, amfCalls)
		})
	}
}
