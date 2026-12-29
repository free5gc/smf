package processor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/wmnsk/go-pfcp/ie"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
)

var errPFCPRecoveryPending = errors.New("PDU session release is pending after uncertain PFCP modification")

type pfcpModificationRecovery struct {
	n4Released bool
	// n4FailureCounted keeps retries of the N4 deletion from counting the same failure again.
	n4FailureCounted bool
	retryAt          time.Time
	attempts         int
}

// TS 29.244 V17.10.0, 6.4 leaves recovery after an unsuccessful transfer to
// the upper layer. SMF releases the affected PDU session as its local policy
// because the UPF may already have applied the modification.
func (p *Processor) queuePFCPModificationRecovery(
	sm *smf_context.SMContext, session *smf_context.PFCPSessionContext, err error,
) error {
	err = uncertainPFCPResult(session, err)
	p.pfcpRecoveries.LoadOrStore(sm, &pfcpModificationRecovery{})
	p.kickChargingRetries()
	return err
}

// retryPFCPModificationRecovery runs under SMLock after the modification
// caller has handled the failed operation and released the lock.
func (p *Processor) retryPFCPModificationRecovery(ctx context.Context, sm *smf_context.SMContext, now time.Time) {
	value, pending := p.pfcpRecoveries.Load(sm)
	if !pending {
		return
	}
	work := value.(*pfcpModificationRecovery)
	if smf_context.GetSMContextByRef(sm.Ref) != sm || sm.State() == smf_context.InActive ||
		(sm.State() == smf_context.InActivePending && !work.n4Released) {
		p.pfcpRecoveries.Delete(sm)
		return
	}
	if now.Before(work.retryAt) {
		return
	}
	if err := p.releaseAfterUncertainModification(ctx, sm, work); err != nil {
		work.retryAt = time.Now().Add(chargingRetryDelay(work.attempts))
		work.attempts++
		sm.Log.Warnf("PDU session release after uncertain PFCP modification will retry: %v", err)
		return
	}
	p.pfcpRecoveries.Delete(sm)
}

func (p *Processor) releaseAfterUncertainModification(
	ctx context.Context, sm *smf_context.SMContext, work *pfcpModificationRecovery,
) error {
	if !work.n4Released {
		// TS 23.502 V17.15.0, 4.3.4.2 steps 2a and 2b: release the N4
		// resources and collect the final reports before AMF-side release.
		if err := p.releaseUncertainN4Sessions(ctx, sm); err != nil {
			if !work.n4FailureCounted {
				work.n4FailureCounted = true
				business_metrics.IncrPduSessionReleaseFailure(
					business_metrics.RELEASE_TRIGGER_PFCP_OUTCOME_UNKNOWN, business_metrics.RELEASE_PFCP_DELETION_FAILURE)
			}
			return err
		}
		business_metrics.IncrPduSessionReleaseSuccess(business_metrics.RELEASE_TRIGGER_PFCP_OUTCOME_UNKNOWN)
		for _, path := range sm.Tunnel.DataPathPool {
			path.DeactivateTunnelAndPDR(sm)
		}
		if sm.NrdcIndicator {
			for _, path := range sm.DCTunnel.DataPathPool {
				path.DeactivateDcTunnelAndPDR(sm)
			}
		}
		work.n4Released = true
		sm.PFCPReleaseDone = true
		sm.StopT3591()
		sm.PendingUEModification = nil
		sm.StopT3592()
		sm.SetState(smf_context.InActivePending)
		p.queueNFCleanup(sm).deregisterUECM = true
	}

	includeN2 := sm.UpCnxState == models.Smf_PDUSess_UpCnxState_ACTIVATED
	request := buildPDUResourceReleaseRequest(sm, includeN2)
	if request.BinaryDataN1Message == nil || (includeN2 && request.BinaryDataN2Information == nil) {
		return fmt.Errorf("could not build PDU session release command")
	}
	tokenCtx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
		models.Nrf_NFMgmt_ServiceName_NAMF_COMM, models.Nrf_NFMgmt_NFType_AMF, sm.AMFProfile.NfInstanceId)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithTimeout(tokenCtx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	response, err := p.Consumer().N1N2MessageTransfer(requestCtx, sm.Supi, request, sm.CommunicationClientApiPrefix)
	if err != nil {
		// TS 29.518 V17.11.0, 5.2.2.3.1.2: remove an invalid SM
		// context without sending a status notification to that AMF.
		if n1n2TransferProblemCause(err) == "INVALID_SM_CONTEXT" {
			p.queueSMContextRelease(sm, false)
			return nil
		}
		return err
	}
	if response == nil {
		return fmt.Errorf("AMF returned no PDU session release response")
	}
	switch response.Cause {
	case models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED:
		// TS 23.502 V17.15.0, 4.3.4.2 steps 3b and 11: when N1
		// delivery is skipped, complete release with status notification.
		p.queueSMContextRelease(sm, true)
	case models.Amf_Comm_N1N2MessageTransferCause_N1_N2_TRANSFER_INITIATED:
		// TS 24.501 V17.17.0, 6.3.3.2–6.3.3.3: wait for Release
		// Complete using the existing T3592 retransmission procedure.
		p.sendGSMPDUSessionReleaseCommand(sm, request.BinaryDataN1Message.Content)
	default:
		return fmt.Errorf("AMF returned unexpected PDU session release cause %q", response.Cause)
	}
	return nil
}

func (p *Processor) releaseUncertainN4Sessions(ctx context.Context, sm *smf_context.SMContext) error {
	ctx, cancel := context.WithTimeout(ctx, pfcpDeletionDeadline)
	defer cancel()
	var failures []error
	for _, session := range sm.PFCPContext {
		if session == nil || session.RemoteSEID == 0 {
			continue
		}
		// TS 29.244 V17.10.0, 6.3.4.2: the F-SEID identifies a session
		// at its UPF. Keep using the UPF bound to that session even if
		// another configuration entry has the same Node ID.
		upf := session.UPF
		if upf == nil {
			failures = append(failures, fmt.Errorf("UPF %s is unavailable", session.NodeID.String()))
			continue
		}
		response, err := p.requestSessionDeletion(ctx, upf, session.LocalSEID, session.RemoteSEID)
		// TS 29.244 V17.10.0, 6.3.4.3 and Table 7.5.7.1-1: an accepted
		// deletion can carry final reports. Cause 65 confirms the identified
		// session is already absent, which also satisfies this recovery.
		if err != nil && !errors.Is(err, pfcpSessionDeletionRejection(ie.CauseSessionContextNotFound)) {
			failures = append(failures, err)
			continue
		}
		session.ForgetRemoteSession()
		if response != nil && len(response.UsageReport) != 0 {
			if err = sm.HandleReports(response.UsageReport, upf.NodeID, ""); err != nil {
				sm.Log.Warnf("Decode final PFCP usage reports during recovery: %v", err)
			}
		}
	}
	return errors.Join(failures...)
}
