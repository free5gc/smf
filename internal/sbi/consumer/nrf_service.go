package consumer

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/pkg/errors"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/nrf/NFDisc"
	"github.com/free5gc/openapi/nrf/NFMgmt"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/util"
	sbi_metrics "github.com/free5gc/util/metrics/sbi"
	"github.com/free5gc/util/nfheartbeat"
	"github.com/free5gc/util/serviceuri"
)

const registerRetryInterval = 2 * time.Second

type nnrfService struct {
	consumer *Consumer

	NFManagementgMu sync.RWMutex
	NFDiscoveryMu   sync.RWMutex

	NFManagementClients map[string]*NFMgmt.APIClient
	NFDiscoveryClients  map[string]*NFDisc.APIClient

	heartbeat *nfheartbeat.Runner

	// Interval in seconds from the last registration response. Written before the heartbeat starts, then only on
	// the heartbeat goroutine.
	heartbeatTimer int32
}

func (s *nnrfService) getNFManagementClient(uri string) *NFMgmt.APIClient {
	if uri == "" {
		return nil
	}
	s.NFManagementgMu.RLock()
	client, ok := s.NFManagementClients[uri]
	s.NFManagementgMu.RUnlock()
	if ok {
		return client
	}

	s.NFManagementgMu.Lock()
	defer s.NFManagementgMu.Unlock()
	// Another caller may have stored a client while the read lock was down.
	if client, ok = s.NFManagementClients[uri]; ok {
		return client
	}

	configuration := NFMgmt.NewConfiguration()
	configuration.SetBasePath(uri)
	configuration.SetMetrics(sbi_metrics.SbiMetricHook)
	client = NFMgmt.NewAPIClient(configuration)

	s.NFManagementClients[uri] = client
	return client
}

func (s *nnrfService) getNFDiscoveryClient(uri string) *NFDisc.APIClient {
	if uri == "" {
		return nil
	}
	s.NFDiscoveryMu.RLock()
	client, ok := s.NFDiscoveryClients[uri]
	s.NFDiscoveryMu.RUnlock()
	if ok {
		return client
	}

	s.NFDiscoveryMu.Lock()
	defer s.NFDiscoveryMu.Unlock()
	// Another caller may have stored a client while the read lock was down.
	if client, ok = s.NFDiscoveryClients[uri]; ok {
		return client
	}

	configuration := NFDisc.NewConfiguration()
	configuration.SetBasePath(uri)
	configuration.SetMetrics(sbi_metrics.SbiMetricHook)
	client = NFDisc.NewAPIClient(configuration)

	s.NFDiscoveryClients[uri] = client
	return client
}

// RegisterNFInstance PUTs the profile on the NF's own instance ID (3GPP TS 29.510 clause 5.2.2.2.2) until it
// succeeds or ctx is done. Only the startup call may pass applyOAuth2: it writes OAuth2Required unsynchronized.
func (s *nnrfService) RegisterNFInstance(ctx context.Context, applyOAuth2 bool) error {
	smfContext := s.consumer.Context()
	client := s.getNFManagementClient(smfContext.NrfUri)
	if client == nil {
		return fmt.Errorf("RegisterNFInstance: nrf not found")
	}

	nfProfile, err := s.buildNfProfile(smfContext)
	if err != nil {
		return fmt.Errorf("RegisterNFInstance buildNfProfile(): %w", err)
	}

	var res *NFMgmt.RegisterNFInstanceResponse
	registerNFInstanceRequest := &NFMgmt.RegisterNFInstanceRequest{
		NfInstanceID: &smfContext.NfInstanceID,
		RequestBody:  &nfProfile,
	}
	for ctx.Err() == nil {
		res, err = client.NFInstanceIDDocumentApi.RegisterNFInstance(ctx, registerNFInstanceRequest)
		if err == nil && res != nil {
			if err = s.processRegisterResponse(smfContext, res.Nrf_NFMgmt_NFProfile, applyOAuth2); err != nil {
				return err
			}
			logger.InitLog.Infof("SMF registered to NRF as %s", smfContext.NfInstanceID)
			return nil
		}
		logger.ConsumerLog.Errorf("SMF register to NRF Error[%v]", err)
		select {
		case <-ctx.Done():
		case <-time.After(registerRetryInterval):
		}
	}
	return fmt.Errorf("NFRegister aborted: %w (last error: %v)", ctx.Err(), err)
}

