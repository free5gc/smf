package util_test

import (
	"testing"

	"github.com/free5gc/smf/internal/util"
)

func TestBitRateToKbpsWithValidBpsBitRateShouldReturnValidKbpsBitRate(t *testing.T) {
	bitrate := "1000 bps"
	correctBitRateKbps := uint64(1)

	bitrateKbps, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should be nil since act should work correctly.")
	if err != nil {
		t.Errorf("Error: err should be nil but it returns %s", err)
	}
	t.Log("Check: convert should act correctly.")
	if bitrateKbps != correctBitRateKbps {
		t.Errorf("Error: bitrate convert failed. Expect: %d. Actually: %d", correctBitRateKbps, bitrateKbps)
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsWithValidKbpsBitRateShouldReturnValidKbpsBitRate(t *testing.T) {
	bitrate := "1000 Kbps"
	correctBitRateKbps := uint64(1000)

	bitrateKbps, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should be nil since act should work correctly.")
	if err != nil {
		t.Errorf("Error: err should be nil but it returns %s", err)
	}
	t.Log("Check: convert should act correctly.")
	if bitrateKbps != correctBitRateKbps {
		t.Errorf("Error: bitrate convert failed. Expect: %d. Actually: %d", correctBitRateKbps, bitrateKbps)
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsWithValidMbpsBitRateShouldReturnValidKbpsBitRate(t *testing.T) {
	bitrate := "1000 Mbps"
	correctBitRateKbps := uint64(1000000)

	bitrateKbps, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should be nil since act should work correctly.")
	if err != nil {
		t.Errorf("Error: err should be nil but it returns %s", err)
	}
	t.Log("Check: convert should act correctly.")
	if bitrateKbps != correctBitRateKbps {
		t.Errorf("Error: bitrate convert failed. Expect: %d. Actually: %d", correctBitRateKbps, bitrateKbps)
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsWithValidGbpsBitRateShouldReturnValidKbpsBitRate(t *testing.T) {
	bitrate := "1000 Gbps"
	correctBitRateKbps := uint64(1000000000)

	bitrateKbps, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should be nil since act should work correctly.")
	if err != nil {
		t.Errorf("Error: err should be nil but it returns %s", err)
	}
	t.Log("Check: convert should act correctly.")
	if bitrateKbps != correctBitRateKbps {
		t.Errorf("Error: bitrate convert failed. Expect: %d. Actually: %d", correctBitRateKbps, bitrateKbps)
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsWithValidTbpsBitRateShouldReturnValidKbpsBitRate(t *testing.T) {
	bitrate := "1000 Tbps"
	correctBitRateKbps := uint64(1000000000000)

	bitrateKbps, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should be nil since act should work correctly.")
	if err != nil {
		t.Errorf("Error: err should be nil but it returns %s", err)
	}
	t.Log("Check: convert should act correctly.")
	if bitrateKbps != correctBitRateKbps {
		t.Errorf("Error: bitrate convert failed. Expect: %d. Actually: %d", correctBitRateKbps, bitrateKbps)
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsWithInvalidBitRateShouldReturnError(t *testing.T) {
	bitrate := "1000" // The unit is absent. It should raise error for `BitRateToKbps`.

	_, err := util.BitRateTokbps(bitrate)

	t.Log("Check: err should not be nil.")
	if err == nil {
		t.Error("Error: err should not be nil.")
	}
	t.Log("Passed.")
}

func TestBitRateToKbpsPreservesFractionBeforeScaling(t *testing.T) {
	for input, expected := range map[string]uint64{
		"1000.000000 Kbps": 1000,
		"2.5 Mbps":         2500,
		"1.001 Mbps":       1001,
		"0.125 Gbps":       125000,
		"999 bps":          0,
	} {
		t.Run(input, func(t *testing.T) {
			actual, err := util.BitRateTokbps(input)
			if err != nil || actual != expected {
				t.Fatalf("BitRateTokbps(%q) = %d, %v; want %d", input, actual, err, expected)
			}
		})
	}
	for _, input := range []string{"-1 Mbps", "NaN Mbps", "Inf Mbps", "1 invalid", "18446744073709551616 Kbps"} {
		t.Run(input, func(t *testing.T) {
			if actual, err := util.BitRateTokbps(input); err == nil {
				t.Fatalf("BitRateTokbps(%q) = %d without an error", input, actual)
			}
		})
	}
}

// TS 29.571 V17.11.0 Table 5.5.2-1 and TS 29.244 V17.10.0, 8.2.8 and 8.2.9.
func TestPFCPBitRate(t *testing.T) {
	for input, want := range map[string]uint64{
		"1.5 Mbps": 1500, "1501 bps": 2, "0.125 Gbps": 125000, "0.001 bps": 1,
		"1.000000000000000001 Kbps": 2, "0.000000001 Tbps": 1, "0 bps": 0, "1099511627775 Kbps": 1099511627775,
	} {
		got, err := util.PFCPBitRateKbps(input)
		if err != nil || got != want {
			t.Errorf("%q: got %d, %v, want %d", input, got, err, want)
		}
	}
	for _, input := range []string{
		"1 mbps", "1 Mbps extra", "-1 Mbps", "1e3 bps", "1. Kbps",
		"1099511627775.1 Kbps", "18446744073709551616 Kbps",
	} {
		if _, err := util.PFCPBitRateKbps(input); err == nil {
			t.Errorf("accepted %q", input)
		}
	}
}
