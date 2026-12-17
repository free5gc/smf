package processor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/pkg/factory"
)

// A failed request is retransmitted at least chargingMaxRetries times. A CHF
// request whose outcome is unknown is retransmitted with its original sequence
// until the charging retry budget (factory Charging.RetryBudget) has passed,
// because the CHF keeps such an invocation fenced for its chargingRetryRetention
// and rejects every new sequence with 503 meanwhile. Quota delivery to the UPF
// after a CHF acknowledgement is bounded by chargingMaxRetries only.
const (
	chargingMaxRetries    = 3
	chargingRetryMaxDelay = 8 * time.Second
)

type chargingOwner struct {
	rg  int32
	upf string
}

// SMLock guards this in-memory continuation, including its immutable response
// and original report batch. It does not survive a process restart.
type chargingWork struct {
	sm            *smf_context.SMContext
	kind          smf_context.RequestType
	reports       []smf_context.UsageReport
	usageConsumed bool
	quotaDelivery bool
	chfResponse   []byte
	owners        map[chargingOwner][]*smf_context.URR
	bindings      map[string]*chargingQuotaTarget
	prepared      bool
	retryable     bool
	retryAt       time.Time
	attempts      int
	// deadline ends same-sequence retransmission; now is the clock of the
	// latest attempt (the retry pass time for background retries).
	deadline time.Time
	now      time.Time
	// quotaOnly marks a fresh credit request sent after an abandoned Update.
	quotaOnly bool
	// refreshQuota lists online rating groups whose credit request was lost.
	refreshQuota []chargingOwner
}

// exhausted reports whether the frozen request must not be retransmitted again.
func (work *chargingWork) exhausted(now time.Time) bool {
	if work.attempts < chargingMaxRetries {
		return false
	}
	if work.chfResponse != nil {
		return true
	}
	return !now.Before(work.deadline)
}

func (p *Processor) chargingRetryBudget() time.Duration {
	if p.retryBudget > 0 {
		return p.retryBudget
	}
	return factory.SmfConfig.GetChargingRetryBudget()
}

func (p *Processor) CreateChargingSession(smContext *smf_context.SMContext) {
	_, problemDetails, err := p.Consumer().SendConvergedChargingRequest(smContext, smf_context.CHARGING_INIT, nil)
	if problemDetails != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Failed Problem[%+v]", problemDetails)
	} else if err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Init] Error[%+v]", err)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Init] successfully")
	}
}

func (p *Processor) UpdateChargingSession(
	smContext *smf_context.SMContext, urrList []*smf_context.URR, trigger models.Chf_ConvCharging_Trigger,
) {
	var multipleUnitUsage []models.Chf_ConvCharging_MultipleUnitUsage

	for _, urr := range urrList {
		if chgInfo := smContext.ChargingInfo[urr.URRID]; chgInfo != nil {
			rg := chgInfo.RatingGroup
			logger.PduSessLog.Tracef("Receive Usage Report from URR[%d], correspopnding Rating Group[%d], ChargingMethod %v",
				urr.URRID, rg, chgInfo.ChargingMethod)
			triggerTime := time.Now()

			uu := models.Chf_ConvCharging_UsedUnitContainer{
				QuotaManagementIndicator: chgInfo.ChargingMethod,
				Triggers:                 []models.Chf_ConvCharging_Trigger{trigger},
				TriggerTimestamp:         &triggerTime,
			}

			muu := models.Chf_ConvCharging_MultipleUnitUsage{
				RatingGroup:       rg,
				UPFID:             chgInfo.UpfId,
				UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{uu},
			}

			multipleUnitUsage = append(multipleUnitUsage, muu)
		}
	}

	if _, err := p.sendChargingUpdate(smContext, multipleUnitUsage, 0); err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Update] failed: %v", err)
	} else {
		logger.ChargingLog.Infof("Send Charging Data Request[Update] successfully")
	}
}