// processRegisterResponse adopts what the NRF answered to the NFRegister PUT: the
// heartbeat interval and the oauth2 custom info. A nil profile is a legal answer.
func (s *nnrfService) processRegisterResponse(
	smfContext *smf_context.SMFContext,
	nf *models.Nrf_NFMgmt_NFProfile,
	applyOAuth2 bool,
) error {
	if nf == nil {
		nf = &models.Nrf_NFMgmt_NFProfile{}
	}
	s.heartbeatTimer = nf.HeartBeatTimer

	oauth2 := false
	if customInfo, ok := nf.CustomInfo.(map[string]interface{}); ok {
		if v, isBool := customInfo["oauth2"].(bool); isBool {
			oauth2 = v
			logger.MainLog.Infoln("OAuth2 setting receive from NRF:", oauth2)
		}
	}
	if applyOAuth2 {
		if oauth2 {
			if err := openapi.ValidateOAuthTLS(string(smfContext.URIScheme), smfContext.NrfUri); err != nil {
				return err
			}
		}
		if err := smfContext.SetOAuth2Required(oauth2); err != nil {
			return err
		}
	} else if oauth2 != smfContext.OAuth2Required {
		logger.ConsumerLog.Warnf("NRF OAuth2 setting changed to %v, restart SMF to apply it", oauth2)
	}
	return nil
}

// SendUpdateNFInstance sends an NFUpdate PATCH to the NRF, honoring ctx. The
// raw err comes back alongside any ProblemDetails so callers can read its
// GenericOpenAPIError status.
func (s *nnrfService) SendUpdateNFInstance(ctx context.Context, patchItems []models.PatchItem) (
	nf models.Nrf_NFMgmt_NFProfile, problemDetails *models.ProblemDetails, err error,
) {
	smfContext := s.consumer.Context()
	tokCtx, pd, err := smfContext.GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_NFM)
	if err != nil {
		return nf, pd, err
	}
	// GetTokenCtx takes no parent, so the token request stays uncancellable;
	// transplanting the token lets at least the PATCH honor ctx.
	if tok := tokCtx.Value(openapi.ContextOAuth2); tok != nil {
		ctx = context.WithValue(ctx, openapi.ContextOAuth2, tok)
	}

	client := s.getNFManagementClient(smfContext.NrfUri)
	if client == nil {
		return nf, nil, errors.Errorf("SendUpdateNFInstance: nrf not found")
	}

	request := &NFMgmt.UpdateNFInstanceRequest{
		NfInstanceID: &smfContext.NfInstanceID,
		RequestBody:  patchItems,
	}

	res, err := client.NFInstanceIDDocumentApi.UpdateNFInstance(ctx, request)
	if err != nil {
		var apiErr openapi.GenericOpenAPIError
		if errors.As(err, &apiErr) {
			if updateErr, okModel := apiErr.Model().(NFMgmt.UpdateNFInstanceError); okModel {
				return nf, updateErr.ProblemDetails, err
			}
		}
		return nf, nil, err
	}
	if res == nil {
		return nf, nil, errors.Errorf("empty NFUpdate response")
	}
	if res.Nrf_NFMgmt_NFProfile != nil {
		nf = *res.Nrf_NFMgmt_NFProfile
	}
	return nf, nil, nil
}

