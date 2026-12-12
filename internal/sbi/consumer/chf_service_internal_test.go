package consumer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/chf/ConvCharging"
	"github.com/free5gc/openapi/models"
	smf_context "github.com/free5gc/smf/internal/context"
)

func TestChargingRequestPreparationReusesOriginalRequest(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requestType smf_context.RequestType
	}{
		{name: "update", requestType: smf_context.CHARGING_UPDATE},
		{name: "release", requestType: smf_context.CHARGING_RELEASE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewConsumer(&nupfTestApp{smfContext: &smf_context.SMFContext{NfInstanceID: "original-smf"}})
			require.NoError(t, err)
			sm := &smf_context.SMContext{
				ChargingDataRef: "original-ref",
				ChargingID:      42,
				Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
					Supi: "imsi-208930000001226", SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
				},
			}
			usage := []models.Chf_ConvCharging_MultipleUnitUsage{{
				RatingGroup: 10, UPFID: "upf-a",
				UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{{TotalVolume: 40}},
			}}
			request, ref, err := c.prepareConvergedChargingRequest(sm, tc.requestType, usage)
			require.NoError(t, err)
			require.Equal(t, "original-ref", ref)
			require.Equal(t, int32(1), request.InvocationSequenceNumber)
			require.False(t, request.RetransmissionIndicator)
			require.Equal(t, int32(1), request.MultipleUnitUsage[0].UsedUnitContainer[0].LocalSequenceNumber)
			require.Zero(t, usage[0].UsedUnitContainer[0].LocalSequenceNumber, "the caller's usage is not modified")
			original, err := json.Marshal(request)
			require.NoError(t, err)

			// All of these values were inputs to the first request. Preparing the same
			// pending operation must ignore their new values and preserve its identity.
			sm.ChargingDataRef = "changed-ref"
			sm.Supi = "imsi-changed"
			sm.SNssai.Sd = "ffffff"
			usage[0].UsedUnitContainer[0].TotalVolume = 999
			request.InvocationSequenceNumber = 99
			request.NfConsumerIdentification.NFName = "changed-smf"
			request, ref, err = c.prepareConvergedChargingRequest(sm, tc.requestType, usage)
			require.NoError(t, err)
			require.Equal(t, "original-ref", ref)
			require.True(t, request.RetransmissionIndicator)
			// Only the outgoing retransmission marker may differ from the frozen identity.
			request.RetransmissionIndicator = false
			replayed, err := json.Marshal(request)
			require.NoError(t, err)
			require.JSONEq(t, string(original), string(replayed), "the full pending request must remain fixed")
			_, frozen, err := sm.PendingChargingRequest(tc.requestType)
			require.NoError(t, err)
			require.NotNil(t, frozen)
			require.False(t, frozen.RetransmissionIndicator, "retries must not mutate the stored snapshot")
			request, _, err = c.prepareConvergedChargingRequest(sm, tc.requestType, nil)
			require.NoError(t, err)
			require.True(t, request.RetransmissionIndicator, "every subsequent retry is marked")
			require.Equal(t, int32(2), sm.NextChargingSequenceNumber(), "reusing a request must not allocate another sequence")
			require.Equal(t, int32(1), request.MultipleUnitUsage[0].UsedUnitContainer[0].LocalSequenceNumber)
			require.Equal(t, int32(2), sm.NextUsedUnitSequenceNumber(), "a retransmission keeps its localSequenceNumber")
		})
	}
}

// TS 32.291 UsedUnitContainer.localSequenceNumber is mandatory: it starts from 1
// and increases by 1 for each Used Unit generation in the charging session.
func TestChargingUsedUnitLocalSequenceNumbers(t *testing.T) {
	c, err := NewConsumer(&nupfTestApp{smfContext: &smf_context.SMFContext{NfInstanceID: "smf"}})
	require.NoError(t, err)
	sm := &smf_context.SMContext{
		ChargingDataRef: "ref",
		Smf_PDUSess_SmContextCreateData: &models.Smf_PDUSess_SmContextCreateData{
			Supi: "imsi-208930000001226", SNssai: &models.Snssai{Sst: 1, Sd: "010203"},
		},
	}
	online := models.Chf_ConvCharging_QuotaManagementIndicator_ONLINE_CHARGING
	first := c.buildConvergedChargingRequest(sm, []models.Chf_ConvCharging_MultipleUnitUsage{
		{RatingGroup: 10, UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{
			{QuotaManagementIndicator: online, TotalVolume: 1}, {QuotaManagementIndicator: online, TotalVolume: 2},
		}},
		{RatingGroup: 20, UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{
			{QuotaManagementIndicator: online},
		}},
	})
	second := c.buildConvergedChargingRequest(sm, []models.Chf_ConvCharging_MultipleUnitUsage{
		{RatingGroup: 10, UsedUnitContainer: []models.Chf_ConvCharging_UsedUnitContainer{
			{QuotaManagementIndicator: online},
		}},
	})
	var got []int32
	for _, request := range []*models.Chf_ConvCharging_ChargingDataRequest{first, second} {
		for _, usage := range request.MultipleUnitUsage {
			for _, container := range usage.UsedUnitContainer {
				got = append(got, container.LocalSequenceNumber)
			}
		}
	}
	require.Equal(t, []int32{1, 2, 3, 4}, got)
	body, err := json.Marshal(second)
	require.NoError(t, err)
	require.Contains(t, string(body), `"localSequenceNumber":4`)
}

func TestChargingUpdateResponseHandling(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"preserve HTTP status", http.StatusTooManyRequests, `{"status":400,"cause":"OVERLOAD","detail":"retry later"}`},
		{"reject null response", http.StatusOK, "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, writeErr := w.Write([]byte(tc.body))
				if writeErr != nil {
					t.Error(writeErr)
				}
			}))
			defer server.Close()
			cfg := ConvCharging.NewConfiguration()
			cfg.SetBasePath(server.URL)
			cfg.SetHTTPClient(server.Client())
			rsp, err := postChargingUpdate(t.Context(), cfg, "test", &models.Chf_ConvCharging_ChargingDataRequest{})
			require.Nil(t, rsp)
			if tc.status == http.StatusOK {
				require.ErrorContains(t, err, "no response body")
				return
			}
			var apiErr openapi.GenericOpenAPIError
			require.ErrorAs(t, err, &apiErr)
			problem := chargingHTTPProblem(apiErr)
			require.Equal(t, int32(tc.status), problem.Status)
			require.Equal(t, "OVERLOAD", problem.Cause)
			require.Equal(t, "retry later", problem.Detail)
		})
	}
}
