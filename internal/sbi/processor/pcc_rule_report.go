package processor

import (
	"errors"
	"net/http"
	"reflect"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
)

// PCC Rule Error Report, TS 29.512 clauses 4.2.3.2 and 4.2.4.15.

// pccRuleEventCause is the application error reported when the PCC rules provisioned in an
// SM policy update request cannot be installed or activated (TS 29.512 table 5.7.3-2).
const pccRuleEventCause = "PCC_RULE_EVENT"

// maxRuleReportRounds bounds how many times in a row the SMF reports a PCC rule that the PCF
// provides again in the SM policy decisions it returns, and that fails again for the same reason,
// so that such a PCF does not lead to an endless exchange. Only these repeated reports are
// bounded: the decisions the PCF returns are always enforced, and a PCC rule failing for the
// first time or for another reason is always reported (TS 29.512 clause 4.2.4.15).
const maxRuleReportRounds = 3

// reportPccRuleFailures reports the PCC rules the SMF failed to install, activate or enforce to
// the PCF in an SM policy update (TS 29.512 clause 4.2.4.15), then enforces the policies the PCF
// updated in its response (clause 4.2.4.2). It is sent asynchronously, without the SM context
// lock held by the caller.
func (p *Processor) reportPccRuleFailures(
	smContext *smf_context.SMContext, ruleReports []models.Pcf_SMPolCtrl_RuleReport,
) {
	if len(ruleReports) == 0 {
		return
	}
	pcfProfile, smPolicyID, smContextRef := smContext.SelectedPCFProfile, smContext.SMPolicyID, smContext.Ref
	go func() {
		decision, err := p.Consumer().SendSMPolicyAssociationUpdateByRuleReports(
			&pcfProfile, smPolicyID, ruleReports)
		if err != nil {
			logger.PduSessLog.Errorf("Report PCC rule failures failed: %v", err)
			return
		}
		p.enforceSmPolicyUpdateResponse(smContextRef, decision)
	}()
}

// enforceSmPolicyUpdateResponse enforces the policies the PCF updated in its response to an SM
// policy update sent in the background (a PCC rule report or an access network information
// report), as for an SM policy update notification. Nothing is done for an empty decision, which
// the PCF returns when it does not update the policies (TS 29.512 clause 4.2.4.2, NOTE 5).
func (p *Processor) enforceSmPolicyUpdateResponse(
	smContextRef string, decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) {
	if decision == nil || reflect.ValueOf(*decision).IsZero() {
		return
	}
	smContext := smf_context.GetSMContextByRef(smContextRef)
	if smContext == nil {
		logger.PduSessLog.Warnf("SMContext[%s] released before the PCF response to the SM policy update",
			smContextRef)
		return
	}
	// A response can request another QoS allocation just like a notification.
	// Capture the previous rules/flows before enforcement and serialize with an
	// outstanding N1/N2 procedure; otherwise only N4 would receive the new QoS.
	// The shared guard also rejects responses for a releasing/deleted session.
	unlock, status := p.lockPolicyUpdate(nil, smContext, decision)
	if unlock == nil {
		smContext.Log.Warnf("Cannot enforce the PCF policy response: status %d", status)
		return
	}
	defer unlock()

	// The decision is enforced in any case, so that its other policies, e.g. the PCC rules it
	// removes, apply even if some of its PCC rules fail again.
	err := p.enforceSmPolicyDecision(smContext, decision)
	var ruleErr *smf_context.PccRuleError
	if !errors.As(err, &ruleErr) {
		if err != nil {
			smContext.Log.Errorf("Enforce the SM policy decision returned by the PCF: %+v", err)
		}
		boundRepeatedRuleReports(smContext, decision, nil)
		return
	}
	smContext.Log.Errorf("Enforce the SM policy decision returned by the PCF: %+v", err)
	p.reportPccRuleFailures(smContext, boundRepeatedRuleReports(smContext, decision, ruleErr.RuleReports))
}

// boundRepeatedRuleReports returns ruleReports, the reports of the PCC rules of decision that
// failed, without the PCC rules already reported maxRuleReportRounds times in a row with the same
// failure code. The count of the other PCC rules of decision, installed, modified or removed, is
// reset.
func boundRepeatedRuleReports(smContext *smf_context.SMContext,
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision, ruleReports []models.Pcf_SMPolCtrl_RuleReport,
) []models.Pcf_SMPolCtrl_RuleReport {
	if smContext.RuleReportRounds == nil {
		smContext.RuleReportRounds = make(map[string]smf_context.RuleReportRound)
	}
	failed := make(map[string]bool)
	var bounded []models.Pcf_SMPolCtrl_RuleReport
	for _, report := range ruleReports {
		reported := report
		reported.PccRuleIds = nil
		for _, id := range report.PccRuleIds {
			failed[id] = true
			round := smContext.RuleReportRounds[id]
			if round.FailureCode != report.FailureCode {
				round = smf_context.RuleReportRound{FailureCode: report.FailureCode}
			}
			if round.Count >= maxRuleReportRounds {
				smContext.Log.Warnf("PCC rule[%s] returned by the PCF not reported again: "+
					"it failed with %s %d times in a row", id, round.FailureCode, round.Count)
				continue
			}
			round.Count++
			smContext.RuleReportRounds[id] = round
			reported.PccRuleIds = append(reported.PccRuleIds, id)
		}
		if len(reported.PccRuleIds) > 0 {
			bounded = append(bounded, reported)
		}
	}
	for id := range decision.PccRules {
		if !failed[id] {
			delete(smContext.RuleReportRounds, id)
		}
	}
	return bounded
}

// reportApplyPccRulesFailure reports the PCC rules of an SM policy decision that err says
// the SMF could not install, if any.
func (p *Processor) reportApplyPccRulesFailure(smContext *smf_context.SMContext, err error) {
	var ruleErr *smf_context.PccRuleError
	if errors.As(err, &ruleErr) {
		p.reportPccRuleFailures(smContext, ruleErr.RuleReports)
	}
}

// reportQosFlowFailures reports the PCC rules bound to the QoS flows the AN failed to set up
// or modify.
func (p *Processor) reportQosFlowFailures(smContext *smf_context.SMContext) {
	reports := smContext.TakeQosFlowFailureReports()
	if pending := smContext.PendingUEModification; pending != nil {
		for _, report := range reports {
			for _, id := range report.PccRuleIds {
				pending.Reported[id] = true
			}
		}
	}
	p.reportPccRuleFailures(smContext, reports)
}

// pccRuleErrorReport returns the ErrorReport rejecting an SM policy update request whose PCC
// rules cannot be installed (TS 29.512 clause 4.2.3.2), or nil if err is not about PCC rules.
func pccRuleErrorReport(err error) *models.Pcf_SMPolCtrl_ErrorReport {
	var ruleErr *smf_context.PccRuleError
	if !errors.As(err, &ruleErr) {
		return nil
	}
	return &models.Pcf_SMPolCtrl_ErrorReport{
		Error: &models.ProblemDetails{
			Title:  "PCC rules not installed",
			Status: http.StatusBadRequest,
			Detail: ruleErr.Error(),
			Cause:  pccRuleEventCause,
		},
		RuleReports: ruleErr.RuleReports,
	}
}
