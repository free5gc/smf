package context_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestPolicyRestoreAfterPreparationFailure(t *testing.T) {
	sm := newTIPolicyContext(t)
	installDefault(t, sm)
	original := sm.PCCRules["default"].Datapath
	before := len(sm.PFCPContext[original.FirstDPNode.GetNodeIP()].PDRs)
	restore := sm.SavePolicy()
	invalid := tiPCC("default", "invalid-qos", "", 255)
	err := sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"default": invalid},
		QosDecs: map[string]*models.Pcf_SMPolCtrl_QosData{
			"invalid-qos": {QosId: "invalid-qos", Var5qi: 9, MaxbrUl: "invalid", MaxbrDl: "1000 Kbps"},
		},
	})
	require.Error(t, err)
	restore()
	require.Same(t, original, sm.PCCRules["default"].Datapath)
	require.True(t, original.IsDefaultPath)
	require.Empty(t, sm.DataPathToBeRemoved)
	require.Len(t, sm.Tunnel.DataPathPool, 1)
	require.Len(t, sm.PFCPContext[original.FirstDPNode.GetNodeIP()].PDRs, before)
}

func TestPolicyRestoreKeepsRequestedRemoval(t *testing.T) {
	sm := newTIPolicyContext(t)
	installDefault(t, sm)
	require.NoError(t, sm.ApplyPccRules(&models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"remove": tiPCC("remove", "", "", 100)},
	}))
	original := sm.PCCRules["default"].Datapath
	removed := sm.PCCRules["remove"].Datapath
	restore := sm.SavePolicy()
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"default": tiPCC("default", "", "", 254), "remove": nil},
	}
	require.NoError(t, sm.ApplyPccRules(decision))
	restore()
	sm.RetainPolicyRemovals(decision)
	require.Same(t, original, sm.PCCRules["default"].Datapath)
	require.NotContains(t, sm.PCCRules, "remove")
	require.Same(t, removed, sm.DataPathToBeRemoved[removed.PathID])
	require.Equal(t, smf_context.RULE_REMOVE, removed.FirstDPNode.UpLinkTunnel.PDR.State)
}