// sendChargingUpdate requires SMLock. Its pending work survives CHF and PFCP
// failures within the retry limit and consumes only the acknowledged report batch.
func (p *Processor) sendChargingUpdate(
	smContext *smf_context.SMContext, multipleUnitUsage []models.Chf_ConvCharging_MultipleUnitUsage, reportCount int,
) (*models.Chf_ConvCharging_ChargingDataResponse, error) {
	if smContext.ChargingDataRef == "" {
		return nil, fmt.Errorf("charging session has no resource reference")
	}
	if reportCount < 0 || reportCount > len(smContext.UrrReports) {
		return nil, fmt.Errorf("invalid charging report count")
	}
	if err := smContext.BeginChargingUpdate(); err != nil {
		return nil, err
	}
	work := p.newChargingWork(smContext, smf_context.CHARGING_UPDATE, multipleUnitUsage, reportCount)
	response, err := p.runChargingWork(context.Background(), work, multipleUnitUsage)
	if !p.chargingWorkPending(work) {
		p.requestFreshQuota(smContext, work.refreshQuota)
	}
	return response, err
}

func (p *Processor) chargingWorkPending(work *chargingWork) bool {
	current, pending := p.chargingWork.Load(work.sm.Ref)
	return pending && current == work
}

// requestFreshQuota requires SMLock. After an Update that asked for credit was
// abandoned, the UPF may sit at zero quota and will not report again. Ask once,
// under a new invocation sequence, for credit only. The entry carries an online
// used-unit container with zero volume: it marks the rating group as under
// online credit control (TS 32.291 quotaManagementIndicator) so the CHF
// reserves quota, while reporting no usage, so nothing is charged twice.
func (p *Processor) requestFreshQuota(sm *smf_context.SMContext, owners []chargingOwner) {
	if len(owners) == 0 || sm.ChargingReleaseRequested() || sm.ChargingDataRef == "" {
		return
	}
	var usage []models.Chf_ConvCharging_MultipleUnitUsage
	for _, owner := range owners {
		if !chargingOwnerOnline(sm, owner) {
			continue
		}
		usage = append(usage, models.Chf_ConvCharging_MultipleUnitUsage{
			RatingGroup: owner.rg, UPFID: owner.upf,
			UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{{
				QuotaManagementIndicator: models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING,
			}},
			RequestedUnit: &models.Chf_ConvCharging_RequestedUnit{
				TotalVolume: sm.RequestedUnit, DownlinkVolume: sm.RequestedUnit, UplinkVolume: sm.RequestedUnit,
			},
		})
	}
	if len(usage) == 0 {
		return
	}
	if err := sm.BeginChargingUpdate(); err != nil {
		logger.ChargingLog.Warnf("Skip fresh quota request for %s: %v", sm.Ref, err)
		return
	}
	logger.ChargingLog.Infof("Request fresh quota after an abandoned update: session=%s groups=%d", sm.Ref, len(usage))
	work := p.newChargingWork(sm, smf_context.CHARGING_UPDATE, usage, 0)
	work.quotaDelivery, work.quotaOnly = true, true
	if _, err := p.runChargingWork(context.Background(), work, usage); err != nil {
		logger.ChargingLog.Warnf("Fresh quota request for %s failed: %v", sm.Ref, err)
	}
}

// chargingOwnerOnline reports whether an online rating group still has a live
// URR and was not rejected by the CHF (RATING_FAILED, END_USER_SERVICE_DENIED).
func chargingOwnerOnline(sm *smf_context.SMContext, owner chargingOwner) bool {
	for _, rule := range getUrrsByRg(sm, owner.upf, owner.rg) {
		if info := sm.ChargingInfo[rule.URRID]; info != nil && info.QuotaResultCode == "" &&
			info.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING {
			return true
		}
	}
	return false
}

// ReleaseChargingSession requires SMLock. Remember termination even when an
// unresolved Update prevents sending Release yet. NF cleanup is requested
// separately, when the owning UE/AMF release path permits context removal.
func (p *Processor) ReleaseChargingSession(smContext *smf_context.SMContext) error {
	if smContext.ChargingDataRef == "" {
		return nil
	}
	p.rememberChargingRelease(smContext)
	return p.startChargingRelease(context.Background(), smContext)
}

