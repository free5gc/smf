package message_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/smf/internal/context"
	pfcpmessage "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

// TS 29.244 V17.10.0, 6.3.3.2: the request has one operation per Rule ID.
// A shared rule cannot rely on premature state mutation for deduplication.
func TestPreparedRulesDeduplicateAndCommitOnce(t *testing.T) {
	initDirectBuilderTestContext(t)
	sm := context.NewSMContext("imsi-208930000000131", 10)
	t.Cleanup(func() { context.RemoveSMContext(sm.Ref) })
	sm.PFCPContext["192.0.2.128"] = &context.PFCPSessionContext{LocalSEID: 101, RemoteSEID: 202}
	far := &context.FAR{FARID: 1, State: context.RULE_INITIAL}
	pdr := &context.PDR{PDRID: 1, State: context.RULE_INITIAL, FAR: far}
	for _, establishment := range []bool{false, true} {
		pdr.State, far.State = context.RULE_INITIAL, context.RULE_INITIAL
		var changes *pfcpmessage.RuleChanges
		if establishment {
			request, prepared, err := pfcpmessage.PrepareSessionEstablishmentRequest(*testNodeID,
				"192.0.2.128", "upf", sm, []*context.PDR{pdr, pdr}, []*context.FAR{far, far}, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, request.CreatePDR, 1)
			require.Len(t, request.CreateFAR, 1)
			changes = prepared
		} else {
			request, prepared, err := pfcpmessage.PrepareSessionModificationRequest(
				"192.0.2.128", "upf", sm, []*context.PDR{pdr, pdr}, []*context.FAR{far, far}, nil, nil, nil)
			require.NoError(t, err)
			require.Len(t, request.CreatePDR, 1)
			require.Len(t, request.CreateFAR, 1)
			changes = prepared
		}
		require.Equal(t, context.RULE_INITIAL, pdr.State)
		require.Equal(t, context.RULE_INITIAL, far.State)
		changes.Commit()
		require.Equal(t, context.RULE_CREATE, pdr.State)
		require.Equal(t, context.RULE_CREATE, far.State)
		pdr.State = context.RULE_UPDATE
		changes.Commit()
		require.Equal(t, context.RULE_UPDATE, pdr.State, "settled work cannot consume a later update")
	}
}

func TestFailedPreparationKeepsEarlierRulesPending(t *testing.T) {
	initDirectBuilderTestContext(t)
	sm := context.NewSMContext("imsi-208930000000132", 10)
	t.Cleanup(func() { context.RemoveSMContext(sm.Ref) })
	sm.PFCPContext["192.0.2.128"] = &context.PFCPSessionContext{LocalSEID: 101, RemoteSEID: 202}
	far := &context.FAR{FARID: 1, State: context.RULE_INITIAL}
	pdr := &context.PDR{PDRID: 1, State: context.RULE_INITIAL, FAR: far}
	qer := &context.QER{QERID: 1, QFI: &pfcptype.QFI{QFI: 64}}
	request, changes, err := pfcpmessage.PrepareSessionModificationRequest("192.0.2.128", "upf", sm,
		[]*context.PDR{pdr}, []*context.FAR{far}, nil, []*context.QER{qer}, nil)
	require.Error(t, err)
	require.Nil(t, request)
	require.Nil(t, changes)
	require.Equal(t, context.RULE_INITIAL, pdr.State)
	require.Equal(t, context.RULE_INITIAL, far.State)
}

func TestFARInstallationTracksAcceptedCreateAndRemove(t *testing.T) {
	initDirectBuilderTestContext(t)
	sm := context.NewSMContext("imsi-208930000000133", 10)
	t.Cleanup(func() { context.RemoveSMContext(sm.Ref) })
	sm.PFCPContext["192.0.2.128"] = &context.PFCPSessionContext{LocalSEID: 101, RemoteSEID: 202}
	far := &context.FAR{FARID: 1, State: context.RULE_INITIAL}
	prepare := func() *pfcpmessage.RuleChanges {
		t.Helper()
		_, changes, err := pfcpmessage.PrepareSessionModificationRequest(
			"192.0.2.128", "upf", sm, nil, []*context.FAR{far}, nil, nil, nil)
		require.NoError(t, err)
		return changes
	}

	for _, operation := range []context.RuleState{context.RULE_INITIAL, context.RULE_REMOVE, context.RULE_INITIAL} {
		far.State = operation
		wasInstalled := far.Installed
		prepare() // Discarded changes simulate rejection.
		require.Equal(t, wasInstalled, far.Installed)
		require.Equal(t, operation, far.State)

		prepare().Commit()
		require.Equal(t, operation == context.RULE_INITIAL, far.Installed)
		require.Equal(t, context.RULE_CREATE, far.State)
	}
}
