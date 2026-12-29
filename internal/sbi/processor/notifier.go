package processor

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/smf/EvtExpos"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/util/metrics/sbi"
)

var errPFCPPolicyUpdate = errors.New("PFCP session update failed")

func (p *Processor) HandleChargingNotification(
	c *gin.Context,
	chargingNotifyRequest models.Chf_ConvCharging_ChargingNotifyRequest,
	smContextRef string,
) {
	logger.ChargingLog.Info("Handle Charging Notification")

	problemDetails := p.chargingNotificationProcedure(chargingNotifyRequest, smContextRef)
	if problemDetails == nil {
		c.Status(http.StatusNoContent)
		return
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
	c.JSON(int(problemDetails.Status), problemDetails)
}

// While receive Charging Notification from CHF, SMF will send Charging Information to CHF and update UPF
// The Charging Notification will be sent when CHF found the changes of the quota file.
func (p *Processor) chargingNotificationProcedure(
	req models.Chf_ConvCharging_ChargingNotifyRequest, smContextRef string,
) *models.ProblemDetails {
	if smContext := smf_context.GetSMContextByRef(smContextRef); smContext != nil {
		smContext.SMLock.Lock()
		defer smContext.SMLock.Unlock()
		upfUrrMap := make(map[string][]*smf_context.URR)
		for _, reauthorizeDetail := range req.ReauthorizationDetails {
			rg := reauthorizeDetail.RatingGroup
			logger.ChargingLog.Infof("Force update charging information for rating group %d", rg)
			for upfId, entries := range smContext.UrrTable {
				for urrID, entry := range entries {
					if entry == nil || entry.Rule == nil {
						logger.ChargingLog.Errorf("URR[%d] rule not found for rating group %d", urrID, rg)
						continue
					}
					chgInfo := smContext.ChargingInfo[urrID]
					if chgInfo == nil {
						if smf_context.IsChargingRelatedUrr(entry.Rule) {
							logger.ChargingLog.Errorf("Charging-related URR[%d] missing ChargingInfo", urrID)
						} else {
							logger.ChargingLog.Tracef("Skip non-charging URR[%d] with no ChargingInfo", urrID)
						}
						continue
					}
					if chgInfo.RatingGroup == rg ||
						chgInfo.ChargingLevel == smf_context.PduSessionCharging {
						logger.ChargingLog.Tracef("Query URR (%d) for Rating Group (%d)", urrID, rg)
						upfUrrMap[upfId] = append(upfUrrMap[upfId], entry.Rule)
					}
				}
			}
		}
		for upfId, urrList := range upfUrrMap {
			upf := smf_context.GetUpfById(upfId)
			if upf == nil {
				logger.ChargingLog.Warnf("Cound not find upf %s", upfId)
				continue
			}
			p.QueryReport(smContext, upf, urrList, models.Chf_ConvCharging_TriggerType_FORCED_REAUTHORISATION)
		}
		p.ReportUsageAndUpdateQuota(smContext)
	} else {
		detail := fmt.Sprintf("SM Context [%s] Not Found ", smContextRef)
		return openapi.ProblemDetailsDataNotFound(detail)
	}

	return nil
}

func (p *Processor) HandleSMPolicyUpdateNotify(
	c *gin.Context,
	request models.Pcf_SMPolCtrl_SmPolicyNotification,
	smContextRef string,
) {
	logger.PduSessLog.Infoln("In HandleSMPolicyUpdateNotify")
	decision := request.SmPolicyDecision
	smContext := smf_context.GetSMContextByRef(smContextRef)

	if smContext == nil || decision == nil {
		logger.PduSessLog.Warnf("Invalid SM policy update for SMContext[%s]", smContextRef)
		c.Status(http.StatusBadRequest)
		return
	}

	unlock, status := p.lockPolicyUpdate(c.Request, smContext, decision)
	if unlock == nil {
		if status == http.StatusInternalServerError {
			problem := openapi.ProblemDetailsSystemFailure("SM context is not active")
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problem.Cause)
			c.Header("Content-Type", "application/problem+json")
			c.JSON(status, problem)
		} else {
			c.Status(status)
		}
		return
	}
	defer unlock()

	if !smContext.CheckState(smf_context.Active) {
		// TS 29.512 V17.18.0, 4.2.3.2: report an error when the notification cannot be processed.
		problem := openapi.ProblemDetailsSystemFailure("SM context is not active")
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problem.Cause)
		c.Header("Content-Type", "application/problem+json")
		c.JSON(http.StatusInternalServerError, problem)
		return
	}

	// PCC rules provided by the PCF on its own initiative: their reports are bounded afresh.
	if decision != nil {
		for id := range decision.PccRules {
			delete(smContext.RuleReportRounds, id)
		}
	}
	if err := p.enforceSmPolicyDecision(smContext, decision); err != nil {
		smContext.Log.Errorf("SMPolicyUpdateNotify err: %+v", err)
		if errors.Is(err, errPFCPPolicyUpdate) {
			// TS 29.512 V17.18.0, 4.2.3.2 and 5.7 require a notification error response.
			// Use TS 29.500 V17.16.0, Table 5.2.7.2-1 SYSTEM_FAILURE for this
			// aggregate PFCP failure when no per-rule cause is available here.
			problem := openapi.ProblemDetailsSystemFailure(err.Error())
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problem.Cause)
			c.Header("Content-Type", "application/problem+json")
			c.JSON(http.StatusInternalServerError, problem)
			return
		}
		// TODO: Response data type -
		// [200 OK] UeCampingRep
		// [200 OK] array(PartialSuccessReport)
		// TS 29.512 V17.18.0, 4.2.3.2 and 4.2.3.16: use ErrorReport for the rejected
		// PCC rules. The SMF enforces the rules together and does not use PartialSuccessReport.
		if errorReport := pccRuleErrorReport(err); errorReport != nil {
			c.JSON(http.StatusBadRequest, errorReport)
			return
		}
		// TODO: Fill the error body
		c.Status(http.StatusBadRequest)
		return
	}

	c.Status(http.StatusNoContent)
}

