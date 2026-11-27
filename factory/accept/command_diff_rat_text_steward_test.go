package accept

import (
	"math/big"
	"testing"
)

func TestStewardRatText(t *testing.T) {
	cases := []struct {
		r    *big.Rat
		want string
	}{
		{new(big.Rat).SetInt64(0), "0"},
		{new(big.Rat).SetInt64(1), "1"},
		{new(big.Rat).SetInt64(-1), "-1"},
		{new(big.Rat).SetFloat64(1.5), "1.5"},
		{new(big.Rat).SetFloat64(1.0), "1"},
		{new(big.Rat).SetFloat64(1.23456789), "1.234568"},
		{new(big.Rat).SetFloat64(1.234567), "1.234567"},
		{new(big.Rat).SetFloat64(0.000001), "0.000001"},
		{new(big.Rat).SetFloat64(0.0000001), "0"},
		{new(big.Rat).SetFloat64(-0.5), "-0.5"},
	}
	for _, c := range cases {
		got := ratText(c.r)
		if got != c.want {
			t.Errorf("ratText(%v) = %q, want %q", c.r, got, c.want)
		}
	}
}
