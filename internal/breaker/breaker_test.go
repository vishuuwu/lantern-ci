package breaker

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/config"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newBreaker(t *testing.T, cfg config.ResolvedBreaker) (*Breaker, *fakeClock, *prometheus.Registry) {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	reg := prometheus.NewRegistry()
	b, err := New(cfg, Options{Now: clk.Now, Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return b, clk, reg
}

func gauge(t *testing.T, reg *prometheus.Registry, repo string) string {
	t.Helper()
	families, err := reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		for _, m := range f.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "repo" && l.GetValue() == repo {
					return fmt.Sprint(m.GetGauge().GetValue())
				}
			}
		}
	}
	return "absent"
}

func TestDefaults(t *testing.T) {
	b, _, _ := newBreaker(t, config.ResolvedBreaker{})
	require.Equal(t, 3, b.threshold)
	require.Equal(t, defaultBackoff, b.backoff)
}

func TestOpensAtThreshold(t *testing.T) {
	b, clk, reg := newBreaker(t, config.ResolvedBreaker{})
	ok, _ := b.Allow("r")
	require.True(t, ok)

	require.False(t, b.RecordFailure("r", "boot timeout"))
	require.False(t, b.RecordFailure("r", "boot timeout"))
	require.True(t, b.RecordFailure("r", "enospc"))

	ok, retryAt := b.Allow("r")
	require.False(t, ok)
	require.Equal(t, clk.Now().Add(time.Minute), retryAt)
	st := b.State("r")
	require.True(t, st.Open)
	require.Equal(t, 3, st.Failures)
	require.Equal(t, "enospc", st.LastReason)
	require.Equal(t, 1, st.OpenedCount)
	require.Equal(t, "1", gauge(t, reg, "r"))

	// Other repos are unaffected.
	ok, _ = b.Allow("other")
	require.True(t, ok)
	require.Equal(t, "absent", gauge(t, reg, "other"))
}

func TestSuccessResetsConsecutiveCount(t *testing.T) {
	b, _, _ := newBreaker(t, config.ResolvedBreaker{})
	b.RecordFailure("r", "x")
	b.RecordFailure("r", "x")
	b.RecordSuccess("r")
	require.False(t, b.RecordFailure("r", "x"))
	require.False(t, b.RecordFailure("r", "x"))
	require.False(t, b.State("r").Open)
	b.RecordSuccess("never-failed") // no-op
	require.Equal(t, 0, b.State("never-failed").Failures)
}

func TestEscalationAndRecovery(t *testing.T) {
	backoff := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}
	b, clk, reg := newBreaker(t, config.ResolvedBreaker{Threshold: 2, Backoff: backoff})

	b.RecordFailure("r", "x")
	require.True(t, b.RecordFailure("r", "x"))

	// Each half-open trial that fails re-opens at the next step, then stays
	// on the last step.
	for i, want := range []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour, time.Hour} {
		prev := b.State("r").RetryAt
		clk.Advance(prev.Sub(clk.Now()) - time.Second)
		ok, _ := b.Allow("r")
		require.False(t, ok, "step %d: still open just before retryAt", i)
		// A straggler failure while fully open does not escalate.
		require.False(t, b.RecordFailure("r", "straggler"))
		require.Equal(t, prev, b.State("r").RetryAt)

		clk.Advance(time.Second)
		ok, _ = b.Allow("r")
		require.True(t, ok, "step %d: half-open at retryAt", i)
		require.True(t, b.RecordFailure("r", "trial failed"))
		require.Equal(t, clk.Now().Add(want), b.State("r").RetryAt, "step %d", i)
		require.Equal(t, i+2, b.State("r").OpenedCount)
	}

	// A success while fully open (a runner from before) changes nothing.
	b.RecordSuccess("r")
	require.True(t, b.State("r").Open)

	// A success once half-open closes it and resets escalation.
	clk.Advance(time.Hour)
	b.RecordSuccess("r")
	st := b.State("r")
	require.False(t, st.Open)
	require.Zero(t, st.OpenedCount)
	require.Zero(t, st.Failures)
	require.Equal(t, "0", gauge(t, reg, "r"))

	b.RecordFailure("r", "x")
	require.True(t, b.RecordFailure("r", "x"))
	require.Equal(t, clk.Now().Add(time.Minute), b.State("r").RetryAt, "escalation restarts at the first step")
}

func TestReset(t *testing.T) {
	b, _, reg := newBreaker(t, config.ResolvedBreaker{Threshold: 1})
	require.True(t, b.RecordFailure("r", "x"))
	b.Reset("r")
	ok, _ := b.Allow("r")
	require.True(t, ok)
	require.Equal(t, "absent", gauge(t, reg, "r"))
}

func TestRegisterConflict(t *testing.T) {
	reg := prometheus.NewRegistry()
	_, err := New(config.ResolvedBreaker{}, Options{Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	_, err = New(config.ResolvedBreaker{}, Options{Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Error(t, err)
}

func TestConcurrent(t *testing.T) {
	b, _, reg := newBreaker(t, config.ResolvedBreaker{Threshold: 50})
	var wg sync.WaitGroup
	var mu sync.Mutex
	opened := 0
	for i := range 100 {
		wg.Go(func() {
			repo := fmt.Sprintf("r%d", i%2)
			if b.RecordFailure(repo, "x") {
				mu.Lock()
				opened++
				mu.Unlock()
			}
			b.Allow(repo)
			b.State(repo)
		})
	}
	wg.Wait()
	require.Equal(t, 2, opened, "each repo opens exactly once")
	require.Equal(t, "1", gauge(t, reg, "r0"))
	require.Equal(t, "1", gauge(t, reg, "r1"))
}