// enforceSmPolicyDecision enforces the policies of an SM policy decision provided by the PCF,
// either in an SM policy update notification or in the response to an SM policy update. The
// caller holds the SM context lock. TS 29.512 V17.18.0, 4.2.4.2 also requires applying policy
// changes in the PCF response.
func (p *Processor) enforceSmPolicyDecision(
	smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) error {
	previousState := smContext.State()
	smContext.SetState(smf_context.ModificationPending)
	defer func() {
		if smContext.State() == smf_context.ModificationPending {
			smContext.SetState(previousState)
		}
	}()
	restorePolicy := smContext.SavePolicy()
	committed, pccAttempted := false, false
	defer func() {
		if !committed {
			restorePolicy()
			if pccAttempted {
				smContext.RetainPolicyRemovals(decision)
			}
		}
	}()

	// Update SessionRule from decision
	if err := smContext.ApplySessionRules(decision); err != nil {
		return err
	}

	pccAttempted = true
	if err := smContext.ApplyPccRules(decision); err != nil {
		return err
	}

	if result := p.applyPolicyUpdateToUPF(smContext, decision); !result.success {
		if result.changed {
			// The PFCP recovery worker owns the release if a modification
			// already queued it. Keep the resources for that worker to release.
			committed = true
			if _, recovering := p.pfcpRecoveries.Load(smContext); recovering {
				smContext.SetState(smf_context.PFCPModification)
				return errPFCPPolicyUpdate
			}
			// TS 29.244 V17.10.0, 6.4: no response does not prove rejection.
			// A local rollback cannot undo remote acceptance. This implementation
			// releases this PDU session (TS 23.502 V17.15.0, 4.3.4.2 steps 1e-3b)
			// when it cannot confirm that the prior policy is still active.
			status := p.releaseSession(smContext, business_metrics.RELEASE_TRIGGER_PFCP_POLICY_FAILURE)
			if status != smf_context.SessionReleaseSuccess {
				smContext.Log.Warn("PFCP policy failure: session deletion is unconfirmed")
			}
			smContext.SetState(smf_context.InActive)
			sendNotify, removeContext := p.requestAMFToReleasePDUResources(smContext)
			if sendNotify {
				p.SendReleaseNotification(smContext)
			}
			if removeContext {
				p.RemoveSMContextFromAllNF(smContext, false)
			}
			p.finishPolicyAllocation(smContext, false)
		} else {
			// A confirmed rejection preserved the remote rules. Restore local
			// policy before reporting the remaining ACTIVE/INACTIVE rule status.
			restorePolicy()
			smContext.RetainPolicyRemovals(decision)
			committed = true
			p.failPolicyAllocation(smContext, false)
		}
		return errPFCPPolicyUpdate
	}

	committed = true

	// TS 29.512 V17.18.0, 4.2.4.9: use the enforced decision's access network information trigger.
	smContext.RecordSmPolicyDecision(decision)
	p.reportAccessNetworkInfo(smContext, decision)
	return nil
}

