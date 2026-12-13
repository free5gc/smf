package processor

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/nas/message"
	ngapie "github.com/free5gc/ngap/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/pcf/SMPolCtrl"
	"github.com/free5gc/openapi/udm/SDM"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	business_metrics "github.com/free5gc/smf/internal/metrics/business"
	"github.com/free5gc/smf/internal/pfcp/pfcptype"
	"github.com/free5gc/smf/internal/util"
	smf_errors "github.com/free5gc/smf/pkg/errors"
	"github.com/free5gc/smf/pkg/factory"
	"github.com/free5gc/util/metrics/sbi"
)

// relatedBytes extracts the binary content of a multipart RelatedContent part,
// returning nil when the part is absent (openapi models now wrap binary body
// parts in *multipart.RelatedContent instead of a bare []byte).
func relatedBytes(rc *multipart.RelatedContent) []byte {
	if rc == nil {
		return nil
	}
	return rc.Content
}

// related wraps a binary payload as a multipart RelatedContent part. contentID
// must match the RefToBinaryData ContentId referenced from the JSON body so the
// receiver can correlate the part (the marshaller emits it as the Content-ID).
func related(contentID string, content []byte) *multipart.RelatedContent {
	return &multipart.RelatedContent{ContentID: contentID, Content: content}
}

func (p *Processor) HandlePDUSessionSMContextCreate(
	c *gin.Context,
	request models.PostSmContextsRequestBody,
	isDone <-chan struct{},
) {
	// GSM State
	// PDU Session Establishment Accept/Reject
	var response models.PostSmContextsResponse201
	response.JsonData = new(models.Smf_PDUSess_SmContextCreatedData)
	logger.PduSessLog.Infoln("In HandlePDUSessionSMContextCreate")

	// Check has PDU Session Establishment Request
	gsmMessage, parseErr := message.ParseGSM(relatedBytes(request.BinaryDataN1SmMessage))
	establishmentRequest, isEstReq := gsmMessage.(*message.PDUSessEstReq)
	if parseErr != nil || !isEstReq {
		logger.PduSessLog.Warnln("ParseGSM Error: ", parseErr)
		postSmContextsError := models.PostSmContextsResponse403{
			JsonData: &models.Smf_PDUSess_SmContextCreateError{
				Error: &smf_errors.N1SmError,
			},
		}
		business_metrics.IncrPduSessionEstablishmentFailure(postSmContextsError.JsonData.Error.Cause)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, postSmContextsError.JsonData.Error.Cause)
		c.JSON(http.StatusForbidden, postSmContextsError)
		return
	}

	// TS 24.501 7.3.1 c), d): the PTI of a UE-requested procedure is an assigned value (TS 24.007 11.2.3.1a)
	switch pti := establishmentRequest.ProcedureTransactionID(); pti {
	case reservedPTI:
		// The message is ignored: no SM context, and no N1 SM message for the UE
		logger.PduSessLog.Warnf("Ignore PDU Session Establishment Request with the reserved PTI[%d]", pti)
		p.nasErrorResponse(c, http.StatusForbidden, models.PostSmContextsResponse403{
			JsonData: &models.Smf_PDUSess_SmContextCreateError{Error: &smf_errors.N1SmError},
		})
		return
	case unassignedPTI:
		logger.PduSessLog.Warnf("PDU Session Establishment Request with the unassigned PTI; answer 5GSM STATUS")
		p.makeGSMStatusRes(c, establishmentRequest.PDUSessionID(), pti, nasie.Cause5GSM_InvalidPTIValue)
		return
	}

	createData := request.JsonData
	// ServingNetwork is mandatory for SM Context Create Request, if it is missing, reject the request with 400 Bad Request
	if createData.ServingNetwork == nil {
		logger.PduSessLog.Errorf("Reject SM Context Create: ServingNetwork is missing for SUPI[%s]", createData.Supi)
		postSmContextsError := models.PostSmContextsResponse403{
			JsonData: &models.Smf_PDUSess_SmContextCreateError{
				Error: &models.Smf_PDUSess_ExtProblemDetails{
					Title:  "Bad Request",
					Status: http.StatusBadRequest,
					Detail: "Mandatory IE ServingNetwork is missing",
					Cause:  "MANDATORY_IE_MISSING",
				},
			},
		}
		business_metrics.IncrPduSessionEstablishmentFailure(postSmContextsError.JsonData.Error.Cause)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, postSmContextsError.JsonData.Error.Cause)
		c.JSON(http.StatusBadRequest, postSmContextsError)
		return
	}

	// TS 24.501 5.4.5.2.2 and 9.4: the PDU session ID of the UL NAS TRANSPORT
	// and the PDU session identity in the 5GSM header identify the same PDU
	// session. When they differ, reject before the duplicate check and before
	// any SM context is created, so that neither an existing session of either
	// identity is touched nor an SM context is created under an identity the
	// AMF does not use for it.
	if int32(establishmentRequest.PDUSessionID()) != createData.PduSessionId {
		logger.PduSessLog.Warnf("PDU Session ID mismatch for SUPI[%s]: UL NAS TRANSPORT[%d], "+
			"5GSM PDU session identity[%d]; reject SM Context Create",
			createData.Supi, createData.PduSessionId, establishmentRequest.PDUSessionID())
		p.makeEstRejectRes(c, establishmentRequest.PDUSessionID(), establishmentRequest.ProcedureTransactionID(),
			nasie.Cause5GSM_InvalidPDUSessId, &smf_errors.N1SmError)
		return
	}

	// Check duplicate SM Context
	if dup_smCtx := smf_context.GetSMContextById(createData.Supi, createData.PduSessionId); dup_smCtx != nil {
		p.HandlePDUSessionSMContextLocalRelease(dup_smCtx, createData)
	}

	smContext := smf_context.NewSMContext(createData.Supi, createData.PduSessionId)
	smContext.SetState(smf_context.ActivePending)
	smContext.Smf_PDUSess_SmContextCreateData = createData
	smContext.UpdateAccessNetworkInfo(createData.UeLocation, createData.UeTimeZone)
	smContext.SmStatusNotifyUri = createData.SmContextStatusUri

	smContext.SMLock.Lock()
	needUnlock := true
	defer func() {
		if needUnlock {
			smContext.SMLock.Unlock()
		}
	}()

	upi := smf_context.GetUserPlaneInformation()
	upi.Mu.RLock()
	defer upi.Mu.RUnlock()

	// DNN Information from config
	smContext.DNNInfo = smf_context.RetrieveDnnInformation(smContext.SNssai, smContext.Dnn)
	if smContext.DNNInfo == nil {
		var sst int32
		var sd string
		if smContext.SNssai != nil {
			sst = smContext.SNssai.Sst
			sd = smContext.SNssai.Sd
		}
		logger.PduSessLog.Warnf("S-NSSAI[sst: %d, sd: %s] DNN[%s] not matched DNN Config",
			sst, sd, smContext.Dnn)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_ReqRejected,
			&smf_errors.DnnNotSupported)
		return
	}
	smContext.Log.Debugf("S-NSSAI[sst: %d, sd: %s] DNN[%s]",
		smContext.SNssai.Sst, smContext.SNssai.Sd, smContext.Dnn)

	// Query UDM
	if problemDetails, err := p.Consumer().SendNFDiscoveryUDM(); err != nil {
		smContext.Log.Warnf("Send NF Discovery Serving UDM Error[%v]", err)
	} else if problemDetails != nil {
		smContext.Log.Warnf("Send NF Discovery Serving UDM Problem[%+v]", problemDetails)
	} else {
		smContext.Log.Infoln("Send NF Discovery Serving UDM Successfully")
	}

	smPlmnID := createData.Guami.PlmnId

	smDataParams := &SDM.GetSmDataRequest{
		Dnn: &createData.Dnn,
		PlmnId: &models.PlmnId{
			Mcc: smPlmnID.Mcc,
			Mnc: smPlmnID.Mnc,
		},
		SingleNssai: smContext.SNssai,
	}

	// Set PTI from the request so that a reject built before
	// HandlePDUSessionEstablishmentRequest carries the UE's PTI.
	smContext.Pti = establishmentRequest.ProcedureTransactionID()

	ctx, _, oauthErr := smf_context.GetSelf().GetTokenCtxForNFInstance(
		models.Nrf_NFMgmt_ServiceName_NUDM_SDM, models.Nrf_NFMgmt_NFType_UDM,
		smf_context.GetSelf().UDMProfile.NfInstanceId)
	if oauthErr != nil {
		smContext.Log.Errorf("Get Token Context Error[%v]", oauthErr)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_NwFailure,
			&smf_errors.NetworkFailure)
		return
	}

	if sessSubData, err := p.Consumer().
		GetSmData(ctx, smContext.Supi, smDataParams); err != nil {
		smContext.Log.Errorln("Get SessionManagementSubscriptionData error:", err)
	} else {
		if len(sessSubData) > 0 {
			smContext.DnnConfiguration = sessSubData[0].DnnConfigurations[smContext.Dnn]
			// UP Security info present in session management subscription data
			if smContext.DnnConfiguration.UpSecurity != nil {
				smContext.UpSecurity = smContext.DnnConfiguration.UpSecurity
			}
		} else {
			smContext.Log.Errorln("SessionManagementSubscriptionData from UDM is nil")
		}
	}

	doSubscribe := false
	defer func() {
		if doSubscribe {
			if !p.Context().Ues.UeExists(smContext.Supi) {
				if problemDetails, err := p.Consumer().
					Subscribe(ctx, smContext, smPlmnID); problemDetails != nil {
					smContext.Log.Errorln("SDM Subscription Failed Problem:", problemDetails)
				} else if err != nil {
					smContext.Log.Errorln("SDM Subscription Error:", err)
				}
			} else {
				p.Context().Ues.IncrementPduSessionCount(smContext.Supi)
				smContext.SdmCounted = true
			}
		}
	}()

	if err := HandlePDUSessionEstablishmentRequest(smContext, establishmentRequest); err != nil {
		smContext.Log.Errorf("PDU Session Establishment fail by %s", err)
		gsmError := &GSMError{}
		if errors.As(err, &gsmError) {
			p.makeEstRejectResAndReleaseSMContext(c, smContext,
				gsmError.GSMCause,
				&smf_errors.N1SmError)
			return
		}
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_ReqRejected,
			&smf_errors.N1SmError)
		return
	}

	// Discover and new Namf_Comm client for use later
	if problemDetails, err := p.Consumer().SendNFDiscoveryServingAMF(smContext); err != nil {
		smContext.Log.Warnf("Send NF Discovery Serving AMF Error[%v]", err)
	} else if problemDetails != nil {
		smContext.Log.Warnf("Send NF Discovery Serving AMF Problem[%+v]", problemDetails)
	} else {
		smContext.Log.Traceln("Send NF Discovery Serving AMF successfully")
	}

	// Store a complete API root for subsequent AMF N1/N2 requests.
	smContext.CommunicationClientApiPrefix = util.SearchNFServiceUri(
		&smContext.AMFProfile, models.Nrf_NFMgmt_ServiceName_NAMF_COMM)
	if smContext.CommunicationClientApiPrefix == "" {
		smContext.Log.Warnln("No usable AMF Communication API root from NRF discovery")
	}

	if err := smContext.AllocUeIP(); err != nil {
		smContext.SetState(smf_context.InActive)
		smContext.Log.Errorf("PDUSessionSMContextCreate err: %v", err)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_InsufRsrcForSpecificSliceAndDNN,
			&smf_errors.InsufficientResourceSliceDnn)
		return
	}

	// BSF-aware PCF selection: first check BSF for existing PCF binding
	if bsfErr := p.Consumer().BSFAwarePCFSelection(smContext); bsfErr != nil {
		smContext.Log.Errorln("PCF selection error (with BSF integration):", bsfErr)
		// Fallback to traditional PCF selection if BSF integration fails
		if fallbackErr := p.Consumer().PCFSelection(smContext); fallbackErr != nil {
			smContext.Log.Errorln("fallback PCF selection error:", fallbackErr)
		}
	}

	smPolicyID, smPolicyDecision, err := p.Consumer().SendSMPolicyAssociationCreate(smContext)
	if err != nil {
		if openapiError, ok := err.(openapi.GenericOpenAPIError); ok {
			switch errModel := openapiError.Model().(type) {
			case SMPolCtrl.CreateSMPolicyError:
				problemDetails := errModel.ProblemDetails
				smContext.Log.Errorln("set sm policy association failed:", err, problemDetails)
				smContext.SetState(smf_context.InActive)

				if problemDetails.Cause == "USER_UNKNOWN" {
					p.makeEstRejectResAndReleaseSMContext(c, smContext,
						nasie.Cause5GSM_ReqRejected,
						&smf_errors.SubscriptionDenied)
					return
				}
			default:
				smContext.Log.Errorln("set sm policy association failed with unknown error model:", err)
			}
		}
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_NwFailure,
			&smf_errors.NetworkFailure)
		return
	}
	smContext.SMPolicyID = smPolicyID
	smContext.RecordSmPolicyDecision(smPolicyDecision)
	p.reportAccessNetworkInfo(smContext, smPolicyDecision)

	// PDU　session create is a charging event
	logger.PduSessLog.Infof("CHF Selection for SMContext SUPI[%s] PDUSessionID[%d]\n",
		smContext.Supi, smContext.PDUSessionID)
	if err = p.Consumer().CHFSelection(smContext); err != nil {
		logger.PduSessLog.Errorln("chf selection error:", err)
	} else {
		p.CreateChargingSession(smContext)
	}

	// Update SessionRule from decision
	if err = smContext.ApplySessionRules(smPolicyDecision); err != nil {
		smContext.Log.Errorf("PDUSessionSMContextCreate err: %v", err)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_ReqRejected,
			&smf_errors.SubscriptionDenied)
		return
	}

	// If PCF prepares default Pcc Rule, SMF do not need to create defaultDataPath.
	if err = smContext.ApplyPccRules(smPolicyDecision); err != nil {
		smContext.Log.Errorf("apply sm policy decision error: %+v", err)
		p.reportApplyPccRulesFailure(smContext, err)
	}

	// SelectDefaultDataPath() will create a default data path if default data path is not found.
	if err = smContext.SelectDefaultDataPath(); err != nil {
		smContext.SetState(smf_context.InActive)
		smContext.Log.Errorf("PDUSessionSMContextCreate err: %v", err)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_InsufRsrcForSpecificSliceAndDNN,
			&smf_errors.InsufficientResourceSliceDnn)
		return
	}

	// SelectULCLDataPaths() will create other paths if ULCL is enabled.
	if err = smContext.SelectULCLDataPaths(); err != nil {
		smContext.SetState(smf_context.InActive)
		smContext.Log.Errorf("PDUSessionSMContextCreate err: %v", err)
		p.makeEstRejectResAndReleaseSMContext(c, smContext,
			nasie.Cause5GSM_InsufRsrcForSpecificSliceAndDNN,
			&smf_errors.InsufficientResourceSliceDnn)
		return
	}

	// generate goroutine to handle PFCP and
	// reply PDUSessionSMContextCreate rsp immediately
	needUnlock = false
	go func() {
		defer smContext.SMLock.Unlock()

		smContext.SendUpPathChgNotification("EARLY", SendUpPathChgEventExposureNotification)

		handler := func(smContext *smf_context.SMContext, success bool) {
			p.EstHandler(isDone, smContext, success)
		}

		p.ActivateUPFSession(smContext, handler)

		smContext.SendUpPathChgNotification("LATE", SendUpPathChgEventExposureNotification)

		smContext.PostRemoveDataPath()
	}()

	doSubscribe = true
	response.JsonData = smContext.BuildCreatedData()

	// default location value will only be used in test environment
	// in real environment, location value will be formatted as a full URI
	location := smContext.Ref // this is the default location value
	if c.Request != nil {
		protocol := "http"
		if c.Request.TLS != nil {
			protocol += "s"
		}
		smContextRefParts := strings.Split(smContext.Ref, ":")
		if len(smContextRefParts) > 2 {
			location = fmt.Sprintf("%s://%s%s/%s",
				protocol,
				c.Request.Host,
				strings.TrimSuffix(c.Request.URL.Path, "/"),
				smContextRefParts[2])
		} else {
			logger.PduSessLog.Errorln("smContext.Ref(uuid) format is incorrect")
		}
	}
	c.Header("Location", location)
	c.JSON(http.StatusCreated, response)
}

