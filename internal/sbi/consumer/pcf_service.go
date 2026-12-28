package consumer

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/errors"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/pcf/SMPolCtrl"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/util"
	"github.com/free5gc/util/flowdesc"
	sbi_metrics "github.com/free5gc/util/metrics/sbi"
)

type npcfService struct {
	consumer *Consumer

	SMPolicyControlMu sync.RWMutex

	SMPolicyControlClients map[string]*SMPolCtrl.APIClient
}

func (s *npcfService) getSMPolicyControlClient(uri string) *SMPolCtrl.APIClient {
	if uri == "" {
		return nil
	}
	s.SMPolicyControlMu.RLock()
	client, ok := s.SMPolicyControlClients[uri]
	if ok {
		s.SMPolicyControlMu.RUnlock()
		return client
	}

	configuration := SMPolCtrl.NewConfiguration()
	configuration.SetBasePath(uri)
	configuration.SetMetrics(sbi_metrics.SbiMetricHook)
	client = SMPolCtrl.NewAPIClient(configuration)

	s.SMPolicyControlMu.RUnlock()
	s.SMPolicyControlMu.Lock()
	defer s.SMPolicyControlMu.Unlock()
	s.SMPolicyControlClients[uri] = client
	return client
}

// SendSMPolicyAssociationCreate create the session management association to the PCF
func (s *npcfService) SendSMPolicyAssociationCreate(smContext *smf_context.SMContext) (
	string, *models.Pcf_SMPolCtrl_SmPolicyDecision, error,
) {
	var client *SMPolCtrl.APIClient

	// Create SMPolicyControl Client for this SM Context
	pcfURI := util.SearchNFServiceUri(&smContext.SelectedPCFProfile, models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL)
	client = s.getSMPolicyControlClient(pcfURI)

	if client == nil {
		return "", nil, errors.Errorf("smContext not selected PCF")
	}

	smPolicyData := models.Pcf_SMPolCtrl_SmPolicyContextData{}

	smPolicyData.Supi = smContext.Supi
	smPolicyData.PduSessionId = smContext.PDUSessionID
	smPolicyData.NotificationUri = fmt.Sprintf("%s://%s:%d/nsmf-callback/v1/sm-policies/%s",
		smf_context.GetSelf().URIScheme,
		smf_context.GetSelf().RegisterIPv4,
		smf_context.GetSelf().SBIPort,
		smContext.Ref,
	)
	smPolicyData.Dnn = smContext.Dnn
	smPolicyData.PduSessionType = smf_context.PDUSessionTypeToModels(smContext.SelectedPDUSessionType)
	smPolicyData.AccessType = smContext.AnType
	smPolicyData.RatType = smContext.RatType
	smPolicyData.Ipv4Address = smContext.PDUAddress.To4().String()
	smPolicyData.SubsSessAmbr = smContext.DnnConfiguration.SessionAmbr
	smPolicyData.SubsDefQos = smContext.DnnConfiguration.Var5gQosProfile
	smPolicyData.SliceInfo = smContext.SNssai
	smPolicyData.ServingNetwork = &models.PlmnIdNid{
		Mcc: smContext.ServingNetwork.Mcc,
		Mnc: smContext.ServingNetwork.Mnc,
	}
	smPolicyData.SuppFeat = smf_context.SmPolicySuppFeat
	smPolicyData.UserLocationInfo = smContext.PolicyUserLocation()
	smPolicyData.UeTimeZone = smContext.PolicyUeTimeZone()

	ctx, _, err := smf_context.GetSelf().
		GetTokenCtxForNFInstance(models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL,
			models.Nrf_NFMgmt_NFType_PCF, smContext.SelectedPCFProfile.NfInstanceId)
	if err != nil {
		return "", nil, err
	}

	var smPolicyID string
	var smPolicyDecision *models.Pcf_SMPolCtrl_SmPolicyDecision
	request := &SMPolCtrl.CreateSMPolicyRequest{
		RequestBody: &smPolicyData,
	}

	smPolicyDecisionFromPCF, err := client.SMPoliciesCollectionApi.CreateSMPolicy(ctx, request)
	if err != nil || smPolicyDecisionFromPCF == nil {
		return "", nil, err
	}

	smPolicyDecision = smPolicyDecisionFromPCF.Pcf_SMPolCtrl_SmPolicyDecision
	loc := smPolicyDecisionFromPCF.Location
	if smPolicyID = s.extractSMPolicyIDFromLocation(loc); len(smPolicyID) == 0 {
		return "", nil, fmt.Errorf("SMPolicy ID parse failed")
	}
	return smPolicyID, smPolicyDecision, nil
}

