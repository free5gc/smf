package context

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
)

func TestAllocationTracksOnlyPCCRulesInstalledByPolicyUpdate(t *testing.T) {
	const (
		retained = "rejected-update"
		absent   = "rejected-new-rule"
		applied  = "accepted-rule"
		existing = "already-installed"
	)
	oldRule := NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{PccRuleId: retained})
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
			retained: {PccRuleId: retained},
			absent:   {PccRuleId: absent},
			applied:  {PccRuleId: applied},
		},
	}
	allocation := &PolicyAllocation{
		Decision:      decision,
		RuleQFIs:      map[string]uint8{retained: 0, absent: 0, applied: 0, existing: 0},
		PreviousRules: map[string]*PCCRule{retained: oldRule},
		Rollback: &models.Pcf_SMPolCtrl_SmPolicyDecision{
			PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
				retained: oldRule.Pcf_SMPolCtrl_PccRule, absent: nil, applied: nil, existing: nil,
			},
		},
	}
	sm := &SMContext{PCCRules: map[string]*PCCRule{
		retained: oldRule, applied: NewPCCRule(decision.PccRules[applied]),
		existing: NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{PccRuleId: existing}),
	}}
	allocation.KeepInstalledRules(sm)
	require.Equal(t, map[string]uint8{applied: 0, existing: 0}, allocation.RuleQFIs)
	require.Equal(t, map[string]*models.Pcf_SMPolCtrl_PccRule{applied: nil, existing: nil}, allocation.Rollback.PccRules)
}