// reportAccessNetworkInfo reports the access network information requested in an SM policy
// decision, if any (subclause 4.2.4.9 in TS29512), then enforces the policies the PCF updated in
// its response (subclause 4.2.4.2 in TS29512). The information the SMF does not have is requested
// from the AMF first, which provides it in its response or notifies it later. It is sent
// asynchronously, without the SM context lock held by the caller.
func (p *Processor) reportAccessNetworkInfo(
	smContext *smf_context.SMContext, decision *models.Pcf_SMPolCtrl_SmPolicyDecision,
) {
	report, missing := smContext.AccessNetworkInfoReport(decision)
	if report == nil {
		return
	}
	pending := &smf_context.PendingAccessNetworkInfo{
		Report: report, Missing: missing,
		PcfProfile: smContext.SelectedPCFProfile, SmPolicyID: smContext.SMPolicyID,
	}
	if !missing.Location && !missing.TimeZone {
		go p.sendAccessNetworkInfoReport(smContext.Ref, pending)
		return
	}
	// The information the SMF does not have is requested from the AMF, which provides it in its
	// response if available, or notifies it later: the report waits for it from now on, so that an
	// early notification is not missed.
	smContext.AddPendingAccessNetworkInfo(pending)
	amfProfile, supi := smContext.AMFProfile, smContext.Supi
	notifyURI := fmt.Sprintf("%s://%s:%d%s/amf-events/%s", smf_context.GetSelf().URIScheme,
		smf_context.GetSelf().RegisterIPv4, smf_context.GetSelf().SBIPort, factory.SmfCallbackUriPrefix, smContext.Ref)
	go func() {
		ueLocation, ueTimeZone, err := p.Consumer().RequestAccessNetworkInfo(&amfProfile, supi, notifyURI, missing)
		if err != nil {
			// Nothing to wait for: the report is sent with the information the SMF has.
			logger.PduSessLog.Warnf("Access network information from the AMF unavailable: %v", err)
			if stopWaitingAccessNetworkInfo(smContext, pending) {
				p.sendAccessNetworkInfoReport(smContext.Ref, pending)
			}
			return
		}
		p.completeAccessNetworkInfo(smContext, ueLocation, ueTimeZone)
	}()
}

// HandleAmfEventNotification handles the notification of a one-time AMF event subscription made for
// the access network information the AMF could not provide immediately (TS 29.512 clause 4.2.4.9):
// the reports waiting for it are completed and sent to the PCF.
func (p *Processor) HandleAmfEventNotification(
	c *gin.Context, smContextRef string, notification models.Amf_EvtExpos_AmfEventNotification,
) {
	smContext := smf_context.GetSMContextByRef(smContextRef)
	if smContext == nil {
		c.Status(http.StatusNotFound)
		return
	}
	ueLocation, ueTimeZone := smf_context.AccessNetworkInfoFromAmfReports(notification.ReportList)
	p.completeAccessNetworkInfo(smContext, ueLocation, ueTimeZone)
	c.Status(http.StatusNoContent)
}