var smPolicyRegexp = regexp.MustCompile(`http[s]?\://.*/npcf-smpolicycontrol/v\d+/sm-policies/(.*)`)

func (s *npcfService) extractSMPolicyIDFromLocation(location string) string {
	match := smPolicyRegexp.FindStringSubmatch(location)
	if len(match) > 1 {
		return match[1]
	}
	// not match submatch
	return ""
}

func (s *npcfService) SendSMPolicyAssociationUpdateByUERequestModification(
	smContext *smf_context.SMContext,
	qosRules nasie.QosRules, qosFlowDescs nasie.QosFlowDescs,
) (*models.Pcf_SMPolCtrl_SmPolicyDecision, []string, error) {
	updateSMPolicy := models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{}

	hasQoSRules := len(qosRules.Rules) > 0
	hasQoSFlowDescs := len(qosFlowDescs.Descs) > 0

	if !hasQoSRules && !hasQoSFlowDescs {
		// No UE-initiated resource request; update without RES_MO_RE.
	} else if !hasQoSRules {
		return nil, nil, errors.New("QoS rules missing for UE-initiated request")
	} else {
		// UE SHOULD only create ONE QoS Flow in a request (TS 24.501 6.4.2.2)
		rule := qosRules.Rules[0]
		var flowDesc *nasie.QosFlowDesc
		if hasQoSFlowDescs {
			flowDesc = &qosFlowDescs.Descs[0]
		}

		var ruleOp models.Pcf_SMPolCtrl_RuleOperation
		switch rule.OpCode {
		case nasie.OpCode_CreateNewQosRule:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_CREATE_PCC_RULE
		case nasie.OpCode_DelExistingQosRule:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_DELETE_PCC_RULE
		case nasie.OpCode_ModifyAddPktFilters:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_MODIFY_PCC_RULE_AND_ADD_PACKET_FILTERS
		case nasie.OpCode_ModifyDelPktFilters:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_MODIFY_PCC_RULE_AND_DELETE_PACKET_FILTERS
		case nasie.OpCode_ModifyReplaceAllPktFilters:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_MODIFY_PCC_RULE_AND_REPLACE_PACKET_FILTERS
		case nasie.OpCode_ModifyWoModifyingPktFilters:
			ruleOp = models.Pcf_SMPolCtrl_RuleOperation_MODIFY_PCC_RULE_WITHOUT_MODIFY_PACKET_FILTERS
		default:
			return nil, nil, errors.New("QoS Rule Operation Unknown")
		}

		requiresFlowDesc := rule.OpCode == nasie.OpCode_CreateNewQosRule ||
			rule.OpCode == nasie.OpCode_ModifyWoModifyingPktFilters
		if requiresFlowDesc && flowDesc == nil {
			return nil, nil, errors.New("QoS flow description required for QoS rule operation")
		}

		updateSMPolicy.RepPolicyCtrlReqTriggers = []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_RES_MO_RE,
		}

		ueInitResReq := &models.Pcf_SMPolCtrl_UeInitiatedResourceRequest{}
		ueInitResReq.RuleOp = ruleOp
		ueInitResReq.Precedence = int32(rule.Precedence)
		if flowDesc != nil {
			ueInitResReq.ReqQos = new(models.Pcf_SMPolCtrl_RequestedQos)
			ueInitResReq.ReqQos.Var5qi = int32(flowDesc.FiveQI)
			ueInitResReq.ReqQos.GbrUl = flowDesc.GFBRUplink
			ueInitResReq.ReqQos.GbrDl = flowDesc.GFBRDownlink
		}

		updateSMPolicy.UeInitResReq = ueInitResReq

		for _, pf := range rule.PktFilterList {
			if PackFiltInfo, err := s.buildPktFilterInfo(pf); err != nil {
				smContext.Log.Warning("Build PackFiltInfo failed", err)
				continue
			} else {
				updateSMPolicy.UeInitResReq.PackFiltInfo = append(updateSMPolicy.UeInitResReq.PackFiltInfo, *PackFiltInfo)
			}
		}
	}

	return sendSMPolicyUpdate(&smContext.SelectedPCFProfile, smContext.SMPolicyID, &updateSMPolicy)
}