func (p *Processor) HandlePDUSessionSMContextUpdate(
	c *gin.Context,
	body models.UpdateSmContextRequestBody,
	smContextRef string,
) {
	// GSM State
	// PDU Session Modification Reject(Cause Value == 43 || Cause Value != 43)/Complete
	// PDU Session Release Command/Complete
	var buf []byte
	var n2Buf []byte
	var err error

	smContext := smf_context.GetSMContextByRef(smContextRef)

	upi := smf_context.GetUserPlaneInformation()
	upi.Mu.RLock()
	defer upi.Mu.RUnlock()

	if smContext == nil {
		logger.PduSessLog.Warnf("SMContext[%s] is not found", smContextRef)

		updateSmContextError := models.UpdateSmContextResponse400{
			JsonData: &models.Smf_PDUSess_SmContextUpdateError{
				UpCnxState: models.Smf_PDUSess_UpCnxState_DEACTIVATED,
				Error: &models.Smf_PDUSess_ExtProblemDetails{
					Type:   "Resource Not Found",
					Title:  "SMContext Ref is not found",
					Status: http.StatusNotFound,
				},
			},
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, updateSmContextError.JsonData.Error.Title)
		c.JSON(http.StatusNotFound, updateSmContextError)
		return
	}

	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()

	var sendPFCPModification bool
	var createdIndirectForwarding bool
	var removeIndirectForwardingAfterSuccess bool
	var handoverCommandAfterPFCP bool
	// Set at a UPF that chooses the split tunnel's F-TEID, which the Modify
	// Confirm Transfer of the split carries: it is built after its answer.
	var splitConfirmAfterPFCP bool
	// The rules of a split, or of its end, at the UPFs after the AN UPF on
	// the split tunnel's path, by UPF.
	var splitRules map[string]*PFCPState
	// Set by an accepted PDU Session Resource Modify Indication: puts back the
	// split state the indication found if the UPF refuses the N4 update.
	var restoreSplitState func()
	var pfcpResponseStatus smf_context.PFCPSessionResponseStatus
	var response models.UpdateSmContextResponse200
	response.JsonData = new(models.Smf_PDUSess_SmContextUpdatedData)

	smContextUpdateData := body.JsonData
	// Keep the access network information reported to the PCF current (subclause 4.2.4.9 in TS29512)
	var prevUeLocation *models.UserLocation
	if smContext.Smf_PDUSess_SmContextCreateData != nil {
		prevUeLocation = smContext.UeLocation
	}
	if smContextUpdateData != nil {
		smContext.UpdateAccessNetworkInfo(smContextUpdateData.UeLocation, smContextUpdateData.UeTimeZone)
	}

	if body.BinaryDataN1SmMessage != nil {
		var gsmMessage message.GSMMessage
		gsmMessage, err = message.ParseGSM(relatedBytes(body.BinaryDataN1SmMessage))
		smContext.Log.Tracef("N1 Message: %s", hex.EncodeToString(relatedBytes(body.BinaryDataN1SmMessage)))
		if err != nil {
			smContext.Log.Errorf("N1 Message parse failed: %v", err)
			updateSmContextError := models.UpdateSmContextResponse400{
				JsonData: &models.Smf_PDUSess_SmContextUpdateError{
					Error: &smf_errors.N1SmError,
				},
			} // Depends on the reason why N4 fail
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, updateSmContextError.JsonData.Error.Cause)
			c.JSON(http.StatusForbidden, updateSmContextError)
			return
		}

		// TS 24.501 7.3.1 d): a 5GSM message with the reserved PTI is ignored; c): a PDU SESSION MODIFICATION
		// REQUEST or RELEASE REQUEST with the unassigned PTI is answered with a 5GSM STATUS, cause #81
		_, isModificationRequest := gsmMessage.(*message.PDUSessModReq)
		_, isReleaseRequest := gsmMessage.(*message.PDUSessRelReq)
		if pti := gsmMessage.ProcedureTransactionID(); pti == reservedPTI ||
			(pti == unassignedPTI && (isModificationRequest || isReleaseRequest)) {
			p.refuseUnknownPTI(c, smContext, pti)
			return
		}

		switch m := gsmMessage.(type) {
		case *message.PDUSessRelReq:
			smContext.CheckState(smf_context.Active)
			// Wait till the state becomes Active again
			// TODO: implement sleep wait in concurrent architecture

			HandlePDUSessionReleaseRequest(smContext, m)
			if smContext.SelectedUPF != nil && smContext.PDUAddress != nil {
				smContext.Log.Infof("Release IP[%s]", smContext.PDUAddress)
				upi.ReleaseUEIP(smContext.SelectedUPF, smContext.PDUAddress, smContext.UseStaticIP)
				smContext.PDUAddress = nil
				// keep SelectedUPF until PDU Session Release is completed
			}

			if smContext.UeCmRegistered {
				problemDetails, errUeCmDeregistration := p.Consumer().UeCmDeregistration(smContext)
				if problemDetails != nil {
					if problemDetails.Cause != CONTEXT_NOT_FOUND {
						logger.PduSessLog.Errorf("UECM_DeRegistration Failed Problem[%+v]", problemDetails)
					}
				} else if errUeCmDeregistration != nil {
					logger.PduSessLog.Errorf("UECM_DeRegistration Error[%+v]", errUeCmDeregistration)
				} else {
					logger.PduSessLog.Traceln("UECM_DeRegistration successful")
				}
			}

			cause := nasie.Cause5GSM_RegularDeactivation
			if m.Cause5GSM != nil {
				cause = m.Cause5GSM.Value
			}

			if buf, err = smf_context.
				BuildGSMPDUSessionReleaseCommand(smContext, cause, true); err != nil {
				smContext.Log.Errorf("Build GSM PDUSessionReleaseCommand failed: %+v", err)
			} else {
				response.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
				response.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "PDUSessionReleaseCommand"}
				p.sendGSMPDUSessionReleaseCommand(smContext, buf)
			}

			// Only send N2 PDU Session Resource Release when UP connection is active
			if smContext.UpCnxState == models.Smf_PDUSess_UpCnxState_ACTIVATED {
				if buf, err = smf_context.
					BuildPDUSessionResourceReleaseCommandTransfer(smContext); err != nil {
					smContext.Log.Errorf("Build PDUSessionResourceReleaseCommandTransfer failed: %+v", err)
				} else {
					response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_REL_CMD
					response.BinaryDataN2SmInformation = related("PDUResourceReleaseCommand", buf)
					response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDUResourceReleaseCommand"}
				}
			}

			smContext.SetState(smf_context.PFCPModification)

			pfcpResponseStatus = p.releaseSession(smContext, business_metrics.RELEASE_TRIGGER_UE_REQUESTED)
		case *message.PDUSessRelComplete:
			// A Release Complete answers a PDU SESSION RELEASE COMMAND, i.e. a
			// release that already deleted the N4 session (InActivePending, or
			// InActive when the Release Command went out but the N2 side is
			// still pending). Outside a release no PTI is in use for it:
			// answer 5GSM STATUS #47 "PTI mismatch" and keep the established
			// session, its N4 session included (TS 24.501 7.3.1 a).
			if state := smContext.State(); state != smf_context.InActivePending && state != smf_context.InActive {
				smContext.Log.Warnf("Ignore PDU Session Release Complete with PTI[%d] in state [%s]: no release in progress",
					m.PTI, state)
				if buf, err = smf_context.BuildGSM5GSMStatus(smContext, m.PTI, nasie.Cause5GSM_PTIMismatch); err != nil {
					smContext.Log.Errorf("Build GSM 5GSMStatus failed: %+v", err)
				} else {
					response.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
					response.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "GSM_NAS"}
				}
				c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
				return
			}

			smContext.SetState(smf_context.InActive)
			response.JsonData.UpCnxState = models.Smf_PDUSess_UpCnxState_DEACTIVATED
			smContext.StopT3592()

			// If CN tunnel resource is released, should. The retry worker
			// settles charging and removes the context; the AMF is not held.
			if smContext.Tunnel.ANInformation.IPAddress == nil {
				p.queueSMContextRelease(smContext, true)
			}
		case *message.PDUSessModReq:
			if rsp, errHandleReq := p.
				HandlePDUSessionModificationRequest(smContext, m); errHandleReq != nil {
				if buf, err = smf_context.BuildGSMPDUSessionModificationReject(smContext); err != nil {
					smContext.Log.Errorf("build GSM PDUSessionModificationReject failed: %+v", err)
				} else {
					response.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
				}
			} else {
				if buf, err = rsp.MarshalBinary(); err != nil {
					smContext.Log.Errorf("build GSM PDUSessionModificationCommand failed: %+v", err)
				} else {
					response.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
					p.sendGSMPDUSessionModificationCommand(smContext, buf)
				}
			}

			if buf, err = smf_context.BuildPDUSessionResourceModifyRequestTransfer(smContext); err != nil {
				smContext.Log.Errorf("build N2 BuildPDUSessionResourceModifyRequestTransfer failed: %v", err)
			} else {
				response.BinaryDataN2SmInformation = related("PDU_RES_MOD", buf)
				response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDU_RES_MOD"}
				response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_REQ
			}

			response.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "PDUSessionModificationReject"}
			c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
			return
		case *message.PDUSessModComplete:
			smContext.StopT3591()
		case *message.PDUSessModRej:
			smContext.StopT3591()
		}
	}

	// Once a PDU session release has deleted the N4 session (InActivePending)
	// or been completed by the UE (InActive), the user plane of the session
	// must not be activated or modified again (TS 23.502 4.3.4.2, TS 24.501
	// 6.3.3.5 d). A late request must neither run a PFCP modification against
	// the deleted N4 session nor bring the SM context back to Active, which
	// would keep it from being removed. Only the N2 PDU Session Resource
	// Release Response (and the N1 messages above) still apply.
	if state := smContext.State(); state == smf_context.InActivePending || state == smf_context.InActive {
		if smContextUpdateData.UpCnxState == models.Smf_PDUSess_UpCnxState_DEACTIVATED {
			smContext.Log.Infof("PDU session is released (state %s), skip deactivation of the user plane", state)
			response.JsonData.UpCnxState = models.Smf_PDUSess_UpCnxState_DEACTIVATED
			c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
			return
		}
		if smContextUpdateData.UpCnxState != "" || smContextUpdateData.HoState != "" ||
			(smContextUpdateData.N2SmInfoType != "" &&
				smContextUpdateData.N2SmInfoType != models.Smf_PDUSess_N2SmInfoType_PDU_RES_REL_RSP) {
			// Answer as for a released SM context (TS 29.502 5.2.2.3.2.2 step 2b).
			smContext.Log.Warnf("PDU session is released (state %s), reject update (upCnxState[%s] "+
				"n2SmInfoType[%s] hoState[%s])", state, smContextUpdateData.UpCnxState,
				smContextUpdateData.N2SmInfoType, smContextUpdateData.HoState)
			updateSmContextError := models.UpdateSmContextResponse400{
				JsonData: &models.Smf_PDUSess_SmContextUpdateError{
					UpCnxState: models.Smf_PDUSess_UpCnxState_DEACTIVATED,
					Error: &models.Smf_PDUSess_ExtProblemDetails{
						Title:  "PDU session is released",
						Status: http.StatusNotFound,
						Cause:  CONTEXT_NOT_FOUND,
					},
				},
			}
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, updateSmContextError.JsonData.Error.Cause)
			c.JSON(http.StatusNotFound, updateSmContextError)
			return
		}
	}

	tunnel := smContext.Tunnel
	dcTunnel := smContext.DCTunnel
	pdrList := []*smf_context.PDR{}
	farList := []*smf_context.FAR{}
	barList := []*smf_context.BAR{}
	qerList := []*smf_context.QER{}
	urrList := []*smf_context.URR{}

	switch smContextUpdateData.UpCnxState {
	case models.Smf_PDUSess_UpCnxState_ACTIVATING:
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDUSessionResourceSetupRequestTransfer"}
		response.JsonData.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATING
		response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_REQ

		n2Buf, err = smf_context.BuildPDUSessionResourceSetupRequestTransfer(smContext)
		if err != nil {
			logger.PduSessLog.Errorf("Build PDUSession Resource Setup Request Transfer Error(%s)", err.Error())
		} else {
			response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_REQ
			response.BinaryDataN2SmInformation = related("PDUSessionResourceSetupRequestTransfer", n2Buf)
			response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDUSessionResourceSetupRequestTransfer"}
		}
		smContext.UpCnxState = models.Smf_PDUSess_UpCnxState_ACTIVATING
	case models.Smf_PDUSess_UpCnxState_DEACTIVATED:
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		response.JsonData.UpCnxState = models.Smf_PDUSess_UpCnxState_DEACTIVATED
		smContext.UpCnxState = body.JsonData.UpCnxState
		// UE location change is a charging event
		// TODO: This is not tested yet
		if !reflect.DeepEqual(prevUeLocation, body.JsonData.UeLocation) {
			// All rating group related to this Pdu session should send charging request
			for _, dataPath := range tunnel.DataPathPool {
				if dataPath.Activated {
					for curDataPathNode := dataPath.FirstDPNode; curDataPathNode != nil; curDataPathNode = curDataPathNode.Next() {
						if curDataPathNode.IsANUPF() {
							urrList = append(urrList, curDataPathNode.UpLinkTunnel.PDR.URR...)
							p.QueryReport(smContext, curDataPathNode.UPF, urrList, models.Chf_ConvCharging_TriggerType_USER_LOCATION_CHANGE)
						}
					}
				}
			}

			p.ReportUsageAndUpdateQuota(smContext)
		}

		// Set FAR and An, N3 Release Info
		// TODO: Deactivate all datapath in ANUPF
		farList = []*smf_context.FAR{}
		for _, dataPath := range smContext.Tunnel.DataPathPool {
			ANUPF := dataPath.FirstDPNode
			DLPDR := ANUPF.DownLinkTunnel.PDR
			if DLPDR == nil {
				smContext.Log.Warnf("Access network resource is released")
			} else {
				DLPDR.FAR.State = smf_context.RULE_UPDATE
				DLPDR.FAR.ApplyAction.Forw = false
				DLPDR.FAR.ApplyAction.Buff = true
				DLPDR.FAR.ApplyAction.Nocp = true
				farList = append(farList, DLPDR.FAR)
				sendPFCPModification = true
				smContext.SetState(smf_context.PFCPModification)
			}
		}
	}

	switch smContextUpdateData.N2SmInfoType {
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_RSP:
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		pdrList = []*smf_context.PDR{}
		farList = []*smf_context.FAR{}

		for _, dataPath := range tunnel.DataPathPool {
			if dataPath.Activated {
				ANUPF := dataPath.FirstDPNode
				DLPDR := ANUPF.DownLinkTunnel.PDR

				DLPDR.FAR.ApplyAction = pfcptype.ApplyAction{
					Buff: false,
					Drop: false,
					Dupl: false,
					Forw: true,
					Nocp: false,
				}
				DLPDR.FAR.ForwardingParameters = &smf_context.ForwardingParameters{
					DestinationInterface: pfcptype.DestinationInterface{
						InterfaceValue: pfcptype.DestinationInterfaceAccess,
					},
					NetworkInstance: &pfcptype.NetworkInstance{
						NetworkInstance: smContext.Dnn,
						FQDNEncoding:    factory.SmfConfig.Configuration.NwInstFqdnEncoding,
					},
				}

				DLPDR.State = smf_context.RULE_UPDATE
				DLPDR.FAR.State = smf_context.RULE_UPDATE

				pdrList = append(pdrList, DLPDR)
				farList = append(farList, DLPDR.FAR)
			}
		}

		if err = smf_context.
			HandlePDUSessionResourceSetupResponseTransfer(relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
			smContext.Log.Errorf("Handle PDUSessionResourceSetupResponseTransfer failed: %+v", err)
		} else if smContext.NrdcIndicator {
			for _, pdr := range pdrList {
				// Remove all PDRs and FARs except the default PDR
				if pdr.Precedence != 255 {
					pdr.State = smf_context.RULE_REMOVE
					for _, far := range farList {
						if far == pdr.FAR {
							far.State = smf_context.RULE_REMOVE
						}
					}
				}
			}
			if err = smContext.ApplyDcPccRulesOnDcTunnel(); err != nil {
				smContext.Log.Errorf("ApplyDcPccRulesOnDcTunnel failed: %+v", err)
			}
			for _, dataPath := range dcTunnel.DataPathPool {
				if dataPath.Activated {
					ANUPF := dataPath.FirstDPNode
					ULPDR := ANUPF.UpLinkTunnel.PDR
					DLPDR := ANUPF.DownLinkTunnel.PDR

					if DLPDR.Precedence == 255 {
						continue
					}

					ULPDR.FAR.ApplyAction = pfcptype.ApplyAction{
						Buff: false,
						Drop: false,
						Dupl: false,
						Forw: true,
						Nocp: false,
					}
					DLPDR.FAR.ApplyAction = pfcptype.ApplyAction{
						Buff: false,
						Drop: false,
						Dupl: false,
						Forw: true,
						Nocp: false,
					}

					DLPDR.State = smf_context.RULE_INITIAL
					DLPDR.FAR.State = smf_context.RULE_INITIAL
					ULPDR.State = smf_context.RULE_INITIAL
					ULPDR.FAR.State = smf_context.RULE_INITIAL

					pdrList = append(pdrList, DLPDR)
					farList = append(farList, DLPDR.FAR)

					pdrList = append(pdrList, ULPDR)
					farList = append(farList, ULPDR.FAR)

					urrList = append(urrList, ULPDR.URR...)
					urrList = append(urrList, DLPDR.URR...)
				}
			}
			splitRules = splitPathRules(tunnel, dcTunnel, true)
		}
		p.reportQosFlowFailures(smContext)
		sendPFCPModification = true
		smContext.SetState(smf_context.PFCPModification)
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_FAIL:
		if err = smf_context.HandlePDUSessionResourceSetupUnsuccessfulTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
			smContext.Log.Errorf("Handle PDUSessionResourceSetupResponseTransfer failed: %+v", err)
		}
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_RSP:
		if err = smf_context.
			HandlePDUSessionResourceModifyResponseTransfer(relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
			smContext.Log.Errorf("Handle PDUSessionResourceModifyResponseTransfer failed: %+v", err)
		}
		p.reportQosFlowFailures(smContext)
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_FAIL:
		if err = smf_context.HandlePDUSessionResourceModifyUnsuccessfulTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
			smContext.Log.Errorf("Handle PDUSessionResourceModifyUnsuccessfulTransfer failed: %+v", err)
		}
		p.reportQosFlowFailures(smContext)
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_IND:
		// This handler only processes changes in the number of tunnels:
		// 1. Single tunnel to dual tunnels (1->2)
		// 2. Dual tunnels to single tunnel (2->1)
		// Does NOT handle modifications between same number of tunnels (1->1 or 2->2). It doesn't make sense.

		// After check the smContext is active, change it to modification pending
		smContext.CheckState(smf_context.Active)
		smContext.SetState(smf_context.ModificationPending)

		// The Modify Confirm Transfer is built before any rule is changed, so
		// that an indication the SMF cannot confirm leaves the session as it is.
		var n2CfmBuf []byte
		if smContext.NrdcIndicator {
			smContext.Log.Infof("Both tunnels are active - Tunnel TEID: %d, DCTunnel TEID: %d",
				smContext.Tunnel.ANInformation.TEID, smContext.DCTunnel.ANInformation.TEID)

			if n2CfmBuf, err = smf_context.BuildPDUSessionResourceModifyConfirmTransfer(
				smContext, smContext.Tunnel, smContext.LocalULTeid); err != nil {
				p.rejectPDUSessionResourceModifyIndication(c, smContext, err)
				return
			}

			// avtivate the rules for specified QoS traffic on Tunnel
			for _, dataPath := range tunnel.DataPathPool {
				if dataPath.Activated {
					ANUPF := dataPath.FirstDPNode
					DLPDR := ANUPF.DownLinkTunnel.PDR
					if DLPDR.Precedence == 255 {
						continue
					}

					DLPDR.State = smf_context.RULE_INITIAL
					DLPDR.FAR.State = smf_context.RULE_INITIAL

					pdrList = append(pdrList, DLPDR)
					farList = append(farList, DLPDR.FAR)
				}
			}

			// remove the rules on DCTunnel
			for _, dataPath := range dcTunnel.DataPathPool {
				if dataPath.Activated {
					ANUPF := dataPath.FirstDPNode
					ULPDR := ANUPF.UpLinkTunnel.PDR
					DLPDR := ANUPF.DownLinkTunnel.PDR
					if DLPDR.Precedence == 255 {
						continue
					}

					ULPDR.State = smf_context.RULE_REMOVE
					ULPDR.FAR.State = smf_context.RULE_REMOVE
					DLPDR.State = smf_context.RULE_REMOVE
					DLPDR.FAR.State = smf_context.RULE_REMOVE

					pdrList = append(pdrList, ULPDR)
					farList = append(farList, ULPDR.FAR)

					pdrList = append(pdrList, DLPDR)
					farList = append(farList, DLPDR.FAR)
				}
			}

			splitRules = splitPathRules(tunnel, dcTunnel, false)

			// re-initialize DCTunnel
			smContext.DCTunnel = smf_context.NewUPTunnel()
			smContext.NrdcIndicator, sendPFCPModification = false, true
			restoreSplitState = func() { smContext.NrdcIndicator, smContext.DCTunnel = true, dcTunnel }

			smContext.Log.Infoln("Release DCTunnel")
		} else {
			smContext.Log.Infof("Only master tunnel is active - Tunnel TEID: %d", smContext.Tunnel.ANInformation.TEID)

			// handle the PDU session resource modify indication transfer message
			if err = smf_context.HandlePDUSessionResourceModifyIndicationTransfer(
				relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
				smContext.Log.Errorf("Handle PDUSessionResourceModifyIndicationTransfer failed: %+v", err)
				sendPFCPModification = false
			} else if !smContext.NrdcIndicator {
				// Without the Additional DL QoS Flow per TNL Information IE the
				// indication does not split the session (1->1), which this
				// handler does not support (TS 38.413 8.2.5.2 "if accepted").
				err = errors.New("no Additional DL QoS Flow per TNL Information: the PDU session is not split")
				sendPFCPModification = false
			} else {
				// apply the rules on DCTunnel
				if err = smContext.ApplyDcPccRulesOnDcTunnel(); err != nil {
					smContext.Log.Errorf("ApplyDcPccRulesOnDcTunnel failed: %+v", err)
				} else if splitConfirmAfterPFCP = splitFTEIDChosenByUPF(smContext.DCTunnel); splitConfirmAfterPFCP {
					err = smf_context.CheckModifyConfirm(smContext.DCTunnel)
				} else {
					n2CfmBuf, err = smf_context.BuildPDUSessionResourceModifyConfirmTransferOfASplit(smContext)
				}
				if err != nil {
					sendPFCPModification = false
				} else {
					// append the rules on DCTunnel
					for _, dataPath := range dcTunnel.DataPathPool {
						if dataPath.Activated {
							ANUPF := dataPath.FirstDPNode
							ULPDR := ANUPF.UpLinkTunnel.PDR
							DLPDR := ANUPF.DownLinkTunnel.PDR
							if DLPDR.Precedence == 255 {
								continue
							}

							ULPDR.FAR.ApplyAction = pfcptype.ApplyAction{
								Buff: false,
								Drop: false,
								Dupl: false,
								Forw: true,
								Nocp: false,
							}
							DLPDR.FAR.ApplyAction = pfcptype.ApplyAction{
								Buff: false,
								Drop: false,
								Dupl: false,
								Forw: true,
								Nocp: false,
							}

							DLPDR.State = smf_context.RULE_INITIAL
							DLPDR.FAR.State = smf_context.RULE_INITIAL
							ULPDR.State = smf_context.RULE_INITIAL
							ULPDR.FAR.State = smf_context.RULE_INITIAL

							pdrList = append(pdrList, DLPDR)
							farList = append(farList, DLPDR.FAR)

							pdrList = append(pdrList, ULPDR)
							farList = append(farList, ULPDR.FAR)

							urrList = append(urrList, ULPDR.URR...)
							urrList = append(urrList, DLPDR.URR...)
						}
					}

					// remove the rules for specified QoS traffic on Tunnel
					for _, dataPath := range tunnel.DataPathPool {
						if dataPath.Activated {
							ANUPF := dataPath.FirstDPNode
							DLPDR := ANUPF.DownLinkTunnel.PDR
							if DLPDR.Precedence == 255 {
								continue
							}

							DLPDR.State = smf_context.RULE_REMOVE
							DLPDR.FAR.State = smf_context.RULE_REMOVE

							pdrList = append(pdrList, DLPDR)
							farList = append(farList, DLPDR.FAR)
							urrList = append(urrList, DLPDR.URR...)
						}
					}
					splitRules = splitPathRules(tunnel, dcTunnel, true)
					smContext.NrdcIndicator, sendPFCPModification = true, true
					restoreSplitState = func() {
						smContext.NrdcIndicator, smContext.DCTunnel = false, smf_context.NewUPTunnel()
					}

					smContext.Log.Infoln("Activate DCTunnel")
				}
			}
			if !sendPFCPModification {
				// No rule was changed and nothing was sent to the UPF: drop the
				// split state the steps above may have set up.
				smContext.NrdcIndicator = false
				smContext.DCTunnel = smf_context.NewUPTunnel()
				p.rejectPDUSessionResourceModifyIndication(c, smContext, err)
				return
			}
		}

		smContext.SetState(smf_context.PFCPModification)
		response.BinaryDataN2SmInformation = related("PDU_RES_MOD_CFM", n2CfmBuf)
		response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDU_RES_MOD_CFM"}
		response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_CFM
	case models.Smf_PDUSess_N2SmInfoType_PDU_RES_REL_RSP:
		// remove an tunnel info
		smContext.Log.Infoln("Handle N2 PDU Resource Release Response")
		smContext.Tunnel.ANInformation = struct {
			IPAddress net.IP
			TEID      uint32
		}{nil, 0}

		if smContext.PDUSessionRelease_DUE_TO_DUP_PDU_ID {
			smContext.CheckState(smf_context.InActivePending)
			// Wait till the state becomes Active again
			// TODO: implement sleep wait in concurrent architecture
			smContext.Log.Infoln("Release_DUE_TO_DUP_PDU_ID: Send Update SmContext Response")
			response.JsonData.UpCnxState = models.Smf_PDUSess_UpCnxState_DEACTIVATED
			// If NAS layer is inActive, the context should be remove
			if smContext.CheckState(smf_context.InActive) {
				p.queueSMContextRelease(smContext, true)
			}
		} else if smContext.CheckState(smf_context.InActive) { // normal case
			// Wait till the state becomes Active again
			// TODO: implement sleep wait in concurrent architecture

			// If N1 PDU Session Release Complete is received, smContext state is InActive.
			// Remove SMContext when receiving N2 PDU Resource Release Response.
			// The retry worker settles charging and removes the context.
			p.queueSMContextRelease(smContext, true)
		}
	case models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ:
		smContext.Log.Traceln("Handle Path Switch Request")
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		if err = smf_context.HandlePathSwitchRequestTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext); err != nil {
			smContext.Log.Errorf("Handle PathSwitchRequestTransfer: %+v", err)

			c.Set(sbi.IN_PB_DETAILS_CTX_STR, smf_errors.N2SmError.Cause)
			c.JSON(http.StatusForbidden, models.Smf_PDUSess_SmContextUpdateError{
				Error: &smf_errors.N2SmError,
			})
			return
		}

		smContext.SetState(smf_context.ModificationPending)

		if n2Buf, err = smf_context.BuildPathSwitchRequestAcknowledgeTransfer(smContext); err != nil {
			smContext.Log.Errorf("Build Path Switch Transfer Error(%+v)", err)
		} else {
			response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_REQ_ACK
			response.BinaryDataN2SmInformation = related("PATH_SWITCH_REQ_ACK", n2Buf)
			response.JsonData.N2SmInfo = &models.RefToBinaryData{
				ContentId: "PATH_SWITCH_REQ_ACK",
			}
		}

		for _, dataPath := range tunnel.DataPathPool {
			if dataPath.Activated {
				ANUPF := dataPath.FirstDPNode
				DLPDR := ANUPF.DownLinkTunnel.PDR

				// skip the specified QoS traffic rules on Tunnel if DC is activated
				if smContext.NrdcIndicator && DLPDR.Precedence != 255 {
					continue
				}

				pdrList = append(pdrList, DLPDR)
				farList = append(farList, DLPDR.FAR)
			}
		}

		if smContext.NrdcIndicator {
			for _, dataPath := range dcTunnel.DataPathPool {
				ANUPF := dataPath.FirstDPNode
				DLPDR := ANUPF.DownLinkTunnel.PDR

				// skip the default traffic rules
				if DLPDR.Precedence == 255 {
					continue
				}

				pdrList = append(pdrList, DLPDR)
				farList = append(farList, DLPDR.FAR)
			}
		}

		sendPFCPModification = true
		smContext.SetState(smf_context.PFCPModification)
	case models.Smf_PDUSess_N2SmInfoType_PATH_SWITCH_SETUP_FAIL:
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		err = smf_context.HandlePathSwitchRequestSetupFailedTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext)
		if err != nil {
			smContext.Log.Errorf("HandlePathSwitchRequestSetupFailedTransfer failed: %v", err)
		}
	case models.Smf_PDUSess_N2SmInfoType_HANDOVER_REQUIRED:
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture
		smContext.SetState(smf_context.ModificationPending)
		response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "Handover"}
	}

	switch smContextUpdateData.HoState {
	case models.Smf_PDUSess_HoState_PREPARING:
		smContext.Log.Traceln("In HoState_PREPARING")
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		smContext.HoState = models.Smf_PDUSess_HoState_PREPARING
		err = smf_context.HandleHandoverRequiredTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext)
		if err != nil {
			smContext.Log.Errorf("Handle HandoverRequiredTransfer failed: %+v", err)
		}
		response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_REQ

		if n2Buf, err = smf_context.BuildPDUSessionResourceSetupRequestTransfer(smContext); err != nil {
			smContext.Log.Errorf("Build PDUSession Resource Setup Request Transfer Error(%s)", err.Error())
		} else {
			response.BinaryDataN2SmInformation = related("PDU_RES_SETUP_REQ", n2Buf)
			response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_SETUP_REQ
			response.JsonData.N2SmInfo = &models.RefToBinaryData{
				ContentId: "PDU_RES_SETUP_REQ",
			}
		}
		response.JsonData.HoState = models.Smf_PDUSess_HoState_PREPARING
	case models.Smf_PDUSess_HoState_PREPARED:
		smContext.Log.Traceln("In HoState_PREPARED")
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.SetState(smf_context.ModificationPending)
		smContext.HoState = models.Smf_PDUSess_HoState_PREPARED
		response.JsonData.HoState = models.Smf_PDUSess_HoState_PREPARED
		err = smf_context.HandleHandoverRequestAcknowledgeTransfer(
			relatedBytes(body.BinaryDataN2SmInformation), smContext)
		if err != nil {
			smContext.Log.Errorf("Handle HandoverRequestAcknowledgeTransfer failed: %+v", err)
			// The session is not handed over: a later COMPLETED must keep its
			// downlink on the source.
			smContext.HandoverTargetANTunnel = nil
			smContext.SetState(smf_context.Active)
			// TODO: Classify handover errors before mapping them to an HTTP response.
			// Malformed NGAP input, missing local tunnel state, TEID exhaustion, and
			// an unavailable/releasing UPF should not all become UPF_NOT_AVAILABLE.
			problemDetail := models.Smf_PDUSess_ExtProblemDetails{
				Status: http.StatusServiceUnavailable,
				Cause:  "UPF_NOT_AVAILABLE",
			}
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetail.Cause)
			c.JSON(http.StatusServiceUnavailable, models.UpdateSmContextResponse400{
				JsonData: &models.Smf_PDUSess_SmContextUpdateError{Error: &problemDetail},
			})
			return
		}

		// request UPF establish indirect forwarding path for DL
		if smContext.DLForwardingType == smf_context.IndirectForwarding {
			IndirectForwardingPDR := smContext.IndirectForwardingTunnel.FirstDPNode.UpLinkTunnel.PDR

			pdrList = append(pdrList, IndirectForwardingPDR)
			farList = append(farList, IndirectForwardingPDR.FAR)
			createdIndirectForwarding = true
			sendPFCPModification = true
			smContext.SetState(smf_context.PFCPModification)
			// A UPF that allocates the F-TEIDs chooses the forwarding tunnel's
			// in its answer: the Handover Command that carries it is built then.
			handoverCommandAfterPFCP = IndirectForwardingPDR.PDI.LocalFTeid.Ch
		}

		if !handoverCommandAfterPFCP {
			if n2Buf, err = smf_context.BuildHandoverCommandTransfer(smContext); err != nil {
				smContext.Log.Errorf("Build HandoverCommandTransfer failed: %v", err)
				if createdIndirectForwarding {
					smContext.RemoveIndirectForwardingTunnel()
				}
				smContext.HandoverTargetANTunnel = nil
				smContext.SetState(smf_context.Active)
				problemDetail := models.Smf_PDUSess_ExtProblemDetails{
					Status: http.StatusInternalServerError,
					Cause:  "SYSTEM_FAILURE",
				}
				c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetail.Cause)
				c.JSON(http.StatusInternalServerError, models.UpdateSmContextResponse400{
					JsonData: &models.Smf_PDUSess_SmContextUpdateError{Error: &problemDetail},
				})
				return
			}
			response.BinaryDataN2SmInformation = related("HANDOVER_CMD", n2Buf)
			response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_HANDOVER_CMD
			response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "HANDOVER_CMD"}
		}
		response.JsonData.HoState = models.Smf_PDUSess_HoState_PREPARING
	case models.Smf_PDUSess_HoState_COMPLETED:
		smContext.Log.Traceln("In HoState_COMPLETED")
		smContext.CheckState(smf_context.Active)
		// Wait till the state becomes Active again
		// TODO: implement sleep wait in concurrent architecture

		smContext.ApplyHandoverTargetANTunnel()
		for _, dataPath := range tunnel.DataPathPool {
			if dataPath.Activated {
				ANUPF := dataPath.FirstDPNode
				DLPDR := ANUPF.DownLinkTunnel.PDR

				pdrList = append(pdrList, DLPDR)
				farList = append(farList, DLPDR.FAR)
			}
		}

		// Remove the indirect forwarding path, if there is one: a COMPLETED that
		// the AMF repeats, or one that crosses a cancel, finds none.
		if smContext.IndirectForwardingTunnel != nil {
			indirectForwardingPDR := smContext.IndirectForwardingTunnel.FirstDPNode.GetUpLinkPDR()
			indirectForwardingPDR.State = smf_context.RULE_REMOVE
			indirectForwardingPDR.FAR.State = smf_context.RULE_REMOVE
			pdrList = append(pdrList, indirectForwardingPDR)
			farList = append(farList, indirectForwardingPDR.FAR)
			removeIndirectForwardingAfterSuccess = true
		}

		sendPFCPModification = true
		smContext.SetState(smf_context.PFCPModification)
		smContext.HoState = models.Smf_PDUSess_HoState_COMPLETED
		response.JsonData.HoState = models.Smf_PDUSess_HoState_COMPLETED
	case models.Smf_PDUSess_HoState_CANCELLED: //nolint:misspell // the TS 29.502 HoState value
		// Release what the preparation reserved for the target (TS 23.502
		// 4.11.1.2.3 step 4b, TS 29.502 5.2.2.3.4.4). The AMF cancels every PDU
		// session of the UE, so a session with no handover in progress gets the
		// same answer.
		smContext.Log.Traceln("In HoState_CANCELLED") //nolint:misspell
		smContext.HandoverTargetANTunnel = nil
		if smContext.IndirectForwardingTunnel != nil {
			indirectForwardingPDR := smContext.IndirectForwardingTunnel.FirstDPNode.GetUpLinkPDR()
			indirectForwardingPDR.State = smf_context.RULE_REMOVE
			indirectForwardingPDR.FAR.State = smf_context.RULE_REMOVE
			pdrList = append(pdrList, indirectForwardingPDR)
			farList = append(farList, indirectForwardingPDR.FAR)
			removeIndirectForwardingAfterSuccess = true
			sendPFCPModification = true
			smContext.SetState(smf_context.PFCPModification)
		}
		smContext.HoState = models.Smf_PDUSess_HoState_NONE
		response.JsonData.HoState = models.Smf_PDUSess_HoState_CANCELLED //nolint:misspell
	}

	if smContextUpdateData.Cause == models.Smf_PDUSess_Cause_REL_DUE_TO_DUPLICATE_SESSION_ID {
		// * release PDU Session Here
		smContext.Log.Infoln("[SMF] Cause_REL_DUE_TO_DUPLICATE_SESSION_ID")
		if smContext.CheckState(smf_context.Active) {
			// Wait till the state becomes Active again
			// TODO: implement sleep wait in concurrent architecture
			logger.PduSessLog.Warnf("SMContext[%s-%02d] should be Active, but actual %s",
				smContext.Supi, smContext.PDUSessionID, smContext.State().String())
		}

		smContext.PDUSessionRelease_DUE_TO_DUP_PDU_ID = true

		switch smContext.State() {
		case smf_context.ActivePending, smf_context.ModificationPending, smf_context.Active:
			if buf, err = smf_context.BuildPDUSessionResourceReleaseCommandTransfer(smContext); err != nil {
				smContext.Log.Errorf("Build PDUSessionResourceReleaseCommandTransfer failed: %v", err)
			} else {
				response.BinaryDataN2SmInformation = related("PDUResourceReleaseCommand", buf)
				response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_REL_CMD
				response.JsonData.N2SmInfo = &models.RefToBinaryData{
					ContentId: "PDUResourceReleaseCommand",
				}
			}

			pfcpResponseStatus = p.releaseSession(smContext, business_metrics.RELEASE_TRIGGER_DUPLICATE_SESSION_ID)
		default:
			smContext.Log.Infof("Not needs to send pfcp release")
		}

		smContext.Log.Infoln("[SMF] Cause_REL_DUE_TO_DUPLICATE_SESSION_ID")
	}

	// Check FSM and take corresponding action
	switch smContext.State() {
	case smf_context.PFCPModification:
		smContext.Log.Traceln("In case PFCPModification")

		if sendPFCPModification {
			pfcpResponseStatus = p.updateAnUpfPfcpSession(smContext, pdrList, farList, barList, qerList, urrList,
				splitRules)
		}

		switch pfcpResponseStatus {
		case smf_context.SessionUpdateSuccess:
			smContext.Log.Traceln("In case SessionUpdateSuccess")
			if removeIndirectForwardingAfterSuccess {
				smContext.RemoveIndirectForwardingTunnel()
			}
			smContext.SetState(smf_context.Active)
			if splitConfirmAfterPFCP {
				if n2Buf, err = smf_context.BuildPDUSessionResourceModifyConfirmTransferOfASplit(smContext); err != nil {
					restoreSplitState()
					p.rejectPDUSessionResourceModifyIndication(c, smContext, err)
					break
				}
				response.BinaryDataN2SmInformation = related("PDU_RES_MOD_CFM", n2Buf)
			}
			if restoreSplitState != nil && !smContext.NrdcIndicator {
				// The split ended: its PDRs are removed, and with them the
				// F-TEIDs that the UPF chose for them.
				for _, sessionContext := range smContext.PFCPContext {
					sessionContext.ForgetSplitFTEIDs()
				}
			}
			if handoverCommandAfterPFCP {
				if n2Buf, err = smf_context.BuildHandoverCommandTransfer(smContext); err != nil {
					smContext.Log.Errorf("Build HandoverCommandTransfer failed: %v", err)
					smContext.HandoverTargetANTunnel = nil
					problemDetail := models.Smf_PDUSess_ExtProblemDetails{
						Status: http.StatusInternalServerError,
						Cause:  "SYSTEM_FAILURE",
					}
					c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetail.Cause)
					c.JSON(http.StatusInternalServerError, models.UpdateSmContextResponse400{
						JsonData: &models.Smf_PDUSess_SmContextUpdateError{Error: &problemDetail},
					})
					break
				}
				response.BinaryDataN2SmInformation = related("HANDOVER_CMD", n2Buf)
				response.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_HANDOVER_CMD
				response.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "HANDOVER_CMD"}
			}
			c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
		case smf_context.SessionUpdateFailed:
			smContext.Log.Traceln("In case SessionUpdateFailed")
			if restoreSplitState != nil {
				// The UPF keeps its existing rules (TS 29.244 6.3.3.3), so the
				// session keeps the split state the indication found, and the
				// NG-RAN gets the Unsuccessful Transfer (TS 29.502 5.2.2.3.7).
				restoreSplitState()
				p.rejectPDUSessionResourceModifyIndication(c, smContext,
					errors.New("the UPF did not accept the PFCP Session Modification"))
				break
			}
			if createdIndirectForwarding {
				smContext.RemoveIndirectForwardingTunnel()
				smContext.HandoverTargetANTunnel = nil
			}
			smContext.SetState(smf_context.Active)
			// It is just a template
			updateSmContextError := models.UpdateSmContextResponse400{
				JsonData: &models.Smf_PDUSess_SmContextUpdateError{
					Error: &smf_errors.N1SmError,
				},
			} // Depends on the reason why N4 fail
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, updateSmContextError.JsonData.Error.Cause)
			c.JSON(http.StatusForbidden, updateSmContextError)

		case smf_context.SessionReleaseSuccess:
			// N4 release succeeded. Return N1/N2 to AMF without waiting for CHF;
			// recovery settles charging and releases the PCF policy and UDM
			// subscription while UE/AMF finish their release handshake. Only
			// removal of the SM context waits for N1 Release Complete and N2
			// Release Response (or T3592 expiry).
			p.queueNFCleanup(smContext)

			smContext.Log.Traceln("In case SessionReleaseSuccess")
			smContext.SetState(smf_context.InActivePending)
			c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})

		case smf_context.SessionReleaseFailed:
			// Update SmContext Request(N1 PDU Session Release Request)
			// Send PDU Session Release Reject
			smContext.Log.Traceln("In case SessionReleaseFailed")
			problemDetail := models.Smf_PDUSess_ExtProblemDetails{
				Status: http.StatusInternalServerError,
				Cause:  "SYSTEM_FAILURE",
			}
			smContext.SetState(smf_context.Active)
			errResponse := models.UpdateSmContextResponse400{
				JsonData: &models.Smf_PDUSess_SmContextUpdateError{
					Error: &problemDetail,
				},
			}
			if smContextUpdateData.Cause != models.Smf_PDUSess_Cause_REL_DUE_TO_DUPLICATE_SESSION_ID {
				if buf, err = smf_context.BuildGSMPDUSessionReleaseReject(smContext); err != nil {
					logger.PduSessLog.Errorf("build GSM PDUSessionReleaseReject failed: %+v", err)
				} else {
					errResponse.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
					errResponse.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "PDUSessionReleaseReject"}
				}
			}
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, errResponse.JsonData.Error.Cause)
			c.JSON(int(problemDetail.Status), errResponse)
		}
		smContext.PostRemoveDataPath()
	case smf_context.ModificationPending:
		smContext.Log.Traceln("In case ModificationPending")
		smContext.SetState(smf_context.Active)
		c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
	case smf_context.InActive, smf_context.InActivePending:
		smContext.Log.Traceln("In case InActive, InActivePending")
		c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
	default:
		c.Render(http.StatusOK, openapi.MultipartRelatedRender{Data: response})
	}

	if smContext.PDUSessionRelease_DUE_TO_DUP_PDU_ID {
		// Note:
		// We don't want to launch timer to wait for N2SmInfoType_PDU_RES_REL_RSP.
		// So, local release smCtx and notify AMF after sending PDUSessionResourceReleaseCommand
		p.queueSMContextRelease(smContext, true)
	}
}

