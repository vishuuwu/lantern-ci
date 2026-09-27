package v1alpha1

import (
	"fmt"
	"math/big"
	"strings"
)

// quantitySuffixes maps Kubernetes-style size suffixes to their multiplier.
// Binary (Ki, Mi, ...) and decimal (k, M, ...) forms are both accepted.
var quantitySuffixes = []struct {
	suffix string
	mult   int64
}{
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50}, {"Ei", 1 << 60},
	{"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15}, {"E", 1e18},
}

// ParseBytes parses a byte quantity such as "512Mi", "40Gi", "1.5G" or
// "1048576". Negative values and values overflowing int64 are rejected.
func ParseBytes(s string) (int64, error) {
	in := strings.TrimSpace(s)
	if in == "" {
		return 0, fmt.Errorf("empty quantity")
	}
	num, mult := in, int64(1)
	for _, q := range quantitySuffixes {
		if strings.HasSuffix(in, q.suffix) {
			num, mult = strings.TrimSuffix(in, q.suffix), q.mult
			break
		}
	}
	// Reject forms big.Rat would otherwise accept ("1/2", "0x10", "1e3").
	if num == "" || strings.Trim(num, "0123456789.") != "" || strings.Count(num, ".") > 1 {
		return 0, fmt.Errorf("invalid quantity %q: want a number with an optional suffix like Mi, Gi or G", s)
	}
	r, ok := new(big.Rat).SetString(num)
	if !ok {
		return 0, fmt.Errorf("invalid quantity %q", s)
	}
	r.Mul(r, new(big.Rat).SetInt64(mult))
	// Round up: a fractional byte still needs a whole byte.
	n := new(big.Int).Quo(r.Num(), r.Denom())
	if new(big.Rat).SetInt(n).Cmp(r) < 0 {
		n.Add(n, big.NewInt(1))
	}
	if !n.IsInt64() {
		return 0, fmt.Errorf("quantity %q overflows", s)
	}
	return n.Int64(), nil
}
