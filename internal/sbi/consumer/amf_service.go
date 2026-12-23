package consumer

import (
	"context"
	"fmt"
	"sync"

	"github.com/free5gc/openapi/amf/Comm"
	"github.com/free5gc/openapi/amf/EvtExpos"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/util"
	sbi_metrics "github.com/free5gc/util/metrics/sbi"
)

type namfService struct {
	consumer *Consumer

	CommunicationMu sync.RWMutex

	CommunicationClients map[string]*Comm.APIClient

	EventExposureMu sync.RWMutex

	EventExposureClients map[string]*EvtExpos.APIClient
}

func (s *namfService) getCommunicationClient(uri string) *Comm.APIClient {
	if uri == "" {
		return nil
	}
	s.CommunicationMu.RLock()
	client, ok := s.CommunicationClients[uri]
	if ok {
		s.CommunicationMu.RUnlock()
		return client
	}

	configuration := Comm.NewConfiguration()
	configuration.SetBasePath(uri)
	configuration.SetMetrics(sbi_metrics.SbiMetricHook)
	client = Comm.NewAPIClient(configuration)

	s.CommunicationMu.RUnlock()
	s.CommunicationMu.Lock()
	defer s.CommunicationMu.Unlock()
	s.CommunicationClients[uri] = client
	return client
}

func (s *namfService) N1N2MessageTransfer(
	ctx context.Context, supi string, n1n2Request models.N1N2MessageTransferRequestBody, apiPrefix string,
) (*models.Amf_Comm_N1N2MessageTransferRspData, error) {
	data, _, err := s.N1N2MessageTransferWithLocation(ctx, supi, n1n2Request, apiPrefix)
	return data, err
}

// N1N2MessageTransferWithLocation also returns the 202 resource URI for failure notifications.
func (s *namfService) N1N2MessageTransferWithLocation(
	ctx context.Context, supi string, n1n2Request models.N1N2MessageTransferRequestBody, apiPrefix string,
) (*models.Amf_Comm_N1N2MessageTransferRspData, string, error) {
	client := s.getCommunicationClient(apiPrefix)
	if client == nil {
		return nil, "", fmt.Errorf("N1N2MessageTransfer client is nil: (%v)", apiPrefix)
	}

	n1n2MessageTransferRequest := &Comm.N1N2MessageTransferRequest{
		UeContextId: &supi,
		RequestBody: &n1n2Request,
	}

	rsp, err := client.N1N2MessageCollectionCollectionApi.N1N2MessageTransfer(ctx, n1n2MessageTransferRequest)
	if err != nil || rsp == nil {
		return nil, "", err
	}

	return rsp.Amf_Comm_N1N2MessageTransferRspData, rsp.Location, nil
}

func (s *namfService) getEventExposureClient(uri string) *EvtExpos.APIClient {
	if uri == "" {
		return nil
	}
	s.EventExposureMu.RLock()
	client, ok := s.EventExposureClients[uri]
	s.EventExposureMu.RUnlock()
	if ok {
		return client
	}

	configuration := EvtExpos.NewConfiguration()
	configuration.SetBasePath(uri)
	configuration.SetMetrics(sbi_metrics.SbiMetricHook)
	client = EvtExpos.NewAPIClient(configuration)

	s.EventExposureMu.Lock()
	defer s.EventExposureMu.Unlock()
	s.EventExposureClients[uri] = client
	return client
}

// RequestAccessNetworkInfo gets the UE location and/or time zone from the AMF with a one-time
// Namf_EventExposure subscription to the Location-Report and/or Time-Zone-Report events, reported
// immediately (TS 29.512 clause 4.2.4.9, TS 29.518 clause 5.3.2.2). notifyURI receives the reports
// the AMF would not provide immediately.
func (s *namfService) RequestAccessNetworkInfo(amfProfile *models.Nrf_NFDisc_NFProfile, supi, notifyURI string,
	requested smf_context.AccessNetworkInfo,
) (ueLocation *models.UserLocation, ueTimeZone string, err error) {
	client := s.getEventExposureClient(
		util.SearchNFServiceUri(amfProfile, models.Nrf_NFMgmt_ServiceName_NAMF_EVTS))
	if client == nil {
		return nil, "", fmt.Errorf("AMF event exposure API root unavailable")
	}
	ctx, _, err := smf_context.GetSelf().GetTokenCtxForNFInstance(models.Nrf_NFMgmt_ServiceName_NAMF_EVTS,
		models.Nrf_NFMgmt_NFType_AMF, amfProfile.NfInstanceId)
	if err != nil {
		return nil, "", err
	}

	var events []models.Amf_EvtExpos_AmfEvent
	if requested.Location {
		events = append(events, models.Amf_EvtExpos_AmfEvent{
			Type: models.Amf_EvtExpos_AmfEventType_LOCATION_REPORT, ImmediateFlag: true,
		})
	}
	if requested.TimeZone {
		events = append(events, models.Amf_EvtExpos_AmfEvent{
			Type: models.Amf_EvtExpos_AmfEventType_TIMEZONE_REPORT, ImmediateFlag: true,
		})
	}
	rsp, err := client.SubscriptionsCollectionCollectionApi.CreateSubscription(ctx, &EvtExpos.CreateSubscriptionRequest{
		RequestBody: &models.Amf_EvtExpos_AmfCreateEventSubscription{
			Subscription: &models.Amf_EvtExpos_AmfEventSubscription{
				EventList:      events,
				EventNotifyUri: notifyURI,
				NfId:           smf_context.GetSelf().NfInstanceID,
				Supi:           supi,
				Options:        &models.Amf_EvtExpos_AmfEventMode{Trigger: models.Amf_EvtExpos_AmfEventTrigger_ONE_TIME},
			},
		},
	})
	if err != nil {
		return nil, "", fmt.Errorf("AMF event exposure subscription failed: %w", err)
	}
	if rsp == nil || rsp.Amf_EvtExpos_AmfCreatedEventSubscription == nil {
		return nil, "", nil
	}
	ueLocation, ueTimeZone = smf_context.AccessNetworkInfoFromAmfReports(
		rsp.Amf_EvtExpos_AmfCreatedEventSubscription.ReportList)
	return ueLocation, ueTimeZone, nil
}