// splitFTEIDChosenByUPF reports whether the AN UPF of the split tunnel chooses
// its F-TEIDs (TS 29.244 5.5.1).
func splitFTEIDChosenByUPF(dcTunnel *smf_context.UPTunnel) bool {
	anNode := dcTunnel.ANNode()
	return anNode != nil && anNode.UPF.AllocatesFTEID()
}

// rejectPDUSessionResourceModifyIndication answers a PDU Session Resource
// Modify Indication that the SMF does not accept, without any N4 change: the
// error carries a PDU Session Resource Modify Indication Unsuccessful Transfer
// (TS 29.502 5.2.2.3.7 step 2b), which the AMF reports to the NG-RAN in the
// PDU Session Resource Failed to Modify List (TS 38.413 8.2.5.2).
func (p *Processor) rejectPDUSessionResourceModifyIndication(
	c *gin.Context, smContext *smf_context.SMContext, reason error,
) {
	smContext.Log.Warnf("Reject PDU Session Resource Modify Indication: %v", reason)
	smContext.SetState(smf_context.Active)
	errResponse := models.UpdateSmContextResponse403{
		JsonData: &models.Smf_PDUSess_SmContextUpdateError{
			Error: &smf_errors.N2SmError,
		},
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, errResponse.JsonData.Error.Cause)
	buf, err := smf_context.BuildPDUSessionResourceModifyIndicationUnsuccessfulTransfer(
		&ngapie.CauseMisc{Value: ngapie.CauseMiscPresentUnspecified})
	if err != nil {
		smContext.Log.Errorf("Build PDUSessionResourceModifyIndicationUnsuccessfulTransfer failed: %+v", err)
		c.JSON(http.StatusForbidden, errResponse)
		return
	}
	errResponse.BinaryDataN2SmInformation = related("PDU_RES_MOD_IND_FAIL", buf)
	errResponse.JsonData.N2SmInfo = &models.RefToBinaryData{ContentId: "PDU_RES_MOD_IND_FAIL"}
	errResponse.JsonData.N2SmInfoType = models.Smf_PDUSess_N2SmInfoType_PDU_RES_MOD_IND_FAIL
	c.Render(http.StatusForbidden, openapi.MultipartRelatedRender{Data: errResponse})
}

