package factory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestChargingRetryBudget(t *testing.T) {
	var nilConfig *Config
	require.Equal(t, 70*time.Second, nilConfig.GetChargingRetryBudget())
	cfg := &Config{Configuration: &Configuration{}}
	require.Equal(t, DefaultChargingRetryBudget, cfg.GetChargingRetryBudget())

	var parsed Configuration
	require.NoError(t, yaml.Unmarshal([]byte("charging:\n  retryBudget: 90s\n"), &parsed))
	require.Equal(t, 90*time.Second, *parsed.Charging.RetryBudget)
	require.NoError(t, parsed.Charging.validate())
	cfg.Configuration = &parsed
	require.Equal(t, 90*time.Second, cfg.GetChargingRetryBudget())

	// A bare number is nanoseconds in yaml.v2; reject it with a unit hint.
	require.NoError(t, yaml.Unmarshal([]byte("charging:\n  retryBudget: 70\n"), &parsed))
	err := parsed.Charging.validate()
	require.ErrorContains(t, err, "write it with a unit")
	tooLong := 20 * time.Minute
	require.Error(t, (&Charging{RetryBudget: &tooLong}).validate())
}
