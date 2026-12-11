package processor

import (
	"context"
	"fmt"
	"time"

	smf_context "github.com/free5gc/smf/internal/context"
)

const smContextCleanupMaxRetries = 3

// RemoveSMContextFromAllNF requires SMLock. This is the lifecycle boundary
// authorizing removal; a charging Release alone does not authorize it.
func (p *Processor) RemoveSMContextFromAllNF(smContext *smf_context.SMContext, sendNotification bool) {
	if smf_context.GetSMContextByRef(smContext.Ref) != smContext {
		return
	}
	work := p.queueSMContextRelease(smContext, sendNotification)
	if work.removalScheduled || time.Now().Before(work.retryAt) {
		return
	}
	if err := p.startChargingRelease(context.Background(), smContext); err != nil {
		smContext.SetState(smf_context.InActivePending)
		smContext.Log.Warnf("Retain SMContext and policy for unsettled charging: %v", err)
		return
	}
	p.completeSMContextRelease(context.Background(), work)
}

// queueSMContextRelease requires SMLock and performs no external I/O. The
// existing retry worker settles or abandons charging before policy/context cleanup.
func (p *Processor) queueSMContextRelease(
	smContext *smf_context.SMContext, sendNotification bool,
) *chargingReleaseContinuation {
	p.pfcpRecoveries.Delete(smContext)
	work := p.queueNFCleanup(smContext)
	work.removalRequested = true
	work.sendNotification = work.sendNotification || sendNotification
	return work
}

// queueNFCleanup requires SMLock and performs no external I/O. Call it once the
// N4 session is deleted: the retry worker settles charging and then releases
// the PCF policy and UDM subscription without waiting for the UE/AMF release
// handshake. Only removal of the SM context waits for queueSMContextRelease.
func (p *Processor) queueNFCleanup(smContext *smf_context.SMContext) *chargingReleaseContinuation {
	work := p.rememberChargingRelease(smContext)
	work.nfCleanupRequested = true
	p.kickChargingRetries()
	return work
}

func (p *Processor) completeSMContextRelease(ctx context.Context, work *chargingReleaseContinuation) {
	smContext := work.sm
	if ctx.Err() != nil || work.removalScheduled {
		return
	}
	if !work.nfCleanupDone && !p.releaseNFResources(ctx, work) {
		return
	}
	if !work.removalRequested {
		// UE/AMF completion will request removal later.
		return
	}
	// TS 23.502 V17.15.0, 4.3.4.2 step 15: deregister the released
	// PDU session at the UDM. A replacement can own the same session ID.
	if work.deregisterUECM && smContext.UeCmRegistered &&
		smf_context.GetSMContextById(smContext.Identifier, smContext.PDUSessionID) == smContext {
		deregCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		problem, err := p.Consumer().UeCmDeregistrationContext(deregCtx, smContext)
		cancel()
		if problem != nil && problem.Cause != CONTEXT_NOT_FOUND {
			err = fmt.Errorf("UDM UE context deregistration failed: %+v", problem)
		}
		if err != nil && work.scheduleCleanupRetry("UDM UE context deregistration", err) {
			return
		}
	}
	smContext.SetState(smf_context.InActive)

	// Because the amfUE who called this SMF API is being locked until the API Handler returns,
	// sending SMContext Status Notification should run asynchronously
	// so that this function returns immediately.
	work.removalScheduled = true
	go p.sendSMContextStatusNotificationAndRemoveSMContext(work)
}

// releaseNFResources requires SMLock. It returns false while a PCF/UDM step
// waits for its retry.
func (p *Processor) releaseNFResources(ctx context.Context, work *chargingReleaseContinuation) bool {
	smContext := work.sm
	// Notify BSF about PCF binding release if we have a binding ID
	if smContext.BSFBindingID != "" {
		p.Consumer().NotifyBSFBindingRelease(smContext)
	}

	// Delete policy-owned charging data after settlement succeeds or is explicitly abandoned.
	if !work.pcfCleanupDone && smContext.SMPolicyID != "" {
		if err := p.Consumer().SendSMPolicyAssociationTerminationContext(ctx, smContext); err != nil {
			if work.scheduleCleanupRetry("PCF SM policy termination", err) {
				return false
			}
		} else {
			smContext.SMPolicyID = ""
		}
		work.pcfCleanupDone = true
		work.cleanupRetries = 0
	}

	// UnSubscribe decrements the session count or deletes the last subscription.
	ues := smf_context.GetSelf().Ues
	if smContext.SdmCounted && ues.UeExists(smContext.Supi) {
		problemDetails, err := p.Consumer().UnSubscribeContext(ctx, smContext)
		if problemDetails != nil {
			err = fmt.Errorf("SDM unsubscription failed: %+v", problemDetails)
		}
		if err != nil {
			if work.scheduleCleanupRetry("UDM SDM unsubscription", err) {
				return false
			}
			// An exhausted remote cleanup still ends this session's local bookkeeping.
			ues.ForgetPduSession(smContext.Supi)
		}
		smContext.SdmCounted = false
	}
	work.nfCleanupDone = true
	work.cleanupRetries = 0
	return true
}

