package message_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/smf/internal/context"
	pfcpmessage "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

// TS 29.244 V17.10.0 / V18.8.0, 6.3.2.2, 6.3.3.2-3 and Table 7.5.4.1-1:
// building a message alone supplies no confirmation that a rule was applied.
// Keeping the pending enum here is a project design choice, not a 3GPP enum.
func TestIssue1280BuilderPreservesPendingChanges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		state     context.RuleState
		establish bool
	}{
		{"modification_create", context.RULE_INITIAL, false},
		{"modification_update", context.RULE_UPDATE, false},
		{"modification_remove", context.RULE_REMOVE, false},
		{"establishment_create", context.RULE_INITIAL, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initDirectBuilderTestContext(t)
			const upfIP, upfID = "192.0.2.128", "issue1280"
			sm := context.NewSMContext("imsi-208930000000128", 10)
			t.Cleanup(func() { context.RemoveSMContext(sm.Ref) })
			sm.PFCPContext[upfIP] = &context.PFCPSessionContext{LocalSEID: 101, RemoteSEID: 202}
			far := &context.FAR{FARID: 1, State: tc.state, ApplyAction: pfcptype.ApplyAction{Drop: true}}
			pdr := &context.PDR{PDRID: 1, State: tc.state, FAR: far, Precedence: 20}
			urr := &context.URR{URRID: 1, MeasureMethod: context.MesureMethodVol}
			sm.RegisterUrr(upfID, urr)
			sm.SetUrrState(upfID, urr.URRID, tc.state)
			var qers []*context.QER
			if tc.state == context.RULE_INITIAL {
				qers = []*context.QER{{QERID: 1, State: tc.state, GateStatus: &pfcptype.GateStatus{}, QFI: &pfcptype.QFI{QFI: 1}}}
				pdr.QER = qers
			}
			pdr.URR = []*context.URR{urr}
			build := func() [4]int {
				if tc.establish {
					r, err := pfcpmessage.BuildSessionEstablishmentRequest(*testNodeID, upfIP, upfID, sm,
						[]*context.PDR{pdr}, []*context.FAR{far}, nil, qers, []*context.URR{urr})
					require.NoError(t, err)
					wire, err := r.Marshal()
					require.NoError(t, err)
					parsed, err := message.ParseSessionEstablishmentRequest(wire)
					require.NoError(t, err)
					return [4]int{len(parsed.CreatePDR), len(parsed.CreateFAR), len(parsed.CreateQER), len(parsed.CreateURR)}
				}
				r, err := pfcpmessage.BuildSessionModificationRequest(upfIP, upfID, sm,
					[]*context.PDR{pdr}, []*context.FAR{far}, nil, qers, []*context.URR{urr})
				require.NoError(t, err)
				wire, err := r.Marshal()
				require.NoError(t, err)
				parsed, err := message.ParseSessionModificationRequest(wire)
				require.NoError(t, err)
				switch tc.state {
				case context.RULE_INITIAL:
					return [4]int{len(parsed.CreatePDR), len(parsed.CreateFAR), len(parsed.CreateQER), len(parsed.CreateURR)}
				case context.RULE_UPDATE:
					return [4]int{len(parsed.UpdatePDR), len(parsed.UpdateFAR), 0, len(parsed.UpdateURR)}
				default:
					return [4]int{len(parsed.RemovePDR), len(parsed.RemoveFAR), 0, len(parsed.RemoveURR)}
				}
			}
			first := build()
			want := [4]int{1, 1, len(qers), 1}
			require.Equal(t, want, first, "first message must encode the intended pending operations")
			t.Logf("no request sent: PDR=%d FAR=%d URR=%d", pdr.State, far.State, sm.GetUrrState(upfID, 1))
			second := build()
			t.Logf("wire operations [PDR FAR QER URR]: first=%v second=%v", first, second)
			require.Equal(t, want, second, "no accepted response has consumed these operations")
		})
	}
}

func TestIssue1280UnknownPDRStateIsReported(t *testing.T) {
	initDirectBuilderTestContext(t)
	sm := context.NewSMContext("imsi-208930000000129", 10)
	t.Cleanup(func() { context.RemoveSMContext(sm.Ref) })
	sm.PFCPContext["192.0.2.128"] = &context.PFCPSessionContext{LocalSEID: 101, RemoteSEID: 202}
	pdr := &context.PDR{PDRID: 1, State: context.RuleState(255)}
	r, err := pfcpmessage.BuildSessionModificationRequest("192.0.2.128", "issue1280", sm,
		[]*context.PDR{pdr}, nil, nil, nil, nil)
	if r != nil {
		t.Logf("invalid state produced PDR operations=%d and state=%d",
			len(r.CreatePDR)+len(r.UpdatePDR)+len(r.RemovePDR), pdr.State)
	}
	require.Error(t, err, "unknown state is distinct from a valid unchanged RULE_CREATE")
}
