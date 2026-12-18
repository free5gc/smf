package context_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	pfcp "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/pkg/factory"
)

func TestPFDFlowDescriptionsOnDataPath(t *testing.T) {
	sm := newTIPolicyContext(t)
	installDefault(t, sm)
	old := factory.UERoutingConfig
	t.Cleanup(func() { factory.UERoutingConfig = old })
	want := []string{
		"permit out 6 from 192.0.2.1 80 to any",
		"permit out 6 from 192.0.2.1 443 to any",
		"permit out 17 from 192.0.2.2 443 to any",
	}
	factory.UERoutingConfig = &factory.RoutingConfig{PfdDatas: []*factory.PfdDataForApp{
		{AppID: "other", Pfds: []factory.PfdContent{{FlowDescriptions: []string{"invalid"}}}},
		{AppID: "edge", Pfds: []factory.PfdContent{
			{PfdID: "domain", DomainNames: []string{"example.org"}},
			{PfdID: "tcp", FlowDescriptions: want[:2]},
			{PfdID: "udp", FlowDescriptions: want[2:]},
		}},
	}}
	rule := &models.Pcf_SMPolCtrl_PccRule{PccRuleId: "app", AppId: "edge", Precedence: 10}
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{"app": rule},
	}
	require.NoError(t, sm.ApplyPccRules(decision))
	require.Empty(t, rule.FlowInfos, "local PFDs must not change the PCF rule")
	level, levelErr := sm.PCCRules["app"].IdentifyChargingLevel()
	require.NoError(t, levelErr)
	require.Equal(t, smf_context.FlowCharging, level)

	self := smf_context.GetSelf()
	oldAddr := self.ExternalAddr
	t.Cleanup(func() { self.ExternalAddr = oldAddr })
	self.ExternalAddr = "127.0.0.1"
	path := sm.PCCRules["app"].Datapath
	require.NotNil(t, path.FirstDPNode)
	for node := path.FirstDPNode; node != nil; node = node.Next() {
		addr := node.GetNodeIP()
		session := sm.PFCPContext[addr]
		require.NotNil(t, session)
		session.RemoteSEID = 123
		pdrList := append(node.UpLinkTunnel.PDRs(), node.DownLinkTunnel.PDRs()...)
		req, err := pfcp.BuildSessionModificationRequest(addr, node.UPF.UUID(), sm, pdrList, nil, nil, nil, nil)
		require.NoError(t, err)
		wire := make([]byte, req.MarshalLen())
		require.NoError(t, req.MarshalTo(wire))
		parsed, err := message.ParseSessionModificationRequest(wire)
		require.NoError(t, err)
		require.Len(t, parsed.CreatePDR, 2*len(want))
		bySource := make(map[uint8][]string)
		for _, created := range parsed.CreatePDR {
			source, srcErr := created.SourceInterface()
			require.NoError(t, srcErr)
			filter, decodeErr := created.SDFFilter()
			require.NoError(t, decodeErr)
			bySource[source] = append(bySource[source], filter.FlowDescription)
		}
		require.ElementsMatch(t, want, bySource[ie.SrcInterfaceAccess])
		require.ElementsMatch(t, want, bySource[ie.SrcInterfaceCore])

		for _, tunnel := range []*smf_context.GTPTunnel{node.UpLinkTunnel, node.DownLinkTunnel} {
			pdrs := tunnel.PDRs()
			require.Len(t, pdrs, len(want))
			for _, pdr := range pdrs {
				require.Same(t, pdr, session.PDRs[pdr.PDRID])
				require.Same(t, tunnel.PDR.FAR, pdr.FAR)
				require.Equal(t, tunnel.PDR.QER, pdr.QER)
				require.Equal(t, uint32(rule.Precedence), pdr.Precedence)
			}
		}
	}
}

func TestPFDInvalidReplacementKeepsInstalledRule(t *testing.T) {
	sm := newTIPolicyContext(t)
	old := factory.UERoutingConfig
	t.Cleanup(func() { factory.UERoutingConfig = old })
	factory.UERoutingConfig = nil
	const id = "service"
	rule := tiPCC(id, "", "", 10)
	rule.AppId = "edge"
	decision := &models.Pcf_SMPolCtrl_SmPolicyDecision{
		PccRules: map[string]*models.Pcf_SMPolCtrl_PccRule{id: rule},
	}
	// Explicit FlowInfos take precedence even without a routing configuration.
	require.NoError(t, sm.ApplyPccRules(decision))
	installed := sm.PCCRules[id]
	replacement := *rule
	replacement.FlowInfos = nil
	decision.PccRules[id] = &replacement
	valid := rule.FlowInfos[0].FlowDescription
	for name, pfds := range map[string][]factory.PfdContent{
		"missing":            nil,
		"no flow":            {{DomainNames: []string{"example.org"}}},
		"mixed properties":   {{FlowDescriptions: []string{valid}, Urls: []string{"https://example.org"}}},
		"invalid later flow": {{FlowDescriptions: []string{valid, "bad filter"}}},
	} {
		t.Run(name, func(t *testing.T) {
			factory.UERoutingConfig = &factory.RoutingConfig{PfdDatas: []*factory.PfdDataForApp{
				{AppID: "edge", Pfds: pfds},
			}}
			var report *smf_context.PccRuleError
			require.ErrorAs(t, sm.ApplyPccRules(decision), &report)
			require.Equal(t, models.Pcf_SMPolCtrl_FailureCode_APP_ID_ERR, report.RuleReports[0].FailureCode)
			require.Same(t, installed, sm.PCCRules[id])
			require.Empty(t, sm.DataPathToBeRemoved)
		})
	}
}
