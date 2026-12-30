package processor

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	pfcp_message "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/pkg/factory"
)

func TestQuotaHoldingTimeRules(t *testing.T) {
	const qht = models.Chf_ConvCharging_TriggerType_QHT
	for _, tc := range []struct {
		name     string
		triggers []models.Chf_ConvCharging_Trigger
		seconds  int32
		offline  bool
		want     time.Duration
	}{
		{"duration only", nil, 75, false, 75 * time.Second},
		{"QHT without VTIME support", []models.Chf_ConvCharging_Trigger{{TriggerType: qht}}, 257, false, 257 * time.Second},
		{"zero", []models.Chf_ConvCharging_Trigger{{TriggerType: qht}}, 0, false, 0},
		{"negative", []models.Chf_ConvCharging_Trigger{{TriggerType: qht}}, -1, false, 0},
		{"offline", []models.Chf_ConvCharging_Trigger{{TriggerType: qht}}, 40, true, 0},
		{"empty trigger list", []models.Chf_ConvCharging_Trigger{}, 50, false, 0},
		{"only another trigger", []models.Chf_ConvCharging_Trigger{{
			TriggerType: models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED,
		}}, 35, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, sm, upfs := quotaChargingSession(t, 2)
			upf := upfs[0]
			if tc.offline {
				sm.ChargingInfo[1].ChargingMethod = models.Chf_ConvCharging_QuotaManagementIndicator_OFFLINE_CHARGING
			}
			info := quotaInfo(upf.UUID())
			info.QuotaHoldingTime, info.Triggers = tc.seconds, tc.triggers
			p.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{info})
			require.Equal(t, smf_context.RULE_CREATE, sm.GetUrrState(upfs[1].UUID(), 2))
			rule := sm.GetUrrRule(upf.UUID(), 1)
			for _, state := range []smf_context.RuleState{smf_context.RULE_INITIAL, smf_context.RULE_UPDATE} {
				sm.SetUrrState(upf.UUID(), 1, state)
				req, err := pfcp_message.BuildSessionModificationRequest(
					upf.NodeID.IP.String(), upf.UUID(), sm, nil, nil, nil, nil, []*smf_context.URR{rule})
				require.NoError(t, err)
				wire, err := req.Marshal()
				require.NoError(t, err)
				decoded, err := message.Parse(wire)
				require.NoError(t, err)
				mod := decoded.(*message.SessionModificationRequest)
				rules := mod.UpdateURR
				if state == smf_context.RULE_INITIAL {
					rules = mod.CreateURR
				}
				require.Len(t, rules, 1)
				assertHoldingTime(t, rules[0], tc.want)
			}
		})
	}
}

func assertHoldingTime(t *testing.T, rule *ie.IE, want time.Duration) {
	t.Helper()
	assert.Equal(t, want > 0, rule.HasQUHTI(), "QUHTI on IE %d", rule.Type)
	duration, err := rule.QuotaHoldingTime()
	if want == 0 {
		assert.ErrorIs(t, err, ie.ErrIENotFound)
		return
	}
	assert.NoError(t, err, "IE 71 on IE %d", rule.Type)
	assert.Equal(t, want, duration)
}

func captureQuotaUpdates(t *testing.T, p *Processor) <-chan *ie.IE {
	t.Helper()
	updates := make(chan *ie.IE, 1)
	p.SetActivePFCPClient(&chargingPFCPClient{modify: func(
		req *message.SessionModificationRequest, _ *net.UDPAddr, local uint64,
	) (*message.SessionModificationResponse, error) {
		wire, err := req.Marshal()
		require.NoError(t, err)
		decoded, err := message.Parse(wire)
		require.NoError(t, err)
		mod := decoded.(*message.SessionModificationRequest)
		require.Len(t, mod.UpdateURR, 1)
		require.Empty(t, updates)
		updates <- mod.UpdateURR[0]
		return message.NewSessionModificationResponse(
			0, 0, local, req.Sequence(), 0, ie.NewCause(ie.CauseRequestAccepted)), nil
	}})
	return updates
}

