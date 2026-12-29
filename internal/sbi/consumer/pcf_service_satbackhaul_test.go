package consumer_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

func TestSendSMPolicyAssociationCreateSatelliteBackhaulCategory(t *testing.T) {
	testCases := []struct {
		name string
		cat  models.SatelliteBackhaulCategory
	}{
		{"geo backhaul is reported", models.SatelliteBackhaulCategory_GEO},
		{"non-satellite is reported", models.SatelliteBackhaulCategory_NON_SATELLITE},
		{"unknown category is omitted", ""},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			c := newAniTestConsumer(t)
			openapi.InterceptInnerHttp2Client(t, false)
			gock.Flush()
			t.Cleanup(gock.Off)

			var got models.Pcf_SMPolCtrl_SmPolicyContextData
			gock.New(aniTestPcfURL+factory.PcfSmpolicycontrolUriPrefix).Post("/sm-policies").
				AddMatcher(func(req *http.Request, _ *gock.Request) (bool, error) {
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return false, err
					}
					return true, json.Unmarshal(raw, &got)
				}).
				Reply(http.StatusCreated).
				SetHeader("Location", aniTestPcfURL+factory.PcfSmpolicycontrolUriPrefix+"/sm-policies/"+aniTestSmPolicyID).
				JSON(models.Pcf_SMPolCtrl_SmPolicyDecision{})

			smContext := smf_context.NewSMContext("imsi-208930000001241", 10)
			t.Cleanup(func() { smf_context.RemoveSMContext(smContext.Ref) })
			smContext.Smf_PDUSess_SmContextCreateData = &models.Smf_PDUSess_SmContextCreateData{
				SatelliteBackhaulCat: tc.cat,
				ServingNetwork:       &models.PlmnIdNid{Mcc: "208", Mnc: "93"},
			}
			smContext.SelectedPCFProfile = aniTestPcfProfile
			smContext.PDUAddress = net.ParseIP("10.60.0.1")

			_, _, err := c.SendSMPolicyAssociationCreate(smContext)
			require.NoError(t, err)
			require.True(t, gock.IsDone())
			require.Equal(t, tc.cat, got.SatBackhaulCategory)
		})
	}
}
