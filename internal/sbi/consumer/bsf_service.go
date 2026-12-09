package consumer

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	"github.com/free5gc/openapi/nrf/NFDisc"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/logger"
	"github.com/free5gc/smf/internal/util"
)

type nbsfService struct {
	consumer *Consumer

	httpClientMu sync.RWMutex
	httpClient   *http.Client
}

func (s *nbsfService) getHTTPClient() *http.Client {
	s.httpClientMu.RLock()
	defer s.httpClientMu.RUnlock()
	if s.httpClient == nil {
		s.httpClient = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
			// #nosec G402 -- Verification is controlled by the NF configuration.
			TLSClientConfig: &tls.Config{InsecureSkipVerify: !s.consumer.Config().GetTLSVerify()},
		}}
	}
	return s.httpClient
}

// BSFSelection discovers and selects BSF for PCF binding operations
func (s *nbsfService) BSFSelection() (string, error) {
	// Discover BSF via NRF
	ctx, _, err := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
	if err != nil {
		return "", fmt.Errorf("failed to get token context: %w", err)
	}

	targetNfType := models.Nrf_NFMgmt_NFType_BSF
	requesterNfType := models.Nrf_NFMgmt_NFType_SMF
	request := &NFDisc.SearchNFInstancesRequest{
		TargetNfType:    &targetNfType,
		RequesterNfType: &requesterNfType,
	}

	client := s.consumer.nnrfService.getNFDiscoveryClient(s.consumer.Context().NrfUri)
	res, err := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
	if err != nil {
		return "", fmt.Errorf("BSF discovery failed: %w", err)
	}

	if res == nil || len(res.Nrf_NFDisc_SearchResult.NfInstances) == 0 {
		return "", fmt.Errorf("no BSF instances found")
	}

	if _, uri := util.SelectNFService(res.Nrf_NFDisc_SearchResult.NfInstances,
		models.Nrf_NFMgmt_ServiceName_NBSF_MANAGEMENT); uri != "" {
		return uri, nil
	}
	return "", fmt.Errorf("BSF management service not found")
}

// QueryPCFBinding queries BSF for existing PCF binding
func (s *nbsfService) QueryPCFBinding(smContext *smf_context.SMContext) (*models.Bsf_Mgmt_PcfBinding, error) {
	bsfUri, err := s.BSFSelection()
	if err != nil {
		logger.ConsumerLog.Warnf("BSF selection failed: %v", err)
		return nil, err
	}

	// Build query URL with parameters
	queryURL := fmt.Sprintf("%s/nbsf-management/v1/pcfBindings", bsfUri)
	params := url.Values{}

	// Query by SUPI and DNN combination
	if smContext.Supi != "" {
		params.Add("supi", smContext.Supi)
	}
	if smContext.Dnn != "" {
		params.Add("dnn", smContext.Dnn)
	}

	// Add S-NSSAI if available
	if smContext.SNssai != nil {
		snssaiStr := fmt.Sprintf(`{"sst":%d`, smContext.SNssai.Sst)
		if smContext.SNssai.Sd != "" {
			snssaiStr += fmt.Sprintf(`,"sd":"%s"`, smContext.SNssai.Sd)
		}
		snssaiStr += "}"
		params.Add("snssai", snssaiStr)
	}

	if len(params) > 0 {
		queryURL += "?" + params.Encode()
	}

	// Create HTTP request with context
	req, err := http.NewRequestWithContext(context.Background(), "GET", queryURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	// Add headers
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// Add the OAuth2 access token for nbsf-management (3GPP TS 33.501 clause 13.4.1)
	if err = s.setAccessToken(req); err != nil {
		return nil, err
	}

	// Send request
	client := s.getHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		logger.ConsumerLog.Warnf("BSF query failed: %v", err)
		return nil, err
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			logger.ConsumerLog.Warnf("Failed to close response body: %v", closeErr)
		}
	}()

	if resp.StatusCode == http.StatusNoContent {
		logger.ConsumerLog.Tracef("No existing PCF binding found for SUPI: %s, DNN: %s", smContext.Supi, smContext.Dnn)
		return nil, nil
	}

	if resp.StatusCode == http.StatusOK {
		var pcfBinding models.Bsf_Mgmt_PcfBinding
		if decodeErr := json.NewDecoder(resp.Body).Decode(&pcfBinding); decodeErr != nil {
			return nil, fmt.Errorf("failed to decode response: %w", decodeErr)
		}
		logger.ConsumerLog.Infof("Found existing PCF binding for SUPI: %s, DNN: %s", smContext.Supi, smContext.Dnn)

		// Store binding ID if provided in response header (enhancement)
		if bindingId := resp.Header.Get("X-BSF-Binding-ID"); bindingId != "" {
			smContext.BSFBindingID = bindingId
			logger.ConsumerLog.Debugf("Stored BSF binding ID: %s for SMContext", bindingId)
		}

		return &pcfBinding, nil
	}

	return nil, fmt.Errorf("unexpected response status: %d", resp.StatusCode)
}