func (s *npcfService) ReportSuccessfulResourceAllocation(
	policyID string, profile *models.Nrf_NFDisc_NFProfile, ruleIDs []string,
) (*models.Pcf_SMPolCtrl_SmPolicyDecision, []string, error) {
	return sendSMPolicyUpdate(profile, policyID, &models.Pcf_SMPolCtrl_SmPolicyUpdateContextData{
		RepPolicyCtrlReqTriggers: []models.Pcf_SMPolCtrl_PolicyControlRequestTrigger{
			models.Pcf_SMPolCtrl_PolicyControlRequestTrigger_SUCC_RES_ALLO,
		},
		RuleReports: []models.Pcf_SMPolCtrl_RuleReport{{
			PccRuleIds: ruleIDs,
			RuleStatus: models.Pcf_SMPolCtrl_RuleStatus_ACTIVE,
		}},
	})
}

func parsePortRange(portRange string) []flowdesc.PortRange {
	if portRange == "" {
		return nil
	}
	ports := strings.Split(portRange, "-")
	start, err := strconv.ParseUint(ports[0], 10, 16)
	if err != nil {
		return nil
	}
	end := start
	if len(ports) > 1 {
		if end, err = strconv.ParseUint(ports[1], 10, 16); err != nil {
			return nil
		}
	}
	return []flowdesc.PortRange{{Start: uint16(start), End: uint16(end)}}
}

func (s *npcfService) buildPktFilterInfo(pf nasie.PacketFilter) (*models.Pcf_SMPolCtrl_PacketFilterInfo, error) {
	pfInfo := &models.Pcf_SMPolCtrl_PacketFilterInfo{}

	switch pf.Dir {
	case nasie.PFD_Downlink:
		pfInfo.FlowDirection = models.Pcf_SMPolCtrl_FlowDirection_DOWNLINK
	case nasie.PFD_Uplink:
		pfInfo.FlowDirection = models.Pcf_SMPolCtrl_FlowDirection_UPLINK
	case nasie.PFD_BiDir:
		pfInfo.FlowDirection = models.Pcf_SMPolCtrl_FlowDirection_BIDIRECTIONAL
	default:
		pfInfo.FlowDirection = models.Pcf_SMPolCtrl_FlowDirection_UNSPECIFIED
	}

	const ProtocolNumberAny = 0xfc
	packetFilter := &flowdesc.IPFilterRule{
		Action: "permit",
		Dir:    "out",
		Proto:  ProtocolNumberAny,
	}

	contents := pf.Contents
	if contents.RemoteAddr != "" && contents.RemoteAddr != "any" {
		if _, remoteIPnet, err := net.ParseCIDR(contents.RemoteAddr); err == nil {
			packetFilter.Src = remoteIPnet.String()
		}
	}
	if contents.LocalAddr != "" && contents.LocalAddr != "any" && contents.LocalAddr != "assigned" {
		if _, localIPnet, err := net.ParseCIDR(contents.LocalAddr); err == nil {
			packetFilter.Dst = localIPnet.String()
		}
	}
	if contents.HavePIorNH {
		packetFilter.Proto = contents.PIorNH
	}
	if localPorts := parsePortRange(contents.LocalPortRange); localPorts != nil {
		packetFilter.DstPorts = append(packetFilter.DstPorts, localPorts...)
	}
	if remotePorts := parsePortRange(contents.RemotePortRange); remotePorts != nil {
		packetFilter.SrcPorts = append(packetFilter.SrcPorts, remotePorts...)
	}
	// SPI, TosTrafficClass and FlowLabel are already hex strings in the new IE.
	pfInfo.Spi = contents.SPI
	pfInfo.TosTrafficClass = contents.TosTrafficClass
	pfInfo.FlowLabel = contents.FlowLabel

	if desc, err := flowdesc.Encode(packetFilter); err != nil {
		return nil, err
	} else {
		pfInfo.PackFiltCont = desc
	}
	// according TS 29.212 IPFilterRule cannot use [options]
	return pfInfo, nil
}

func (s *npcfService) SendSMPolicyAssociationTermination(smContext *smf_context.SMContext) error {
	return s.SendSMPolicyAssociationTerminationContext(context.Background(), smContext)
}

