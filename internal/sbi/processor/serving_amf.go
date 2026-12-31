package processor

import (
	"fmt"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/internal/util"
)

type servingAMFDiscovery interface {
	SendNFDiscoveryServingAMF(*smf_context.SMContext) (*models.ProblemDetails, error)
}

type servingAMFRoute struct {
	profile models.Nrf_NFDisc_NFProfile
	prefix  string
}

// During handover preparation targetServingNfId does not replace the serving AMF.
func needsServingAMFDiscovery(sm *smf_context.SMContext, id string) bool {
	return id != "" && (id != sm.ServingNfId || id != sm.AMFProfile.NfInstanceId ||
		sm.CommunicationClientApiPrefix == "")
}

// Discovery writes the returned profile to its argument. Keep the live session
// untouched until the SMF accepts the update.
func resolveServingAMF(client servingAMFDiscovery, id string) (*servingAMFRoute, error) {
	candidate := &smf_context.SMContext{
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{ServingNfId: id},
	}
	pd, err := client.SendNFDiscoveryServingAMF(candidate)
	if err != nil {
		return nil, fmt.Errorf("discover serving AMF: %w", err)
	}
	if pd != nil {
		return nil, fmt.Errorf("serving AMF discovery failed: %d %s", pd.Status, pd.Cause)
	}
	if candidate.AMFProfile.NfInstanceId != id {
		return nil, fmt.Errorf("NRF returned a different AMF")
	}
	prefix := util.SearchNFServiceUri(&candidate.AMFProfile, models.Nrf_NFMgmt_ServiceName_NAMF_COMM)
	if prefix == "" {
		return nil, fmt.Errorf("no usable AMF communication API root")
	}
	return &servingAMFRoute{profile: candidate.AMFProfile, prefix: prefix}, nil
}

// Apply accepted fields under SMLock. The status callback and the Namf
// communication API root are distinct destinations (TS 29.502, 6.1.6.2.4).
func applyServingAMFUpdate(
	sm *smf_context.SMContext, data *models.Smf_PDUSess_SmContextUpdateData, route *servingAMFRoute,
) {
	if data == nil || sm.Smf_PDUSess_SmContextCreateData == nil {
		return
	}
	if route != nil {
		sm.ServingNfId = route.profile.NfInstanceId
		sm.AMFProfile = route.profile
		sm.CommunicationClientApiPrefix = route.prefix
	}
	if data.Guami != nil {
		sm.Guami = data.Guami
	}
	if data.ServingNetwork != nil {
		sm.ServingNetwork = data.ServingNetwork
	}
	if data.SmContextStatusUri != "" {
		sm.SmContextStatusUri = data.SmContextStatusUri
		sm.SmStatusNotifyUri = data.SmContextStatusUri
	}
}