func (p *Processor) startChargingRelease(ctx context.Context, smContext *smf_context.SMContext) error {
	if smContext.ChargingDataRef == "" {
		return nil
	}
	if !smContext.BeginChargingRelease() {
		state, lastErr := smContext.ChargingReleaseResult()
		switch state {
		case smf_context.ChargingReleaseSucceeded:
			return nil
		case smf_context.ChargingReleaseAbandoned:
			p.dropChargingReports(smContext, lastErr)
			return nil
		case smf_context.ChargingReleaseFailed:
			return lastErr
		case smf_context.ChargingReleaseInProgress:
			return fmt.Errorf("charging release is in progress")
		default:
			return fmt.Errorf("charging release blocked by an unsettled update")
		}
	}
	discardMismatchedUsage(smContext, 0)
	reports := smContext.UrrReports
	usage := buildMultiUnitUsage(smContext, reports)
	work := p.newChargingWork(smContext, smf_context.CHARGING_RELEASE, usage, len(reports))
	_, err := p.runChargingWork(ctx, work, usage)
	state, lastErr := smContext.ChargingReleaseResult()
	if state == smf_context.ChargingReleaseAbandoned && lastErr != nil {
		return nil // Local cleanup is permitted; settlement remains explicitly abandoned.
	}
	return err
}

// ReportUsageAndUpdateQuota requires SMLock.
func (p *Processor) ReportUsageAndUpdateQuota(smContext *smf_context.SMContext) {
	if state, lastErr := smContext.ChargingReleaseResult(); state == smf_context.ChargingReleaseAbandoned {
		p.dropChargingReports(smContext, lastErr)
		return
	}
	if value, pending := p.chargingWork.Load(smContext.Ref); pending {
		work := value.(*chargingWork)
		if work.sm == smContext {
			prefix := 0
			if !work.usageConsumed {
				prefix = len(work.reports)
			}
			discardMismatchedUsage(smContext, prefix)
			return
		}
	}
	discardMismatchedUsage(smContext, 0)
	reports := smContext.UrrReports
	usage := buildMultiUnitUsage(smContext, reports)
	if len(usage) == 0 {
		return
	}
	if _, err := p.sendChargingUpdate(smContext, usage, len(reports)); err != nil {
		logger.ChargingLog.Errorf("Send Charging Data Request[Update] failed: %v", err)
	}
}

// Keep the unacknowledged prefix intact even if ownership changes during backoff.
func discardMismatchedUsage(sm *smf_context.SMContext, prefix int) {
	if prefix >= len(sm.UrrReports) {
		return
	}
	kept := slices.DeleteFunc(sm.UrrReports[prefix:], func(ur smf_context.UsageReport) bool {
		return mismatchedUsageUPF(ur, sm.ChargingInfo[ur.UrrId])
	})
	sm.UrrReports = sm.UrrReports[:prefix+len(kept)]
}

func mismatchedUsageUPF(ur smf_context.UsageReport, info *smf_context.ChargingInfo) bool {
	if info == nil || ur.UpfId == "" || info.UpfId == "" || ur.UpfId == info.UpfId {
		return false
	}
	logger.ChargingLog.Warnf("Usage report UPF mismatch for URR[%d] RG[%d]: "+
		"report.UpfId=%s chargingInfo.UpfId=%s reportType=%s",
		ur.UrrId, info.RatingGroup, ur.UpfId, info.UpfId, ur.ReportTpye)
	return true
}

