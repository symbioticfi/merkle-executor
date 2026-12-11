// Package parse holds protocol-neutral address and integer parsing.
package parse

import (
	"encoding/hex"
	"math/big"
	"strconv"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
)

func Uint256(s string) (*big.Int, error) {
	if s == "" {
		return nil, errors.New("empty uint256")
	}
	// Avoid big.Int's decimal scanner for the common machine-word range.
	// Explicit base ten rejects signs, base prefixes, whitespace and separators.
	if len(s) <= 20 {
		if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			return new(big.Int).SetUint64(n), nil
		}
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return nil, errors.New("uint256 must be an unsigned decimal string")
		}
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.BitLen() > 256 {
		return nil, errors.New("uint256 out of range")
	}
	return v, nil
}

func Address(s string) (common.Address, error) {
	if len(s) == 2+common.AddressLength*2 && (s[:2] == "0x" || s[:2] == "0X") {
		s = s[2:]
	}
	var v common.Address
	if len(s) != len(v)*2 {
		return v, errors.New("invalid address")
	}
	if _, err := hex.Decode(v[:], []byte(s)); err != nil {
		return common.Address{}, errors.New("invalid address")
	}
	if v == (common.Address{}) {
		return v, errors.New("zero address")
	}
	return v, nil
}

// MaxInputIndex is the shared service bound for a sparse runtime input vector.
const MaxInputIndex = 4095

func InputIndex(index uint) error {
	if index > MaxInputIndex {
		return errors.Errorf("input index exceeds limit of %d", MaxInputIndex)
	}
	return nil
}
