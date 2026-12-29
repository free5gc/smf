package processor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"time"

	"github.com/wmnsk/go-pfcp/ie"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	pfcp_message "github.com/free5gc/smf/internal/pfcp/message"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
)

type chargingQuotaTarget struct {
	upfID                 string
	peerIP                string
	upf                   *smf_context.UPF
	generation            uint64
	localSEID, remoteSEID uint64
	rules                 []*smf_context.URR
	values                []smf_context.URR
	sent, done            bool
	uncertain             error
}

// Update the urr by the charging information renewed by chf
func (p *Processor) updateGrantedQuota(
	smContext *smf_context.SMContext, multipleUnitInformation []models.Chf_ConvCharging_MultipleUnitInformation,
) {
	logger.ChargingLog.Debugf("updateGrantedQuota: Received %d MultipleUnitInformation from CHF",
		len(multipleUnitInformation))

	for _, ui := range multipleUnitInformation {
		rg := ui.RatingGroup
		upfId := ui.UPFID
		logger.ChargingLog.Debugf("Processing CHF response: RatingGroup=%d, UpfId=%s", rg, upfId)

		urrs := getUrrsByRg(smContext, upfId, rg)
		if len(urrs) == 0 {
			retired := false
			for _, info := range smContext.ChargingInfo {
				if info.UpfId == upfId && info.RatingGroup == rg {
					retired = true
					break
				}
			}
			if retired {
				logger.ChargingLog.Debugf("Ignore quota for retired RatingGroup[%d], UpfId=%s", rg, upfId)
				continue
			}
			logger.ChargingLog.Errorf("Cannot find URR for RatingGroup[%d], UpfId=%s - Quota will NOT be updated", rg, upfId)
			continue
		}

		if chargingQuotaRejected(smContext, ui, urrs) {
			continue
		}
		p.updateGrantedQuotaForRules(smContext, ui, urrs)
	}
}

// chargingQuotaRejected handles a rating group the CHF could not rate
// (TS 32.291 6.1.6.3.14 resultCode RATING_FAILED or END_USER_SERVICE_DENIED). Such an
// entry carries no grant: keep the URRs as they are, record the result so no
// fresh credit is requested for it, and let the other groups proceed.
func chargingQuotaRejected(
	sm *smf_context.SMContext, ui models.Chf_ConvCharging_MultipleUnitInformation, urrs []*smf_context.URR,
) bool {
	switch ui.ResultCode {
	case models.Chf_ConvCharging_ResultCode_RATING_FAILED,
		models.Chf_ConvCharging_ResultCode_END_USER_SERVICE_DENIED:
	default:
		if ui.GrantedUnit != nil {
			for _, urr := range urrs {
				if info := sm.ChargingInfo[urr.URRID]; info != nil {
					info.QuotaResultCode = ""
				}
			}
		}
		return false
	}
	logger.ChargingLog.Warnf("CHF returned %s for RatingGroup[%d] UpfId=%s: no quota granted for this group",
		ui.ResultCode, ui.RatingGroup, ui.UPFID)
	for _, urr := range urrs {
		if info := sm.ChargingInfo[urr.URRID]; info != nil {
			info.QuotaResultCode = ui.ResultCode
		}
	}
	return true
}