// completeAccessNetworkInfo completes the access network information reports of the SM context
// waiting for the AMF, and sends those that are complete.
func (p *Processor) completeAccessNetworkInfo(
	smContext *smf_context.SMContext, ueLocation *models.UserLocation, ueTimeZone string,
) {
	smContext.SMLock.Lock()
	completed := smContext.CompletePendingAccessNetworkInfo(ueLocation, ueTimeZone)
	smContext.SMLock.Unlock()
	for _, pending := range completed {
		go p.sendAccessNetworkInfoReport(smContext.Ref, pending)
	}
}

// stopWaitingAccessNetworkInfo removes pending from the reports of the SM context waiting for the
// AMF, and reports whether it was still waiting.
func stopWaitingAccessNetworkInfo(
	smContext *smf_context.SMContext, pending *smf_context.PendingAccessNetworkInfo,
) bool {
	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()
	return smContext.RemovePendingAccessNetworkInfo(pending)
}

// sendAccessNetworkInfoReport sends an access network information report to the PCF, without the
// SM context lock held, and enforces the policies the PCF updated in its response.
func (p *Processor) sendAccessNetworkInfoReport(
	smContextRef string, pending *smf_context.PendingAccessNetworkInfo,
) {
	updated, err := p.Consumer().SendSMPolicyAssociationUpdateByAccessNetworkInfo(
		&pending.PcfProfile, pending.SmPolicyID, pending.Report)
	if err != nil {
		logger.PduSessLog.Errorf("Report access network information failed: %v", err)
		return
	}
	p.enforceSmPolicyUpdateResponse(smContextRef, updated)
}

// reportSatBackhaulCategory reports the satellite backhaul category to the PCF, if it provisioned the
// SAT_CATEGORY_CHG trigger (TS 23.501 clause 5.43.4), then enforces the policies the PCF updated in its
// response. It is sent asynchronously, without the SM context lock held by the caller.
func (p *Processor) reportSatBackhaulCategory(smContext *smf_context.SMContext) {
	if smContext.SatBackhaulReport() == nil {
		return
	}
	go p.sendSatBackhaulCategoryReport(smContext.Ref)
}

// sendSatBackhaulCategoryReport sends the current satellite backhaul category, so that reports sent for
// changes in quick succession all end with the latest one.
func (p *Processor) sendSatBackhaulCategoryReport(smContextRef string) {
	smContext := smf_context.GetSMContextByRef(smContextRef)
	if smContext == nil {
		return
	}
	smContext.SMLock.Lock()
	report := smContext.SatBackhaulReport()
	pcfProfile, smPolicyID := smContext.SelectedPCFProfile, smContext.SMPolicyID
	smContext.SMLock.Unlock()
	if report == nil || smPolicyID == "" {
		return
	}
	updated, err := p.Consumer().SendSMPolicyAssociationUpdateBySatBackhaulCategory(&pcfProfile, smPolicyID, report)
	if err != nil {
		logger.PduSessLog.Errorf("Report satellite backhaul category failed: %v", err)
		return
	}
	p.enforceSmPolicyUpdateResponse(smContextRef, updated)
}

func SendUpPathChgEventExposureNotification(
	uri string, notification *models.Smf_EvtExpos_NsmfEventExposureNotification,
) {
	configuration := EvtExpos.NewConfiguration()
	client := EvtExpos.NewAPIClient(configuration)
	request := &EvtExpos.CreateIndividualSubcriptionMyNotificationRequest{
		RequestBody: notification,
	}

	// Nsmf_EventExposure_Notify (TS 29.508 4.2.2) is a Notify operation;
	// TS 29.500 6.7.3 excludes OAuth access tokens.
	_, err := client.SubscriptionsCollectionApi.
		CreateIndividualSubcriptionMyNotification(context.Background(), uri, request)

	switch err := err.(type) {
	case openapi.GenericOpenAPIError:
		logger.PduSessLog.Warnf("SMF Event Exposure Notification Error[%s]", err.Error())
	case error:
		logger.PduSessLog.Warnf("SMF Event Exposure Notification Failed[%s]", err.Error())
	case nil:
		logger.PduSessLog.Tracef("SMF Event Exposure Notification Success")
	default:
		logger.PduSessLog.Warnf("SMF Event Exposure Notification Unknown Error: %+v", err)
	}
}
