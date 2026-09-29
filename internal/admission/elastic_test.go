package admission

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestComputeCeiling(t *testing.T) {
	tests := []struct {
		name                                                string
		floor, memAvailable, safetyMargin, maxCeiling, want int64
	}{
		{"below the safety margin: no headroom", 4 * gi, 1 * gi, 2 * gi, 20 * gi, 4 * gi},
		{"exactly the margin: no headroom", 4 * gi, 2 * gi, 2 * gi, 20 * gi, 4 * gi},
		{"free memory above the margin grows the ceiling", 4 * gi, 10 * gi, 2 * gi, 20 * gi, 12 * gi},
		{"capped by the absolute max", 4 * gi, 100 * gi, 2 * gi, 12 * gi, 12 * gi},
		{"maxCeiling below the floor disables growth", 4 * gi, 50 * gi, 2 * gi, 3 * gi, 4 * gi},
		{"no free memory reading (0) never drops below the floor", 4 * gi, 0, 2 * gi, 20 * gi, 4 * gi},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := computeCeiling(tt.floor, tt.memAvailable, tt.safetyMargin, tt.maxCeiling)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestLiveMax(t *testing.T) {
	require.Equal(t, 8*gi+8*gi/8, liveMax(8*gi, 0.125))
	// A non-positive slack falls back to the package default (12.5%).
	require.Equal(t, liveMax(8*gi, defaultHighMaxSlack), liveMax(8*gi, 0))
	require.Greater(t, liveMax(8*gi, 0.125), int64(8*gi), "memory.max always sits above memory.high")
}

func TestCrossedHysteresis(t *testing.T) {
	tests := []struct {
		name      string
		cur, next int64
		want      bool
	}{
		{"unchanged", 10 * gi, 10 * gi, false},
		{"tiny growth under both thresholds", 10 * gi, 10*gi + 100<<20, false},
		{"crosses the absolute band", 10 * gi, 10*gi + 300<<20, true},
		{"crosses the percent band on a small floor", 1 * gi, 1*gi + 120<<20, true},
		{"shrink crosses the absolute band", 10 * gi, 10*gi - 300<<20, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, crossedHysteresis(tt.cur, tt.next))
		})
	}
}

// fakeElasticProbe adds MemAvailable to fakeProbe so it satisfies
// MemAvailableProber; tests that do not need it keep using *fakeProbe alone.
type fakeElasticProbe struct {
	*fakeProbe
	available int64
	availErr  error
}

func (f *fakeElasticProbe) MemAvailable() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.available, f.availErr
}

func (f *fakeElasticProbe) setAvailable(v int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.available = v
}

// fakeLimiter records every SetLimits call; errNext, once set, is returned
// exactly once (mirrors a transient failure) unless errAlways is set too.
type fakeLimiter struct {
	mu        sync.Mutex
	calls     int
	high, max int64
	err       error
}

func (l *fakeLimiter) SetLimits(high, max int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	l.high, l.max = high, max
	return l.err
}