func (p *Processor) updateGrantedQuotaForRules(
	smContext *smf_context.SMContext, ui models.Chf_ConvCharging_MultipleUnitInformation, urrs []*smf_context.URR,
) {
	rg := ui.RatingGroup
	upfId := ui.UPFID

	// Update ALL URRs with the same Rating Group
	for _, urr := range urrs {
		logger.ChargingLog.Debugf("Will update URR[%d] with quota from RatingGroup[%d]", urr.URRID, rg)
		smContext.SetUrrState(upfId, urr.URRID, smf_context.RULE_UPDATE)
		chgInfo := smContext.ChargingInfo[urr.URRID]

		// TS 32.290 V17.8.0 clause 5.4.5 and TS 32.291 V17.12.0
		// Table 6.1.6.2.1.8-1: an absent list keeps the rating group's
		// trigger settings. A present list replaces them, even if empty.
		trigger := urr.ReportingTrigger
		if ui.Triggers != nil {
			p.replaceChargingTriggers(smContext, upfId, urr, chgInfo, ui.Triggers)
			trigger = pfcptype.ReportingTrigger{}
		}
		configured := chgInfo.QuotaReportingTriggers
		const quotaTriggers = pfcptype.RPT_TRIG_VOLTH | pfcptype.RPT_TRIG_VOLQU | pfcptype.RPT_TRIG_QUVTI
		// Keep any default triggers already configured on the URR when the CHF is silent.
		// A VOLTH installed solely for a volume limit is not a quota preference.
		if chgInfo.VolumeLimit != 0 {
			trigger.Flags &^= pfcptype.RPT_TRIG_VOLTH
		}
		configured.Flags |= trigger.Flags & quotaTriggers
		trigger.Flags &^= quotaTriggers
		online := chgInfo.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING

		// TS 29.244 clauses 5.2.2.2.1 and 8.2.13. Both CHF triggers use
		// VOLTH. Arm the earlier threshold, independently of forwarding quota.
		chgInfo.QuotaThreshold = quotaThreshold(ui, urr, chgInfo, configured.HasVOLTH(), online)
		urr.VolumeThreshold = chgInfo.QuotaThreshold
		urr.VolumeThresholdIsTotal = online
		if limit := chgInfo.VolumeLimit; limit > 0 && (urr.VolumeThreshold == 0 || limit <= urr.VolumeThreshold) {
			urr.VolumeThreshold = limit
			urr.VolumeThresholdIsTotal = true
		}
		if urr.VolumeThreshold > 0 {
			trigger.SetVOLTH()
		}

		urr.QuotaValidityTime = 0
		if configured.HasQUVTI() && ui.ValidityTime > 0 {
			// TS 29.244 V17.10.0 clauses 5.2.2.2.1, 8.2.19 and 8.2.132:
			// send QUVTI with the other reporting triggers and the grant
			// duration in seconds for a UPF that supports VTIME.
			if upf := smf_context.GetUpfById(upfId); upf != nil && upf.SupportsQuotaValidityTime() {
				trigger.SetQUVTI()
				urr.QuotaValidityTime = time.Duration(ui.ValidityTime) * time.Second
			}
		}

		// TS 29.244 V17.10.0 clause 5.2.2.2.1 and Table 7.5.4.4-1:
		// Volume Quota also governs forwarding. Refresh an installed quota
		// from a new grant even if the new trigger list disables its reporting.
		if online {
			if configured.HasVOLQU() {
				trigger.SetVOLQU()
				urr.VolumeQuotaPresent = true
				urr.VolumeQuota = 0
			}
			if ui.GrantedUnit != nil && urr.VolumeQuotaPresent {
				urr.VolumeQuota = ui.GrantedUnit.TotalVolume
			}
		}

		urr.ReportingTrigger = trigger
	}
}

func quotaThreshold(
	ui models.Chf_ConvCharging_MultipleUnitInformation, urr *smf_context.URR, info *smf_context.ChargingInfo,
	enabled, online bool,
) uint64 {
	if !enabled {
		return 0
	}
	if !online {
		if ui.Triggers == nil && ui.VolumeQuotaThreshold == 0 {
			if info.VolumeLimit != 0 {
				return info.QuotaThreshold
			}
			return urr.VolumeThreshold
		}
		return ui.VolumeQuotaThreshold
	}
	if ui.VolumeQuotaThreshold == 0 || ui.GrantedUnit == nil || ui.GrantedUnit.TotalVolume == 0 {
		return 0
	}
	// TS 32.290 5.4.2 specifies remaining quota. PFCP expects consumed volume.
	// gtp5g treats zero as disabled, so use the smallest active threshold.
	quota := ui.GrantedUnit.TotalVolume
	return max(uint64(1), quota-min(quota, ui.VolumeQuotaThreshold))
}

