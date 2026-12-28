package context

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
)

// The PCC rules of a decision are enforced all together: when one fails, the others are not
// enforced either. A PCC rule installed before keeps its previous definition.
func TestNewPccRuleErrorReportsTheDecision(t *testing.T) {
	c := &SMContext{PCCRules: map[string]*PCCRule{
		"PccRuleId-1": NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{PccRuleId: "PccRuleId-1"}),
		"PccRuleId-4": NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{PccRuleId: "PccRuleId-4"}),
	}}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{
		"PccRuleId-1": {PccRuleId: "PccRuleId-1"},
		"PccRuleId-2": {PccRuleId: "PccRuleId-2"},
		"PccRuleId-3": {PccRuleId: "PccRuleId-3"},
		"PccRuleId-4": nil, // removed
		"PccRuleId-5": {PccRuleId: "PccRuleId-5"},
	}}
	cause := errors.New("no QFI available")

	err := c.newPccRuleError(decision, nil, "PccRuleId-3",
		ruleFailure{code: models.Pcf_SMPolCtrl_FailureCode_MAX_NR_QO_S_FLOW, err: cause})

	require.ErrorIs(t, err, cause)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{
		{
			PccRuleIds:  []string{"PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_MAX_NR_QO_S_FLOW,
		},
		{
			PccRuleIds:  []string{"PccRuleId-1"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
		{
			PccRuleIds:  []string{"PccRuleId-2", "PccRuleId-5"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
	}, err.RuleReports)
}

func TestFlowInfoFailureCode(t *testing.T) {
	withFlow := NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{
		FlowInfos: []models.Pcf_SMPolCtrl_FlowInformation{{FlowDescription: "permit out ip from any to assigned"}},
	})
	withApp := NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{AppId: "app"})
	withNone := NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{})

	require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_INCOR_FLOW_INFO, flowInfoFailureCode(withFlow))
	require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_APP_ID_ERR, flowInfoFailureCode(withApp))
	require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_MISS_FLOW_INFO, flowInfoFailureCode(withNone))
}

func TestTakeQosFlowFailureReports(t *testing.T) {
	bound := func(id string, qfi uint8) *PCCRule {
		pcc := NewPCCRule(&models.Pcf_SMPolCtrl_PccRule{PccRuleId: id})
		pcc.SetQFI(qfi)
		return pcc
	}
	c := &SMContext{PCCRules: map[string]*PCCRule{
		"PccRuleId-1": bound("PccRuleId-1", 1),
		"PccRuleId-2": bound("PccRuleId-2", 2),
		"PccRuleId-3": bound("PccRuleId-3", 2),
	}}
	require.Nil(t, c.TakeQosFlowFailureReports())

	c.recordFailedQosFlow(2, false)
	c.recordFailedQosFlow(9, false) // bound to no PCC rule
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{{
		PccRuleIds:  []string{"PccRuleId-2", "PccRuleId-3"},
		RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
		FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
	}}, c.TakeQosFlowFailureReports())
	require.Nil(t, c.TakeQosFlowFailureReports(), "reported once")

	c.recordFailedQosFlow(9, false)
	require.Nil(t, c.TakeQosFlowFailureReports())

	// The modification of the established QoS flow 1 failed: its PCC rules keep their previous
	// definition.
	c.recordFailedQosFlow(1, true)
	c.recordFailedQosFlow(2, false)
	require.Equal(t, []models.Pcf_SMPolCtrl_RuleReport{
		{
			PccRuleIds:  []string{"PccRuleId-2", "PccRuleId-3"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_INACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
		{
			PccRuleIds:  []string{"PccRuleId-1"},
			RuleStatus:  models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
			FailureCode: models.Pcf_SMPolCtrl_FailureCode_RES_ALLO_FAIL,
		},
	}, c.TakeQosFlowFailureReports())
}

// A new QoS profile for an established QoS flow modifies it; for a QoS flow not established yet,
// it is still to be set up.
func TestAddQosFlowModifiesEstablishedFlow(t *testing.T) {
	c := &SMContext{AdditionalQosFlows: map[uint8]*QoSFlow{}}
	c.AddQosFlow(2, &models.Pcf_SMPolCtrl_QosData{QosId: "QosId-2", Var5qi: 9})
	require.Equal(t, QoSFlowUnset, c.AdditionalQosFlows[2].State)
	c.AddQosFlow(2, &models.Pcf_SMPolCtrl_QosData{QosId: "QosId-2", Var5qi: 8})
	require.Equal(t, QoSFlowUnset, c.AdditionalQosFlows[2].State)

	c.AdditionalQosFlows[2].State = QoSFlowSet
	c.AddQosFlow(2, &models.Pcf_SMPolCtrl_QosData{QosId: "QosId-2", Var5qi: 7})
	require.Equal(t, QoSFlowToBeModify, c.AdditionalQosFlows[2].State)
	require.Equal(t, int32(7), c.AdditionalQosFlows[2].QoSProfile.Var5qi)

	// Modified again before the AN answers: the QoS the AN enforces is still the one it accepted.
	c.AddQosFlow(2, &models.Pcf_SMPolCtrl_QosData{QosId: "QosId-2", Var5qi: 6})
	require.Equal(t, QoSFlowToBeModify, c.AdditionalQosFlows[2].State)
	c.restoreQosFlow(c.AdditionalQosFlows[2])
	require.Equal(t, QoSFlowSet, c.AdditionalQosFlows[2].State)
	require.Equal(t, int32(8), c.AdditionalQosFlows[2].QoSProfile.Var5qi)
}

func TestQosFlowModifyUnsuccessfulDecodeErrorPreservesFlows(t *testing.T) {
	previous := &models.Pcf_SMPolCtrl_QosData{QosId: "qos-2", Var5qi: 9}
	pending := &models.Pcf_SMPolCtrl_QosData{QosId: "qos-2", Var5qi: 8}
	c := &SMContext{
		AdditionalQosFlows: map[uint8]*QoSFlow{},
		QosDatas:           map[string]*models.Pcf_SMPolCtrl_QosData{pending.QosId: pending},
	}
	c.AddQosFlow(2, previous)
	c.AdditionalQosFlows[2].State = QoSFlowSet
	c.AddQosFlow(2, pending)
	c.AddQosFlow(3, &models.Pcf_SMPolCtrl_QosData{QosId: "qos-3", Var5qi: 7})

	for _, transfer := range [][]byte{nil, {0x00}} {
		require.Error(t, HandlePDUSessionResourceModifyUnsuccessfulTransfer(transfer, c))
		flow := c.AdditionalQosFlows[2]
		require.Equal(t, QoSFlowToBeModify, flow.State)
		require.Same(t, previous, flow.previousQoSProfile)
		require.Same(t, pending, flow.QoSProfile)
		require.Same(t, pending, c.QosDatas[pending.QosId])
		require.Equal(t, QoSFlowUnset, c.AdditionalQosFlows[3].State)
		require.Empty(t, c.failedQosFlows)
	}
}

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
