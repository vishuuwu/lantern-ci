package admission

import (
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// sliceIOProbe adds the slice-scoped IO pressure capability to fakeProbe.
type sliceIOProbe struct {
	*fakeProbe
	avg60 float64
	err   error
}

func (s *sliceIOProbe) SliceIOPressure() (float64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.avg60, s.err
}

func newSliceIOHarness(t *testing.T, l Limits, p *sliceIOProbe) harness {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)}
	reg := prometheus.NewRegistry()
	a, err := New(l, p, nil, Options{Now: clk.Now, Registerer: reg, ProbeTTL: time.Second}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return harness{a: a, clock: clk, reg: reg}
}

func sliceLimits(max float64) Limits {
	l := limits()
	l.MaxSliceIOPressure = max
	return l
}

// TestSliceIOPressureHoldsNewJobs is the incident this gate exists for: the
// device busy% gate passed (host PSI quiet), but the slice's own IO pressure
// shows jobs thrashing each other's page cache, so no further job is admitted.
func TestSliceIOPressureHoldsNewJobs(t *testing.T) {
	p := &sliceIOProbe{fakeProbe: healthyProbe(), avg60: 35}
	h := newSliceIOHarness(t, sliceLimits(20), p)

	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.False(t, dec.Admitted)
	require.Equal(t, "slice io pressure 35.0 > 20 (avg60)", dec.Reason)
	require.Equal(t, 1.0, h.metric(t, "lantern_admission_denials_total", "reason", reasonSliceIOPressure))
	require.Equal(t, 35.0, h.metric(t, "lantern_slice_io_pressure_some_avg60"))
}

func TestSliceIOPressureBelowThresholdAdmits(t *testing.T) {
	p := &sliceIOProbe{fakeProbe: healthyProbe(), avg60: 5}
	h := newSliceIOHarness(t, sliceLimits(20), p)

	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.True(t, dec.Admitted, dec.Reason)
}

// TestSliceIOPressureReadingRefreshes: a reading is cached for ProbeTTL only,
// so a slice that recovers is admitted again without a restart.
func TestSliceIOPressureReadingRefreshes(t *testing.T) {
	p := &sliceIOProbe{fakeProbe: healthyProbe(), avg60: 35}
	h := newSliceIOHarness(t, sliceLimits(20), p)

	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.False(t, dec.Admitted)

	p.mu.Lock()
	p.avg60 = 2
	p.mu.Unlock()
	h.clock.Advance(2 * time.Second)

	_, dec = h.a.TryAcquire("repo", profile(1), 0)
	require.True(t, dec.Admitted, dec.Reason)
}

// TestSliceIOPressureFailsOpen: no slice (or no cgroup io.pressure) must
// never block CI; the check is skipped like PSI when unsupported.
func TestSliceIOPressureFailsOpen(t *testing.T) {
	t.Run("read fails", func(t *testing.T) {
		p := &sliceIOProbe{fakeProbe: healthyProbe(), err: errors.New("no cgroup")}
		h := newSliceIOHarness(t, sliceLimits(20), p)
		_, dec := h.a.TryAcquire("repo", profile(1), 0)
		require.True(t, dec.Admitted, dec.Reason)
	})
	t.Run("probe has no capability", func(t *testing.T) {
		h := newHarness(t, sliceLimits(20), healthyProbe())
		_, dec := h.a.TryAcquire("repo", profile(1), 0)
		require.True(t, dec.Admitted, dec.Reason)
	})
}

// TestSliceIOPressureDisabled: a negative threshold (as config documents it)
// turns the gate off entirely, even at extreme pressure.
func TestSliceIOPressureDisabled(t *testing.T) {
	p := &sliceIOProbe{fakeProbe: healthyProbe(), avg60: 99}
	h := newSliceIOHarness(t, sliceLimits(-1), p)
	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.True(t, dec.Admitted, dec.Reason)
}
