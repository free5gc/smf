package consumer

import (
	"encoding/json"
	"math"
	"net"
	"net/http"
	"testing"

	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/util/idgenerator"
)

// The AMF gives the SMF the PEI and the GPSI of the UE. The SM policy create for the PCF must have the PEI
// (TS 29.512 clause 4.2.2.2) and can have the GPSI. The CHF gets both as user information.
func TestUeIdentitiesReachPcfAndChf(t *testing.T) {
	const pcf, gpsi, pei = "http://127.0.0.7:8000", "msisdn-0900000000", "imeisv-1110000000000000"
	c, err := NewConsumer(&nupfTestApp{smfContext: &smf_context.SMFContext{}})
	require.NoError(t, err)
	previous := smf_context.TeidGenerator
	smf_context.TeidGenerator = idgenerator.NewGenerator(1, math.MaxUint32)
	t.Cleanup(func() { smf_context.TeidGenerator = previous })
	sm := smf_context.NewSMContext("imsi-208930000000001", 10)
	t.Cleanup(func() { smf_context.RemoveSMContext(sm.Ref) })
	sm.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
		Supi: "imsi-208930000000001", Gpsi: gpsi, Pei: pei, Dnn: "internet",
		SNssai: &models.Snssai{Sst: 1, Sd: "010203"}, ServingNetwork: &models.PlmnIdNid{Mcc: "208", Mnc: "93"},
	}
	sm.PDUAddress = net.IPv4(10, 60, 0, 1)
	sm.SelectedPCFProfile = models.Nrf_NFDisc_NFProfile{NfServices: []models.Nrf_NFDisc_NFService{{
		ServiceName:     models.Nrf_NFMgmt_ServiceName_NPCF_SMPOLICYCONTROL,
		NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
		Scheme:          models.UriScheme_HTTP,
		IpEndPoints:     []models.Nrf_NFMgmt_IpEndPoint{{Ipv4Address: "127.0.0.7", Port: 8000}},
	}}}

	var sent models.Pcf_SMPolCtrl_SmPolicyContextData
	openapi.InterceptInnerHttp2Client(t, false)
	gock.Flush()
	t.Cleanup(gock.Off)
	gock.New(pcf).Post("/npcf-smpolicycontrol/v1/sm-policies").
		AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
			return true, json.NewDecoder(req.Body).Decode(&sent)
		}).
		Reply(http.StatusCreated).
		AddHeader("Location", pcf+"/npcf-smpolicycontrol/v1/sm-policies/imsi-208930000000001-10").
		JSON(models.Pcf_SMPolCtrl_SmPolicyDecision{})
	_, _, err = c.SendSMPolicyAssociationCreate(sm)
	require.NoError(t, err)
	require.Equal(t, gpsi, sent.Gpsi)
	require.Equal(t, pei, sent.Pei)

	charging, _, err := c.prepareConvergedChargingRequest(sm, smf_context.CHARGING_INIT, nil)
	require.NoError(t, err)
	require.Equal(t, gpsi, charging.PDUSessionChargingInformation.UserInformation.ServedGPSI)
	require.Equal(t, pei, charging.PDUSessionChargingInformation.UserInformation.ServedPEI)
}