func (p *Processor) HandlePDUSessionSMContextRelease(
	c *gin.Context,
	body models.ReleaseSmContextRequestBody,
	smContextRef string,
) {
	logger.PduSessLog.Infoln("In HandlePDUSessionSMContextRelease")
	smContext := smf_context.GetSMContextByRef(smContextRef)

	if smContext == nil {
		logger.PduSessLog.Warnf("SMContext[%s] is not found", smContextRef)

		updateSmContextError := &models.UpdateSmContextResponse400{
			JsonData: &models.Smf_PDUSess_SmContextUpdateError{
				UpCnxState: models.Smf_PDUSess_UpCnxState_DEACTIVATED,
				Error: &models.Smf_PDUSess_ExtProblemDetails{
					Type:   "Resource Not Found",
					Title:  "SMContext Ref is not found",
					Status: http.StatusNotFound,
				},
			},
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, updateSmContextError.JsonData.Error.Title)
		c.JSON(http.StatusNotFound, updateSmContextError)
		return
	}

	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()

	smContext.StopT3591()
	smContext.StopT3592()

	if smContext.UeCmRegistered {
		problemDetails, err := p.Consumer().UeCmDeregistration(smContext)
		if problemDetails != nil {
			if problemDetails.Cause != CONTEXT_NOT_FOUND {
				logger.PduSessLog.Errorf("UECM_DeRegistration Failed Problem[%+v]", problemDetails)
			}
		} else if err != nil {
			logger.PduSessLog.Errorf("UECM_DeRegistration Error[%+v]", err)
		} else {
			logger.PduSessLog.Traceln("UECM_DeRegistration successful")
		}
	}

	var pfcpResponseStatus smf_context.PFCPSessionResponseStatus
	if smContext.PFCPReleaseDone {
		smContext.Log.Infof("PFCP session already released (State: %s), skip PFCP releaseSession", smContext.State().String())
		pfcpResponseStatus = smf_context.SessionReleaseSuccess
	} else {
		pfcpResponseStatus = p.releaseSession(smContext, business_metrics.RELEASE_TRIGGER_AMF_REQUESTED)
	}

	switch pfcpResponseStatus {
	case smf_context.SessionReleaseSuccess:
		// AMF can complete release once N4 is gone. Charging and NF cleanup
		// continue in recovery and cannot turn this response into a failure.
		p.queueSMContextRelease(smContext, false)
		smContext.Log.Traceln("In case SessionReleaseSuccess")
		smContext.SetState(smf_context.InActivePending)
		c.Status(http.StatusNoContent)
		return

	case smf_context.SessionReleaseFailed:
		// Update SmContext Request(N1 PDU Session Release Request)
		// Send PDU Session Release Reject
		smContext.Log.Traceln("In case SessionReleaseFailed")
		problemDetail := models.Smf_PDUSess_ExtProblemDetails{
			Status: http.StatusInternalServerError,
			Cause:  "SYSTEM_FAILURE",
		}
		smContext.SetState(smf_context.Active)
		errResponse := models.UpdateSmContextResponse400{
			JsonData: &models.Smf_PDUSess_SmContextUpdateError{
				Error: &problemDetail,
			},
		}
		if buf, err := smf_context.BuildGSMPDUSessionReleaseReject(smContext); err != nil {
			smContext.Log.Errorf("Build GSM PDUSessionReleaseReject failed: %+v", err)
		} else {
			errResponse.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
			errResponse.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "PDUSessionReleaseReject"}
		}

		c.Set(sbi.IN_PB_DETAILS_CTX_STR, errResponse.JsonData.Error.Cause)
		c.JSON(int(problemDetail.Status), errResponse)

	default:
		smContext.Log.Warnf("The state shouldn't be [%s]\n", pfcpResponseStatus)

		smContext.Log.Traceln("In case Unknown")
		problemDetail := models.Smf_PDUSess_ExtProblemDetails{
			Status: http.StatusInternalServerError,
			Cause:  "SYSTEM_FAILURE",
		}
		smContext.SetState(smf_context.Active)
		errResponse := models.UpdateSmContextResponse400{
			JsonData: &models.Smf_PDUSess_SmContextUpdateError{
				Error: &problemDetail,
			},
		}
		if buf, err := smf_context.BuildGSMPDUSessionReleaseReject(smContext); err != nil {
			smContext.Log.Errorf("Build GSM PDUSessionReleaseReject failed: %+v", err)
		} else {
			errResponse.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
			errResponse.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "PDUSessionReleaseReject"}
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, errResponse.JsonData.Error.Cause)
		c.JSON(int(problemDetail.Status), errResponse)
	}

	p.RemoveSMContextFromAllNF(smContext, false)
}