func (s *nnrfService) buildNfProfile(smfContext *smf_context.SMFContext) (
	profile models.Nrf_NFMgmt_NFProfile, err error,
) {
	smfProfile := smfContext.NfProfile
	if smfProfile.NFServices == nil {
		return profile, fmt.Errorf("SMF NFServices is nil")
	}

	services := make([]models.Nrf_NFMgmt_NFService, 0, len(*smfProfile.NFServices))
	for _, nfService := range *smfProfile.NFServices {
		allowed, known := smf_context.AllowedNfTypesForService(nfService.ServiceName)
		if !known {
			return profile, fmt.Errorf("no AllowedNfTypes policy for service %q", nfService.ServiceName)
		}
		nfService.AllowedNfTypes = allowed
		services = append(services, nfService)
	}

	sNssais := []models.ExtSnssai{}
	for _, snssaiSmfInfo := range smfProfile.SMFInfo.SNssaiSmfInfoList {
		sNssais = append(sNssais, *snssaiSmfInfo.SNssai)
	}

	// set nfProfile
	profile = models.Nrf_NFMgmt_NFProfile{
		NfInstanceId: smfContext.NfInstanceID,
		NfType:       models.Nrf_NFMgmt_NFType_SMF,
		NfStatus:     models.Nrf_NFMgmt_NFStatus_REGISTERED,
		NfServices:   services,
		SmfInfo:      smfProfile.SMFInfo,
		SNssais:      sNssais,
	}
	addr := serviceuri.NewAddressing(smfContext.RegisterIPv4)
	profile.Fqdn = addr.FQDN
	profile.Ipv4Addresses = addr.IPv4Addresses
	profile.Ipv6Addresses = addr.IPv6Addresses
	// plmnList is optional in the config, only set it when it is configured
	if smfProfile.PLMNList != nil {
		profile.PlmnList = *smfProfile.PLMNList
	}
	if smfContext.Locality != "" {
		profile.Locality = smfContext.Locality
	}
	return profile, err
}

func (s *nnrfService) SendDeregisterNFInstance() (err error) {
	logger.ConsumerLog.Infof("Send Deregister NFInstance")

	smfContext := s.consumer.Context()
	ctx, pd, err := smfContext.GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_NFM)
	if err != nil {
		logger.ConsumerLog.Errorf("Get token context failed, problem details: %+v", pd)
		return err
	}

	client := s.getNFManagementClient(smfContext.NrfUri)
	request := &NFMgmt.DeregisterNFInstanceRequest{
		NfInstanceID: &smfContext.NfInstanceID,
	}

	_, err = client.NFInstanceIDDocumentApi.DeregisterNFInstance(ctx, request)

	return err
}

func (s *nnrfService) SendSearchNFInstances(
	nrfUri string,
	targetNfType, requestNfType models.Nrf_NFMgmt_NFType,
	param *NFDisc.SearchNFInstancesRequest,
) (*models.Nrf_NFDisc_SearchResult, error) {
	// Set client and set url
	smfContext := s.consumer.Context()
	client := s.getNFDiscoveryClient(smfContext.NrfUri)

	if client == nil {
		return nil, openapi.ReportError("nrf not found")
	}

	ctx, _, err := smfContext.GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return nil, err
	}

	res, err := client.NFInstancesStoreApi.SearchNFInstances(ctx, param)
	if err != nil || res == nil {
		logger.ConsumerLog.Errorf("SearchNFInstances failed: %+v", err)
		return nil, err
	}
	return res.Nrf_NFDisc_SearchResult, err
}

func (s *nnrfService) NFDiscoveryUDM(ctx context.Context) (
	result models.Nrf_NFDisc_SearchResult, localErr error,
) {
	targetNfType := models.Nrf_NFMgmt_NFType_UDM
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
	}

	smfContext := s.consumer.Context()

	client := s.getNFDiscoveryClient(smfContext.NrfUri)
	// Check data
	res, localErr := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if res != nil && res.Nrf_NFDisc_SearchResult != nil {
		result = *res.Nrf_NFDisc_SearchResult
	}
	return result, localErr
}

