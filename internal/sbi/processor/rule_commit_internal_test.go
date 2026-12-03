package processor

import (
	"context"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smfcontext "github.com/free5gc/smf/internal/context"
)

type ruleCommitClient struct {
	fakeActivePFCPClient
	modify    func(*message.SessionModificationRequest, uint64) (*message.SessionModificationResponse, error)
	establish func(*message.SessionEstablishmentRequest, uint64) (*message.SessionEstablishmentResponse, error)
}

func (c *ruleCommitClient) SendSessionModificationRequest(
	_ context.Context, request *message.SessionModificationRequest, _ *net.UDPAddr, localSEID uint64,
) (*message.SessionModificationResponse, error) {
	return c.modify(request, localSEID)
}

func (c *ruleCommitClient) SendSessionEstablishmentRequest(
	_ context.Context, request *message.SessionEstablishmentRequest, _ *net.UDPAddr, localSEID uint64,
) (*message.SessionEstablishmentResponse, error) {
	return c.establish(request, localSEID)
}

// TS 29.244 V17.10.0, 6.4: no valid response means the remote outcome is
// unknown. The project blocks fresh rule operations until session recovery.
func TestRuleUnknownOutcomeBlocksFreshRequests(t *testing.T) {
	for _, outcome := range []string{
		"timeout_applied", "timeout_not_applied", "nil", "missing_cause", "partial", "invalid_created",
	} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, state, client := issue1280Env(t, outcome)
			calls := 0
			if outcome == "nil" || outcome == "missing_cause" || outcome == "partial" || outcome == "invalid_created" {
				p.SetActivePFCPClient(&ruleCommitClient{modify: func(
					_ *message.SessionModificationRequest, localSEID uint64,
				) (*message.SessionModificationResponse, error) {
					calls++
					if outcome == "nil" {
						return nil, nil
					}
					if outcome == "partial" {
						return message.NewSessionModificationResponse(0, 0, localSEID, 0, 0, ie.NewCause(3)), nil
					}
					if outcome == "invalid_created" {
						return message.NewSessionModificationResponse(0, 0, localSEID, 0, 0,
							ie.NewCause(1), ie.NewCreatedPDR(ie.NewPDRID(999),
								ie.NewFTEID(1, 10, net.ParseIP("192.0.2.128").To4(), nil, 0))), nil
					}
					return message.NewSessionModificationResponse(0, 0, localSEID, 0, 0), nil
				}})
			}
			_, err := p.sendSessionModificationRequest(sm, state)
			require.Error(t, err)
			session := sm.PFCPContext["192.0.2.128"]
			require.Error(t, session.RuleStateError)
			require.Equal(t, smfcontext.RULE_UPDATE, state.pdrList[0].State)
			var success bool
			p.ActivateUPFSession(sm, func(_ *smfcontext.SMContext, ok bool) { success = ok })
			require.False(t, success, "uncertainty cannot be reported as an unchanged-UPF success")
			if calls != 0 {
				require.Equal(t, 1, calls)
			} else {
				require.Len(t, client.requests, 1)
			}
			// Model a recovered remote session before issuing a new modification.
			session.ForgetRemoteSession()
			require.NoError(t, session.RuleStateError)
			session.RemoteSEID = 303
			client.outcome = "accept"
			p.SetActivePFCPClient(client)
			_, err = p.sendSessionModificationRequest(sm, state)
			require.NoError(t, err)
			require.Equal(t, smfcontext.RULE_CREATE, state.pdrList[0].State)
		})
	}
}

func TestRuleRequestKnownCancellationCanBeRetried(t *testing.T) {
	p, sm, state, client := issue1280Env(t, "accept")
	p.SetActivePFCPClient(&ruleCommitClient{modify: func(
		_ *message.SessionModificationRequest, _ uint64,
	) (*message.SessionModificationResponse, error) {
		return nil, fmt.Errorf("%w: %w", smfcontext.ErrPFCPRequestNotSent, context.Canceled)
	}})
	_, err := p.sendSessionModificationRequest(sm, state)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, sm.PFCPContext["192.0.2.128"].RuleStateError)
	require.Equal(t, smfcontext.RULE_UPDATE, state.pdrList[0].State)
	p.SetActivePFCPClient(client)
	_, err = p.sendSessionModificationRequest(sm, state)
	require.NoError(t, err)
	require.Equal(t, uint32(20), client.remotePrecedence)
}

// TS 29.244 V17.10.0, 6.3.4.2-3: uncertainty about a modification must not
// prevent deletion of the known remote session and its rules.
func TestUncertainRuleSessionCanStillBeDeleted(t *testing.T) {
	p, sm, state, client := issue1280Env(t, "timeout_not_applied")
	_, err := p.sendSessionModificationRequest(sm, state)
	require.Error(t, err)
	session := sm.PFCPContext["192.0.2.128"]
	require.Error(t, session.RuleStateError)
	client.deleteCtx = func(
		_ context.Context, request *message.SessionDeletionRequest, _ *net.UDPAddr, localSEID uint64,
	) (*message.SessionDeletionResponse, error) {
		return message.NewSessionDeletionResponse(0, 0, localSEID, request.Sequence(), 0, ie.NewCause(1)), nil
	}
	ch := make(chan SendPfcpResult, 1)
	p.deletePfcpSession(state.upf, sm, ch)
	require.Equal(t, smfcontext.SessionReleaseSuccess, (<-ch).Status)
	require.Zero(t, session.RemoteSEID)
	require.NoError(t, session.RuleStateError)
}

// TS 29.244 V17.10.0, 6.3.2.2-3: rejected establishment must retain the
// unsatisfied creation; acceptance commits it after the response is validated.
func TestEstablishmentCommitsOnlyAfterAcceptance(t *testing.T) {
	p, sm, state, _ := issue1280Env(t, "accept")
	session := sm.PFCPContext["192.0.2.128"]
	session.RemoteSEID = 0
	pdr, far := state.pdrList[0], state.farList[0]
	pdr.State, far.State = smfcontext.RULE_INITIAL, smfcontext.RULE_INITIAL
	var observed []smfcontext.RuleState
	calls := 0
	p.SetActivePFCPClient(&ruleCommitClient{establish: func(
		request *message.SessionEstablishmentRequest, localSEID uint64,
	) (*message.SessionEstablishmentResponse, error) {
		calls++
		observed = append(observed, pdr.State)
		cause := uint8(73)
		ies := []*ie.IE{ie.NewFailedRuleID(0, 1)}
		if calls > 1 {
			cause = 1
			ies = []*ie.IE{ie.NewFSEID(202, net.ParseIP("192.0.2.128").To4(), nil)}
		}
		ies = append(ies, ie.NewCause(cause), ie.NewNodeIDHeuristic("192.0.2.128"))
		return message.NewSessionEstablishmentResponse(0, 0, localSEID, request.Sequence(), 0, ies...), nil
	}})
	ch := make(chan SendPfcpResult, 1)
	p.establishPfcpSession(sm, state, ch)
	require.Equal(t, smfcontext.SessionEstablishFailed, (<-ch).Status)
	require.Equal(t, smfcontext.RULE_INITIAL, pdr.State)
	require.Zero(t, session.RemoteSEID)
	p.establishPfcpSession(sm, state, ch)
	require.Equal(t, smfcontext.SessionEstablishSuccess, (<-ch).Status)
	require.Equal(t, []smfcontext.RuleState{smfcontext.RULE_INITIAL, smfcontext.RULE_INITIAL}, observed)
	require.Equal(t, smfcontext.RULE_CREATE, pdr.State)
	require.Equal(t, smfcontext.RULE_CREATE, far.State)
}