// notifyOldAmfOfRelease sends the RELEASED notification to the callback URI the
// released context was created with, but only when the incoming create carries
// a different one: a same-URI registrant learns of the replacement through the
// new context anyway. Terminal branches call it via `go` so a slow or
// attacker-supplied URI cannot stall the release while SMLock is held.
func (p *Processor) notifyOldAmfOfRelease(smContext *smf_context.SMContext, newStatusUri string) {
	if newStatusUri == smContext.SmStatusNotifyUri {
		return
	}
	problemDetails, err := p.Consumer().SendSMContextStatusNotification(smContext.SmStatusNotifyUri)
	if problemDetails != nil {
		smContext.Log.Warnf("Send SMContext Status Notification Problem[%+v]", problemDetails)
	} else if err != nil {
		smContext.Log.Warnf("Send SMContext Status Notification Error[%v]", err)
	} else {
		smContext.Log.Traceln("Send SMContext Status Notification successfully")
	}
}

func (p *Processor) HandlePDUSessionSMContextLocalRelease(
	smContext *smf_context.SMContext, createData *models.Smf_PDUSess_SmContextCreateData,
) {
	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()

	if smContext.UeCmRegistered {
		problemDetails, err := p.Consumer().UeCmDeregistration(smContext)
		if problemDetails != nil {
			if problemDetails.Cause != CONTEXT_NOT_FOUND {
				logger.PduSessLog.Errorf("UECM_DeRegistration Failed Problem[%+v]", problemDetails)
			}
		} else if err != nil {
			logger.PduSessLog.Errorf("UECM_DeRegistration Error[%+v]", err)
		} else {
			logger.PduSessLog.Traceln("UECM_DeRegistration successful")
		}
	}

	var pfcpResponseStatus smf_context.PFCPSessionResponseStatus
	if smContext.PFCPReleaseDone {
		smContext.Log.Infof("PFCP session already released (State: %s), skip PFCP releaseSession", smContext.State().String())
		pfcpResponseStatus = smf_context.SessionReleaseSuccess
	} else {
		pfcpResponseStatus = p.releaseSession(smContext, business_metrics.RELEASE_TRIGGER_DUPLICATE_SM_CONTEXT)
	}

	switch pfcpResponseStatus {
	case smf_context.SessionReleaseSuccess:
		logger.CtxLog.Traceln("In case SessionReleaseSuccess")
		smContext.SetState(smf_context.InActivePending)
	case smf_context.SessionReleaseFailed:
		logger.CtxLog.Traceln("In case SessionReleaseFailed")
	default:
		smContext.Log.Warnf("The state shouldn't be [%s]", pfcpResponseStatus)
		logger.CtxLog.Traceln("In case Unknown")
	}

	// Notify the old registrant even if charging fails, but retain the context
	// and policy until settlement succeeds. PFCP release has already been attempted.
	chargingErr := p.ReleaseChargingSession(smContext)
	go p.notifyOldAmfOfRelease(smContext, createData.SmContextStatusUri)
	if chargingErr != nil {
		smContext.SetState(smf_context.InActivePending)
	}
	p.RemoveSMContextFromAllNF(smContext, false)
}

