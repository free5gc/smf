package context

import (
	"sort"

	"github.com/free5gc/openapi/models"
)

// PCC Rule Error Report, TS 29.512 clauses 4.2.3.2 and 4.2.4.15.

// PccRuleError is the failure of the SMF to install, activate or modify the PCC rules of
// an SM policy decision. RuleReports identifies the affected PCC rules for the PCF.
type PccRuleError struct {
	Partial     bool // The other rules were installed by ApplyPccRuleUpdate.
	RuleReports []models.Pcf_SMPolCtrl_RuleReport
	err         error
}

func (e *PccRuleError) Error() string { return e.err.Error() }

func (e *PccRuleError) Unwrap() error { return e.err }

// RuleReportRound counts the consecutive reports of a PCC rule failing with FailureCode.
type RuleReportRound struct {
	FailureCode models.Pcf_SMPolCtrl_FailureCode
	Count       int
}

// ruleFailure is the failure of one PCC rule, with the failure code reported to the PCF.
type ruleFailure struct {
	code models.Pcf_SMPolCtrl_FailureCode
	err  error
}

// newPccRuleError reports the PCC rules of decision that are not enforced because the PCC rule
// failedID failed with failure. This path rolls back the whole batch and leaves the SM context as
// it was, so that the other PCC rules provisioned in decision, and the PCC rules installed before
// that decision modifies through the data they refer to (modified), are not enforced either. A
// PCC rule that was installed before keeps its previous definition (ruleStatus ACTIVE); a new PCC
// rule is not installed (ruleStatus INACTIVE).
func (c *SMContext) newPccRuleError(
	decision *models.Pcf_SMPolCtrl_SmPolicyDecision, modified []string, failedID string, failure ruleFailure,
) *PccRuleError {
	status := func(id string) models.Pcf_SMPolCtrl_RuleStatus {
		if c.PCCRules[id] != nil {
			return models.Pcf_SMPolCtrl_RuleStatus_ACTIVE
		}
		return models.Pcf_SMPolCtrl_RuleStatus_INACTIVE
	}

	reports := []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{failedID},
		RuleStatus:  status(failedID),
		FailureCode: failure.code,
	}}

	var others []string
	for id, rule := range decision.PccRules {
		if rule != nil && id != failedID {
			others = append(others, id)
		}
	}
	for _, id := range modified {
		if id != failedID {
			others = append(others, id)
		}
	}
	sort.Strings(others)
	byStatus := make(map[models.Pcf_SMPolCtrl_RuleStatus][]string)
	for _, id := range others {
		// TS 29.512 V17.11.0 clause 4.2.6.2.6.2: a separate failure in
		// this batch must not hide a known steering failure.
		rule := c.PCCRules[id]
		if model := decision.PccRules[id]; model != nil {
			rule = NewPCCRule(model)
		}
		if rule != nil && c.checkPccRoute(decision, rule) != nil {
			reports = append(reports, models.Pcf_SMPolCtrl_RuleReport{
				PccRuleIds: []string{id}, RuleStatus: status(id),
				FailureCode: models.Pcf_SMPolCtrl_FailureCode_DNAI_STEERING_ERROR,
			})
			continue
		}
		byStatus[status(id)] = append(byStatus[status(id)], id)
	}
	for _, st := range []models.Pcf_SMPolCtrl_RuleStatus{
		models.Pcf_SMPolCtrl_RuleStatus_ACTIVE, models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
	} {
		if ids := byStatus[st]; len(ids) != 0 {
			reports = append(reports, models.Pcf_SMPolCtrl_RuleReport{
				PccRuleIds:  ids,
				RuleStatus:  st,
				FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
			})
		}
	}
	return &PccRuleError{RuleReports: reports, err: failure.err}
}

// flowInfoFailureCode returns the failure code of a PCC rule whose packet filters cannot be applied.
func flowInfoFailureCode(pcc *PCCRule) models.Pcf_SMPolCtrl_FailureCode {
	switch {
	case len(pcc.FlowInfos) != 0:
		return models.Pcf_SMPolCtrl_FailureCode_INCOR_FLOW_INFO
	case pcc.AppId != "":
		return models.Pcf_SMPolCtrl_FailureCode_APP_ID_ERR
	default:
		return models.Pcf_SMPolCtrl_FailureCode_MISS_FLOW_INFO
	}
}

// failedQosFlow is a QoS flow the AN failed to set up or to modify.
type failedQosFlow struct {
	qfi uint8
	// modification is set when the AN rejected the modification of an established QoS flow,
	// which it keeps with its previous parameters.
	modification bool
}

// restoreQosFlow restores the QoS profile an established QoS flow had before a modification the
// AN rejected, in the QoS flow and in the QoS data of the SM policy, so that the SMF state matches
// what the AN enforces and a later provisioning of the rejected QoS is a modification again.
func (c *SMContext) restoreQosFlow(qosFlow *QoSFlow) {
	qosFlow.State = QoSFlowSet
	previous := qosFlow.previousQoSProfile
	qosFlow.previousQoSProfile = nil
	if previous == nil {
		return
	}
	qosFlow.QoSProfile = previous
	if _, ok := c.QosDatas[previous.QosId]; ok {
		c.QosDatas[previous.QosId] = previous
	}
}

// recordFailedQosFlow keeps a QoS flow the AN failed to set up or modify, to report its PCC rules.
func (c *SMContext) recordFailedQosFlow(qfi uint8, modification bool) {
	c.failedQosFlows = append(c.failedQosFlows, failedQosFlow{qfi: qfi, modification: modification})
}

// TakeQosFlowFailureReports returns the reports of the PCC rules bound to the QoS flows the AN
// failed to set up or modify since the last call (TS 29.512 clause 4.2.4.15): resource allocation
// was unsuccessful. The PCC rules of a QoS flow that could not be set up are not enforced
// (ruleStatus INACTIVE); those of an established QoS flow whose modification failed keep their
// previous definition (ruleStatus ACTIVE).
func (c *SMContext) TakeQosFlowFailureReports() []models.Pcf_SMPolCtrl_RuleReport {
	if len(c.failedQosFlows) == 0 {
		return nil
	}
	failed := make(map[uint8]models.Pcf_SMPolCtrl_RuleStatus, len(c.failedQosFlows))
	for _, flow := range c.failedQosFlows {
		if flow.modification {
			failed[flow.qfi] = models.Pcf_SMPolCtrl_RuleStatus_ACTIVE
		} else {
			failed[flow.qfi] = models.Pcf_SMPolCtrl_RuleStatus_INACTIVE
		}
	}
	c.failedQosFlows = nil

	byStatus := make(map[models.Pcf_SMPolCtrl_RuleStatus][]string)
	for id, pcc := range c.PCCRules {
		if pcc == nil || pcc.QFI == 0 {
			continue
		}
		if status, ok := failed[pcc.QFI]; ok {
			byStatus[status] = append(byStatus[status], id)
		}
	}
	var reports []models.Pcf_SMPolCtrl_RuleReport
	for _, status := range []models.Pcf_SMPolCtrl_RuleStatus{
		models.Pcf_SMPolCtrl_RuleStatus_INACTIVE, models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
	} {
		if ids := byStatus[status]; len(ids) != 0 {
			sort.Strings(ids)
			reports = append(reports, models.Pcf_SMPolCtrl_RuleReport{
				PccRuleIds:  ids,
				RuleStatus:  status,
				FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
			})
		}
	}
	return reports
}
