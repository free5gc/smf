package processor

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

type servingAMFStub struct {
	requested string
	profile   models.Nrf_NFDisc_NFProfile
	problem   *models.ProblemDetails
	err       error
}

func (s *servingAMFStub) SendNFDiscoveryServingAMF(sm *smf_context.SMContext) (*models.ProblemDetails, error) {
	s.requested = sm.ServingNfId
	sm.AMFProfile = s.profile
	return s.problem, s.err
}

func oldServingAMFContext() *smf_context.SMContext {
	return &smf_context.SMContext{
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			ServingNfId: "old", SmContextStatusUri: "http://old/status",
			Guami: &models.Guami{AmfId: "000001"}, ServingNetwork: &models.PlmnIdNid{Mcc: "208", Mnc: "93"},
		},
		AMFProfile:                   models.Nrf_NFDisc_NFProfile{NfInstanceId: "old"},
		CommunicationClientApiPrefix: "http://old",
		SmStatusNotifyUri:            "http://old/status",
	}
}

func TestServingAMFRelocation(t *testing.T) {
	sm := oldServingAMFContext()
	data := &models.Smf_PDUSess_SmContextUpdateData{
		ServingNfId: "new", SmContextStatusUri: "http://new/status",
		Guami: &models.Guami{AmfId: "000002"}, ServingNetwork: &models.PlmnIdNid{Mcc: "208", Mnc: "94"},
	}
	client := &servingAMFStub{profile: models.Nrf_NFDisc_NFProfile{
		NfInstanceId: "new",
		NfServices: []models.Nrf_NFDisc_NFService{{
			ServiceName:     models.Nrf_NFMgmt_ServiceName_NAMF_COMM,
			NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
			Scheme:          models.UriScheme_HTTP,
			IpEndPoints:     []models.Nrf_NFMgmt_IpEndPoint{{Ipv4Address: "10.0.0.2", Port: 8000}},
		}},
	}}
	require.True(t, needsServingAMFDiscovery(sm, data.ServingNfId))
	route, err := resolveServingAMF(client, data.ServingNfId)
	require.NoError(t, err)
	require.Equal(t, "new", client.requested)
	require.Equal(t, "old", sm.ServingNfId)
	require.Equal(t, "http://old", sm.CommunicationClientApiPrefix)

	applyServingAMFUpdate(sm, data, route)
	require.Equal(t, "new", sm.ServingNfId)
	require.Equal(t, client.profile, sm.AMFProfile)
	require.Equal(t, "http://10.0.0.2:8000", sm.CommunicationClientApiPrefix)
	require.Equal(t, data.Guami, sm.Guami)
	require.Equal(t, data.ServingNetwork, sm.ServingNetwork)
	require.Equal(t, data.SmContextStatusUri, sm.SmContextStatusUri)
	require.Equal(t, data.SmContextStatusUri, sm.SmStatusNotifyUri)
}

func TestServingAMFDiscoveryFailure(t *testing.T) {
	for name, client := range map[string]*servingAMFStub{
		"transport":       {err: errors.New("unavailable")},
		"problem":         {problem: &models.ProblemDetails{Status: 503}},
		"wrong instance":  {profile: models.Nrf_NFDisc_NFProfile{NfInstanceId: "other"}},
		"missing service": {profile: models.Nrf_NFDisc_NFProfile{NfInstanceId: "new"}},
	} {
		t.Run(name, func(t *testing.T) {
			route, err := resolveServingAMF(client, "new")
			require.Error(t, err)
			require.Nil(t, route)
		})
	}
}

func TestServingAMFPartialUpdate(t *testing.T) {
	sm := oldServingAMFContext()
	data := &models.Smf_PDUSess_SmContextUpdateData{TargetServingNfId: "new"}
	require.False(t, needsServingAMFDiscovery(sm, data.ServingNfId))
	applyServingAMFUpdate(sm, data, nil)
	require.Equal(t, "old", sm.ServingNfId)
	require.Equal(t, "http://old/status", sm.SmStatusNotifyUri)

	applyServingAMFUpdate(sm, &models.Smf_PDUSess_SmContextUpdateData{SmContextStatusUri: "http://old/new-status"}, nil)
	require.Equal(t, "http://old/new-status", sm.SmStatusNotifyUri)
	require.Equal(t, sm.SmStatusNotifyUri, sm.SmContextStatusUri)
	require.Equal(t, "000001", sm.Guami.AmfId)
	require.Equal(t, "93", sm.ServingNetwork.Mnc)
	require.False(t, needsServingAMFDiscovery(sm, "old"))
	sm.CommunicationClientApiPrefix = ""
	require.True(t, needsServingAMFDiscovery(sm, "old"))
	sm.CommunicationClientApiPrefix = "http://old"
	sm.AMFProfile.NfInstanceId = "stale"
	require.True(t, needsServingAMFDiscovery(sm, "old"))
}