// releaseSession deletes the PFCP sessions of the PDU session on its UPFs and counts the outcome.
// trigger is one of the business_metrics.RELEASE_TRIGGER_* values.
func (p *Processor) releaseSession(
	smContext *smf_context.SMContext,
	trigger string,
) smf_context.PFCPSessionResponseStatus {
	status := p.releasePfcpSessions(smContext)
	if status == smf_context.SessionReleaseSuccess {
		business_metrics.IncrPduSessionReleaseSuccess(trigger)
	} else {
		business_metrics.IncrPduSessionReleaseFailure(trigger, business_metrics.RELEASE_PFCP_DELETION_FAILURE)
	}
	return status
}

func (p *Processor) releasePfcpSessions(smContext *smf_context.SMContext) smf_context.PFCPSessionResponseStatus {
	smContext.PFCPReleaseDone = false
	smContext.SetState(smf_context.PFCPModification)

	for _, res := range p.ReleaseTunnel(smContext) {
		if res.Status != smf_context.SessionReleaseSuccess {
			return res.Status
		}
	}
	if !smContext.NrdcIndicator {
		smContext.PFCPReleaseDone = true
		return smf_context.SessionReleaseSuccess
	}

	for _, res := range p.ReleaseDcTunnel(smContext) {
		if res.Status != smf_context.SessionReleaseSuccess {
			return res.Status
		}
	}
	smContext.PFCPReleaseDone = true
	return smf_context.SessionReleaseSuccess
}