func (p *Processor) sendSMContextStatusNotificationAndRemoveSMContext(
	work *chargingReleaseContinuation,
) {
	smContext := work.sm
	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()

	defer p.chargingReleases.CompareAndDelete(smContext.Ref, work)
	// Notify once for the current context.
	if smf_context.GetSMContextByRef(smContext.Ref) != smContext {
		return
	}
	if work.sendNotification && len(smContext.SmStatusNotifyUri) != 0 {
		p.SendReleaseNotification(smContext)
	}

	smf_context.RemoveSMContext(smContext.Ref)
}

func (p *Processor) SendReleaseNotification(smContext *smf_context.SMContext) {
	// Use go routine to send Notification to prevent blocking the handling process
	problemDetails, err := p.Consumer().SendSMContextStatusNotification(smContext.SmStatusNotifyUri)
	if problemDetails != nil || err != nil {
		if problemDetails != nil {
			smContext.Log.Warnf("Send SMContext Status Notification Problem[%+v]", problemDetails)
		}

		if err != nil {
			smContext.Log.Warnf("Send SMContext Status Notification Error[%v]", err)
		}
	} else {
		smContext.Log.Traceln("Send SMContext Status Notification successfully")
	}
}

// SMLock guards this continuation. Settlement may finish before the UE/AMF
// handshake allows NF cleanup, so cleanup is an explicit, separate intent.
type chargingReleaseContinuation struct {
	sm *smf_context.SMContext
	// nfCleanupRequested allows PCF/UDM cleanup (N4 is gone);
	// removalRequested also allows removing the SM context (UE/AMF are done).
	nfCleanupRequested bool
	nfCleanupDone      bool
	removalRequested   bool
	sendNotification   bool
	removalScheduled   bool
	pcfCleanupDone     bool
	deregisterUECM     bool
	retryAt            time.Time
	cleanupRetries     int
}

func (p *Processor) rememberChargingRelease(sm *smf_context.SMContext) *chargingReleaseContinuation {
	sm.RequestChargingRelease()
	value, _ := p.chargingReleases.LoadOrStore(sm.Ref, &chargingReleaseContinuation{sm: sm})
	return value.(*chargingReleaseContinuation)
}

func (work *chargingReleaseContinuation) scheduleCleanupRetry(stage string, err error) bool {
	if work.cleanupRetries >= smContextCleanupMaxRetries {
		work.sm.Log.Errorf("%s failed after %d retries: %v", stage, work.cleanupRetries, err)
		return false
	}
	work.retryAt = time.Now().Add(chargingRetryDelay(work.cleanupRetries))
	work.cleanupRetries++
	work.sm.Log.Warnf("%s failed, scheduling retry %d/%d: %v",
		stage, work.cleanupRetries, smContextCleanupMaxRetries, err)
	return true
}

// retryChargingRelease requires SMLock.
func (p *Processor) retryChargingRelease(ctx context.Context, sm *smf_context.SMContext, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	value, exists := p.chargingReleases.Load(sm.Ref)
	if !exists {
		return
	}
	work := value.(*chargingReleaseContinuation)
	if work.sm != sm {
		return
	}
	if smf_context.GetSMContextByRef(sm.Ref) != sm {
		p.chargingReleases.CompareAndDelete(sm.Ref, work)
		return
	}
	if work.removalScheduled || now.Before(work.retryAt) {
		return
	}
	if work.nfCleanupDone && !work.removalRequested {
		return
	}
	// The existing invocation owns its bounded retries. Cleanup resumes
	// after it succeeds or is explicitly abandoned and removed.
	if _, pending := p.chargingWork.Load(sm.Ref); pending {
		return
	}
	if err := p.startChargingRelease(ctx, sm); err != nil {
		sm.Log.Warnf("Final charging settlement remains pending: %v", err)
		return
	}
	if work.nfCleanupRequested || work.removalRequested {
		p.completeSMContextRelease(ctx, work)
	} else {
		// UE/AMF completion will explicitly request removal later.
		p.chargingReleases.CompareAndDelete(sm.Ref, work)
	}
}
