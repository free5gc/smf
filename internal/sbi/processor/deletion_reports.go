package processor

import (
	"context"
	"net"
	"sync"
	"time"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

// TS 29.244 5.2.2.3.1 leaves this timer to the implementation. Start it
// once per accepted deletion, within the existing deletion deadline.
const deletionReportWait = 3 * time.Second

type deletionReports struct {
	sm         *smf_context.SMContext
	upf        *smf_context.UPF
	remoteSEID uint64
	ipv4, ipv6 net.IP

	mu       sync.Mutex
	received int
	expected int
	closed   bool
	done     chan struct{}
}

// TS 29.244 8.2.91: with AURI set the receiver must ignore the count.
func additionalReportCount(info *ie.IE) int {
	if info == nil || info.HasAURI() {
		return 0
	}
	count, err := info.AdditionalUsageReportsInformation()
	if err != nil {
		logger.PfcpLog.Warnf("decode Additional Usage Reports Information: %v", err)
		return 0
	}
	return int(count)
}

func (r *deletionReports) wait(ctx context.Context, response *message.SessionDeletionResponse) {
	cause, err := response.Cause.Cause()
	if err != nil || cause == ie.CauseSessionContextNotFound {
		return
	}
	info := response.AdditionalUsageReportsInformation
	count := additionalReportCount(info)
	// Also honor an explicit indication from a peer using Request Accepted.
	pending := cause == pfcptype.CauseMoreUsageReports || count > 0 || (info != nil && info.HasAURI())
	// PFCPSDRsp-Flags is an unknown IE in go-pfcp. PURU means the UPF is
	// still awaiting acknowledgements for earlier reports (8.2.215).
	for _, extra := range response.IEs {
		if extra != nil && extra.Type == 318 && len(extra.Payload) > 0 && extra.Payload[0]&1 != 0 {
			pending = true
		}
	}
	if !pending {
		return
	}

	r.mu.Lock()
	if count > 0 && !r.closed {
		r.expected = count
	}
	complete := r.complete()
	r.mu.Unlock()
	if complete {
		return
	}

	timer := time.NewTimer(deletionReportWait)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-ctx.Done():
		logger.PfcpLog.Warnf("PFCP deletion report wait stopped for SEID %d: %v", response.SEID(), ctx.Err())
	case <-timer.C:
		logger.PfcpLog.Warnf("PFCP deletion report wait expired for SEID %d", response.SEID())
	}
}

func (r *deletionReports) complete() bool {
	return r.closed || (r.expected > 0 && r.received >= r.expected)
}

// Synchronize even on timeout with any handler already appending usage.
func (r *deletionReports) finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
}

func (r *deletionReports) handle(req *message.SessionReportRequest, remote *net.UDPAddr) (uint8, uint64) {
	if remote == nil || remote.IP == nil || remote.IP.IsUnspecified() ||
		(!remote.IP.Equal(r.ipv4) && !remote.IP.Equal(r.ipv6) && !r.upf.MatchesPFCPSource(remote.IP)) {
		return ie.CauseSessionContextNotFound, 0
	}
	if r.upf.IsAssociated() != nil {
		return ie.CauseNoEstablishedPFCPAssociation, r.remoteSEID
	}
	if req.ReportType == nil {
		return ie.CauseMandatoryIEMissing, r.remoteSEID
	}
	if _, err := req.ReportType.ReportType(); err != nil {
		return ie.CauseMandatoryIEIncorrect, r.remoteSEID
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.complete() {
		return ie.CauseSessionContextNotFound, 0
	}
	if req.ReportType.HasUSAR() {
		if len(req.UsageReport) == 0 {
			return ie.CauseMandatoryIEMissing, r.remoteSEID
		}
		if err := r.sm.HandleReportsAtomically(req.UsageReport, r.upf.NodeID, ""); err != nil {
			logger.PfcpLog.Errorf("decode PFCP deletion Usage Report: %v", err)
			return ie.CauseMandatoryIEIncorrect, r.remoteSEID
		}
		r.received += len(req.UsageReport)
		if r.expected == 0 {
			r.expected = additionalReportCount(req.AdditionalUsageReportsInformation)
		}
	}
	if r.complete() || (req.PFCPSRReqFlags != nil && req.PFCPSRReqFlags.HasPSDBU()) {
		r.closed = true
		close(r.done)
	}
	return ie.CauseRequestAccepted, r.remoteSEID
}