func (s *npcfService) SendSMPolicyAssociationTerminationContext(
	parent context.Context, smContext *smf_context.SMContext,
) error {
	var client *SMPolCtrl.APIClient

	// Create SMPolicyControl Client for this SM Context
	pcfURI := util.SearchNFServiceUri(&smContext.SelectedPCFProfile, models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL)
	client = s.getSMPolicyControlClient(pcfURI)

	if client == nil {
		return errors.Errorf("smContext not selected PCF")
	}

	tokenCtx, _, err := smf_context.GetSelf().
		GetTokenCtxForNFInstance(models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL,
			models.Nrf_NFMgmt_NFType_PCF, smContext.SelectedPCFProfile.NfInstanceId)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	if token := tokenCtx.Value(openapi.ContextOAuth2); token != nil {
		ctx = context.WithValue(ctx, openapi.ContextOAuth2, token)
	}

	deleteData := smContext.SmPolicyDeleteData()
	request := &SMPolCtrl.DeleteSMPolicyRequest{
		SmPolicyId:  &smContext.SMPolicyID,
		RequestBody: &deleteData,
	}

	_, err = client.IndividualSMPolicyDocumentApi.DeleteSMPolicy(ctx, request)
	// A previous deletion can have succeeded even if its reply was lost.
	if apiError, ok := err.(openapi.GenericOpenAPIError); ok && apiError.ErrorStatus == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("SM Policy termination failed: %v", err)
	}
	return nil
}

// SendSMPolicyAssociationUpdateByAccessNetworkInfo reports the access network information
// requested by the PCF (TS 29.512 clause 4.2.4.9), and returns the policies the PCF updated in its
// response (clause 4.2.4.2). It takes copies of the PCF profile and SM policy ID so that it can run
// without holding the SM context lock.
func (s *npcfService) SendSMPolicyAssociationUpdateByAccessNetworkInfo(
	pcfProfile *models.Nrf_NFDisc_NFProfile, smPolicyID string,
	report *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData,
) (*models.Pcf_SMPolCtrl_SmPolicyDecision, []string, error) {
	return sendSMPolicyUpdate(pcfProfile, smPolicyID, report)
}

// TS 29.512 V17.18.0, 4.2.4.2 and 4.2.6.3.2.1: retain the original 200
// response alongside decoding the decision, since UpdateSMPolicy discards
// whether refCondData was explicitly null. Keep the OpenAPI transport and auth.
func sendSMPolicyUpdate(profile *models.Nrf_NFDisc_NFProfile, id string,
	update *models.Pcf_SMPolCtrl_SmPolicyUpdateContextData,
) (*models.Pcf_SMPolCtrl_SmPolicyDecision, []string, error) {
	const service = models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL
	uri := util.SearchNFServiceUri(profile, service)
	if uri == "" {
		return nil, nil, fmt.Errorf("SM Policy Control PCF API root unavailable")
	}
	ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(
		service, models.Nrf_NFMgmt_NFType_PCF, profile.NfInstanceId)
	if err != nil {
		return nil, nil, err
	}
	cfg := SMPolCtrl.NewConfiguration()
	cfg.SetBasePath(uri)
	cfg.SetMetrics(sbi_metrics.SbiMetricHook)
	path := cfg.BasePath() + "/sm-policies/" + id + "/update"
	headers := map[string]string{
		"Content-Type": "application/json", "Accept": "application/json, application/problem+json",
	}
	req, err := openapi.PrepareRequest(ctx, cfg, path, http.MethodPost, update, headers, nil, nil, "", "", nil)
	if err != nil {
		return nil, nil, err
	}
	rsp, err := openapi.CallAPI(cfg, req)
	if err != nil {
		return nil, nil, fmt.Errorf("update sm policy [%s]: %w", id, err)
	}
	body, err := io.ReadAll(rsp.Body)
	closeErr := rsp.Body.Close()
	if err != nil {
		return nil, nil, err
	}
	if closeErr != nil {
		return nil, nil, closeErr
	}
	if rsp.StatusCode != http.StatusOK {
		apiErr := openapi.GenericOpenAPIError{RawBody: body, ErrorStatus: rsp.StatusCode}
		return nil, nil, fmt.Errorf("update sm policy [%s]: %w", id, apiErr)
	}
	var decision models.Pcf_SMPolCtrl_SmPolicyDecision
	if err = openapi.Deserialize(&decision, body, rsp.Header.Get("Content-Type")); err != nil {
		return nil, nil, err
	}
	return &decision, smf_context.RemovedSessionConditions(body), nil
}