func buildMultiUnitUsage(
	smContext *smf_context.SMContext, reports []smf_context.UsageReport,
) []models.Chf_ConvCharging_MultipleUnitUsage {
	logger.ChargingLog.Infof("build MultiUnitUsage")

	type usageKey struct {
		ratingGroup int32
		upfID       string
	}
	var ratingGroupUnitUsagesMap map[usageKey]models.Chf_ConvCharging_MultipleUnitUsage
	var multipleUnitUsage []models.Chf_ConvCharging_MultipleUnitUsage

	ratingGroupUnitUsagesMap = make(map[usageKey]models.Chf_ConvCharging_MultipleUnitUsage)
	for _, ur := range reports {
		logger.ChargingLog.Debugf("Processing Usage Report: URR ID=%d, ReportType=%s", ur.UrrId, ur.ReportTpye)
		if ur.ReportTpye != "" {
			var triggers []models.Chf_ConvCharging_Trigger

			chgInfo := smContext.ChargingInfo[ur.UrrId]
			if chgInfo == nil {
				var urrRule *smf_context.URR
				if ur.UpfId != "" {
					if entries, ok := smContext.UrrTable[ur.UpfId]; ok {
						if entry := entries[ur.UrrId]; entry != nil {
							urrRule = entry.Rule
						}
					}
				}
				if urrRule == nil {
					for _, entries := range smContext.UrrTable {
						if entry := entries[ur.UrrId]; entry != nil {
							urrRule = entry.Rule
							break
						}
					}
				}

				if urrRule == nil {
					logger.PduSessLog.Errorf("URR[%d] rule not found", ur.UrrId)
				} else if smf_context.IsChargingRelatedUrr(urrRule) {
					logger.PduSessLog.Errorf("Charging-related URR[%d] missing ChargingInfo", ur.UrrId)
				} else {
					logger.PduSessLog.Tracef("Skip non-charging URR[%d] with no ChargingInfo", ur.UrrId)
				}
				continue
			}

			if mismatchedUsageUPF(ur, chgInfo) {
				continue
			}

			if chgInfo.ChargingLevel == smf_context.FlowCharging &&
				ur.ReportTpye == models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT {
				triggers = []models.Chf_ConvCharging_Trigger{
					{
						TriggerType:     ur.ReportTpye,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT,
					},
				}
			} else {
				triggers = []models.Chf_ConvCharging_Trigger{
					{
						TriggerType:     ur.ReportTpye,
						TriggerCategory: models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT,
					},
				}
			}

			rg := chgInfo.RatingGroup
			logger.ChargingLog.Debugf("Receive Usage Report from URR[%d], Rating Group[%d], ReportUpfId=%s, "+
				"ChargingInfoUpfId=%s, ChargingMethod=%v",
				ur.UrrId, rg, ur.UpfId, chgInfo.UpfId, chgInfo.ChargingMethod)
			triggerTime := time.Now()

			uu := models.Chf_ConvCharging_UsedUnitContainer{
				QuotaManagementIndicator: chgInfo.ChargingMethod,
				Triggers:                 triggers,
				TriggerTimestamp:         &triggerTime,
				DownlinkVolume:           ur.DownlinkVolume,
				UplinkVolume:             ur.UplinkVolume,
				TotalVolume:              ur.TotalVolume,
			}
			upfID := ur.UpfId
			if upfID == "" {
				upfID = chgInfo.UpfId
			}
			key := usageKey{ratingGroup: rg, upfID: upfID}
			unitUsage, exists := ratingGroupUnitUsagesMap[key]
			if !exists {
				unitUsage.RatingGroup, unitUsage.UPFID = rg, upfID
			}
			unitUsage.UsedUnitContainer = append(unitUsage.UsedUnitContainer, uu)
			// Preserve final usage, but request credit only for a live service.
			// A later live report can share a group with an earlier final report.
			if chgInfo.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING &&
				ur.ReportTpye != models.Chf_ConvCharging_TriggerType_FINAL &&
				len(getUrrsByRg(smContext, upfID, rg)) != 0 {
				unitUsage.RequestedUnit = &models.Chf_ConvCharging_RequestedUnit{
					TotalVolume: smContext.RequestedUnit, DownlinkVolume: smContext.RequestedUnit,
					UplinkVolume: smContext.RequestedUnit,
				}
			}
			ratingGroupUnitUsagesMap[key] = unitUsage
		} else {
			logger.PduSessLog.Tracef("Report for urr (%d) will not be charged", ur.UrrId)
		}
	}

	for _, unitUsage := range ratingGroupUnitUsagesMap {
		multipleUnitUsage = append(multipleUnitUsage, unitUsage)
	}

	return multipleUnitUsage
}

func getUrrsByRg(smContext *smf_context.SMContext, upfId string, rg int32) []*smf_context.URR {
	var foundUrrs []*smf_context.URR

	if entries, ok := smContext.UrrTable[upfId]; ok {
		for urrID, entry := range entries {
			if entry.State != smf_context.RULE_REMOVE && entry.RefCount > 0 &&
				smContext.ChargingInfo[urrID] != nil && smContext.ChargingInfo[urrID].RatingGroup == rg {
				foundUrrs = append(foundUrrs, entry.Rule)
				logger.ChargingLog.Debugf("Found URR[%d] for RatingGroup[%d], UpfId=%s", urrID, rg, upfId)
			}
		}
	}

	if len(foundUrrs) > 1 {
		logger.ChargingLog.Debugf("Multiple URRs (%d) found for RatingGroup[%d], UpfId=%s - Will update ALL of them",
			len(foundUrrs), rg, upfId)
	}

	return foundUrrs
}

