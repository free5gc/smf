package consumer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/free5gc/openapi/models"
)

// The generated Nchf client decodes quotaHoldingTime into an int32, losing
// the distinction between omitted and explicit zero. Only when a nonzero
// default is configured, capture the successful response as the client reads it.
// Keep the buffer local to the invocation because the client is shared.
type quotaHoldingTimeKey struct{}

type quotaHoldingTimeTransport struct {
	http.RoundTripper
}

func (t quotaHoldingTimeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.RoundTripper.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if buf, ok := req.Context().Value(quotaHoldingTimeKey{}).(*bytes.Buffer); ok &&
		(resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated) {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, buf), resp.Body}
	}
	return resp, nil
}

// TS 32.291 Table 6.1.6.2.1.8-1: an explicit zero always disables QHT.
func applyQuotaHoldingTimeDefault(
	body []byte, units []models.Chf_ConvCharging_MultipleUnitInformation, seconds int32,
) error {
	var fields struct {
		Units []struct {
			HoldingTime json.RawMessage `json:"quotaHoldingTime"`
		} `json:"multipleUnitInformation"`
	}
	if err := json.Unmarshal(body, &fields); err != nil {
		return fmt.Errorf("decode CHF quota holding times: %w", err)
	}
	if len(fields.Units) != len(units) {
		return fmt.Errorf("inconsistent CHF multipleUnitInformation length")
	}
	for i, unit := range fields.Units {
		if unit.HoldingTime == nil {
			units[i].QuotaHoldingTime = seconds
		}
	}
	return nil
}
