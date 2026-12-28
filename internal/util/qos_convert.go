package util

import (
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	ngapie "github.com/free5gc/ngap/ie"
)

func BitRateTokbps(bitrate string) (uint64, error) {
	return bitRateKbps(bitrate, false)
}

// TS 29.571 V17.11.0, Table 5.5.2-1: BitRate has decimal digits and a case-sensitive unit.
var bitRatePattern = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)? (bps|Kbps|Mbps|Gbps|Tbps)$`)

// PFCPBitRateKbps rounds MBR and GBR up to 40-bit kbps fields per TS 29.244
// V17.10.0, 8.2.8 and 8.2.9. Keep the existing NAS conversion separate.
func PFCPBitRateKbps(bitrate string) (uint64, error) {
	if bitrate != "" && !bitRatePattern.MatchString(bitrate) {
		return 0, errors.New("invalid bitrate format")
	}
	return bitRateKbps(bitrate, true)
}

func bitRateKbps(bitrate string, pfcp bool) (uint64, error) {
	if bitrate == "" {
		return 0, nil
	}
	fields := strings.Fields(bitrate)
	if len(fields) != 2 {
		return 0, errors.New("invalid bitrate format")
	}
	value, ok := new(big.Rat).SetString(fields[0])
	if !ok || value.Sign() < 0 {
		return 0, errors.New("invalid bitrate value")
	}
	switch fields[1] {
	case "bps":
		value.Quo(value, big.NewRat(1000, 1))
	case "Kbps":
	case "Mbps":
		value.Mul(value, big.NewRat(1000, 1))
	case "Gbps":
		value.Mul(value, big.NewRat(1000000, 1))
	case "Tbps":
		value.Mul(value, big.NewRat(1000000000, 1))
	default:
		return 0, errors.New("invalid bitrate unit")
	}
	kbps, remainder := new(big.Int).QuoRem(value.Num(), value.Denom(), new(big.Int))
	if pfcp {
		if remainder.Sign() != 0 {
			kbps.Add(kbps, big.NewInt(1))
		}
		if kbps.BitLen() > 40 {
			return 0, errors.New("bitrate exceeds 40 bits")
		}
	}
	if !kbps.IsUint64() {
		return 0, errors.New("bitrate exceeds uint64 range")
	}
	return kbps.Uint64(), nil
}

func BitRateTombps(bitrate string) uint16 {
	s := strings.Split(bitrate, " ")
	var mbps uint16

	var digit int

	if n, err := strconv.Atoi(s[0]); err != nil {
		return 0
	} else {
		digit = n
	}

	switch s[1] {
	case "bps":
		mbps = uint16(digit / 1000000)
	case "Kbps":
		mbps = uint16(digit / 1000)
	case "Mbps":
		mbps = uint16(digit * 1)
	case "Gbps":
		mbps = uint16(digit * 1000)
	case "Tbps":
		mbps = uint16(digit * 1000000)
	}
	return mbps
}

func StringToBitRate(bitrate string) ngapie.BitRate {
	s := strings.Split(bitrate, " ")

	var digit int

	if n, err := strconv.Atoi(s[0]); err != nil {
		return ngapie.BitRate{Value: 0}
	} else {
		digit = n
	}
	switch s[1] {
	case "bps":
		// no need to modify
	case "Kbps":
		digit = (digit * 1000)
	case "Mbps":
		digit = (digit * 1000000)
	case "Gbps":
		digit = (digit * 1000000000)
	case "Tbps":
		digit = (digit * 1000000000000)
	}

	return ngapie.BitRate{Value: int64(digit)}
}
