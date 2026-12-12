package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/chf/ConvCharging"
	"github.com/free5gc/openapi/models"
)

// ChargingResponse retains the presence of optional totalVolume fields in
// response order. The generated uint64 with omitempty loses explicit zeroes
// both during decode and when the SMF freezes the response for quota retries.
type ChargingResponse struct {
	Data               *models.Chf_ConvCharging_ChargingDataResponse
	TotalVolumePresent []bool
}

// Only Update needs the original field presence. Use the generated client's
// configuration and OpenAPI transport for the same authentication and metrics.
func postChargingUpdate(
	ctx context.Context, cfg *ConvCharging.Configuration, ref string, body *models.Chf_ConvCharging_ChargingDataRequest,
) (*ChargingResponse, error) {
	headers := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json, application/problem+json",
	}
	req, err := openapi.PrepareRequest(ctx, cfg, cfg.BasePath()+"/chargingdata/"+ref+"/update",
		http.MethodPost, body, headers, nil, nil, "", "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := openapi.CallAPI(cfg, req)
	if err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(resp.Body)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if resp.StatusCode != http.StatusOK {
		return nil, openapi.GenericOpenAPIError{RawBody: data, ErrorStatus: resp.StatusCode}
	}

	var model *models.Chf_ConvCharging_ChargingDataResponse
	if err = openapi.Deserialize(&model, data, resp.Header.Get("Content-Type")); err != nil {
		return nil, err
	}
	if model == nil {
		return nil, fmt.Errorf("charging update returned no response body")
	}
	// TS 32.291 Table 6.1.6.2.1.11-1: each type of unit is optional.
	var wire struct {
		Units []struct {
			Grant map[string]json.RawMessage `json:"grantedUnit"`
		} `json:"multipleUnitInformation"`
	}
	if err = json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	if len(wire.Units) != len(model.MultipleUnitInformation) {
		return nil, fmt.Errorf("inconsistent charging unit count")
	}
	present := make([]bool, len(wire.Units))
	for i, unit := range wire.Units {
		if len(unit.Grant) == 0 {
			// free5GC CHF sends {} with QUOTA_EXHAUSTED for a final zero
			// grant. Let the existing no-credit fallback handle that case.
			model.MultipleUnitInformation[i].GrantedUnit = nil
			continue
		}
		raw, ok := unit.Grant["totalVolume"]
		present[i] = ok && string(raw) != "null"
	}
	return &ChargingResponse{Data: model, TotalVolumePresent: present}, nil
}
