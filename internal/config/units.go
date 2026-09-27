package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// MarshalJSON renders the duration in its shortest Go form ("15m", "1h30m").
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(FormatDuration(d.Duration))
}

// UnmarshalJSON accepts a Go duration string such as "90s" or "1h30m".
// JSON null leaves the value unchanged (zero means "use the default").
func (d *Duration) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string such as \"15m\", got %s", b)
	}
	v, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = v
	return nil
}

// FormatDuration is time.Duration.String without the redundant zero units
// ("1h0m0s" becomes "1h", "15m0s" becomes "15m").
func FormatDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

var byteUnits = []struct {
	suffix string
	mult   float64
}{
	// Longest suffixes first so "Gi" is not read as "G" followed by junk.
	{"Ki", 1 << 10}, {"Mi", 1 << 20}, {"Gi", 1 << 30}, {"Ti", 1 << 40}, {"Pi", 1 << 50},
	{"k", 1e3}, {"K", 1e3}, {"M", 1e6}, {"G", 1e9}, {"T", 1e12}, {"P", 1e15},
}

// ParseBytes parses a Kubernetes-style quantity: a plain byte count ("1024"),
// a binary suffix ("512Mi", "10Gi") or a decimal suffix ("20G"). Fractions are
// allowed ("1.5Gi") and rounded down to whole bytes.
func ParseBytes(s string) (int64, error) {
	in := strings.TrimSpace(s)
	if in == "" {
		return 0, errors.New("empty size")
	}
	num, mult := in, 1.0
	for _, u := range byteUnits {
		if strings.HasSuffix(in, u.suffix) {
			num, mult = strings.TrimSpace(in[:len(in)-len(u.suffix)]), u.mult
			break
		}
	}
	if mult == 1 {
		// A plain integer keeps full int64 precision.
		if n, err := strconv.ParseInt(num, 10, 64); err == nil {
			if n < 0 {
				return 0, fmt.Errorf("size %q must not be negative", s)
			}
			return n, nil
		}
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("invalid size %q: want a number with an optional unit (Ki, Mi, Gi, Ti, K, M, G, T), e.g. \"10Gi\"", s)
	}
	if f < 0 {
		return 0, fmt.Errorf("size %q must not be negative", s)
	}
	v := f * mult
	if v >= math.MaxInt64 {
		return 0, fmt.Errorf("size %q is too large", s)
	}
	return int64(v), nil
}

// FormatBytes renders n with the largest binary unit not exceeding it:
// exact multiples print as integers ("10Gi"), others with up to two
// decimals ("1.5Gi"). It is meant for humans; ParseBytes accepts the result.
func FormatBytes(n int64) string {
	units := []string{"Pi", "Ti", "Gi", "Mi", "Ki"}
	abs := n
	if abs < 0 {
		abs = -abs
	}
	for i, u := range units {
		m := int64(1) << (10 * (len(units) - i))
		if abs < m {
			continue
		}
		if n%m == 0 {
			return strconv.FormatInt(n/m, 10) + u
		}
		return strconv.FormatFloat(math.Round(float64(n)/float64(m)*100)/100, 'f', -1, 64) + u
	}
	return strconv.FormatInt(n, 10)
}