func (p *Processor) newChargingWork(
	sm *smf_context.SMContext, kind smf_context.RequestType,
	usage []models.Chf_ConvCharging_MultipleUnitUsage, reportCount int,
) *chargingWork {
	now := time.Now()
	work := &chargingWork{
		now: now, deadline: now.Add(p.chargingRetryBudget()),
		quotaDelivery: kind == smf_context.CHARGING_UPDATE && reportCount > 0,
		sm:            sm, kind: kind, reports: append([]smf_context.UsageReport(nil), sm.UrrReports[:reportCount]...),
		owners: make(map[chargingOwner][]*smf_context.URR), bindings: make(map[string]*chargingQuotaTarget),
	}
	for _, entry := range usage {
		key := chargingOwner{rg: entry.RatingGroup, upf: entry.UPFID}
		work.owners[key] = getUrrsByRg(sm, entry.UPFID, entry.RatingGroup)
		if _, exists := work.bindings[entry.UPFID]; exists {
			continue
		}
		target := &chargingQuotaTarget{upfID: entry.UPFID, upf: smf_context.GetUpfById(entry.UPFID)}
		if target.upf != nil {
			_, target.generation = target.upf.AssociationStateAndGeneration()
			target.peerIP = target.upf.NodeID.ResolveNodeIdToIp().String()
			if session := sm.PFCPContext[target.peerIP]; session != nil {
				target.localSEID, target.remoteSEID = session.LocalSEID, session.RemoteSEID
			}
		}
		work.bindings[entry.UPFID] = target
	}
	p.chargingWork.Store(sm.Ref, work)
	return work
}

func (p *Processor) runChargingWork(
	ctx context.Context, work *chargingWork, usage []models.Chf_ConvCharging_MultipleUnitUsage,
) (response *models.Chf_ConvCharging_ChargingDataResponse, err error) {
	sm := work.sm
	defer func() {
		if err == nil {
			p.chargingWork.CompareAndDelete(sm.Ref, work)
			return
		}
		if !work.retryable {
			p.dropChargingWork(work, fmt.Errorf("permanent charging failure: %w", err))
			return
		}
		if work.exhausted(work.now) {
			p.dropChargingWork(work, fmt.Errorf("charging retries exhausted after %d attempts: %w", work.attempts, err))
			return
		}
		delay := chargingRetryDelay(work.attempts)
		if work.kind == smf_context.CHARGING_RELEASE {
			sm.FinishChargingRelease(err)
			delay = min(delay, chargingRetryMaxDelay)
		} else if work.chfResponse != nil {
			sm.ChargingQuotaPending(err)
		} else {
			sm.FinishChargingUpdate(err)
			delay = min(delay, chargingRetryMaxDelay)
		}
		work.retryAt = time.Now().Add(delay)
	}()
	if work.chfResponse == nil {
		rsp, problem, sendErr := p.Consumer().SendConvergedChargingRequestContext(ctx, sm, work.kind, usage)
		work.retryable = true
		if problem != nil {
			work.retryable = problem.Status == 408 || problem.Status == 429 || (problem.Status >= 500 && problem.Status <= 599)
			return nil, fmt.Errorf("charging request failed: status=%d cause=%s detail=%s",
				problem.Status, problem.Cause, problem.Detail)
		}
		if sendErr != nil {
			work.retryable = !errors.Is(sendErr, smf_context.ErrChargingResponseSequence)
			return nil, sendErr
		}
		if work.kind == smf_context.CHARGING_UPDATE {
			if rsp == nil {
				return nil, fmt.Errorf("charging update returned no response body")
			}
			for _, info := range rsp.MultipleUnitInformation {
				if _, exists := work.owners[chargingOwner{rg: info.RatingGroup, upf: info.UPFID}]; !exists {
					work.retryable = false
					return nil, fmt.Errorf("CHF response has an unknown quota owner")
				}
			}
		}
		work.chfResponse, err = json.Marshal(rsp)
		if err != nil {
			return nil, err
		}
	}
	// Removal is tied to the captured batch, never the queue length at retry time.
	if !work.usageConsumed {
		count := len(work.reports)
		if len(sm.UrrReports) < count || (count > 0 && !slices.Equal(sm.UrrReports[:count], work.reports)) {
			work.retryable = false
			return nil, fmt.Errorf("pending charging report batch changed before acknowledgement")
		}
		sm.UrrReports = sm.UrrReports[count:]
		work.usageConsumed = true
	}
	if work.kind == smf_context.CHARGING_RELEASE {
		sm.FinishChargingRelease(nil)
		return nil, nil
	}
	if err = json.Unmarshal(work.chfResponse, &response); err != nil {
		work.retryable = false
		return nil, err
	}
	// Trigger-only ULCL notifications precede PFCP establishment and have no
	// usage batch/quota continuation. Preserve their notification behavior.
	if work.quotaDelivery {
		sm.ChargingQuotaPending(nil)
		work.retryable = true
		if err = p.deliverChargingQuota(ctx, work, response); err != nil {
			return response, err
		}
	}
	sm.FinishChargingUpdate(nil)
	return response, nil
}

