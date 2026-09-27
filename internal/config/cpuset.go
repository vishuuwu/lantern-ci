package config

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// maxCPUID bounds parsing so a typo like "0-4000000000" cannot allocate
// gigabytes; it is well above any kernel's NR_CPUS.
const maxCPUID = 1 << 14

// ParseCPUSet parses a Linux cpuset list ("4-15", "0,2,4-7") into sorted,
// de-duplicated CPU ids.
func ParseCPUSet(s string) ([]int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, fmt.Errorf("empty cpuset")
	}
	var cpus []int
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(strings.TrimSpace(lo))
		if err != nil || a < 0 {
			return nil, fmt.Errorf("invalid cpuset %q: bad cpu %q", s, part)
		}
		b := a
		if isRange {
			b, err = strconv.Atoi(strings.TrimSpace(hi))
			if err != nil || b < a {
				return nil, fmt.Errorf("invalid cpuset %q: bad range %q", s, part)
			}
		}
		if b >= maxCPUID {
			return nil, fmt.Errorf("invalid cpuset %q: cpu %d out of range", s, b)
		}
		for c := a; c <= b; c++ {
			cpus = append(cpus, c)
		}
	}
	slices.Sort(cpus)
	return slices.Compact(cpus), nil
}

// FormatCPUSet renders CPU ids in canonical cpuset list form ("0-3,8").
func FormatCPUSet(cpus []int) string {
	cpus = slices.Compact(slices.Sorted(slices.Values(cpus)))
	var b strings.Builder
	for i := 0; i < len(cpus); {
		j := i
		for j+1 < len(cpus) && cpus[j+1] == cpus[j]+1 {
			j++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(cpus[i]))
		if j > i {
			b.WriteByte('-')
			b.WriteString(strconv.Itoa(cpus[j]))
		}
		i = j + 1
	}
	return b.String()
}
