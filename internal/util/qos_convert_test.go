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

func TestStringToBitRate(t *testing.T) {
	for bitrate, bps := range map[string]int64{
		"1000 bps": 1000, "64 Kbps": 64000, "2 Mbps": 2000000, "3 Gbps": 3000000000, "4 Tbps": 4000000000000,
		"64.000000 Kbps": 64000, "0.5 Mbps": 500000, "1.5 bps": 1,
		"": 0, "64": 0, "-1 Kbps": 0, "x Kbps": 0, "1 kbps": 0,
	} {
		t.Run(bitrate, func(t *testing.T) {
			if got := util.StringToBitRate(bitrate); got.Value != bps {
				t.Errorf("StringToBitRate(%q) = %d, expect %d", bitrate, got.Value, bps)
			}
		})
	}
}