// dropChargingWork requires SMLock. It ends one invocation after a permanent
// failure or exhausted retries. An ambiguous debit is never reissued under a
// fresh invocation, but only a failed Release ends charging for the session:
//   - Release: final settlement is abandoned and remaining usage is dropped.
//   - Update acknowledged by CHF, only UPF quota delivery unconfirmed: the CHF
//     result stands, so the quota-pending state is cleared and accounting goes on.
//   - Update without a CHF acknowledgement: that report batch is dropped (its
//     outcome is unknown), later usage keeps flowing and the final Release is
//     still sent under a new invocation sequence (TS 32.290 clause 5.5.3).
func (p *Processor) dropChargingWork(work *chargingWork, reason error) {
	sm := work.sm
	ref, request, snapshotErr := sm.PendingChargingRequest(work.kind)
	body, encodeErr := json.Marshal(request)
	reason = errors.Join(reason, snapshotErr, encodeErr)
	switch {
	case work.kind == smf_context.CHARGING_RELEASE:
		logger.ChargingLog.Errorf(
			"Abandon charging release: supi=%s session=%s ref=%s retries=%d reason=%v request=%s reports=%+v",
			sm.Supi, sm.Ref, ref, work.attempts, reason, body, work.reports)
		p.dropChargingReports(sm, reason)
		stopChargingTimers(sm)
		sm.AbandonChargingRelease(reason)
	case work.chfResponse != nil:
		work.refreshQuota = p.lostQuotaOwners(work)
		logger.ChargingLog.Warnf(
			"Charging quota delivery unconfirmed, continue accounting: supi=%s session=%s ref=%s retries=%d reason=%v",
			sm.Supi, sm.Ref, ref, work.attempts, reason)
		sm.AbandonChargingUpdate(reason)
	default:
		logger.ChargingLog.Errorf(
			"Abandon charging update: supi=%s session=%s ref=%s retries=%d reason=%v request=%s reports=%+v",
			sm.Supi, sm.Ref, ref, work.attempts, reason, body, work.reports)
		if !work.usageConsumed {
			count := len(work.reports)
			if len(sm.UrrReports) >= count && slices.Equal(sm.UrrReports[:count], work.reports) {
				sm.UrrReports = sm.UrrReports[count:]
			}
			work.usageConsumed = true
		}
		work.refreshQuota = p.lostQuotaOwners(work)
		sm.AbandonChargingUpdate(reason)
	}
	p.chargingWork.CompareAndDelete(sm.Ref, work)
}

// lostQuotaOwners returns the online rating groups whose credit request in an
// abandoned Update may never have reached the UPF. A fresh credit request is
// itself never refreshed, so a CHF outage cannot cause a request loop.
func (p *Processor) lostQuotaOwners(work *chargingWork) []chargingOwner {
	if work.kind != smf_context.CHARGING_UPDATE || work.quotaOnly || !work.quotaDelivery {
		return nil
	}
	owners := make([]chargingOwner, 0, len(work.owners))
	for owner := range work.owners {
		if chargingOwnerOnline(work.sm, owner) {
			owners = append(owners, owner)
		}
	}
	sort.Slice(owners, func(i, j int) bool {
		if owners[i].upf != owners[j].upf {
			return owners[i].upf < owners[j].upf
		}
		return owners[i].rg < owners[j].rg
	})
	return owners
}