func (p *Processor) replaceChargingTriggers(
	sm *smf_context.SMContext, upfID string, urr *smf_context.URR, info *smf_context.ChargingInfo,
	triggers []models.Chf_ConvCharging_Trigger,
) {
	info.QuotaReportingTriggers = pfcptype.ReportingTrigger{}
	info.VolumeLimit = 0
	if info.EventLimitExpiryTimer != nil {
		info.EventLimitExpiryTimer.Stop()
		info.EventLimitExpiryTimer = nil
	}
	for _, trigger := range triggers {
		switch trigger.TriggerType {
		case models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD:
			info.QuotaReportingTriggers.SetVOLTH()
		case models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED:
			info.QuotaReportingTriggers.SetVOLQU()
		case models.Chf_ConvCharging_TriggerType_VALIDITY_TIME:
			info.QuotaReportingTriggers.SetQUVTI()
		case models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT:
			if trigger.TriggerCategory == usageCategory(info.ChargingLevel, trigger.TriggerType) {
				// TS 32.291 Table 6.1.6.2.1.7-1 uses volumeLimit64 since v2.
				// The generated model represents an absent field as zero.
				info.VolumeLimit = trigger.VolumeLimit64
				if info.VolumeLimit == 0 && trigger.VolumeLimit > 0 {
					info.VolumeLimit = uint64(trigger.VolumeLimit)
				}
			}
		case models.Chf_ConvCharging_TriggerType_MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS:
			if info.ChargingLevel == smf_context.PduSessionCharging {
				p.startEventLimitTimer(sm, upfID, urr, info, trigger.EventLimit)
			}
		}
	}
}

func (p *Processor) startEventLimitTimer(
	sm *smf_context.SMContext, upfID string, urr *smf_context.URR,
	info *smf_context.ChargingInfo, seconds int32,
) {
	if seconds <= 0 {
		return
	}
	var timer *smf_context.Timer
	timer = smf_context.NewTimer(time.Duration(seconds)*time.Second, 1, func(int32) {
		sm.SMLock.Lock()
		defer sm.SMLock.Unlock()
		// A replaced timer can already be waiting for SMLock.
		if info.EventLimitExpiryTimer != timer {
			return
		}
		timer.Stop()
		info.EventLimitExpiryTimer = nil
		if !chargingRuleLive(sm, upfID, urr) {
			return
		}
		if upf := smf_context.GetUpfById(upfID); upf != nil {
			p.QueryReport(sm, upf, []*smf_context.URR{urr},
				models.Chf_ConvCharging_TriggerType_MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS)
			p.ReportUsageAndUpdateQuota(sm)
		}
	}, func() {})
	info.EventLimitExpiryTimer = timer
}

// TS 29.244 clause 5.2.2.3.1: the UPF repeats the threshold after VOLTH
// but deducts usage from the quota. If a deferred interval leaves less than
// one interval before the quota threshold, move only the next report forward.
func (p *Processor) adjustDeferredThresholds(
	sm *smf_context.SMContext, upf *smf_context.UPF, reports []smf_context.UsageReport,
) {
	state := &PFCPState{upf: upf}
	updates := make(map[*smf_context.URR]uint64)
	for _, report := range reports {
		if report.ReportTpye != models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT || report.AdditionalTrigger != "" {
			continue
		}
		info := sm.ChargingInfo[report.UrrId]
		if info == nil || info.ChargingLevel != smf_context.FlowCharging || info.QuotaThreshold == 0 ||
			info.QuotaThreshold >= info.VolumeLimit || info.UpfId != upf.UUID() {
			continue
		}
		entry := sm.UrrTable[info.UpfId][report.UrrId]
		if entry == nil || entry.Rule == nil || entry.State != smf_context.RULE_CREATE || entry.RefCount <= 0 ||
			entry.Rule.VolumeThreshold == info.QuotaThreshold || updates[entry.Rule] != 0 {
			continue
		}
		updates[entry.Rule] = info.QuotaThreshold
		state.thresholdUpdates = append(state.thresholdUpdates, ie.NewUpdateURR(
			ie.NewURRID(report.UrrId), ie.NewVolumeThreshold(0x01, info.QuotaThreshold, 0, 0)))
	}
	if len(updates) == 0 {
		return
	}
	result := make(chan SendPfcpResult, 1)
	p.modifyExistingPfcpSession(sm, state, result, "")
	if err := (<-result).Err; err != nil {
		logger.ChargingLog.Warnf("Adjust volume threshold after deferred report: %v", err)
		return
	}
	for rule, threshold := range updates {
		rule.VolumeThreshold = threshold
	}
}

