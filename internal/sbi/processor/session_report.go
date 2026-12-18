package processor

import (
	"fmt"
	"net"

	"github.com/wmnsk/go-pfcp/ie"
	"github.com/wmnsk/go-pfcp/message"

	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
)

// HandleSessionReportRequest executes the SMF procedure for one already parsed
// go-pfcp Session Report Request. It runs in the bounded PFCP worker pool, so a
// report burst cannot create one unbounded goroutine per Usage Report.
func (p *Processor) HandleSessionReportRequest(
	request *message.SessionReportRequest,
	remote *net.UDPAddr,
) (cause uint8, remoteSEID uint64) {
	if request == nil {
		return ie.CauseMandatoryIEMissing, 0
	}

	localSEID := request.SEID()
	smContext := smf_context.GetSMContextBySEID(localSEID)

	// Use the exact session selected by the local SEID. Resolving a Node ID
	// again could select another address of a multi-address UPF.
	var session *smf_context.PFCPSessionContext
	if smContext != nil {
		smContext.SMLock.Lock()
		defer smContext.SMLock.Unlock()
		session = smContext.GetPFCPSessionByLocalSEID(localSEID)
	}
	// Validate before returning the peer SEID or processing any report IEs.
	// A different sender has no known peer SEID for this request (7.2.2.4.2).
	unknownSession := session == nil || session.RemoteSEID == 0
	if unknownSession || remote == nil || !session.MatchesReportSource(remote.IP) {
		// TS 29.244 5.8.3 takes precedence for a known unassociated UPF.
		if remote != nil && smf_context.IsUnassociatedPFCPSource(remote.IP) {
			logger.PfcpLog.Warnf("reject PFCP Session Report Request from %v for SEID[%d]: no established PFCP association",
				remote, localSEID)
			return ie.CauseNoEstablishedPFCPAssociation, 0
		}
		if unknownSession {
			logger.PfcpLog.Errorf("PFCP Session SEID[%d] not found", localSEID)
			return ie.CauseSessionContextNotFound, 0
		}
		logger.PfcpLog.Warnf("reject PFCP Session Report Request for SEID[%d] UPF[%s] from unexpected source %v",
			localSEID, session.NodeID.String(), remote)
		return ie.CauseRequestRejected, 0
	}

	upfNodeID := session.NodeID
	remoteSEID = session.RemoteSEID
	if session.UPF == nil || session.UPF.IsAssociated() != nil {
		logger.PfcpLog.Warnf("reject PFCP Session Report Request: UPF[%s] not associated", upfNodeID.String())
		return ie.CauseNoEstablishedPFCPAssociation, remoteSEID
	}

	if request.ReportType == nil {
		logger.PfcpLog.Error("PFCP Session Report Request is missing Report Type")
		return ie.CauseMandatoryIEMissing, remoteSEID
	}
	if _, err := request.ReportType.ReportType(); err != nil {
		logger.PfcpLog.Errorf("decode PFCP Session Report Request Report Type: %v", err)
		return ie.CauseMandatoryIEIncorrect, remoteSEID
	}

	if request.ReportType.HasDLDR() && smContext.UpCnxState == models.Smf_PDUSess_UpCnxState_DEACTIVATED {
		if request.DownlinkDataReport == nil {
			logger.PfcpLog.Error("PFCP Session Report Request has DLDR but no Downlink Data Report")
			return ie.CauseMandatoryIEMissing, remoteSEID
		}
		children, err := request.DownlinkDataReport.DownlinkDataReport()
		if err != nil {
			logger.PfcpLog.Errorf("decode PFCP Downlink Data Report: %v", err)
			return ie.CauseMandatoryIEIncorrect, remoteSEID
		}
		for _, child := range children {
			if child != nil && child.Type == ie.DownlinkDataServiceInformation {
				logger.PfcpLog.Warn("PFCP Downlink Data Service Information handling is not implemented")
				break
			}
		}
		if err = p.notifyAMFOfDownlinkData(smContext); err != nil {
			logger.PfcpLog.Errorf("notify AMF for PFCP Downlink Data Report: %v", err)
			return ie.CauseSystemFailure, remoteSEID
		}
	}

	if request.ReportType.HasUSAR() {
		if len(request.UsageReport) == 0 {
			logger.PfcpLog.Error("PFCP Session Report Request has USAR but no Usage Report")
			return ie.CauseMandatoryIEMissing, remoteSEID
		}
		if err := smContext.HandleReportsAtomically(request.UsageReport, upfNodeID, ""); err != nil {
			logger.PfcpLog.Errorf("decode PFCP Session Report Usage Report: %v", err)
			return ie.CauseMandatoryIEIncorrect, remoteSEID
		}
		p.ReportUsageAndUpdateQuota(smContext)
	}

	return ie.CauseRequestAccepted, remoteSEID
}

func (p *Processor) notifyAMFOfDownlinkData(smContext *smf_context.SMContext) error {
	n2SM, err := smf_context.BuildPDUSessionResourceSetupRequestTransfer(smContext)
	if err != nil {
		return fmt.Errorf("build PDU Session Resource Setup Request Transfer: %w", err)
	}

	request := models.N1N2MessageTransferRequestBody{
		BinaryDataN2Information: &multipart.RelatedContent{
			ContentID: "N2SmInformation",
			Content:   n2SM,
		},
		JsonData: &models.Amf_Comm_N1N2MessageTransferReqData{
			PduSessionId: smContext.PDUSessionID,
			N1n2FailureTxfNotifURI: fmt.Sprintf("%s://%s:%d",
				smf_context.GetSelf().URIScheme,
				smf_context.GetSelf().RegisterIPv4,
				smf_context.GetSelf().SBIPort,
			),
			N2InfoContainer: &models.Amf_Comm_N2InfoContainer{
				N2InformationClass: models.Amf_Comm_N2InformationClass_SM,
				SmInfo: &models.Amf_Comm_N2SmInformation{
					PduSessionId: smContext.PDUSessionID,
					N2InfoContent: &models.Amf_Comm_N2InfoContent{
						NgapIeType: models.Amf_Comm_NgapIeType_PDU_RES_SETUP_REQ,
						NgapData:   &models.RefToBinaryData{ContentId: "N2SmInformation"},
					},
					SNssai: smContext.SNssai,
				},
			},
		},
	}

	ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
		models.Nrf_NFMgmt_ServiceName_NAMF_COMM,
		models.Nrf_NFMgmt_NFType_AMF,
		smContext.AMFProfile.NfInstanceId,
	)
	if err != nil {
		return fmt.Errorf("get NAMF_COMM token context: %w", err)
	}
	response, err := p.Consumer().N1N2MessageTransfer(
		ctx, smContext.Supi, request, smContext.CommunicationClientApiPrefix,
	)
	if err != nil {
		return fmt.Errorf("N1N2 Message Transfer: %w", err)
	}
	if response == nil {
		return fmt.Errorf("N1N2 Message Transfer returned no response")
	}

	switch response.Cause {
	case models.Amf_Comm_N1N2MessageTransferCause_ATTEMPTING_TO_REACH_UE:
		logger.PfcpLog.Infof("AMF is attempting to reach the UE")
	case models.Amf_Comm_N1N2MessageTransferCause_UE_NOT_RESPONDING:
		logger.PfcpLog.Warn("UE is not responding to AMF paging")
	}
	return nil
}
