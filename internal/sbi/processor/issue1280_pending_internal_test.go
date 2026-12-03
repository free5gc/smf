package processor

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smfcontext "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/pkg/factory"
)

type issue1280Client struct {
	fakeActivePFCPClient
	mu               sync.Mutex
	requests         []*message.SessionModificationRequest
	rejection        *message.SessionModificationResponse
	outcome          string
	remotePrecedence uint32
}

func (c *issue1280Client) SendSessionModificationRequest(
	_ context.Context, r *message.SessionModificationRequest, _ *net.UDPAddr, localSEID uint64,
) (*message.SessionModificationResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	wire, err := r.Marshal()
	if err != nil {
		return nil, err
	}
	parsed, err := message.ParseSessionModificationRequest(wire)
	if err != nil {
		return nil, err
	}
	c.requests = append(c.requests, parsed)
	first := len(c.requests) == 1
	if first && c.outcome == "send_error" {
		return nil, errors.New("in-process mock: request never sent")
	}
	// TS 29.244 V17.10.0 / V18.8.0, 6.3.3.3 and Table 7.5.5.1-1:
	// an explicit rule failure leaves the old context, and identifies the rule.
	if first && c.outcome == "reject" {
		response := message.NewSessionModificationResponse(0, 0, localSEID, r.Sequence(), 0,
			ie.NewCause(73), ie.NewFailedRuleID(0, 1))
		wire, err = response.Marshal()
		if err != nil {
			return nil, err
		}
		c.rejection, err = message.ParseSessionModificationResponse(wire)
		return c.rejection, err
	}
	if !first || c.outcome != "timeout_not_applied" {
		for _, pdr := range parsed.UpdatePDR {
			id, decodeErr := pdr.PDRID()
			if decodeErr != nil {
				return nil, decodeErr
			}
			if id != 1 {
				return nil, errors.New("unexpected PDR ID")
			}
			c.remotePrecedence, err = pdr.Precedence()
			if err != nil {
				return nil, err
			}
		}
	}
	// 6.4 does not let the application infer remote failure from a lost reply.
	if first && (c.outcome == "timeout_applied" || c.outcome == "timeout_not_applied") {
		return nil, context.DeadlineExceeded
	}
	return message.NewSessionModificationResponse(0, 0, localSEID, r.Sequence(), 0, ie.NewCause(1)), nil
}

func issue1280Env(t *testing.T, outcome string) (*Processor, *smfcontext.SMContext, *PFCPState, *issue1280Client) {
	t.Helper()
	require.NoError(t, smfcontext.InitSmfContext(&factory.Config{
		Info: &factory.Info{Version: "1.0.0", Description: "issue1280 isolated mock"},
		Configuration: &factory.Configuration{
			Sbi:  &factory.Sbi{RegisterIPv4: "127.0.0.1", BindingIPv4: "127.0.0.1"},
			PFCP: &factory.PFCP{ExternalAddr: "127.0.0.1", NodeID: "127.0.0.1"},
		},
	}))
	nodeID := pfcptype.NodeID{NodeIdType: pfcptype.NodeIdTypeIpv4Address, IP: net.ParseIP("192.0.2.128").To4()}
	upf := smfcontext.NewUPF(&nodeID, nil)
	upf.EstablishAssociation(context.Background())
	t.Cleanup(func() { upf.CancelAssociation(); smfcontext.RemoveUPFNodeByNodeID(nodeID) })
	sm := smfcontext.NewSMContext("imsi-208930000000128", 10)
	t.Cleanup(func() { smfcontext.RemoveSMContext(sm.Ref) })
	far := &smfcontext.FAR{FARID: 1, State: smfcontext.RULE_CREATE, ApplyAction: pfcptype.ApplyAction{Drop: true}}
	pdr := &smfcontext.PDR{PDRID: 1, State: smfcontext.RULE_UPDATE, Precedence: 20, FAR: far}
	sm.PFCPContext[nodeID.IP.String()] = &smfcontext.PFCPSessionContext{
		LocalSEID: 101, RemoteSEID: 202, PDRs: map[uint16]*smfcontext.PDR{1: pdr},
	}
	node := smfcontext.NewDataPathNode()
	node.UPF, node.UpLinkTunnel.PDR = upf, pdr
	sm.Tunnel.DataPathPool[1] = &smfcontext.DataPath{Activated: true, FirstDPNode: node}
	state := &PFCPState{upf: upf, pdrList: []*smfcontext.PDR{pdr}, farList: []*smfcontext.FAR{far}}
	client := &issue1280Client{outcome: outcome, remotePrecedence: 10}
	p := &Processor{}
	p.SetActivePFCPClient(client)
	return p, sm, state, client
}

