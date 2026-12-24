package context

import (
	"time"

	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi/models"
)

// PolicyAllocation tracks one PCF-initiated QoS modification under SMLock.
// Decision is retained while the PCC rules are being installed.
type PolicyAllocation struct {
	Decision      *models.Pcf_SMPolCtrl_SmPolicyDecision
	RuleQFIs      map[string]uint8
	PreviousRules map[string]*PCCRule
	PreviousFlows map[uint8]*QoSFlow
	Rollback      *models.Pcf_SMPolCtrl_SmPolicyDecision
	Outcomes      map[string]bool
	NewNasRuleIDs map[string]uint8
	Done          chan struct{}
	Timer         *time.Timer // NG-RAN response deadline, independent of NAS T3591.
	NASTimer      *Timer
	UEComplete    bool
	RANComplete   bool
}

// KeepInstalledRules drops rules that a partially accepted policy decision did
// not install. A rejected explicit update can leave its previous PCC rule and
// QFI in place; that old rule cannot confirm the requested update.
func (a *PolicyAllocation) KeepInstalledRules(ctx *SMContext) {
	for id := range a.RuleQFIs {
		rule := ctx.PCCRules[id]
		explicit := a.Decision.PccRules[id] != nil
		if rule == nil || (explicit && rule == a.PreviousRules[id]) {
			delete(a.RuleQFIs, id)
			delete(a.Rollback.PccRules, id)
		}
	}
}

// recordPolicyAllocationResponse matches the NG-RAN result before the processor
// completes the procedure. Install/modify failures can still be reported by
// the normal N2 handler before the allocation procedure restores local rules.
func (ctx *SMContext) recordPolicyAllocationResponse(response *ngapie.PDUSessionResourceModifyResponseTransfer) {
	allocation := ctx.PendingPolicyAllocation
	if allocation == nil {
		return
	}
	results := make(map[uint8]bool)
	if accepted := response.QosFlowAddOrModifyResponseList; accepted != nil {
		for _, item := range accepted.List {
			results[uint8(item.QosFlowIdentifier.Value)] = true
		}
	}
	if rejected := response.QosFlowFailedToAddOrModifyList; rejected != nil {
		for _, item := range rejected.List {
			results[uint8(item.QosFlowIdentifier.Value)] = false
		}
	}
	for id, qfi := range allocation.RuleQFIs {
		if accepted, seen := results[qfi]; seen && qfi != 0 {
			rule := ctx.PCCRules[id]
			allocation.Outcomes[id] = accepted && rule != nil && rule.QFI == qfi
		}
	}
}
