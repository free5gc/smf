package processor

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestSessionAMBRUpdate(t *testing.T) {
	client := &ueQosModPFCPClient{cause: ie.CauseRequestAccepted}
	p, sm := newUEQosModTestSession(t, client)
	upf := sm.PFCPContext[ueQosModTestUPF].UPF
	id := sm.AMBRQerMap[upf.GetUUID()]
	qer := upf.GetQERById(id)
	require.NotNil(t, qer)
	update := func(rate *models.Ambr) error {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		return p.enforceSmPolicyDecision(sm, &models.Pcf_SMPolCtrl_SmPolicyDecision{
			SessRules: map[string]*models.Pcf_SMPolCtrl_SessionRule{
				ueQosModTestRule: {SessRuleId: ueQosModTestRule, AuthSessAmbr: rate},
			},
		})
	}
	// TS 29.244 V17.10.0, Tables 7.5.4.1-1 and 7.5.4.5-1: only the changed MBR and its QER ID.
	check := func(count int, ul, dl uint64) {
		t.Helper()
		requests := client.sent()
		require.Len(t, requests, count)
		wire, err := requests[count-1].Marshal()
		require.NoError(t, err)
		req, err := message.ParseSessionModificationRequest(wire)
		require.NoError(t, err)
		require.Empty(t, req.CreateQER)
		require.Empty(t, req.RemoveQER)
		require.Len(t, req.UpdateQER, 1)
		group := req.UpdateQER[0]
		children, err := group.UpdateQER()
		require.NoError(t, err)
		require.Len(t, children, 2)
		got, err := group.QERID()
		require.NoError(t, err)
		require.Equal(t, id, got)
		gotUL, err := group.MBRUL()
		require.NoError(t, err)
		require.Equal(t, ul, gotUL)
		gotDL, err := group.MBRDL()
		require.NoError(t, err)
		require.Equal(t, dl, gotDL)
	}
	// TS 29.512 V17.18.0, 4.2.6.3.1: a rate-only update retains existing references.
	original := sm.SelectedSessionRule()
	original.RefCondData, original.RefUmData, original.RefUmN3gData = "condition", "usage", "non3g"
	rate := &models.Ambr{Uplink: "0.5 Mbps", Downlink: "1999001 bps"}
	require.NoError(t, update(rate))
	check(1, 500, 2000)
	require.NotNil(t, sm.SelectedSessionRule().AuthDefQos)
	require.Equal(t, "condition", sm.SelectedSessionRule().RefCondData)
	require.Equal(t, "usage", sm.SelectedSessionRule().RefUmData)
	require.Equal(t, "non3g", sm.SelectedSessionRule().RefUmN3gData)
	require.NoError(t, update(nil))
	require.Equal(t, rate, sm.SelectedSessionRule().AuthSessAmbr)
	require.NoError(t, update(rate))
	require.Len(t, client.sent(), 1)
	// TS 29.244 V17.10.0, Figure 8.2.8-1: 2^40 kbps cannot fit in an MBR field.
	for _, invalid := range []string{"invalid", "1 mbps", "1099511627776 Kbps"} {
		require.Error(t, update(&models.Ambr{Uplink: invalid, Downlink: "2 Mbps"}))
		require.Equal(t, rate, sm.SelectedSessionRule().AuthSessAmbr)
		require.Len(t, client.sent(), 1)
	}
	client.cause = ie.CauseRequestRejected
	next := &models.Ambr{Uplink: "1 Mbps", Downlink: "2 Mbps"}
	require.Error(t, update(next))
	check(2, 1000, 2000)
	require.Equal(t, rate, sm.SelectedSessionRule().AuthSessAmbr)
	require.Equal(t, uint64(500), qer.MBR.ULMBR)
	require.Equal(t, smf_context.RULE_CREATE, qer.State)
	client.cause = ie.CauseRequestAccepted
	require.NoError(t, update(next))
	check(3, 1000, 2000)
	require.Equal(t, smf_context.RULE_CREATE, qer.State)
}