func stopChargingTimers(sm *smf_context.SMContext) {
	for _, info := range sm.ChargingInfo {
		if info == nil {
			continue
		}
		if info.VolumeLimitExpiryTimer != nil {
			info.VolumeLimitExpiryTimer.Stop()
			info.VolumeLimitExpiryTimer = nil
		}
		if info.EventLimitExpiryTimer != nil {
			info.EventLimitExpiryTimer.Stop()
			info.EventLimitExpiryTimer = nil
		}
	}
}

// flushPendingUsage requires SMLock. Usage reported while a usage Update waited
// for its retry is held back; send it once the session can account again, since an
// online UPF that exhausted its quota will not report again by itself.
func (p *Processor) flushPendingUsage(sm *smf_context.SMContext) map[chargingOwner]bool {
	if len(sm.UrrReports) == 0 || sm.ChargingReleaseRequested() {
		return nil
	}
	if _, pending := p.chargingWork.Load(sm.Ref); pending {
		return nil
	}
	if state, lastErr := sm.ChargingUpdateResult(); state != smf_context.ChargingUpdateIdle {
		logger.ChargingLog.Debugf("Hold %d usage reports for %s: update state=%d err=%v",
			len(sm.UrrReports), sm.Ref, state, lastErr)
		return nil
	}
	covered := make(map[chargingOwner]bool)
	for _, entry := range buildMultiUnitUsage(sm, sm.UrrReports) {
		if entry.RequestedUnit != nil {
			covered[chargingOwner{rg: entry.RatingGroup, upf: entry.UPFID}] = true
		}
	}
	p.ReportUsageAndUpdateQuota(sm)
	return covered
}

// finishChargingUpdateRetry requires SMLock and runs once a retried Update is
// no longer pending: first send usage held back during the backoff, then ask
// for credit the abandoned Update may have lost.
func (p *Processor) finishChargingUpdateRetry(sm *smf_context.SMContext, work *chargingWork) {
	covered := p.flushPendingUsage(sm)
	var owners []chargingOwner
	for _, owner := range work.refreshQuota {
		if !covered[owner] {
			owners = append(owners, owner)
		}
	}
	if _, pending := p.chargingWork.Load(sm.Ref); pending {
		return
	}
	p.requestFreshQuota(sm, owners)
}

func (p *Processor) dropChargingReports(sm *smf_context.SMContext, reason error) {
	if len(sm.UrrReports) == 0 {
		return
	}
	logger.ChargingLog.Errorf("Drop charging reports: supi=%s session=%s ref=%s reason=%v reports=%+v",
		sm.Supi, sm.Ref, sm.ChargingDataRef, reason, sm.UrrReports)
	sm.UrrReports = nil
}

// RunChargingRetries handles outstanding charging and session release work.
// Pending requests are not persisted or restored after restart.
// Ordinary callers and retries serialize through the original session's SMLock.
// A pass never waits for a slow session: each session runs in its own worker,
// at most one at a time per session and chargingRetryWorkers in total.
func (p *Processor) RunChargingRetries(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var inFlight sync.WaitGroup
	defer inFlight.Wait()
	for {
		if ctx.Err() != nil {
			return
		}
		p.dispatchChargingRetries(ctx, time.Now(), &inFlight)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-p.retryKick():
		}
	}
}

// chargingRetryWorkers bounds how many sessions run CHF/PCF/UDM I/O at once,
// so one unreachable NF cannot serialize every other session behind it.
const chargingRetryWorkers = 16

func (p *Processor) retrySlots() chan struct{} {
	p.retryInit.Do(func() {
		p.retrySlotCh = make(chan struct{}, chargingRetryWorkers)
		p.retryKickCh = make(chan struct{}, 1)
	})
	return p.retrySlotCh
}

func (p *Processor) retryKick() chan struct{} {
	p.retrySlots()
	return p.retryKickCh
}