func (s *nnrfService) NFDiscoveryPCF(ctx context.Context) (
	result models.Nrf_NFDisc_SearchResult, localErr error,
) {
	targetNfType := models.Nrf_NFMgmt_NFType_PCF
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
	}

	smfContext := s.consumer.Context()

	client := s.getNFDiscoveryClient(smfContext.NrfUri)
	// Check data
	res, localErr := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if res != nil && res.Nrf_NFDisc_SearchResult != nil {
		result = *res.Nrf_NFDisc_SearchResult
	}
	return result, localErr
}

func (s *nnrfService) NFDiscoveryAMF(smContext *smf_context.SMContext, ctx context.Context) (
	result models.Nrf_NFDisc_SearchResult, localErr error,
) {
	targetNfType := models.Nrf_NFMgmt_NFType_AMF
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:       &targetNfType,
		RequesterNfType:    &requesterNfType,
		TargetNfInstanceId: &smContext.ServingNfId,
	}

	smfContext := s.consumer.Context()

	client := s.getNFDiscoveryClient(smfContext.NrfUri)
	// Check data
	res, localErr := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if res != nil && res.Nrf_NFDisc_SearchResult != nil {
		result = *res.Nrf_NFDisc_SearchResult
	}
	return result, localErr
}

func (s *nnrfService) SendNFDiscoveryUDM() (*models.ProblemDetails, error) {
	smfContext := s.consumer.Context()
	ctx, pd, err := smfContext.GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return pd, err
	}

	// Check data
	result, localErr := s.NFDiscoveryUDM(ctx)

	switch err := localErr.(type) {
	case openapi.GenericOpenAPIError:
		switch errModel := err.Model().(type) {
		case NFDisc.SearchNFInstancesError:
			return errModel.ProblemDetails, nil
		case error:
			return openapi.ProblemDetailsSystemFailure(errModel.Error()), nil
		default:
			return nil, openapi.ReportError("openapi error")
		}
	case error:
		return openapi.ProblemDetailsSystemFailure(err.Error()), nil
	case nil:
		if len(result.NfInstances) == 0 {
			logger.ConsumerLog.Warnln("UDM discovery returned empty NfInstances")
			return nil, openapi.ReportError("UDM discovery returned empty NfInstances")
		}
		// TS 23.502 4.3.2.2.1 step 4: SDM and UECM go to the same selected UDM,
		// so it must provide both services.
		udm, uris := util.SelectNFServices(result.NfInstances,
			models.Nrf_NFMgmt_ServiceName_NUDM_SDM, models.Nrf_NFMgmt_ServiceName_NUDM_UECM)
		if udm == nil {
			return nil, fmt.Errorf("no UDM provides both SDM and UECM in NRF discovery result")
		}
		smfContext.UDMProfile = *udm
		client := s.consumer.nudmService.getSubscribeDataManagementClient(uris[0])
		if client == nil {
			logger.ConsumerLog.Traceln("Get Subscribe Data Management Client Failed")
			return nil, fmt.Errorf("get Subscribe Data Management Client Failed")
		}
	default:
		return nil, openapi.ReportError("server no response")
	}

	return nil, nil
}

func (s *nnrfService) SendNFDiscoveryPCF() (*models.ProblemDetails, error) {
	ctx, pd, err := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return pd, err
	}

	// Check data
	result, localErr := s.NFDiscoveryPCF(ctx)

	switch err := localErr.(type) {
	case openapi.GenericOpenAPIError:
		switch errModel := err.Model().(type) {
		case NFDisc.SearchNFInstancesError:
			return errModel.ProblemDetails, nil
		case error:
			return openapi.ProblemDetailsSystemFailure(errModel.Error()), nil
		default:
			return nil, openapi.ReportError("openapi error")
		}
	case error:
		return openapi.ProblemDetailsSystemFailure(err.Error()), nil
	case nil:
		logger.ConsumerLog.Traceln(result.NfInstances)
	default:
		return nil, openapi.ReportError("server no response")
	}

	return nil, nil
}

