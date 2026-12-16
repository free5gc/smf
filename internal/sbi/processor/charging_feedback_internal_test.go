package processor

import (
	"encoding/json"
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestChargingTriggerUpdates(t *testing.T) {
	for _, tc := range []struct {
		name             string
		reply            string
		quota, threshold uint64
		omit             bool
	}{
		{"omitted", `{"grantedUnit":{"totalVolume":700}}`, 700, 500, false},
		{"updated value", `{"grantedUnit":{"totalVolume":700},"volumeQuotaThreshold":100}`, 700, 600, false},
		{"zero value", `{"grantedUnit":{"totalVolume":700},"volumeQuotaThreshold":0}`, 700, 0, false},
		{
			"repeat trigger",
			`{"grantedUnit":{"totalVolume":700},"triggers":[{"triggerType":"QUOTA_THRESHOLD"}]}`, 700, 500, false,
		},
		{"query after omitted owner", `{"volumeQuotaThreshold":100}`, 1000, 500, true},
		{"expiry", `{"volumeQuotaThreshold":100}`, 1000, 0, true},
		{"query new value", `{"volumeQuotaThreshold":100}`, 1000, 600, true},
		{"query", `{}`, 1000, 800, true},
		{"explicit empty", `{"grantedUnit":{"totalVolume":700},"triggers":[]}`, 700, 0, false},
		{"reporting only", `{"triggers":[{"triggerType":"QUOTA_EXHAUSTED"}]}`, 900, 0, true},
		{"zero", `{"grantedUnit":{"totalVolume":0}}`, 0, 0, false},
		{"below threshold", `{"grantedUnit":{"totalVolume":100}}`, 100, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 1)
			id := upfs[0].UUID()
			rule := sm.UrrTable[id][1].Rule
			var wire []byte
			client := &chargingPFCPClient{modify: func(request *message.SessionModificationRequest,
				_ *net.UDPAddr, local uint64,
			) (*message.SessionModificationResponse, error) {
				var err error
				wire, err = request.Marshal()
				require.NoError(t, err)
				return message.NewSessionModificationResponse(
					0, 0, local, request.Sequence(), 0, ie.NewCause(ie.CauseRequestAccepted)), nil
			}}
			p.SetActivePFCPClient(client)
			send := func(payload string, quota, threshold uint64, omit bool) {
				t.Helper()
				server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
					var request models.Chf_ConvCharging_ChargingDataRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					if payload == "" {
						w.Header().Set("Content-Type", "application/json")
						require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
							"invocationSequenceNumber": request.InvocationSequenceNumber,
						}))
						return
					}
					var unit map[string]any
					require.NoError(t, json.Unmarshal([]byte(payload), &unit))
					unit["ratingGroup"], unit["uPFID"] = 10, id
					w.Header().Set("Content-Type", "application/json")
					require.NoError(t, json.NewEncoder(w).Encode(map[string]any{
						"invocationSequenceNumber": request.InvocationSequenceNumber,
						"multipleUnitInformation":  []any{unit},
					}))
				})
				sm.SelectedCHFProfile = chargingReleaseOrderProfile(
					models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
				wire = nil
				retry := tc.name == "query after omitted owner" && quota == 1000 && threshold == 500
				if retry {
					p.SetActivePFCPClient(nil)
				}
				p.ReportUsageAndUpdateQuota(sm)
				if retry {
					require.True(t, pendingChargingWork(t, p, sm).prepared)
					p.SetActivePFCPClient(client)
					retryChargingNow(p)
					require.Equal(t, uint64(400), rule.ReportedVolume)
				}
				state, err := sm.ChargingUpdateResult()
				require.NoError(t, err)
				require.Equal(t, smf_context.ChargingUpdateIdle, state)
				if payload == "" {
					require.Empty(t, wire)
					return
				}
				decoded, err := message.Parse(wire)
				require.NoError(t, err)
				updates := decoded.(*message.SessionModificationRequest).UpdateURR
				require.Len(t, updates, 1)
				update := updates[0]
				require.Equal(t, quota, rule.VolumeQuota)
				require.True(t, update.HasVOLQU())
				q, err := update.VolumeQuota()
				if omit {
					require.ErrorIs(t, err, ie.ErrIENotFound)
				} else {
					require.NoError(t, err)
					require.True(t, q.HasTOVOL())
					require.Equal(t, quota, q.TotalVolume)
				}
				require.Equal(t, threshold != 0, update.HasVOLTH())
				v, err := update.VolumeThreshold()
				if threshold == 0 || (omit && threshold == 800) {
					require.ErrorIs(t, err, ie.ErrIENotFound)
				} else {
					require.NoError(t, err)
					require.True(t, v.HasTOVOL())
					require.Equal(t, threshold, v.TotalVolume)
				}
			}
			initial := uint64(1000)
			if tc.omit && tc.quota == 900 {
				initial = 900
			}
			first, err := json.Marshal(map[string]any{
				"grantedUnit": map[string]uint64{"totalVolume": initial}, "volumeQuotaThreshold": 200,
				"triggers": []any{map[string]string{"triggerType": "QUOTA_THRESHOLD"}},
			})
			require.NoError(t, err)
			send(string(first), initial, initial-200, false)
			sm.UrrReports = []smf_context.UsageReport{{
				UrrId: 1, UpfId: id, TotalVolume: initial - 200,
				ReportTpye: models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD,
			}}
			if tc.omit && tc.quota == 1000 {
				sm.UrrReports[0].TotalVolume = 300
				sm.UrrReports[0].ReportTpye = models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT
				if tc.name == "expiry" {
					sm.UrrReports[0].ReportTpye = models.Chf_ConvCharging_TriggerType_VALIDITY_TIME
				}
			}
			if tc.name == "query after omitted owner" {
				report := sm.UrrReports[0]
				send("", 1000, 0, true)
				report.TotalVolume = 100
				sm.UrrReports = []smf_context.UsageReport{report}
			}
			send(tc.reply, tc.quota, tc.threshold, tc.omit)
		})
	}
}
