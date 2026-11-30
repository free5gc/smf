package processor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestSMPolicyUpdateNotifyReportsPFCPResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  uint8
		err    error
		status int
	}{
		{"accepted", ie.CauseRequestAccepted, nil, http.StatusNoContent},
		{"rejected", ie.CauseRequestRejected, nil, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newReleasedTestEnv(t)
			e.sm.SessionRules["session"] = smf_context.NewSessionRule(&models.Pcf_SMPolCtrl_SessionRule{SessRuleId: "session"})
			e.sm.Tunnel.DataPathPool[1].FirstDPNode.UpLinkTunnel.PDR.FAR.State = smf_context.RULE_UPDATE
			retired := &smf_context.DataPath{PathID: 2}
			e.sm.Tunnel.DataPathPool[2], e.sm.DataPathToBeRemoved[2] = retired, retired
			client := &modIndPFCPClient{
				cause: tc.cause, err: tc.err, requests: make(chan *message.SessionModificationRequest, 1),
			}
			e.p.SetActivePFCPClient(client)
			notified := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
				notified <- struct{}{}
			}))
			t.Cleanup(server.Close)
			e.sm.UpPathChgLateNotification["late"] = &smf_context.EventExposureNotification{
				Uri: server.URL, Smf_EvtExpos_NsmfEventExposureNotification: &models.Smf_EvtExpos_NsmfEventExposureNotification{},
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
			e.p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
				SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{},
			}, e.sm.Ref)
			c.Writer.WriteHeaderNow()
			require.Len(t, client.requests, 1, "exercise an actual PFCP modification")
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			require.Same(t, e.sm, smf_context.GetSMContextByRef(e.sm.Ref))
			if tc.status == http.StatusNoContent {
				require.Empty(t, e.sm.DataPathToBeRemoved)
				require.NotContains(t, e.sm.Tunnel.DataPathPool, int64(2))
				require.Empty(t, e.sm.UpPathChgLateNotification)
				select {
				case <-notified:
				case <-time.After(time.Second):
					t.Fatal("missing successful LATE notification")
				}
			} else {
				var problem models.ProblemDetails
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
				require.Equal(t, int32(tc.status), problem.Status)
				require.Equal(t, "SYSTEM_FAILURE", problem.Cause)
				require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
				require.Same(t, retired, e.sm.DataPathToBeRemoved[2])
				require.Same(t, retired, e.sm.Tunnel.DataPathPool[2])
				require.Contains(t, e.sm.UpPathChgLateNotification, "late")
				require.Equal(t, uint64(2), e.sm.PFCPContext["192.0.2.62"].RemoteSEID)
			}
		})
	}
}
