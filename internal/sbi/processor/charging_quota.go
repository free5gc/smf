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
	"github.com/free5gc/smf/internal/sbi/consumer"
)

// The CHF trigger configures future reports. Only the acknowledged batch
// can establish that this particular URR actually exhausted its credit.
func reportedExhaustion(reports []smf_context.UsageReport, upf string, id uint32) bool {
	for _, report := range reports {
		if report.UrrId == id && (report.UpfId == "" || report.UpfId == upf) &&
			report.ReportTpye == models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED {
			return true
		}
	}
	return false
}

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
		// Only decoded Update responses carry explicit field presence.
		grant := ui.GrantedUnit
		hasVolume := grant != nil && (grant.TotalVolume != 0 || *grant == (models.Chf_ConvCharging_GrantedUnit{}))
		p.updateGrantedQuotaForRules(smContext, ui, urrs, consumer.UnitPresence{
			TotalVolume: hasVolume, Threshold: ui.VolumeQuotaThreshold != 0,
		}, smContext.UrrReports)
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
	fields consumer.UnitPresence, reports []smf_context.UsageReport,
) {
	rg := ui.RatingGroup
	upfId := ui.UPFID

	// Update ALL URRs with the same Rating Group
	for _, urr := range urrs {
		logger.ChargingLog.Debugf("Will update URR[%d] with quota from RatingGroup[%d]", urr.URRID, rg)
		trigger := pfcptype.ReportingTrigger{}
		smContext.SetUrrState(upfId, urr.URRID, smf_context.RULE_UPDATE)
		chgInfo := smContext.ChargingInfo[urr.URRID]
		online := chgInfo.ChargingMethod == models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING
		previous := urr.QuotaThreshold
		urr.VolumeThresholdIsTotal = online
		if online {
			// TS 32.291 6.1.6.2.1.8: grants are independent of CHF reporting
			// triggers. gtp5g needs VOLQU to enforce even a threshold-only
			// grant. Keep it armed without resending the old quota on updates.
			urr.OmitVolumeQuotaUpdate = !fields.TotalVolume
			if fields.TotalVolume || urr.ReportingTrigger.HasVOLQU() {
				trigger.SetVOLQU()
			}
			if fields.TotalVolume && ui.GrantedUnit != nil {
				urr.ReportedVolume = 0
				urr.VolumeQuota = ui.GrantedUnit.TotalVolume
				urr.VolumeQuotaSet = true
			}
			// TS 32.255 5.2.1.2.1: threshold values and trigger selection persist independently.
			if fields.Threshold {
				urr.QuotaThreshold = ui.VolumeQuotaThreshold
			}
			// TS 32.290 5.4.5: only a present trigger list replaces the configuration.
			if ui.Triggers != nil {
				urr.ThresholdEnabled = false
			}
			urr.VolumeThreshold = 0
		}
		for _, t := range ui.Triggers {
			switch t.TriggerType {
			case models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT:
				// According to 32.255, the for the trigger "Expirt of datavolume limit" have two reporting level
				// In the Pdu sesion level, the report should be "Immediate report",
				// that is this report should send to CHF immediately
				// In the Rating Group level, the report should be "Defferd report", that is this report should send to CHF
				// when the in the next charging request triggereed
				// by charging trigger that belongs to the type of immediate report

				// TODO: Currently CHF cannot identify the report level since it only knows the rating group,
				// so the both charging level of "Expirt of datavolume limit"
				// will be included in the report, and the report type will be determined by the SMF
				switch chgInfo.ChargingLevel {
				case smf_context.PduSessionCharging:
					if t.TriggerCategory == models.Chf_ConvCharging_TriggerCategory_IMMEDIATE_REPORT {
						smContext.Log.Infof("Add Volume Limit Expiry Timer for Pdu session, it's rating group is [%d]", rg)

						if chgInfo.VolumeLimitExpiryTimer != nil {
							chgInfo.VolumeLimitExpiryTimer.Stop()
							chgInfo.VolumeLimitExpiryTimer = nil
						}

						chgInfo.VolumeLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.VolumeLimit)*time.Second, 1,
							func(expireTimes int32) {
								smContext.SMLock.Lock()
								defer smContext.SMLock.Unlock()
								entry := smContext.UrrTable[ui.UPFID][urr.URRID]
								if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
									return
								}
								urrList := []*smf_context.URR{urr}
								upf := smf_context.GetUpfById(ui.UPFID)
								if upf != nil {
									p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
									p.ReportUsageAndUpdateQuota(smContext)
								}
							},
							func() {
								smContext.Log.Tracef("Volume Limit Expiry for Pdu session, it's rating group is [%d]", rg)
								chgInfo.VolumeLimitExpiryTimer.Stop()
								chgInfo.VolumeLimitExpiryTimer = nil
							})
					}
				case smf_context.FlowCharging:
					if t.TriggerCategory == models.Chf_ConvCharging_TriggerCategory_DEFERRED_REPORT {
						smContext.Log.Infof("Add Volume Limit Expiry Timer for rating group [%d] ", rg)

						if chgInfo.VolumeLimitExpiryTimer != nil {
							chgInfo.VolumeLimitExpiryTimer.Stop()
							chgInfo.VolumeLimitExpiryTimer = nil
						}

						chgInfo.VolumeLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.VolumeLimit)*time.Second, 1,
							func(expireTimes int32) {
								smContext.SMLock.Lock()
								defer smContext.SMLock.Unlock()
								entry := smContext.UrrTable[ui.UPFID][urr.URRID]
								if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
									return
								}
								urrList := []*smf_context.URR{urr}
								upf := smf_context.GetUpfById(ui.UPFID)
								if upf != nil {
									p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
								}
							},
							func() {
								smContext.Log.Tracef("Volume Limit Expiry for rating group [%d]", rg)
								chgInfo.VolumeLimitExpiryTimer.Stop()
								chgInfo.VolumeLimitExpiryTimer = nil
							})
					}
				}
			case models.Chf_ConvCharging_TriggerType_MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS:
				switch chgInfo.ChargingLevel {
				case smf_context.PduSessionCharging:
					chgInfo.EventLimitExpiryTimer = smf_context.NewTimer(time.Duration(t.EventLimit)*time.Second, 1,
						func(expireTimes int32) {
							smContext.SMLock.Lock()
							defer smContext.SMLock.Unlock()
							entry := smContext.UrrTable[ui.UPFID][urr.URRID]
							if entry == nil || entry.RefCount == 0 || entry.State == smf_context.RULE_REMOVE {
								return
							}
							urrList := []*smf_context.URR{urr}
							upf := smf_context.GetUpfById(ui.UPFID)
							if upf != nil {
								p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_VOLUME_LIMIT)
								p.ReportUsageAndUpdateQuota(smContext)
							}
						},
						func() {
							smContext.Log.Tracef("Event Limit Expiry Timer is triggered")
							chgInfo.EventLimitExpiryTimer = nil
						})
				default:
					smContext.Log.Tracef("MAX_NUMBER_OF_CHANGES_IN_CHARGING_CONDITIONS" +
						"should only be applied to PDU session level charging")
				}
			case models.Chf_ConvCharging_TriggerType_QUOTA_THRESHOLD:
				if online {
					urr.ThresholdEnabled = true
					continue
				}
				if ui.VolumeQuotaThreshold == 0 {
					continue
				}
				// Offline charging has no granted quota and retains its usage threshold.
				urr.VolumeThreshold = ui.VolumeQuotaThreshold
				trigger.SetVOLTH()
			// The difference between the quota validity time and the volume limit is
			// that the validity time is counted by the UPF, the volume limit is counted by the SMF
			case models.Chf_ConvCharging_TriggerType_VALIDITY_TIME:
				if ui.ValidityTime != 0 {
					trigger.SetQUVTI()
					urr.QuotaValidityTime = time.Now().Add(time.Second * time.Duration(ui.ValidityTime))
				}
			case models.Chf_ConvCharging_TriggerType_QUOTA_EXHAUSTED:
				if online {
					trigger.SetVOLQU()
					if ui.GrantedUnit == nil && reportedExhaustion(reports, upfId, urr.URRID) {
						// Preserve the existing exhausted-without-credit behavior.
						urr.VolumeQuota = 0
						urr.VolumeQuotaSet = true
						urr.OmitVolumeQuotaUpdate = false
					}
				}
			}
		}

		// TS 29.244 5.2.2.3.1: a query already adjusts the UPF threshold.
		urr.OmitThresholdUpdate = online && urr.OmitVolumeQuotaUpdate &&
			urr.ReportingTrigger.HasVOLTH() && previous == urr.QuotaThreshold
		if online && urr.VolumeQuota > urr.ReportedVolume && urr.ThresholdEnabled && urr.QuotaThreshold > 0 {
			// TS 32.290 5.4.2: CHF specifies remaining octets, PFCP consumed octets.
			// gtp5g treats zero as disabled, so report on the next packet at the boundary.
			quota := urr.VolumeQuota - min(urr.VolumeQuota, urr.ReportedVolume)
			urr.VolumeThreshold = max(uint64(1), quota-min(quota, urr.QuotaThreshold))
			trigger.SetVOLTH()
		}
		urr.ReportingTrigger = trigger
	} // end for each urr
}

