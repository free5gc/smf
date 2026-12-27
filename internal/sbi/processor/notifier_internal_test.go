package processor

import (
	"context"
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

func TestChargingNotificationReportsPFCPResult(t *testing.T) {
	for _, tc := range []struct {
		name       string
		cause      uint8
		err        error
		missingUPF bool
		status     int
	}{
		{"accepted", ie.CauseRequestAccepted, nil, false, http.StatusNoContent},
		{"rejected", ie.CauseRequestRejected, nil, false, http.StatusInternalServerError},
		{"timeout", 0, context.DeadlineExceeded, false, http.StatusInternalServerError},
		{"missing UPF", 0, nil, true, http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 1)
			if tc.missingUPF {
				require.True(t, smf_context.RemoveUPFNodeByNodeID(upfs[0].NodeID))
			}
			// The session already has a buffered report. A failed query must
			// not send that report as the reauthorization update.
			sm.ChargingInfo[1].ChargingMethod = models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING
			updates := make(chan struct{}, 2)
			chf := chargingReleaseOrderServer(t, func(w http.ResponseWriter, _ *http.Request) {
				updates <- struct{}{}
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write([]byte(`{}`)); err != nil {
					t.Error(err)
				}
			})
			sm.SelectedCHFProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, chf.URL)
			client := &modIndPFCPClient{
				cause: tc.cause, err: tc.err, requests: make(chan *message.SessionModificationRequest, 1),
			}
			p.SetActivePFCPClient(client)

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/notify", nil)
			p.HandleChargingNotification(c, models.Chf_ConvCharging_ChargingNotifyRequest{
				NotificationType:       models.Chf_ConvCharging_NotificationType_REAUTHORIZATION,
				ReauthorizationDetails: []models.Chf_ConvCharging_ReauthorizationDetails{{RatingGroup: 10}},
			}, sm.Ref)
			c.Writer.WriteHeaderNow()

			if tc.missingUPF {
				require.Empty(t, client.requests)
			} else {
				require.Len(t, client.requests, 1)
				query := (<-client.requests).QueryURR
				require.Len(t, query, 1)
				id, err := query[0].URRID()
				require.NoError(t, err)
				require.Equal(t, uint32(1), id)
			}
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == http.StatusNoContent {
				require.Len(t, updates, 1)
				require.Empty(t, sm.UrrReports)
				require.Empty(t, rec.Body.Bytes())
				return
			}
			require.Empty(t, updates)
			require.Len(t, sm.UrrReports, 1)
			require.Equal(t, "application/problem+json", rec.Header().Get("Content-Type"))
			var problem models.ProblemDetails
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &problem))
			require.Equal(t, int32(tc.status), problem.Status)
			require.Equal(t, "SYSTEM_FAILURE", problem.Cause)
		})
	}
}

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

// An offline usage report may be acknowledged without granting new quota.
// TS 29.512 V17.18.0, 4.2.3.2: a later valid policy update must still be processed.
func TestOfflineChargingReportAllowsPolicyUpdate(t *testing.T) {
	e := newReleasedTestEnv(t)
	chfRequests := make(chan models.Chf_ConvCharging_ChargingDataRequest, 1)
	chf := newUnencryptedHTTP2TestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/nchf-convergedcharging/v3/chargingdata/offline/update" {
			http.NotFound(w, r)
			return
		}
		var request models.Chf_ConvCharging_ChargingDataRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		chfRequests <- request
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{}`)); err != nil {
			t.Error(err)
		}
	}))
	e.sm.SelectedCHFProfile = models.Nrf_NFDisc_NFProfile{
		NfServices: []models.Nrf_NFDisc_NFService{{
			ServiceInstanceId: "offline", ServiceName: models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING,
			Scheme: "http", NfServiceStatus: "REGISTERED", IpEndPoints: testIPEndPoints(chf.URL),
			Versions: []models.Nrf_NFMgmt_NFServiceVersion{{ApiVersionInUri: "v3", ApiFullVersion: "3.0.0"}},
		}},
	}
	e.sm.ChargingDataRef = "offline"
	e.sm.ChargingInfo[1] = &smf_context.ChargingInfo{
		RatingGroup: 5, UpfId: "offline-upf",
		ChargingMethod: models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING,
	}
	e.sm.UrrTable["offline-upf"] = map[uint32]*smf_context.UrrEntry{
		1: {Rule: &smf_context.URR{URRID: 1}, State: smf_context.RULE_INITIAL, RefCount: 1},
	}
	e.sm.UrrReports = []smf_context.UsageReport{{
		UrrId: 1, UpfId: "offline-upf", ReportTpye: models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT, TotalVolume: 300,
	}}
	e.sm.SessionRules["session"] = smf_context.NewSessionRule(&models.Pcf_SMPolCtrl_SessionRule{SessRuleId: "session"})
	e.sm.SMLock.Lock()
	e.p.ReportUsageAndUpdateQuota(e.sm)
	e.sm.SMLock.Unlock()
	require.Len(t, chfRequests, 1, "exercise successful offline charging, not a skipped or failed report")
	usage := (<-chfRequests).MultipleUnitUsage
	require.Len(t, usage, 1)
	require.Nil(t, usage[0].RequestedUnit)
	require.EqualValues(t, 300, usage[0].UsedUnitContainer[0].TotalVolume)
	require.Empty(t, e.pfcp.requests, "an acknowledgement without new quota requires no N4 update")
	e.sm.Tunnel.DataPathPool[1].FirstDPNode.UpLinkTunnel.PDR.FAR.State = smf_context.RULE_UPDATE
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/update", nil)
	e.p.HandleSMPolicyUpdateNotify(c, models.Pcf_SMPolCtrl_SmPolicyNotification{
		SmPolicyDecision: &models.Pcf_SMPolCtrl_SmPolicyDecision{},
	}, e.sm.Ref)
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Len(t, e.pfcp.requests, 1, "the policy update must reach the UPF")
	require.Equal(t, smf_context.Active, e.sm.State())
}
