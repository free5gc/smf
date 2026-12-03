package util

import (
	"errors"
	"math/big"
	"strconv"
	"strings"

	ngapie "github.com/free5gc/ngap/ie"
)

func BitRateTokbps(bitrate string) (uint64, error) {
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
	kbps := new(big.Int).Quo(value.Num(), value.Denom())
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
