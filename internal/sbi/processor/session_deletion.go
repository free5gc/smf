package processor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

const (
	maxPFCPDeletionAttempts = 3
	// The paired go-upf holds a completed response and its SEID for one minute.
	pfcpDeletionDeadline   = 45 * time.Second
	pfcpDeletionRetryDelay = time.Second
)

type pfcpSessionDeletionRejection uint8

func (cause pfcpSessionDeletionRejection) Error() string {
	return fmt.Sprintf("PFCP Session Deletion rejected with Cause %d", uint8(cause))
}

func (p *Processor) requestSessionDeletion(
	ctx context.Context, sm *smf_context.SMContext, upf *smf_context.UPF,
	session *smf_context.PFCPSessionContext, remoteSEID uint64,
) (*message.SessionDeletionResponse, error) {
	client, ok := p.getActivePFCPClient().(SessionDeletionPFCPClient)
	if !ok {
		return nil, fmt.Errorf("go-pfcp Session Deletion client is not configured")
	}
	peer := &net.UDPAddr{IP: upf.NodeID.ResolveNodeIdToIp(), Port: pfcpPeerPort}
	associationContext, err := upf.AssociationContext()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, pfcpDeletionDeadline)
	defer cancel()
	stop := context.AfterFunc(associationContext, cancel)
	defer stop()
	// Register before sending: the UPF's first report can reach a PFCP
	// worker before the deletion response reaches this goroutine.
	localSEID := session.LocalSEID
	reports := &deletionReports{
		sm: sm, upf: upf, remoteSEID: remoteSEID, done: make(chan struct{}),
		ipv4: session.RemoteIPv4, ipv6: session.RemoteIPv6,
	}
	if _, loaded := p.deletionReports.LoadOrStore(localSEID, reports); loaded {
		return nil, fmt.Errorf("PFCP deletion already in progress for SEID %d", localSEID)
	}
	defer p.deletionReports.Delete(localSEID)
	defer reports.finish()

	response, err := sendSessionDeletion(ctx, client, peer, localSEID, remoteSEID, pfcpDeletionRetryDelay)
	if err == nil {
		reports.wait(ctx, response)
	}
	return response, err
}

func sendSessionDeletion(
	ctx context.Context, client SessionDeletionPFCPClient, peer *net.UDPAddr,
	localSEID, remoteSEID uint64, retryDelay time.Duration,
) (*message.SessionDeletionResponse, error) {
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Each attempt gets a new sequence from the PFCP transaction layer.
		request := message.NewSessionDeletionRequest(0, 0, remoteSEID, 0, 0)
		response, err := client.SendSessionDeletionRequest(ctx, request, peer, localSEID)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		retry := errors.Is(err, context.DeadlineExceeded)
		if err == nil {
			if response == nil || response.Cause == nil {
				return nil, fmt.Errorf("PFCP Session Deletion Response is missing Cause")
			}
			cause, causeErr := response.Cause.Cause()
			if causeErr != nil {
				return nil, fmt.Errorf("decode PFCP Session Deletion Cause: %w", causeErr)
			}
			// TS 29.244 V17.10.0, 6.3.4.3: Cause 65 confirms this session
			// is absent and completes idempotent deletion after a lost response.
			if cause == ie.CauseRequestAccepted || cause == pfcptype.CauseMoreUsageReports ||
				cause == ie.CauseSessionContextNotFound {
				return response, nil
			}
			err = pfcpSessionDeletionRejection(cause)
			retry = cause == ie.CauseSystemFailure
		}
		if !retry || attempt == maxPFCPDeletionAttempts {
			return nil, err
		}

		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}