func (s *nnrfService) SendNFDiscoveryServingAMF(smContext *smf_context.SMContext) (*models.ProblemDetails, error) {
	ctx, pd, err := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return pd, err
	}

	// Check data
	result, localErr := s.NFDiscoveryAMF(smContext, ctx)

	switch err := localErr.(type) {
	case openapi.GenericOpenAPIError:
		switch errModel := err.Model().(type) {
		case NFDisc.SearchNFInstancesError:
			return errModel.ProblemDetails, nil
		case error:
			return openapi.ProblemDetailsSystemFailure(errModel.Error()), nil
		default:
			return nil, openapi.ReportError("openapi error")
		}
	case error:
		return openapi.ProblemDetailsSystemFailure(err.Error()), nil
	case nil:
		if result.NfInstances == nil {
			logger.ConsumerLog.Warnln("NfInstances is nil")
			return nil, openapi.ReportError("NfInstances is nil")
		}
		if len(result.NfInstances) == 0 {
			logger.ConsumerLog.Warnln("AMF NfInstances is empty")
			return nil, openapi.ReportError("AMF NfInstances is empty")
		}
		logger.ConsumerLog.Info("SendNFDiscoveryServingAMF ok")
		smContext.AMFProfile = result.NfInstances[0]
	default:
		return nil, openapi.ReportError("server no response")
	}

	return nil, nil
}

// CHFSelection will select CHF for this SM Context
func (s *nnrfService) CHFSelection(smContext *smf_context.SMContext) error {
	// Send NFDiscovery for find CHF
	targetNfType := models.Nrf_NFMgmt_NFType_CHF
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
		// Supi:            &smContext.Supi,
	}

	ctx, _, err := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return err
	}

	client := s.getNFDiscoveryClient(s.consumer.Context().NrfUri)
	// Check data
	res, err := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if err != nil {
		logger.ConsumerLog.Errorf("SearchNFInstances failed: %+v", err)
		return err
	}

	if res != nil {
		if chf, _ := util.SelectNFService(res.Nrf_NFDisc_SearchResult.NfInstances,
			models.Nrf_NFMgmt_ServiceName_NCHF_CONVERGEDCHARGING); chf != nil {
			smContext.SelectedCHFProfile = *chf
			return nil
		}
	}
	return fmt.Errorf("no CHF found in CHFSelection")
}

// PCFSelection will select PCF for this SM Context
func (s *nnrfService) PCFSelection(smContext *smf_context.SMContext) error {
	ctx, _, errToken := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if errToken != nil {
		return errToken
	}
	// Send NFDiscovery for find PCF
	targetNfType := models.Nrf_NFMgmt_NFType_PCF
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
	}

	if s.consumer.Context().Locality != "" {
		request.PreferredLocality = &s.consumer.Context().Locality
	}

	client := s.getNFDiscoveryClient(s.consumer.Context().NrfUri)
	// Check data
	res, err := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if err != nil {
		return err
	}

	if res == nil {
		return fmt.Errorf("no PCF found in PCFSelection")
	}
	pcf, _ := util.SelectNFService(res.Nrf_NFDisc_SearchResult.NfInstances,
		models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL)
	if pcf == nil {
		return fmt.Errorf("no PCF found in PCFSelection")
	}
	smContext.SelectedPCFProfile = *pcf

	return nil
}

func (s *nnrfService) SearchNFInstances(
	ctx context.Context,
	targetNfType, requesterNfType models.Nrf_NFMgmt_NFType,
	localVarOptionals *NFDisc.SearchNFInstancesRequest,
) (*models.Nrf_NFDisc_SearchResult, error) {
	client := s.getNFDiscoveryClient(s.consumer.Context().NrfUri)

	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
	}

	res, err := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if err != nil {
		return nil, err
	}

	return res.Nrf_NFDisc_SearchResult, err
}
