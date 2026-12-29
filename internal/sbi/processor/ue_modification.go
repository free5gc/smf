package processor

import (
	"maps"
	"slices"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

// TS 24.501 6.4.2.3, 6.3.2.3-5. The UE-requested procedure uses the
// network-requested command. A reject aborts the change and leaves the session active.
// Called with SMLock held, including on the fifth T3591 expiry.
func (p *Processor) finishUEModification(sm *smf_context.SMContext, accepted bool) {
	m := sm.PendingUEModification
	if m == nil {
		return
	}
	sm.PendingUEModification = nil
	sm.StopT3591()
	if smf_context.GetSMContextByRef(sm.Ref) != sm || sm.PFCPReleaseDone ||
		sm.State() == smf_context.InActive || sm.State() == smf_context.InActivePending {
		return
	}
	m.FinishUERules(sm, accepted)
	if accepted {
		return
	}

	// TS 29.244 7.5.4: paths installed before the command need a second
	// Session Modification. A local snapshot cannot undo an accepted N4 change.
	err := m.RestoreUEPolicy(sm)
	restored := err == nil
	if restored && len(m.Rollback.PccRules) > 0 {
		sm.SendUpPathChgNotification("EARLY", SendUpPathChgEventExposureNotification)
		restored = p.ActivateUPFSession(sm, nil)
		if restored {
			sm.SendUpPathChgNotification("LATE", SendUpPathChgEventExposureNotification)
			sm.PostRemoveDataPath()
		}
	}
	if !restored {
		if err != nil {
			sm.Log.Errorf("Cannot rebuild previous UE policy: %v", err)
		}
		sm.Log.Error("Previous policy enforcement unconfirmed, queue PFCP session recovery")
		p.pfcpRecoveries.LoadOrStore(sm, &pfcpModificationRecovery{})
		p.kickChargingRetries()
	}

	// TS 29.512 4.2.4.15: an existing rule stays ACTIVE only if its
	// previous definition can still be enforced. N2 may have reported first.
	var reports []models.Pcf_SMPolCtrl_RuleReport
	for _, id := range slices.Sorted(maps.Keys(m.Rollback.PccRules)) {
		if m.Reported[id] {
			continue
		}
		status := models.Pcf_SMPolCtrl_RuleStatus_INACTIVE
		if restored && sm.PCCRules[id] != nil {
			status = models.Pcf_SMPolCtrl_RuleStatus_ACTIVE
		}
		reports = append(reports, models.Pcf_SMPolCtrl_RuleReport{
			PccRuleIds: []string{id}, FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
			RuleStatus: status,
		})
	}
	p.reportPccRuleFailures(sm, reports)
}