func (p *Processor) makeEstRejectResAndReleaseSMContext(
	c *gin.Context,
	smContext *smf_context.SMContext,
	nasErrorCause uint8,
	sbiError *models.Smf_PDUSess_ExtProblemDetails,
) {
	p.makeEstRejectRes(c, uint8(smContext.PDUSessionID), smContext.Pti, nasErrorCause, sbiError)
	p.RemoveSMContextFromAllNF(smContext, false)
}

// makeEstRejectRes answers an SM Context Create request with a PDU SESSION
// ESTABLISHMENT REJECT for the given PDU session identity and PTI.
func (p *Processor) makeEstRejectRes(
	c *gin.Context,
	pduSessionID uint8,
	pti uint8,
	nasErrorCause uint8,
	sbiError *models.Smf_PDUSess_ExtProblemDetails,
) {
	business_metrics.IncrPduSessionEstablishmentFailure(sbiError.Cause)

	postSmContextsError := models.PostSmContextsResponse403{
		JsonData: &models.Smf_PDUSess_SmContextCreateError{
			Error:   sbiError,
			N1SmMsg: &models.RefToBinaryData{ContentId: "n1SmMsg"},
		},
	}
	reject := &message.PDUSessEstRej{
		PDUSessId: pduSessionID,
		PTI:       pti,
		Cause5GSM: &nasie.Cause5GSM{Value: nasErrorCause},
	}
	if buf, err := reject.MarshalBinary(); err != nil {
		logger.PduSessLog.Errorf("Build GSM PDUSessionEstablishmentReject failed: %+v", err)
	} else {
		postSmContextsError.BinaryDataN1SmMessage = related("GSM_NAS", buf)
	}
	p.nasErrorResponse(c, int(sbiError.Status), postSmContextsError)
}

