package processor

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	pfcp_message "github.com/free5gc/smf/internal/pfcp/message"
)

func TestVolumeLimitPFCPThreshold(t *testing.T) {
	for _, tc := range []struct {
		name        string
		flow        bool
		legacy      int32
		limit, want uint64
	}{
		{name: "session 64-bit only", limit: 1<<40 + 7, want: 1<<40 + 7},
		{name: "flow 64-bit only", flow: true, limit: 1 << 35, want: 1 << 35},
		{name: "prefer 64-bit", legacy: 3600, limit: 4200, want: 4200},
		{name: "legacy flow", flow: true, legacy: 3600, want: 3600},
		{name: "zero"},
		{name: "negative legacy", legacy: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 1)
			upf := upfs[0]
			rule := sm.UrrTable[upf.UUID()][1].Rule
			category := models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT
			if tc.flow {
				sm.ChargingInfo[1].ChargingLevel = smf_context.FlowCharging
				sm.ChargingInfo[1].ChargingMethod = models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING
				category = models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT
			}
			info := models.Chf_ConvCharging_MultipleUnitInformation{
				UPFID: upf.UUID(), RatingGroup: 10,
				Triggers: []models.Chf_ConvCharging_Trigger{{
					TriggerType:     models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT,
					TriggerCategory: category, VolumeLimit: tc.legacy, VolumeLimit64: tc.limit,
				}},
			}
			defer stopChargingTimers(sm)
			p.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{info})
			request, err := pfcp_message.BuildSessionModificationRequest(
				upf.NodeID.IP.String(), upf.UUID(), sm, nil, nil, nil, nil, []*smf_context.URR{rule})
			require.NoError(t, err)
			wire, err := request.Marshal()
			require.NoError(t, err)
			decoded, err := message.Parse(wire)
			require.NoError(t, err)
			updates := decoded.(*message.SessionModificationRequest).UpdateURR
			require.Len(t, updates, 1)
			require.Equal(t, tc.want > 0, updates[0].HasVOLTH())
			require.False(t, updates[0].HasVOLQU())
			threshold, err := updates[0].VolumeThreshold()
			if tc.want == 0 {
				require.ErrorIs(t, err, ie.ErrIENotFound)
				return
			}
			require.NoError(t, err)
			require.True(t, threshold.HasTOVOL())
			require.False(t, threshold.HasULVOL())
			require.False(t, threshold.HasDLVOL())
			require.Equal(t, tc.want, threshold.TotalVolume)
		})
	}
}

func TestVolumeLimitSessionReport(t *testing.T) {
	for _, tc := range []struct {
		name          string
		flow, release bool
	}{
		{name: "immediate session"},
		{name: "deferred flow on update", flow: true},
		{name: "deferred flow on release", flow: true, release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 1)
			upf := upfs[0]
			delete(sm.PFCPContext, upf.NodeID.IP.String())
			sm.AllocateLocalSEIDForUPPath(smf_context.UPPath{{NodeID: upf.NodeID, UPF: upf}})
			session := sm.PFCPContext[upf.NodeID.IP.String()]
			session.RemoteSEID = 200
			category := models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT
			if tc.flow {
				sm.ChargingInfo[1].ChargingLevel = smf_context.FlowCharging
				category = models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT
			}
			info := quotaInfo(upf.UUID())
			info.Triggers = append(info.Triggers, models.Chf_ConvCharging_Trigger{
				TriggerType: models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT, TriggerCategory: category,
				VolumeLimit64: 60,
			})
			var calls atomic.Int32
			requests := make(chan models.Chf_ConvCharging_ChargingDataRequest, 3)
			server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
				var request models.Chf_ConvCharging_ChargingDataRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				if calls.Add(1) == 1 {
					chargingSuccess(t, w, &request, info)
					return
				}
				requests <- request
				if strings.HasSuffix(r.URL.Path, "/release") {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				chargingSuccess(t, w, &request)
			})
			sm.SelectedCHFProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
			var updates []*ie.IE
			p.SetActivePFCPClient(&chargingPFCPClient{modify: func(req *message.SessionModificationRequest,
				_ *net.UDPAddr, local uint64,
			) (*message.SessionModificationResponse, error) {
				updates = append(updates, req.UpdateURR...)
				return message.NewSessionModificationResponse(0, 0, local, req.Sequence(), 0,
					ie.NewCause(ie.CauseRequestAccepted)), nil
			}})
			// The initial quota response carries only volumeLimit64 over HTTP/2.
			p.ReportUsageAndUpdateQuota(sm)
			require.Len(t, updates, 1)
			threshold, err := updates[0].VolumeThreshold()
			require.NoError(t, err)
			require.Equal(t, uint64(60), threshold.TotalVolume)
			require.Empty(t, sm.UrrReports)

			report := func(seq uint32, trigger *ie.IE, volume uint64) {
				t.Helper()
				req := message.NewSessionReportRequest(0, 0, session.LocalSEID, seq, 0, ie.NewReportType(0, 0, 1, 0),
					ie.NewUsageReportWithinSessionReportRequest(
						ie.NewURRID(1), ie.NewURSEQN(seq-1), trigger, ie.NewVolumeMeasurement(1, volume, 0, 0, 0, 0, 0)))
				cause, seid := p.HandleSessionReportRequest(req, nil)
				require.Equal(t, ie.CauseRequestAccepted, cause)
				require.Equal(t, session.RemoteSEID, seid)
			}
			report(1, ie.NewUsageReportTrigger(2, 0), 60)
			var triggered time.Time
			if tc.flow {
				require.Empty(t, requests)
				require.Len(t, sm.UrrReports, 1)
				triggered = sm.UrrReports[0].TriggerTime
				require.False(t, triggered.IsZero())
				p.flushPendingUsage(sm)
				require.Empty(t, requests)
				if tc.release {
					require.NoError(t, p.ReleaseChargingSession(sm))
				} else {
					report(2, ie.NewUsageReportTrigger(0, 1), 40)
				}
			}
			require.Len(t, requests, 1)
			usage := (<-requests).MultipleUnitUsage
			require.Len(t, usage, 1)
			units := usage[0].UsedUnitContainer
			if tc.flow && !tc.release {
				require.Len(t, units, 2)
				require.Equal(t, models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED, units[1].Triggers[0].TriggerType)
			} else {
				require.Len(t, units, 1)
			}
			if tc.flow {
				require.NotNil(t, units[0].TriggerTimestamp)
				require.True(t, triggered.Equal(*units[0].TriggerTimestamp))
			}
			require.Equal(t, uint64(60), units[0].TotalVolume)
			require.Len(t, units[0].Triggers, 1)
			require.Equal(t, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT, units[0].Triggers[0].TriggerType)
			require.Equal(t, category, units[0].Triggers[0].TriggerCategory)
			require.Empty(t, sm.UrrReports)
		})
	}
}