// kickChargingRetries wakes the background worker without waiting for its tick.
func (p *Processor) kickChargingRetries() {
	select {
	case p.retryKick() <- struct{}{}:
	default:
	}
}

// dispatchChargingRetries starts a worker for every session with pending work
// that is not already being processed and returns without waiting for them.
// A session whose worker is still running is skipped until a later pass.
func (p *Processor) dispatchChargingRetries(ctx context.Context, now time.Time, wg *sync.WaitGroup) {
	seen := make(map[*smf_context.SMContext]struct{})
	var sessions []*smf_context.SMContext
	collect := func(sm *smf_context.SMContext) {
		if _, dup := seen[sm]; !dup {
			seen[sm] = struct{}{}
			sessions = append(sessions, sm)
		}
	}
	p.chargingWork.Range(func(_, value any) bool {
		collect(value.(*chargingWork).sm)
		return true
	})
	p.chargingReleases.Range(func(_, value any) bool {
		collect(value.(*chargingReleaseContinuation).sm)
		return true
	})
	p.pfcpRecoveries.Range(func(key, _ any) bool {
		collect(key.(*smf_context.SMContext))
		return true
	})

	slots := p.retrySlots()
	for _, sm := range sessions {
		if ctx.Err() != nil {
			return
		}
		if _, busy := p.retryInFlight.LoadOrStore(sm, struct{}{}); busy {
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			// Every worker is busy; this session waits for a later pass.
			p.retryInFlight.Delete(sm)
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer p.retryInFlight.Delete(sm)
			defer func() { <-slots }()
			p.retryChargingSession(ctx, sm, now)
		}()
	}
}

// retryPendingCharging runs one pass and waits for it; tests use it to step
// the worker deterministically.
func (p *Processor) retryPendingCharging(ctx context.Context, now time.Time) {
	var wg sync.WaitGroup
	p.dispatchChargingRetries(ctx, now, &wg)
	wg.Wait()
}

// chargingRetryLockedDelay re-wakes the worker when a session was busy, e.g.
// when an AMF request queued work and still held SMLock at the wake-up.
const chargingRetryLockedDelay = 50 * time.Millisecond

func (p *Processor) retryChargingSession(ctx context.Context, sm *smf_context.SMContext, now time.Time) {
	if ctx.Err() != nil {
		return
	}
	if !sm.SMLock.TryLock() {
		time.AfterFunc(chargingRetryLockedDelay, p.kickChargingRetries)
		return
	}
	defer sm.SMLock.Unlock()
	p.retryPFCPModificationRecovery(ctx, sm, now)
	p.retryChargingWork(ctx, sm, now)
	p.retryChargingRelease(ctx, sm, now)
}

// retryChargingWork requires SMLock.
func (p *Processor) retryChargingWork(ctx context.Context, sm *smf_context.SMContext, now time.Time) {
	value, exists := p.chargingWork.Load(sm.Ref)
	if !exists {
		return
	}
	work := value.(*chargingWork)
	if work.sm != sm {
		return
	}
	if smf_context.GetSMContextByRef(sm.Ref) != sm {
		p.dropChargingWork(work, fmt.Errorf("session context was removed"))
		return
	}
	defer func() {
		if work.kind == smf_context.CHARGING_UPDATE && !p.chargingWorkPending(work) {
			p.finishChargingUpdateRetry(sm, work)
		}
	}()
	if !work.retryable || work.exhausted(now) {
		p.dropChargingWork(work, fmt.Errorf("charging work cannot be retried"))
		return
	}
	if now.Before(work.retryAt) {
		return
	}
	if !sm.BeginChargingRetry(work.kind) {
		p.dropChargingWork(work, fmt.Errorf("pending charging invocation is unavailable"))
		return
	}
	work.attempts++
	work.now = now
	if _, err := p.runChargingWork(ctx, work, nil); err != nil && p.chargingWorkPending(work) {
		logger.ChargingLog.Warnf("Charging retry for %s deferred: %v", sm.Ref, err)
	}
}

func chargingRetryDelay(attempt int) time.Duration {
	delay := 2 * time.Second
	for i := 0; i < attempt && delay < 5*time.Minute; i++ {
		delay *= 2
	}
	return min(delay, 5*time.Minute)
}