func (l *fakeLimiter) setErr(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

func (l *fakeLimiter) snapshot() (calls int, high, max int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls, l.high, l.max
}

func elasticLimits() Limits {
	l := limits()
	l.MemoryBudget = 4 * gi
	l.MemorySafetyMargin = 2 * gi
	l.MemoryMaxCeiling = 20 * gi
	l.MemoryCeilingInterval = time.Hour // tests tick manually unless stated
	return l
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTickElasticGrowsAndWritesLimiter(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{}
	a, err := New(elasticLimits(), probe, lim, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()

	require.Equal(t, int64(12*gi), a.liveBudget()) // 4Gi floor + (10Gi - 2Gi margin)
	calls, high, max := lim.snapshot()
	require.Equal(t, 1, calls)
	require.Equal(t, int64(12*gi), high)
	require.Equal(t, liveMax(12*gi, defaultHighMaxSlack), max)

	snap := a.Snapshot()
	require.Equal(t, int64(4*gi), snap.MemoryFloor)
	require.Equal(t, int64(12*gi), snap.MemoryCeiling)
	require.Equal(t, int64(12*gi), snap.MemoryBudget)
	require.Equal(t, int64(20*gi), snap.MemoryCeilingMax)
}

func TestTickElasticSkipsWithinHysteresis(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{}
	a, err := New(elasticLimits(), probe, lim, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()
	calls, _, _ := lim.snapshot()
	require.Equal(t, 1, calls)

	// A tiny fluctuation in free memory must not rewrite the cgroup.
	probe.setAvailable(10*gi + 10<<20)
	a.tickElastic()
	calls, _, _ = lim.snapshot()
	require.Equal(t, 1, calls, "small fluctuations stay within the hysteresis band")
}

// TestElasticCeilingRevertsFast proves the ceiling shrinks back toward the
// floor within one recompute after simulated free memory drops, so CI never
// keeps squatting on memory another service now needs.
func TestElasticCeilingRevertsFast(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{}
	l := elasticLimits()
	l.MemoryCeilingInterval = 5 * time.Millisecond
	a, err := New(l, probe, lim, Options{WakeInterval: time.Hour}, discardLog())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	require.Eventually(t, func() bool {
		return a.liveBudget() > int64(4*gi)
	}, time.Second, time.Millisecond, "ceiling should grow while memory is free")

	// Another service now wants the memory the host had free.
	probe.setAvailable(0)

	require.Eventually(t, func() bool {
		return a.liveBudget() == int64(4*gi)
	}, 200*time.Millisecond, time.Millisecond, "ceiling should revert to the floor within about one tick")
}

func TestTickElasticNoErrNotExistDoesNotDegrade(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{err: errSliceNotCreatedYet}
	a, err := New(elasticLimits(), probe, lim, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()

	require.Equal(t, int64(12*gi), a.liveBudget(), "no jobs running yet is not a permission failure")
	require.False(t, a.degraded)
}

func TestTickElasticPermissionErrorDegradesToFloor(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{err: errors.New("open memory.high: permission denied")}
	a, err := New(elasticLimits(), probe, lim, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()
	require.Equal(t, int64(4*gi), a.liveBudget())
	require.True(t, a.degraded)

	calls, _, _ := lim.snapshot()
	// Memory is still free, but a degraded limiter must never be retried:
	// admission degrades permanently to the static floor for this run.
	probe.setAvailable(50 * gi)
	a.tickElastic()
	require.Equal(t, int64(4*gi), a.liveBudget())
	again, _, _ := lim.snapshot()
	require.Equal(t, calls, again, "a degraded limiter is not called again")
}

func TestTickElasticNilLimiterNeverGrows(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 50 * gi}
	a, err := New(elasticLimits(), probe, nil, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()
	require.Equal(t, int64(4*gi), a.liveBudget(), "no limiter: today's static behavior")
}

func TestTickElasticProbeWithoutCapabilityNeverGrows(t *testing.T) {
	lim := &fakeLimiter{}
	a, err := New(elasticLimits(), healthyProbe(), lim, Options{}, discardLog())
	require.NoError(t, err)

	a.tickElastic()
	require.Equal(t, int64(4*gi), a.liveBudget())
	calls, _, _ := lim.snapshot()
	require.Zero(t, calls)
}

func TestTryAcquireUsesLiveCeilingNotFloor(t *testing.T) {
	probe := &fakeElasticProbe{fakeProbe: healthyProbe(), available: 10 * gi}
	lim := &fakeLimiter{}
	a, err := New(elasticLimits(), probe, lim, Options{}, discardLog())
	require.NoError(t, err)

	big := profile(8) // exceeds the 4Gi floor
	_, dec := a.TryAcquire("repo", big, 0)
	require.False(t, dec.Admitted, "must not fit the static floor alone")

	a.tickElastic() // ceiling grows to 12Gi
	_, dec = a.TryAcquire("repo", big, 0)
	require.True(t, dec.Admitted, dec.Reason)
}

// errSliceNotCreatedYet stands in for hostinfo.SliceLimiter's error when the
// slice's cgroup does not exist yet (no jobs running): it satisfies
// errors.Is(err, fs.ErrNotExist), which is what tickElastic checks for.
var errSliceNotCreatedYet error = notExistError{}

type notExistError struct{}

func (notExistError) Error() string        { return "open memory.high: no such file or directory" }
func (notExistError) Is(target error) bool { return target == fs.ErrNotExist }
