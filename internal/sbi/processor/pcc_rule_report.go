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

// maxRuleReportRounds bounds how many times in a row the SMF reports the PCC rules of an SM
// policy decision returned to a PCC rule report that it cannot install either, so that a PCF
// providing them again does not lead to an endless exchange. Only the reports are bounded: the
// decisions the PCF returns are always enforced.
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
	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()

	// The decision is enforced in any case, so that its other policies, e.g. the PCC rules it
	// removes, apply even if some of its PCC rules fail again.
	err := p.enforceSmPolicyDecision(smContext, decision)
	var ruleErr *smf_context.PccRuleError
	if !errors.As(err, &ruleErr) {
		if err != nil {
			smContext.Log.Errorf("Enforce the SM policy decision returned by the PCF: %+v", err)
		}
		smContext.RuleReportRounds = 0
		return
	}
	smContext.Log.Errorf("Enforce the SM policy decision returned by the PCF: %+v", err)
	if smContext.RuleReportRounds >= maxRuleReportRounds {
		smContext.Log.Warnf("PCC rules returned by the PCF not reported again: "+
			"they failed %d times in a row", smContext.RuleReportRounds)
		return
	}
	smContext.RuleReportRounds++
	p.reportPccRuleFailures(smContext, ruleErr.RuleReports)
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
	p.reportPccRuleFailures(smContext, smContext.TakeQosFlowFailureReports())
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