// TS 24.007 11.2.3.1a: the procedure transaction identity values that are not assigned values
const (
	unassignedPTI uint8 = 0
	reservedPTI   uint8 = 255
)

// makeGSMStatusRes answers an SM Context Create request with a 5GSM STATUS for the given PDU session identity and
// PTI.
func (p *Processor) makeGSMStatusRes(c *gin.Context, pduSessionID uint8, pti uint8, cause uint8) {
	postSmContextsError := models.PostSmContextsResponse403{
		JsonData: &models.Smf_PDUSess_SmContextCreateError{
			Error:   &smf_errors.N1SmError,
			N1SmMsg: &models.RefToBinaryData{ContentId: "GSM_NAS"},
		},
	}
	status := &message.Status5GSM{PDUSessId: pduSessionID, PTI: pti, Cause5GSM: &nasie.Cause5GSM{Value: cause}}
	if buf, err := status.MarshalBinary(); err != nil {
		logger.PduSessLog.Errorf("Build GSM 5GSMStatus failed: %+v", err)
	} else {
		postSmContextsError.BinaryDataN1SmMessage = related("GSM_NAS", buf)
	}
	p.nasErrorResponse(c, http.StatusForbidden, postSmContextsError)
}

// refuseUnknownPTI answers an SM Context Update request whose 5GSM message has a PTI that is not an assigned value:
// the message is ignored for the reserved PTI, and answered with a 5GSM STATUS, cause #81 "invalid PTI value", for
// the unassigned one (TS 24.501 7.3.1 c), d)). The PDU session is left as it is.
func (p *Processor) refuseUnknownPTI(c *gin.Context, smContext *smf_context.SMContext, pti uint8) {
	errResponse := models.UpdateSmContextResponse403{
		JsonData: &models.Smf_PDUSess_SmContextUpdateError{
			Error: &smf_errors.N1SmError,
		},
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, errResponse.JsonData.Error.Cause)
	if pti == reservedPTI {
		smContext.Log.Warnf("Ignore a 5GSM message with the reserved PTI[%d]", pti)
		c.JSON(http.StatusForbidden, errResponse)
		return
	}
	smContext.Log.Warnf("5GSM request with the unassigned PTI; answer 5GSM STATUS")
	buf, err := smf_context.BuildGSM5GSMStatus(smContext, pti, nasie.Cause5GSM_InvalidPTIValue)
	if err != nil {
		smContext.Log.Errorf("Build GSM 5GSMStatus failed: %+v", err)
		c.JSON(http.StatusForbidden, errResponse)
		return
	}
	errResponse.BinaryDataN1SmMessage = &multipart.RelatedContent{ContentID: "GSM_NAS", Content: buf}
	errResponse.JsonData.N1SmMsg = &models.RefToBinaryData{ContentId: "GSM_NAS"}
	c.Render(http.StatusForbidden, openapi.MultipartRelatedRender{Data: errResponse})
}

func (p *Processor) sendGSMPDUSessionReleaseCommand(smContext *smf_context.SMContext, nasPdu []byte) {
	n1n2Request := models.N1N2MessageTransferRequestBody{}
	n1n2Request.JsonData = &models.Amf_Comm_N1N2MessageTransferReqData{
		PduSessionId: smContext.PDUSessionID,
		N1MessageContainer: &models.Amf_Comm_N1MessageContainer{
			N1MessageClass:   "SM",
			N1MessageContent: &models.RefToBinaryData{ContentId: "GSM_NAS"},
		},
	}
	n1n2Request.BinaryDataN1Message = related("GSM_NAS", nasPdu)
	if smContext.T3592 != nil {
		smContext.T3592.Stop()
		smContext.T3592 = nil
	}

	// Start T3592
	t3592 := factory.SmfConfig.Configuration.T3592
	if t3592.Enable {
		ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
			models.Nrf_NFMgmt_ServiceName_NAMF_COMM, models.Nrf_NFMgmt_NFType_AMF, smContext.AMFProfile.NfInstanceId)
		if err != nil {
			smContext.Log.Warnf("Get namf-comm token failed: %+v", err)
			return
		}

		smContext.T3592 = smf_context.NewTimer(t3592.ExpireTime, t3592.MaxRetryTimes, func(expireTimes int32) {
			// The retry callback runs in its own goroutine. Every return path
			// must release the SM-context lock: a failed retransmission used to
			// return with SMLock held, which wedged the SM context (and every
			// later N1/N2 message for it) until the SMF was restarted.
			smContext.SMLock.Lock()
			defer smContext.SMLock.Unlock()

			rspData, errMsgTransfer := p.Consumer().
				N1N2MessageTransfer(ctx, smContext.Supi, n1n2Request, smContext.CommunicationClientApiPrefix)
			if errMsgTransfer != nil {
				logger.ConsumerLog.Warnf("N1N2MessageTransfer for GSMPDUSessionReleaseCommand failed: %+v", errMsgTransfer)
				return
			}
			if rspData == nil {
				logger.ConsumerLog.Warnf("N1N2MessageTransfer for GSMPDUSessionReleaseCommand returned no data")
				return
			}

			if rspData.Cause == models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED {
				smContext.Log.Warnf("%v", rspData.Cause)
			}
		}, func() { p.handleT3592Expiry(smContext) })
	}
}

// handleT3592Expiry runs when the UE never answered the PDU Session Release
// Command. N1 Release Complete will not arrive, so queue the remaining cleanup:
// the retry worker settles charging and then terminates the PCF policy and the
// UDM SDM subscription.
func (p *Processor) handleT3592Expiry(smContext *smf_context.SMContext) {
	smContext.Log.Warn("T3592 Expires 3 times, abort notification procedure")
	smContext.SMLock.Lock()
	defer smContext.SMLock.Unlock()
	smContext.T3592 = nil
	p.SendReleaseNotification(smContext)
	if smf_context.GetSMContextByRef(smContext.Ref) == smContext {
		p.queueSMContextRelease(smContext, false)
	}
}

func (p *Processor) sendGSMPDUSessionModificationCommand(smContext *smf_context.SMContext, nasPdu []byte) {
	n1n2Request := models.N1N2MessageTransferRequestBody{}
	n1n2Request.JsonData = &models.Amf_Comm_N1N2MessageTransferReqData{
		PduSessionId: smContext.PDUSessionID,
		N1MessageContainer: &models.Amf_Comm_N1MessageContainer{
			N1MessageClass:   "SM",
			N1MessageContent: &models.RefToBinaryData{ContentId: "GSM_NAS"},
		},
	}
	n1n2Request.BinaryDataN1Message = related("GSM_NAS", nasPdu)

	if smContext.T3591 != nil {
		smContext.T3591.Stop()
		smContext.T3591 = nil
	}

	// Start T3591
	t3591 := factory.SmfConfig.Configuration.T3591
	if t3591.Enable {
		ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
			models.Nrf_NFMgmt_ServiceName_NAMF_COMM, models.Nrf_NFMgmt_NFType_AMF, smContext.AMFProfile.NfInstanceId)
		if err != nil {
			smContext.Log.Warnf("Get namf-comm token failed: %+v", err)
			return
		}

		smContext.T3591 = smf_context.NewTimer(t3591.ExpireTime, t3591.MaxRetryTimes, func(expireTimes int32) {
			smContext.SMLock.Lock()
			defer smContext.SMLock.Unlock()
			rspData, errMsgTransfer := p.Consumer().
				N1N2MessageTransfer(ctx, smContext.Supi, n1n2Request, smContext.CommunicationClientApiPrefix)
			if errMsgTransfer != nil {
				logger.ConsumerLog.Warnf("N1N2MessageTransfer for GSMPDUSessionModificationCommand failed: %+v", errMsgTransfer)
				return
			}

			if rspData.Cause == models.Amf_Comm_N1N2MessageTransferCause_N1_MSG_NOT_TRANSFERRED {
				smContext.Log.Warnf("%v", rspData.Cause)
			}
		}, func() {
			smContext.Log.Warn("T3591 Expires3 times, abort notification procedure")
			smContext.SMLock.Lock()
			defer smContext.SMLock.Unlock()
			smContext.T3591 = nil
		})
	}
}

func (p *Processor) nasErrorResponse(
	c *gin.Context,
	status int,
	errBody models.PostSmContextsResponse403,
) {
	switch status {
	case http.StatusForbidden,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusGatewayTimeout:
		logger.SBILog.Warnf("NAS Error Response: %v", errBody)
		if errBody.BinaryDataN1SmMessage != nil ||
			errBody.BinaryDataN2SmMessage != nil {
			contentType, rspBody, err := openapi.Serialize(errBody, "multipart/related")
			if err != nil {
				logger.SBILog.Infof("MultipartSerialize error: %v", err)
				problemDetails := openapi.ProblemDetailsSystemFailure(err.Error())
				c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
				c.JSON(http.StatusInternalServerError, problemDetails)
			} else {
				c.Data(status, contentType, rspBody)
			}
			return
		}
	}
	c.Set(sbi.IN_PB_DETAILS_CTX_STR, errBody.JsonData.Error.Cause)
	c.JSON(status, errBody)
}
