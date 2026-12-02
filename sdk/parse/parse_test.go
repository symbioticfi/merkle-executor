package parse

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

func TestUint256(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"0", "42", new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).String()} {
		if _, err := Uint256(value); err != nil {
			t.Fatal(err)
		}
	}
	for _, value := range []string{"", "-1", "+1", "0x1", "1.0", "1e18", " 1", new(big.Int).Lsh(big.NewInt(1), 256).String()} {
		if _, err := Uint256(value); err == nil {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestDecimalFastPathBoundaries(t *testing.T) {
	for _, s := range []string{"00", "000000000000000000001", "18446744073709551615", "18446744073709551616", "340282366920938463463374607431768211455"} {
		got, err := Uint256(s)
		want, _ := new(big.Int).SetString(s, 10)
		if err != nil || got.Cmp(want) != 0 {
			t.Errorf("Uint256(%q) = %v, %v, want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"1_000", "00x12", "1 ", "01\n", "٠", "+18446744073709551616"} {
		if _, err := Uint256(s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
}

func TestAddressRepresentations(t *testing.T) {
	const hex = "fF00Ee00Dd00Cc00Bb00Aa009900880077006600"
	for _, s := range []string{hex, "0X" + hex, "0x" + hex} {
		got, err := Address(s)
		if err != nil || got != common.HexToAddress(hex) {
			t.Errorf("Address(%q) = %v, %v", s, got, err)
		}
	}
	for _, s := range []string{"", "0x1", hex + "0", hex[:39] + "z", "0x0000000000000000000000000000000000000000"} {
		got, err := Address(s)
		if err == nil || got != (common.Address{}) {
			t.Errorf("Address(%q) = %v, %v", s, got, err)
		}
	}
}
