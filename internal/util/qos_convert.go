package util

import (
	"errors"
	"math/big"
	"strings"

	ngapie "github.com/free5gc/ngap/ie"
)

// bitRateUnits are the units of a BitRate (TS 29.571 5.5.2), in bits per second.
var bitRateUnits = map[string]int64{"bps": 1, "Kbps": 1e3, "Mbps": 1e6, "Gbps": 1e9, "Tbps": 1e12}

// bitRateIn returns bitrate in whole multiples of unit bits per second. Its value may have a fraction.
func bitRateIn(bitrate string, unit int64) (*big.Int, error) {
	fields := strings.Fields(bitrate)
	if len(fields) != 2 {
		return nil, errors.New("invalid bitrate format")
	}
	value, ok := new(big.Rat).SetString(fields[0])
	if !ok || value.Sign() < 0 {
		return nil, errors.New("invalid bitrate value")
	}
	factor, ok := bitRateUnits[fields[1]]
	if !ok {
		return nil, errors.New("invalid bitrate unit")
	}
	value.Mul(value, big.NewRat(factor, unit))
	return new(big.Int).Quo(value.Num(), value.Denom()), nil
}

func BitRateTokbps(bitrate string) (uint64, error) {
	if bitrate == "" {
		return 0, nil
	}
	kbps, err := bitRateIn(bitrate, 1000)
	if err != nil {
		return 0, err
	}
	if !kbps.IsUint64() {
		return 0, errors.New("bitrate exceeds uint64 range")
	}
	return kbps.Uint64(), nil
}

// StringToBitRate returns bitrate in bits per second. It returns 0 for a value without a unit, with another
// unit than those of a BitRate, below 0 or out of the range of the result.
func StringToBitRate(bitrate string) ngapie.BitRate {
	bps, err := bitRateIn(bitrate, 1)
	if err != nil || !bps.IsInt64() {
		return ngapie.BitRate{Value: 0}
	}
	return ngapie.BitRate{Value: bps.Int64()}
}