func TestQuotaHoldingTimeReport(t *testing.T) {
	p, sm, upfs := quotaChargingSession(t, 1)
	upf := upfs[0]
	addr := upf.NodeID.IP.String()
	delete(sm.PFCPContext, addr)
	sm.AllocateLocalSEIDForDataPath(&smf_context.DataPath{FirstDPNode: &smf_context.DataPathNode{UPF: upf}})
	session := sm.PFCPContext[addr]
	session.RemoteSEID = 200
	sm.UrrReports = nil
	info := quotaInfo(upf.UUID())
	info.QuotaHoldingTime = 12
	info.Triggers = append(info.Triggers, models.Chf_ConvCharging_Trigger{
		TriggerType: models.Chf_ConvCharging_TriggerType_QHT,
	})
	p.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{info})

	requests := make(chan models.Chf_ConvCharging_ChargingDataRequest, 1)
	server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req models.Chf_ConvCharging_ChargingDataRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		requests <- req
		renewal := quotaInfo(upf.UUID())
		renewal.Triggers = nil
		renewal.QuotaHoldingTime = 30
		chargingSuccess(t, w, &req, renewal)
	})
	sm.SelectedCHFProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
	updates := captureQuotaUpdates(t, p)
	report := message.NewSessionReportRequest(0, 0, session.LocalSEID, 1, 0, ie.NewReportType(0, 0, 1, 0),
		ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(1), ie.NewURSEQN(1),
			ie.NewUsageReportTrigger(0x08, 0, 0), ie.NewVolumeMeasurement(7, 42, 12, 30, 0, 0, 0)))
	wire, err := report.Marshal()
	require.NoError(t, err)
	parsed, err := message.Parse(wire)
	require.NoError(t, err)
	cause, _ := p.HandleSessionReportRequest(parsed.(*message.SessionReportRequest), &net.UDPAddr{IP: upf.NodeID.IP})
	require.Equal(t, ie.CauseRequestAccepted, cause)
	require.Len(t, requests, 1)
	req := <-requests
	require.Len(t, req.MultipleUnitUsage, 1)
	group := req.MultipleUnitUsage[0]
	require.Equal(t, info.RatingGroup, group.RatingGroup)
	require.Equal(t, upf.UUID(), group.UPFID)
	require.Len(t, group.UsedUnitContainer, 1)
	used := group.UsedUnitContainer[0]
	require.Equal(t, uint64(42), used.TotalVolume)
	require.Len(t, used.Triggers, 1)
	require.Equal(t, models.Chf_ConvCharging_TriggerType_QHT, used.Triggers[0].TriggerType)
	require.Equal(t, models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT, used.Triggers[0].TriggerCategory)
	require.Len(t, updates, 1)
	update := <-updates
	assertHoldingTime(t, update, 30*time.Second)
	require.True(t, update.HasVOLQU())
}

func TestQuotaHoldingTimeRenewal(t *testing.T) {
	p, sm, upfs := quotaChargingSession(t, 1)
	p.ProcessorSmf.(*chargingReleaseOrderApp).cfg = &factory.Config{Configuration: &factory.Configuration{
		Charging: &factory.Charging{DefaultQuotaHoldingTime: 90},
	}}
	upf := upfs[0]
	upf.SetUPFunctionFeatures([]byte{0, 0, 0, 4})
	const triggers = `,"triggers":[{"triggerType":"QHT"},` +
		`{"triggerType":"VALIDITY_TIME"},{"triggerType":"QUOTA_EXHAUSTED"}]`
	steps := []struct {
		fields        string
		seconds       int
		otherTriggers bool
	}{
		{triggers, 90, true},
		{`,"quotaHoldingTime":0`, 0, true},
		{`,"quotaHoldingTime":13`, 13, true},
		{`,"triggers":[],"quotaHoldingTime":17`, 0, false},
		{``, 0, false},
		{triggers + `,"quotaHoldingTime":31`, 31, true},
	}
	server := chargingReleaseOrderServer(t, func(w http.ResponseWriter, r *http.Request) {
		var req models.Chf_ConvCharging_ChargingDataRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		seq := req.InvocationSequenceNumber
		w.Header().Set("Content-Type", "application/json")
		_, err := fmt.Fprintf(w, `{"invocationSequenceNumber":%d,"multipleUnitInformation":[`+
			`{"ratingGroup":10,"uPFID":%q,"grantedUnit":{"totalVolume":999},"validityTime":60%s}]}`,
			seq, upf.UUID(), steps[seq-1].fields)
		require.NoError(t, err)
	})
	sm.SelectedCHFProfile = chargingReleaseOrderProfile(models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING, server.URL)
	updates := captureQuotaUpdates(t, p)
	report := sm.UrrReports[0]
	for i, step := range steps {
		sm.UrrReports = []smf_context.UsageReport{report}
		p.ReportUsageAndUpdateQuota(sm)
		require.Len(t, updates, 1, "step %d", i)
		update := <-updates
		assertHoldingTime(t, update, time.Duration(step.seconds)*time.Second)
		require.Equal(t, step.otherTriggers, update.HasQUVTI())
		require.Equal(t, step.otherTriggers, update.HasVOLQU())
	}
}

func TestQuotaHoldingTimeExpiryDiscardsCredit(t *testing.T) {
	p, sm, upfs := quotaChargingSession(t, 1)
	upf := upfs[0]
	info := quotaInfo(upf.UUID())
	info.Triggers = []models.Chf_ConvCharging_Trigger{{TriggerType: models.Chf_ConvCharging_TriggerType_QHT}}
	info.QuotaHoldingTime = 17
	p.updateGrantedQuota(sm, []models.Chf_ConvCharging_MultipleUnitInformation{info})
	rule := sm.GetUrrRule(upf.UUID(), 1)
	require.Equal(t, uint64(100), rule.VolumeQuota)
	expired := ie.NewUsageReportWithinSessionReportRequest(ie.NewURRID(1), ie.NewUsageReportTrigger(8, 0, 0))
	require.Error(t, sm.HandleReportsAtomically([]*ie.IE{expired, nil}, upf.NodeID, ""))
	require.Equal(t, uint64(100), rule.VolumeQuota)
	require.NoError(t, sm.HandleReportsAtomically([]*ie.IE{expired}, upf.NodeID, ""))
	require.Zero(t, rule.VolumeQuota)
	require.Zero(t, rule.QuotaHoldingTime)
	require.True(t, rule.VolumeQuotaPresent)
	require.False(t, rule.ReportingTrigger.HasQUHTI())
}
