package processor_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"

	nasie "github.com/free5gc/nas/ie"
	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/mediatype/multipart"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
	"github.com/free5gc/smf/pkg/factory"
)

// The 5GSM cause tells the UE why the PCF rejected its PDU session (TS 29.524 table 5.2.2.2-1).
func TestCreateSMContextWhenPCFRejects(t *testing.T) {
	const psi, pti = 10, 7
	for _, tc := range []struct {
		pcfStatus int32
		pcfCause  string
		cause5GSM uint8
		status    int
		smfCause  string
	}{
		{http.StatusBadRequest, "USER_UNKNOWN", nasie.Cause5GSM_UserAuthOrAuthorizationFailed, 403, "SUBSCRIPTION_DENIED"},
		{
			http.StatusForbidden, "POLICY_CONTEXT_DENIED",
			nasie.Cause5GSM_UserAuthOrAuthorizationFailed, 403, "SUBSCRIPTION_DENIED",
		},
		{http.StatusBadRequest, "ERROR_INITIAL_PARAMETERS", nasie.Cause5GSM_ReqRejected, 504, "NETWORK_FAILURE"},
		{
			http.StatusForbidden, "EXCEEDED_SLICE_DATA_RATE",
			nasie.Cause5GSM_InsufRsrcForSpecificSlice, 500, "INSUFFICIENT_RESOURCES_SLICE",
		},
		{http.StatusInternalServerError, "SYSTEM_FAILURE", nasie.Cause5GSM_NwFailure, 504, "NETWORK_FAILURE"},
	} {
		t.Run(tc.pcfCause, func(t *testing.T) {
			p := setupCreateTest(t, &acceptTestPFCPClient{})
			gock.New("http://127.0.0.7:8000"+factory.PcfSmpolicycontrolUriPrefix).Post("/sm-policies").
				Reply(int(tc.pcfStatus)).SetHeader("Content-Type", "application/problem+json").
				JSON(models.ProblemDetails{Status: tc.pcfStatus, Cause: tc.pcfCause})

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			plmn := &models.PlmnIdNid{Mcc: "208", Mnc: "93"}
			p.HandlePDUSessionSMContextCreate(c, models.PostSmContextsRequestBody{
				JsonData: &models.Smf_PDUSess_SmContextCreateData{
					Supi: acceptTestSupi, PduSessionId: psi, Dnn: "internet",
					SNssai: testConfig.Configuration.SNssaiInfo[0].SNssai,
					Guami:  &models.Guami{PlmnId: plmn}, ServingNetwork: plmn,
					AnType: models.AccessType_3_GPP_ACCESS,
				},
				BinaryDataN1SmMessage: &multipart.RelatedContent{
					Content: buildPDUSessionEstablishmentRequest(psi, pti, nasie.PDUSessType_IPv4),
				},
			}, nil)

			// The SMF removes the context in the background, and the next case sets up the SMF again.
			require.Eventually(t, func() bool { return smf_context.GetSMContextById(acceptTestSupi, psi) == nil },
				2*time.Second, time.Millisecond)

			require.Equal(t, tc.status, rec.Code)
			var rsp models.PostSmContextsResponse403
			require.NoError(t, openapi.Deserialize(&rsp, rec.Body.Bytes(), rec.Header().Get("Content-Type")))
			require.NotNil(t, rsp.JsonData)
			require.NotNil(t, rsp.JsonData.Error)
			require.Equal(t, tc.smfCause, rsp.JsonData.Error.Cause)
			require.NotNil(t, rsp.BinaryDataN1SmMessage)
			require.Equal(t, buildPDUSessionEstablishmentReject(psi, pti, tc.cause5GSM), rsp.BinaryDataN1SmMessage.Content)
		})
	}
}