// PCFSelectionWithBSF performs PCF selection using BSF binding discovery first
func (s *nbsfService) PCFSelectionWithBSF(smContext *smf_context.SMContext) error {
	// First, try to discover existing PCF binding via BSF
	pcfBinding, err := s.QueryPCFBinding(smContext)
	if err != nil {
		logger.ConsumerLog.Warnf("BSF query error (falling back to NRF): %v", err)
	}

	if pcfBinding != nil {
		// Found existing PCF binding, discover PCF NF profile from NRF using PCF ID
		logger.ConsumerLog.Infof("Using existing PCF from BSF binding: %s", pcfBinding.PcfId)

		// Discover the specific PCF instance from NRF
		ctx, _, tokenErr := s.consumer.Context().GetTokenCtxForNRF(models.Nrf_NFMgmt_ServiceName_NNRF_DISC)
		if tokenErr != nil {
			logger.ConsumerLog.Warnf("Failed to get token context for PCF discovery: %v", tokenErr)
			return s.consumer.nnrfService.PCFSelection(smContext)
		}

		targetNfType := models.Nrf_NFMgmt_NFType_PCF
		requesterNfType := models.Nrf_NFMgmt_NFType_SMF
		request := &NFDisc.SearchNFInstancesRequest{
			TargetNfType:       &targetNfType,
			RequesterNfType:    &requesterNfType,
			TargetNfInstanceId: &pcfBinding.PcfId,
		}

		client := s.consumer.nnrfService.getNFDiscoveryClient(s.consumer.Context().NrfUri)
		res, searchErr := client.NFInstancesStoreApi.SearchNFInstances(ctx, request)
		if searchErr != nil || res == nil || len(res.Nrf_NFDisc_SearchResult.NfInstances) == 0 {
			logger.ConsumerLog.Warnf("Failed to discover PCF %s from NRF, falling back to general PCF selection: %v",
				pcfBinding.PcfId, searchErr)
			return s.consumer.nnrfService.PCFSelection(smContext)
		}

		// Use the discovered PCF
		smContext.SelectedPCFProfile = res.Nrf_NFDisc_SearchResult.NfInstances[0]
		logger.ConsumerLog.Infof("Successfully discovered PCF %s for existing BSF binding", pcfBinding.PcfId)
		return nil
	}

	// No existing binding found, use traditional NRF-based PCF selection
	logger.ConsumerLog.Infof("No PCF binding found in BSF, using NRF discovery for SUPI: %s, DNN: %s",
		smContext.Supi, smContext.Dnn)
	return s.consumer.nnrfService.PCFSelection(smContext)
}

// NotifyPCFBindingRelease notifies BSF about PCF binding release when SMF session terminates
// This is called when SMContext.BSFBindingID is available and the session is being cleaned up
func (s *nbsfService) NotifyPCFBindingRelease(smContext *smf_context.SMContext) {
	if smContext.BSFBindingID == "" {
		// No binding ID stored, nothing to notify
		return
	}

	logger.ConsumerLog.Infof("Notifying BSF about PCF binding release for binding ID: %s", smContext.BSFBindingID)

	// Note: In a complete implementation, this could trigger PCF to delete the binding
	// For now, we just log the event. The actual deletion should be handled by PCF
	// when it receives SMF context termination notification.

	// Clear the binding ID from context
	smContext.BSFBindingID = ""
}

// setAccessToken sets the OAuth2 access token for the nbsf-management service on req when the
// NRF requires OAuth2. GetTokenCtx returns a context without a token source otherwise.
func (s *nbsfService) setAccessToken(req *http.Request) error {
	tokenCtx, problemDetails, err := s.consumer.Context().GetTokenCtx(
		models.Nrf_NFMgmt_ServiceName_NBSF_MANAGEMENT, models.Nrf_NFMgmt_NFType_BSF)
	if err != nil {
		return fmt.Errorf("get nbsf-management access token: %w", err)
	}
	if problemDetails != nil {
		return fmt.Errorf("get nbsf-management access token: %s %s", problemDetails.Cause, problemDetails.Detail)
	}

	source, ok := tokenCtx.Value(openapi.ContextOAuth2).(oauth2.TokenSource)
	if !ok {
		return nil
	}
	token, err := source.Token()
	if err != nil {
		return fmt.Errorf("get nbsf-management access token: %w", err)
	}
	token.SetAuthHeader(req)
	return nil
}