func issue1280CheckRejection(t *testing.T, client *issue1280Client) {
	t.Helper()
	if client.outcome != "reject" {
		return
	}
	require.NotNil(t, client.rejection)
	cause, err := client.rejection.Cause.Cause()
	require.NoError(t, err)
	require.Equal(t, uint8(73), cause)
	id, err := client.rejection.FailedRuleID.FailedRuleID()
	require.NoError(t, err)
	require.Equal(t, uint32(1), id)
	kind, err := client.rejection.FailedRuleID.RuleIDType()
	require.NoError(t, err)
	require.Equal(t, uint8(0), kind)
}

// These exercise real failure handling and subsequent caller behavior. Only
// the external PFCP client is replaced; production state/cleanup are untouched.
func TestIssue1280FailedUpdateRemainsDeliverable(t *testing.T) {
	for _, outcome := range []string{"reject", "send_error"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, state, client := issue1280Env(t, outcome)
			ch := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result := <-ch
			require.Equal(t, smfcontext.SessionUpdateFailed, result.Status)
			require.Error(t, result.Err)
			issue1280CheckRejection(t, client)
			require.Equal(t, uint32(10), client.remotePrecedence)
			require.Len(t, client.requests[0].UpdatePDR, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result = <-ch
			t.Logf("second status=%v, UpdatePDR counts=%d/%d, local target=20 remote=%d",
				result.Status, len(client.requests[0].UpdatePDR), len(client.requests[1].UpdatePDR), client.remotePrecedence)
			require.Len(t, client.requests[1].UpdatePDR, 1, "pending PDR must reach the peer on the next opportunity")
			require.Equal(t, uint32(20), client.remotePrecedence)
		})
	}
}

func TestIssue1280ActivationRetriesPendingUpdate(t *testing.T) {
	for _, outcome := range []string{"reject", "send_error", "accept"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, _, client := issue1280Env(t, outcome)
			var callbacks []bool
			notify := func(_ *smfcontext.SMContext, success bool) { callbacks = append(callbacks, success) }
			p.ActivateUPFSession(sm, notify)
			issue1280CheckRejection(t, client)
			p.ActivateUPFSession(sm, notify)
			wantCount := 2
			wantCallbacks := []bool{false, true}
			if outcome == "accept" {
				wantCount, wantCallbacks = 1, []bool{true, true}
			}
			t.Logf("callbacks=%v client calls=%d remote=%d", callbacks, len(client.requests), client.remotePrecedence)
			require.Equal(t, wantCallbacks, callbacks)
			require.Len(t, client.requests, wantCount, "failed modification cannot become an unchanged-UPF skip")
			require.Equal(t, uint32(20), client.remotePrecedence)
		})
	}
}

func TestIssue1280TimeoutHasUnknownRemoteOutcome(t *testing.T) {
	for _, outcome := range []string{"timeout_applied", "timeout_not_applied"} {
		t.Run(outcome, func(t *testing.T) {
			p, sm, state, client := issue1280Env(t, outcome)
			ch := make(chan SendPfcpResult, 1)
			p.modifyExistingPfcpSession(sm, state, ch, "")
			result := <-ch
			require.Equal(t, smfcontext.SessionUpdateFailed, result.Status)
			require.ErrorIs(t, result.Err, context.DeadlineExceeded)
			wantRemote := uint32(10)
			if outcome == "timeout_applied" {
				wantRemote = 20
			}
			require.Equal(t, wantRemote, client.remotePrecedence)
			t.Logf("same local state=%d and timeout error, different remote precedence=%d",
				state.pdrList[0].State, client.remotePrecedence)
		})
	}
}