func chargingRuleLive(sm *smf_context.SMContext, upfID string, rule *smf_context.URR) bool {
	entry := sm.UrrTable[upfID][rule.URRID]
	return entry != nil && entry.Rule == rule && entry.RefCount > 0 && entry.State != smf_context.RULE_REMOVE
}

func (work *chargingWork) accountReportedVolume() {
	for _, report := range work.reports {
		info := work.sm.ChargingInfo[report.UrrId]
		if info == nil || info.ChargingMethod != models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING ||
			(report.UpfId != "" && report.UpfId != info.UpfId) {
			continue
		}
		owner := chargingOwner{rg: info.RatingGroup, upf: info.UpfId}
		for _, rule := range work.owners[owner] {
			if rule.URRID == report.UrrId && chargingRuleLive(work.sm, owner.upf, rule) {
				// TS 29.244 5.2.2.2.1 note 9: expiry discards unused volume.
				// Never derive a fresh threshold from that credit without a new grant.
				if report.ReportTpye == models.Chf_ConvCharging_TriggerType_VALIDITY_TIME {
					rule.ReportedVolume = rule.VolumeQuota
					break
				}
				left := rule.VolumeQuota - min(rule.VolumeQuota, rule.ReportedVolume)
				rule.ReportedVolume += min(left, report.TotalVolume)
				break
			}
		}
	}
}

func (p *Processor) deliverChargingQuota(
	ctx context.Context, work *chargingWork, response *consumer.ChargingResponse,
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
		for _, info := range response.Data.MultipleUnitInformation {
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
		// Account once before applying any new grants. A successful response
		// may omit individual owners or the entire multipleUnitInformation list.
		work.accountReportedVolume()
		for i, info := range response.Data.MultipleUnitInformation {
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
			p.updateGrantedQuotaForRules(sm, info, live, response.Units[i], work.reports)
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