func TestVolumeLimitAndQuotaThreshold(t *testing.T) {
	const (
		limit     = models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT
		quota     = models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD
		exhausted = models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED
	)
	for _, tc := range []struct {
		name              string
		threshold, volume uint64
		volqu             uint8
		want, additional  models.Chf_ConvCharging_TriggerType
	}{
		{name: "quota first", threshold: 30, volume: 30, want: quota},
		{name: "both reached", threshold: 40, volume: 40, want: limit, additional: quota},
		{name: "overshoot", threshold: 42, volume: 45, want: limit, additional: quota},
		{name: "also exhausted", threshold: 80, volume: 100, volqu: 1, want: limit, additional: exhausted},
		{name: "deferred before quota", threshold: 65, volume: 40, want: limit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 1)
			upf := upfs[0]
			sm.ChargingInfo[1].ChargingLevel = smf_context.FlowCharging
			sm.UrrReports = nil
			info := quotaInfo(upf.UUID())
			info.Triggers = append(info.Triggers, models.Chf_ConvCharging_Trigger{
				TriggerType: limit, TriggerCategory: models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT, VolumeLimit64: 40,
			}, models.Chf_ConvCharging_Trigger{TriggerType: quota})
			info.VolumeQuotaThreshold = 100 - tc.threshold
			p.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{info})
			sm.SetUrrState(upf.UUID(), 1, smf_context.RULE_CREATE)
			rule := sm.UrrTable[upf.UUID()][1].Rule
			require.Equal(t, min(uint64(40), tc.threshold), rule.VolumeThreshold)
			require.Equal(t, uint64(100), rule.VolumeQuota)
			require.True(t, rule.ReportingTrigger.HasVOLQU())
			report := func(vol uint64) {
				t.Helper()
				require.NoError(t, sm.HandleReportsAtomically([]*ie.IE{
					ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(1), ie.NewUsageReportTrigger(2, tc.volqu),
						ie.NewVolumeMeasurement(1, vol, 0, 0, 0, 0, 0)),
				}, upf.NodeID, ""))
			}
			report(tc.volume)
			require.Len(t, sm.UrrReports, 1)
			require.Equal(t, tc.want, sm.UrrReports[0].ReportTpye)
			if tc.want == quota || tc.additional != "" {
				require.True(t, hasImmediateUsage(sm, sm.UrrReports))
				units := buildMultiUnitUsage(sm, sm.UrrReports)[0].UsedUnitContainer
				require.Len(t, units, 1)
				require.Equal(t, tc.volume, units[0].TotalVolume)
				if tc.additional != "" {
					require.Len(t, units[0].Triggers, 2)
					require.Equal(t, tc.additional, units[0].Triggers[1].TriggerType)
				}
				return
			}

			require.False(t, hasImmediateUsage(sm, sm.UrrReports))
			calls := 0
			p.SetActivePFCPClient(&chargingPFCPClient{modify: func(req *message.SessionModificationRequest,
				_ *net.UDPAddr, local uint64,
			) (*message.SessionModificationResponse, error) {
				calls++
				wire, err := req.Marshal()
				require.NoError(t, err)
				decoded, err := message.Parse(wire)
				require.NoError(t, err)
				updates := decoded.(*message.SessionModificationRequest).UpdateURR
				require.Len(t, updates, 1)
				next, err := updates[0].VolumeThreshold()
				require.NoError(t, err)
				require.Equal(t, uint64(25), next.TotalVolume)
				_, err = updates[0].VolumeQuota()
				require.ErrorIs(t, err, ie.ErrIENotFound)
				return message.NewSessionModificationResponse(0, 0, local, req.Sequence(), 0,
					ie.NewCause(ie.CauseRequestAccepted)), nil
			}})
			p.adjustDeferredThresholds(sm, upf, sm.UrrReports)
			require.Equal(t, 1, calls)
			require.Equal(t, uint64(25), rule.VolumeThreshold)
			report(25)
			require.True(t, hasImmediateUsage(sm, sm.UrrReports))
			require.Equal(t, quota, sm.UrrReports[1].ReportTpye)
		})
	}
}
