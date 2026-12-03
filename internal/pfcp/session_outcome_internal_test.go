package pfcp

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/wmnsk/go-pfcp/message"

	smfcontext "github.com/free5gc/smf/internal/context"
)

func TestSessionRequestCanceledBeforeQueueingIsNotUncertain(t *testing.T) {
	s := &PfcpServer{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.SendSessionModificationRequest(ctx,
		message.NewSessionModificationRequest(0, 0, 202, 0, 0),
		&net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 8805}, 101)
	if !errors.Is(err, smfcontext.ErrPFCPRequestNotSent) || !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-queue cancellation = %v; want an identifiable unsent request", err)
	}
	if errors.Is(err, smfcontext.ErrPFCPOutcomeUnknown) {
		t.Fatalf("request was never queued, but was classified as uncertain: %v", err)
	}
}

// TS 29.244 V17.10.0, Table 7.5.5.1-1 requires Cause. An invalid response
// cannot establish whether the request was applied, unlike a valid rejection.
func TestSessionMalformedResponseMarksUnknownOutcome(t *testing.T) {
	s, _ := startTestPfcpServer(t)
	peer, done := startAssociationPeer(t, func(request message.Message) (message.Message, error) {
		return message.NewSessionModificationResponse(0, 0, 101, request.Sequence(), 0), nil
	})
	_, err := s.SendSessionModificationRequest(context.Background(),
		message.NewSessionModificationRequest(0, 0, 202, 0, 0), peer, 101)
	if !errors.Is(err, smfcontext.ErrPFCPOutcomeUnknown) {
		t.Fatalf("malformed response error = %v; want unknown outcome", err)
	}
	if peerErr := <-done; peerErr != nil {
		t.Fatal(peerErr)
	}
}
