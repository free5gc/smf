package processor

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

const satBackhaulSessRuleID = "SessRuleId-1"

// armSatCategoryChg records the SM policy decision creating the SM policy association, whose triggers include
// SAT_CATEGORY_CHG if armed.
func armSatCategoryChg(sm *smf_context.SMContext, suppFeat string, armed bool) {
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		SuppFeat:              suppFeat,
		PolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{},
	}
	if armed {
		decision.PolicyCtrlReqTriggers = append(decision.PolicyCtrlReqTriggers,
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SAT_CATEGORY_CHG)
	}
	sm.SMLock.Lock()
	defer sm.SMLock.Unlock()
	sm.RecordSmPolicyDecision(decision)
}

// updateSatBackhaul is the AMF reporting the satellite backhaul category in an SM context update.
func updateSatBackhaul(
	t *testing.T, p *Processor, sm *smf_context.SMContext, category models.SatelliteBackhaulCategory,
) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", nil)
	p.HandlePDUSessionSMContextUpdate(c, models.UpdateSmContextRequestBody{
		JsonData: &models.Smf_PDUSess_SmContextUpdateData{SatelliteBackhaulCat: category},
	}, sm.Ref)
	require.Less(t, rec.Code, http.StatusBadRequest, rec.Body.String())
}

func satBackhaulReports(pcf *ruleReportPCF) []models.SatelliteBackhaulCategory {
	var categories []models.SatelliteBackhaulCategory
	reports := pcf.received()
	for i := range reports {
		categories = append(categories, reports[i].SatBackhaulCategory)
	}
	return categories
}

// A change of the satellite backhaul category the AMF reports is reported to the PCF that provisioned the
// SAT_CATEGORY_CHG trigger (TS 23.501 clause 5.43.4), and a return to a terrestrial backhaul as non-satellite.
func TestSatBackhaulCategoryChangeIsReportedToPcf(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	armSatCategoryChg(sm, smf_context.SmPolicySuppFeat, true)

	updateSatBackhaul(t, p, sm, models.SatelliteBackhaulCategory_GEO)
	require.Eventually(t, func() bool { return len(pcf.received()) == 1 }, 2*time.Second, 10*time.Millisecond)
	report := pcf.received()[0]
	require.Equal(t, []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
		models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SAT_CATEGORY_CHG,
	}, report.RepPolicyCtrlReqTriggers)
	require.Equal(t, models.SatelliteBackhaulCategory_GEO, report.SatBackhaulCategory)

	// the same category again is not a change
	updateSatBackhaul(t, p, sm, models.SatelliteBackhaulCategory_GEO)
	// no category reported: unchanged
	updateSatBackhaul(t, p, sm, "")
	require.Never(t, func() bool { return len(pcf.received()) > 1 }, 200*time.Millisecond, 10*time.Millisecond)

	updateSatBackhaul(t, p, sm, models.SatelliteBackhaulCategory_NON_SATELLITE)
	require.Eventually(t, func() bool { return len(pcf.received()) == 2 }, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, []models.SatelliteBackhaulCategory{
		models.SatelliteBackhaulCategory_GEO, models.SatelliteBackhaulCategory_NON_SATELLITE,
	}, satBackhaulReports(pcf))
}

func TestSatBackhaulCategoryChangeNotReportedUnlessProvisioned(t *testing.T) {
	tests := []struct {
		name     string
		suppFeat string
		armed    bool
	}{
		{"trigger not provisioned", smf_context.SmPolicySuppFeat, false},
		{"feature not negotiated", "2f", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, sm, pcf := newRuleReportTestSession(t)
			armSatCategoryChg(sm, tt.suppFeat, tt.armed)

			updateSatBackhaul(t, p, sm, models.SatelliteBackhaulCategory_GEO)

			require.Never(t, func() bool { return len(pcf.received()) > 0 }, 200*time.Millisecond, 10*time.Millisecond)
			// the category is kept all the same
			sm.SMLock.Lock()
			defer sm.SMLock.Unlock()
			require.Equal(t, models.SatelliteBackhaulCategory_GEO, sm.SatelliteBackhaulCat)
		})
	}
}

// The default QoS the PCF updates in its response to the report is enforced: the SMF applies the session rule.
func TestSatBackhaulCategoryReportResponseIsEnforced(t *testing.T) {
	p, sm, pcf := newRuleReportTestSession(t)
	pcf.answer(`{"sessRules":{"` + satBackhaulSessRuleID + `":{"sessRuleId":"` + satBackhaulSessRuleID +
		`","authDefQos":{"5qi":10,"arp":{"priorityLevel":8,"preemptCap":"NOT_PREEMPT","preemptVuln":"NOT_PREEMPTABLE"}}}}}`)
	armSatCategoryChg(sm, smf_context.SmPolicySuppFeat, true)

	updateSatBackhaul(t, p, sm, models.SatelliteBackhaulCategory_GEO)

	require.Eventually(t, func() bool {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		rule := sm.SessionRules[satBackhaulSessRuleID]
		return rule != nil && rule.AuthDefQos != nil && rule.AuthDefQos.Var5qi == 10
	}, 2*time.Second, 10*time.Millisecond, "the session rule with 5QI 10 is applied")
	require.Len(t, pcf.received(), 1)
}