func chargingRuleLive(sm *smf_context.SMContext, upfID string, rule *smf_context.URR) bool {
	entry := sm.UrrTable[upfID][rule.URRID]
	return entry != nil && entry.Rule == rule && entry.RefCount > 0 && entry.State != smf_context.RULE_REMOVE
}

func (p *Processor) deliverChargingQuota(
	ctx context.Context, work *chargingWork, response *models.Chf_ConvCharging_ChargingDataResponse,
) error {
	sm := work.sm
	// A deleted PFCP session cannot consume or receive any more granted quota.
	// Finish the acknowledged Update so the final CHF Release can proceed.
	if sm.PFCPReleaseDone {
		return nil
	}
	if _, recovering := p.pfcpRecoveries.Load(sm); recovering {
		return errPFCPRecoveryPending
	}
	ref, _, err := sm.PendingChargingRequest(smf_context.CHARGING_UPDATE)
	if err != nil {
		return err
	}
	if ref != sm.ChargingDataRef {
		work.retryable = false
		return fmt.Errorf("charging resource changed before quota delivery")
	}
	if !work.prepared {
		// Validate every live original binding before changing any rule or timer.
		for _, info := range response.MultipleUnitInformation {
			owner := chargingOwner{rg: info.RatingGroup, upf: info.UPFID}
			for _, rule := range work.owners[owner] {
				if chargingRuleLive(sm, owner.upf, rule) {
					if err = validateChargingBinding(sm, work.bindings[owner.upf]); err != nil {
						return err
					}
					break
				}
			}
		}
		for _, info := range response.MultipleUnitInformation {
			owner := chargingOwner{rg: info.RatingGroup, upf: info.UPFID}
			var live []*smf_context.URR
			for _, rule := range work.owners[owner] {
				if chargingRuleLive(sm, info.UPFID, rule) {
					live = append(live, rule)
				}
			}
			if len(live) == 0 || chargingQuotaRejected(sm, info, live) {
				continue
			}
			p.updateGrantedQuotaForRules(sm, info, live)
			target := work.bindings[info.UPFID]
			for _, rule := range live {
				found := false
				for _, existing := range target.rules {
					if existing == rule {
						found = true
						break
					}
				}
				if !found {
					target.rules = append(target.rules, rule)
				}
			}
		}
		for _, target := range work.bindings {
			for _, rule := range target.rules {
				target.values = append(target.values, *rule)
			}
		}
		work.prepared = true
	}
	keys := make([]string, 0, len(work.bindings))
	for key := range work.bindings {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var failures []error
	for _, key := range keys {
		target := work.bindings[key]
		if target.done || len(target.rules) == 0 {
			continue
		}
		if err = p.deliverChargingTarget(ctx, sm, target); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *Processor) deliverChargingTarget(
	ctx context.Context, sm *smf_context.SMContext, target *chargingQuotaTarget,
) error {
	var live []*smf_context.URR
	for i, rule := range target.rules {
		if !chargingRuleLive(sm, target.upfID, rule) {
			continue
		}
		if *rule != target.values[i] {
			return fmt.Errorf("quota rule changed for UPF %s", target.upfID)
		}
		live = append(live, rule)
	}
	if len(live) == 0 {
		target.done = true
		return nil
	}
	// The transaction layer already retransmits the same packet/sequence. A new
	// transaction after an unknown outcome could reset quota already consumed.
	if target.sent {
		return target.uncertain
	}
	if err := validateChargingBinding(sm, target); err != nil {
		return err
	}
	association, finish, err := target.upf.BeginSessionWork()
	if err != nil {
		return err
	}
	defer finish()
	if err = validateChargingBinding(sm, target); err != nil {
		return err
	}
	ip := net.ParseIP(target.peerIP)

	client, ok := p.getActivePFCPClient().(SessionModificationPFCPClient)
	if !ok {
		return fmt.Errorf("PFCP quota client is not configured")
	}
	// Build only this reply's rules. Unrelated RULE_UPDATE entries are excluded.
	for _, rule := range live {
		sm.SetUrrState(target.upfID, rule.URRID, smf_context.RULE_UPDATE)
	}
	request, changes, err := pfcp_message.PrepareSessionModificationRequest(
		ip.String(), target.upfID, sm, nil, nil, nil, nil, live)
	if err != nil {
		return err
	}
	requestCtx, cancel := context.WithCancel(association)
	stop := context.AfterFunc(ctx, cancel)
	defer func() { stop(); cancel() }()
	if err = ctx.Err(); err != nil {
		return err
	}
	previousState := sm.State()
	sm.SetState(smf_context.PFCPModification)
	defer sm.SetState(previousState)
	target.sent = true
	target.uncertain = fmt.Errorf("quota delivery outcome for UPF %s requires confirmation", target.upfID)
	reply, err := client.SendSessionModificationRequest(
		requestCtx, request, &net.UDPAddr{IP: ip, Port: pfcpPeerPort}, target.localSEID)
	if err != nil {
		if uncertainSessionError(err) {
			target.uncertain = p.queuePFCPModificationRecovery(sm, sm.PFCPContext[ip.String()], err)
		}
		target.uncertain = fmt.Errorf("%w: %w", target.uncertain, err)
		return target.uncertain
	}
	if reply == nil || reply.Cause == nil || reply.SEID() != target.localSEID || reply.Sequence() != request.Sequence() {
		target.uncertain = p.queuePFCPModificationRecovery(sm, sm.PFCPContext[ip.String()], target.uncertain)
		return target.uncertain
	}
	cause, causeErr := reply.Cause.Cause()
	if causeErr != nil || cause != ie.CauseRequestAccepted {
		if causeErr != nil || cause < 64 {
			target.uncertain = p.queuePFCPModificationRecovery(sm, sm.PFCPContext[ip.String()], target.uncertain)
		}
		target.uncertain = fmt.Errorf("quota UPF %s returned cause=%d err=%v; confirmation required",
			target.upfID, cause, causeErr)
		return target.uncertain
	}
	// TS 29.244 V17.10.0, 6.3.3.2: settle only this accepted request.
	changes.Commit()
	target.done = true
	target.uncertain = nil
	if len(reply.UsageReport) != 0 {
		if err = sm.HandleReports(reply.UsageReport, target.upf.NodeID, ""); err != nil {
			logger.ChargingLog.Warnf("Decode quota modification usage reports: %v", err)
		}
	}
	return nil
}

func validateChargingBinding(sm *smf_context.SMContext, target *chargingQuotaTarget) error {
	if target == nil || target.upf == nil {
		return fmt.Errorf("original quota UPF is unavailable")
	}
	if smf_context.GetUpfById(target.upfID) != target.upf {
		return fmt.Errorf("original quota UPF %s was replaced", target.upfID)
	}
	state, generation := target.upf.AssociationStateAndGeneration()
	if state != smf_context.AssociationEstablished || generation != target.generation {
		return fmt.Errorf("quota UPF %s association changed", target.upfID)
	}
	if target.upf.NodeID.ResolveNodeIdToIp().String() != target.peerIP {
		return fmt.Errorf("quota UPF %s address changed", target.upfID)
	}
	session := sm.PFCPContext[target.peerIP]
	if session == nil || session.LocalSEID != target.localSEID || session.RemoteSEID != target.remoteSEID {
		return fmt.Errorf("quota PFCP session changed for UPF %s", target.upfID)
	}
	return nil
}
