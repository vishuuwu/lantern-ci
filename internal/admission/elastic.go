package admission

import "time"

// MemAvailableProber is an optional HostProbe capability (internal/hostinfo)
// that reports live free memory the elastic ceiling can borrow.
type MemAvailableProber interface {
	MemAvailable() (int64, error)
}

// SliceLimiter applies memory.high/memory.max live to the CI slice's cgroup
// (internal/hostinfo.SliceLimiter). A nil Limiter means lanternd was not
// granted the privilege to write cgroupfs: the ceiling then stays pinned to
// the static floor, exactly like before this feature existed.
type SliceLimiter interface {
	SetLimits(high, max int64) error
}

// elasticParams are the resolved, defaulted elastic-ceiling settings.
type elasticParams struct {
	safetyMargin int64
	maxCeiling   int64
	interval     time.Duration
	highMaxSlack float64
}

const (
	defaultElasticInterval = 4 * time.Second
	// defaultHighMaxSlack is the midpoint of the SPEC's 10-15% band: how far
	// live memory.max sits above memory.high, so a job is throttled by
	// reclaim under memory.high well before it can hit memory.max and OOM.
	defaultHighMaxSlack = 0.125

	// Hysteresis: a recomputed ceiling only triggers a rewrite when it
	// differs from the live one by more than this, so ordinary MemAvailable
	// jitter does not rewrite memory.high on every tick.
	hysteresisPercent  = 0.05
	hysteresisAbsolute = 256 << 20
)

func newElasticParams(l Limits) elasticParams {
	p := elasticParams{
		safetyMargin: l.MemorySafetyMargin,
		maxCeiling:   l.MemoryMaxCeiling,
		interval:     l.MemoryCeilingInterval,
		highMaxSlack: defaultHighMaxSlack,
	}
	if p.maxCeiling < l.MemoryBudget {
		p.maxCeiling = l.MemoryBudget // disables growth rather than erroring
	}
	if p.interval <= 0 {
		p.interval = defaultElasticInterval
	}
	return p
}

// computeCeiling is CEILING = floor + max(0, live_free - safety_margin),
// clamped to [floor, maxCeiling]. floor is always the current admission
// floor (the static budget formula); maxCeiling is the absolute cap.
func computeCeiling(floor, memAvailable, safetyMargin, maxCeiling int64) int64 {
	if maxCeiling < floor {
		maxCeiling = floor
	}
	headroom := memAvailable - safetyMargin
	if headroom < 0 {
		headroom = 0
	}
	ceiling := floor + headroom
	if ceiling > maxCeiling {
		ceiling = maxCeiling
	}
	if ceiling < floor {
		ceiling = floor
	}
	return ceiling
}

// liveMax is the memory.max written alongside memory.high=ceiling: slack
// above it (10-15% per SPEC; see defaultHighMaxSlack), so reclaim under
// memory.high throttles a job before the hard limit ever kills it.
func liveMax(ceiling int64, slack float64) int64 {
	if slack <= 0 {
		slack = defaultHighMaxSlack
	}
	return ceiling + int64(float64(ceiling)*slack)
}

// crossedHysteresis reports whether next differs from cur by more than the
// hysteresis band.
func crossedHysteresis(cur, next int64) bool {
	if cur == next {
		return false
	}
	diff := next - cur
	if diff < 0 {
		diff = -diff
	}
	if diff >= hysteresisAbsolute {
		return true
	}
	if cur <= 0 {
		return true
	}
	return float64(diff)/float64(cur) > hysteresisPercent
}
