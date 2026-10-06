package admission

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

const gi = int64(1) << 30

type fakeProbe struct {
	mu        sync.Mutex
	usedPct   float64
	free      int64
	inodes    float64
	diskErr   error
	psi       core.PSI
	psiErr    error
	diskCalls int
	lastPath  string
}

func (f *fakeProbe) Facts(context.Context) (core.HostFacts, error) { return core.HostFacts{}, nil }

func (f *fakeProbe) PSI() (core.PSI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.psi, f.psiErr
}

func (f *fakeProbe) Disk(path string) (float64, int64, float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diskCalls++
	f.lastPath = path
	return f.usedPct, f.free, f.inodes, f.diskErr
}

func (f *fakeProbe) set(fn func(*fakeProbe)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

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

func healthyProbe() *fakeProbe {
	return &fakeProbe{usedPct: 40, free: 100 * gi, inodes: 90}
}

func limits() Limits {
	return Limits{
		MemoryBudget:           10 * gi,
		MaxRunners:             10,
		DataDir:                "/data",
		DiskStopPercent:        85,
		DiskMinFree:            20 * gi,
		MinFreeInodesPercent:   5,
		MaxMemoryPressure:      20,
		MaxIOPressure:          40,
		MaxDeviceIOBusyPercent: 80,
	}
}

type harness struct {
	a     *Admitter
	probe *fakeProbe
	clock *fakeClock
	reg   *prometheus.Registry
}

func newHarness(t *testing.T, l Limits, p *fakeProbe) harness {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	reg := prometheus.NewRegistry()
	a, err := New(l, p, nil, Options{Now: clk.Now, Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return harness{a: a, probe: p, clock: clk, reg: reg}
}

func profile(reserveGi int64) core.Profile {
	return core.Profile{Name: fmt.Sprintf("p%d", reserveGi), MemoryReserve: reserveGi * gi}
}

func (h harness) metric(t *testing.T, name string, labels ...string) float64 {
	t.Helper()
	families, err := h.reg.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if matches(m, labels) {
				switch {
				case m.Counter != nil:
					return m.GetCounter().GetValue()
				default:
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	return -1
}

func matches(m *dto.Metric, labels []string) bool {
	for i := 0; i+1 < len(labels); i += 2 {
		found := false
		for _, l := range m.GetLabel() {
			if l.GetName() == labels[i] && l.GetValue() == labels[i+1] {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestNewValidates(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	_, err := New(Limits{MaxRunners: 1}, healthyProbe(), nil, Options{}, log)
	require.ErrorContains(t, err, "memory budget")
	_, err = New(Limits{MemoryBudget: gi}, healthyProbe(), nil, Options{}, log)
	require.ErrorContains(t, err, "max runners")

	reg := prometheus.NewRegistry()
	_, err = New(limits(), healthyProbe(), nil, Options{Registerer: reg}, log)
	require.NoError(t, err)
	_, err = New(limits(), healthyProbe(), nil, Options{Registerer: reg}, log)
	require.ErrorContains(t, err, "register metrics")
}

func TestLimitsFrom(t *testing.T) {
	r, _, err := config.Resolve(config.Config{Resources: config.Resources{MemoryBudget: "8Gi", CPUs: "0-3"}}, core.HostFacts{NumCPU: 4, MemTotal: 16 * gi})
	require.NoError(t, err)
	require.Equal(t, Limits{
		MemoryBudget: 8 * gi, MaxRunners: 64, DataDir: "/var/lib/lantern",
		DiskStopPercent: 85, DiskMinFree: 20 * gi, MinFreeInodesPercent: 5,
		MaxMemoryPressure: 20, MaxIOPressure: 40,
		MemorySafetyMargin: 2 * gi, MemoryMaxCeiling: 16 * gi, MemoryCeilingInterval: 4 * time.Second,
		MaxDeviceIOBusyPercent: 80, MaxSliceIOPressure: 20,
	}, LimitsFrom(r))
}

// Each denial check in order, with the first failing one reported.
func TestDenials(t *testing.T) {
	tests := []struct {
		name       string
		limits     func(*Limits)
		probe      func(*fakeProbe)
		held       []int64 // reservations already held by "other"
		heldSelf   int
		repoCap    int
		reserve    int64
		wantReason string
		wantCode   string
	}{
		{name: "admitted", reserve: 2},
		{name: "global max runners", limits: func(l *Limits) { l.MaxRunners = 2 }, held: []int64{1, 1}, reserve: 1,
			wantReason: "max runners 2 reached", wantCode: reasonMaxRunners},
		{name: "per-repo cap", heldSelf: 2, repoCap: 2, reserve: 1,
			wantReason: "repo cap 2 reached", wantCode: reasonRepoCap},
		{name: "repo cap 0 means unlimited", heldSelf: 3, repoCap: 0, reserve: 1},
		{name: "memory budget", held: []int64{4, 4}, reserve: 3,
			wantReason: "memory budget: 8Gi reserved + 3Gi > 10Gi", wantCode: reasonMemoryBudget},
		{name: "exact fit", held: []int64{4, 4}, reserve: 2},
		{name: "disk used", probe: func(p *fakeProbe) { p.usedPct = 87.2 }, reserve: 1,
			wantReason: "disk 87% >= 85%", wantCode: reasonDiskUsed},
		{name: "disk free", probe: func(p *fakeProbe) { p.free = 10 * gi }, reserve: 1,
			wantReason: "disk free 10Gi < 20Gi", wantCode: reasonDiskFree},
		{name: "inodes", probe: func(p *fakeProbe) { p.inodes = 3 }, reserve: 1,
			wantReason: "inodes free 3.0% < 5%", wantCode: reasonInodes},
		{name: "disk probe error fails closed", probe: func(p *fakeProbe) { p.diskErr = errors.New("EIO") }, reserve: 1,
			wantReason: "disk check failed: EIO", wantCode: reasonDiskProbe},
		{name: "memory pressure", probe: func(p *fakeProbe) { p.psi.Memory = 31.25 }, reserve: 1,
			wantReason: "memory pressure 31.2 > 20", wantCode: reasonMemoryPressure},
		{name: "io pressure", probe: func(p *fakeProbe) { p.psi.IO = 55 }, reserve: 1,
			wantReason: "io pressure 55.0 > 40", wantCode: reasonIOPressure},
		{name: "cpu pressure ignored by default", probe: func(p *fakeProbe) { p.psi.CPU = 99 }, reserve: 1},
		{name: "cpu pressure when enabled", limits: func(l *Limits) { l.MaxCPUPressure = 50 }, probe: func(p *fakeProbe) { p.psi.CPU = 99 }, reserve: 1,
			wantReason: "cpu pressure 99.0 > 50", wantCode: reasonCPUPressure},
		{name: "negative threshold disables", limits: func(l *Limits) { l.MaxIOPressure = -1 }, probe: func(p *fakeProbe) { p.psi.IO = 99 }, reserve: 1},
		{name: "psi unavailable is skipped", probe: func(p *fakeProbe) { p.psiErr = errors.New("no psi"); p.psi.Memory = 99 }, reserve: 1},
		{name: "cap checked before memory", held: []int64{9}, heldSelf: 1, repoCap: 1, reserve: 5,
			wantReason: "repo cap 1 reached", wantCode: reasonRepoCap},
		{name: "memory checked before disk", held: []int64{9}, probe: func(p *fakeProbe) { p.usedPct = 99 }, reserve: 5,
			wantCode: reasonMemoryBudget},
		{name: "disk checked before pressure", probe: func(p *fakeProbe) { p.usedPct = 99; p.psi.IO = 99 }, reserve: 1,
			wantCode: reasonDiskUsed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := limits()
			if tt.limits != nil {
				tt.limits(&l)
			}
			p := healthyProbe()
			if tt.probe != nil {
				tt.probe(p)
			}
			h := newHarness(t, l, p)
			for _, m := range tt.held {
				h.a.Readopt(core.Ticket{RepoName: "other", Memory: m * gi})
			}
			for range tt.heldSelf {
				h.a.Readopt(core.Ticket{RepoName: "r", Memory: 0})
			}

			ticket, d := h.a.TryAcquire("r", profile(tt.reserve), tt.repoCap)
			if tt.wantCode == "" {
				require.True(t, d.Admitted, d.Reason)
				require.Empty(t, d.Reason)
				require.NotEmpty(t, ticket.ID)
				require.Equal(t, "r", ticket.RepoName)
				require.Equal(t, tt.reserve*gi, ticket.Memory)
				require.Equal(t, h.clock.Now(), ticket.Granted)
				return
			}
			require.False(t, d.Admitted)
			require.Zero(t, ticket)
			if tt.wantReason != "" {
				require.Equal(t, tt.wantReason, d.Reason)
			}
			require.Equal(t, 1.0, h.metric(t, "lantern_admission_denials_total", "reason", tt.wantCode))
			snap := h.a.Snapshot()
			require.Equal(t, d.Reason, snap.LastDenial)
			require.Equal(t, h.clock.Now(), snap.LastDenialAt)
		})
	}
}

func TestReleaseIdempotent(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	t1, d := h.a.TryAcquire("r", profile(6), 0)
	require.True(t, d.Admitted)
	_, d = h.a.TryAcquire("r", profile(6), 0)
	require.False(t, d.Admitted)

	h.a.Release(t1)
	require.Len(t, h.a.Changed(), 1, "release notifies")
	h.a.Release(t1)
	h.a.Release(core.Ticket{ID: "unknown", RepoName: "r", Memory: 100 * gi})
	snap := h.a.Snapshot()
	require.Zero(t, snap.MemoryReserved)
	require.Zero(t, snap.Runners)
	require.Empty(t, snap.PerRepo)

	// Release uses the held reservation, not the caller's copy.
	t2, _ := h.a.TryAcquire("r", profile(6), 0)
	forged := t2
	forged.Memory = 1
	h.a.Release(forged)
	require.Zero(t, h.a.Snapshot().MemoryReserved)
}

func TestChangedCoalesces(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	var tickets []core.Ticket
	for range 3 {
		tk, d := h.a.TryAcquire("r", profile(1), 0)
		require.True(t, d.Admitted)
		tickets = append(tickets, tk)
	}
	require.Empty(t, h.a.Changed(), "admission itself does not notify")
	for _, tk := range tickets {
		h.a.Release(tk)
	}
	require.Len(t, h.a.Changed(), 1)
	<-h.a.Changed()
	require.Empty(t, h.a.Changed())
}

func TestFairShare(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())

	// Repo a fills 8Gi of the 10Gi budget while nobody else wants anything.
	var aTickets []core.Ticket
	for range 4 {
		tk, d := h.a.TryAcquire("a", profile(2), 0)
		require.True(t, d.Admitted)
		aTickets = append(aTickets, tk)
	}
	// b needs 4Gi: denied on memory and starts waiting.
	_, d := h.a.TryAcquire("b", profile(4), 0)
	require.Equal(t, "memory budget: 8Gi reserved + 4Gi > 10Gi", d.Reason)

	// a holds more than its share (10Gi / 2 repos) while b waits, so even a
	// job that would fit is held back.
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.False(t, d.Admitted)
	require.Equal(t, "fair share: repo holds 8Gi (share 5Gi) while 1 other repo(s) wait", d.Reason)

	// A third repo below its share is not affected by fairness.
	_, d = h.a.TryAcquire("c", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)

	// When a releases, both a's and b's pumps would retry (Changed() wakes
	// every repo). a's 1Gi now fits without starving b's still-pending 4Gi
	// (the waste-fix), and best-fit ordering (ADR-016) also prefers it over
	// b's larger request, so a goes first; b then succeeds too since a is no
	// longer waiting.
	h.a.Release(aTickets[0])
	h.a.Release(aTickets[1])
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)
	_, d = h.a.TryAcquire("b", profile(4), 0)
	require.True(t, d.Admitted, "a no longer waiting: %s", d.Reason)
}

func TestFairShareWaitExpires(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	for range 4 {
		_, d := h.a.TryAcquire("a", profile(2), 0)
		require.True(t, d.Admitted)
	}
	_, d := h.a.TryAcquire("b", profile(4), 0)
	require.False(t, d.Admitted)
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.Contains(t, d.Reason, "fair share")

	// b gave up (its job was cancelled): after the wait window a proceeds.
	h.clock.Advance(2*time.Minute + time.Second)
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)
}

// TestFairShareNeverDeniesAFittingRequest is the ADR-016 waste-fix: the old
// formula ("share := budget/contenders; deny if held >= share") could deny
// a request that would have fit fine alongside every other waiter's actual
// pending need, manufacturing scarcity that did not exist.
func TestFairShareNeverDeniesAFittingRequest(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())

	// a holds 6Gi of the 10Gi budget: already over a naive 5Gi "fair share"
	// (10Gi / 2 repos) once b starts waiting, but nowhere near exhausting
	// the real budget.
	for range 3 {
		_, d := h.a.TryAcquire("a", profile(2), 0)
		require.True(t, d.Admitted)
	}
	// Fill the rest of the budget momentarily so b's first attempt is
	// denied and recorded as genuinely waiting on a 1Gi need.
	other, d := h.a.TryAcquire("other", profile(4), 0)
	require.True(t, d.Admitted)
	_, d = h.a.TryAcquire("b", profile(1), 0)
	require.False(t, d.Admitted, "memory budget full: %s", d.Reason)
	h.a.Release(other)

	// The old formula would now deny a's request purely because a already
	// holds >= its naive share while b waits. The fix: admitting a's 1Gi
	// still leaves 10-6-1=3Gi >= b's 1Gi need, so nothing is wasted. (The
	// request is sized equal to b's, not larger, so best-fit ordering -
	// a separate mechanism, tested on its own below - does not also come
	// into play here.)
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)
	_, d = h.a.TryAcquire("b", profile(1), 0)
	require.True(t, d.Admitted, "b's actual need was never jeopardized: %s", d.Reason)
}

// TestBestFitYieldsToSmallerPendingRequest and its aging bound (ADR-016).
func TestBestFitYieldsToSmallerPendingRequest(t *testing.T) {
	l := limits()
	clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	reg := prometheus.NewRegistry()
	a, err := New(l, healthyProbe(), nil, Options{Now: clk.Now, Registerer: reg, StarvationBound: 3 * time.Minute},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	// Seed a smaller pending waiter directly, as a second repo's pump would
	// after being denied: reserved (4Gi) + L's 6Gi fits the 10Gi budget
	// alone, but reserved + L + S would not, so admitting L first would
	// cost S its own fit -- genuine contention, not manufactured scarcity.
	a.mu.Lock()
	a.waiting["S"] = waitState{lastDenied: clk.Now(), since: clk.Now(), memory: 5 * gi}
	a.reserved = 4 * gi
	a.mu.Unlock()

	_, d := a.TryAcquire("L", profile(6), 0)
	require.False(t, d.Admitted)
	require.Contains(t, d.Reason, "best-fit ordering")
	require.Contains(t, d.Reason, "S")
	require.Equal(t, 1.0, harness{reg: reg}.metric(t, "lantern_admission_denials_total", "reason", reasonBestFit))

	// S, being smaller, proceeds.
	_, d = a.TryAcquire("S", profile(5), 0)
	require.True(t, d.Admitted, d.Reason)

	// Put S back as a pending competitor and confirm L keeps yielding while
	// under the starvation bound...
	a.mu.Lock()
	a.reserved = 4 * gi
	a.waiting["S"] = waitState{lastDenied: clk.Now(), since: clk.Now(), memory: 5 * gi}
	a.mu.Unlock()
	clk.Advance(2 * time.Minute)
	_, d = a.TryAcquire("L", profile(6), 0)
	require.False(t, d.Admitted, "still under the starvation bound")

	// ...but once L has waited the full StarvationBound, it is force-admitted
	// despite S still being a smaller, currently-pending competitor.
	clk.Advance(time.Minute + time.Second)
	_, d = a.TryAcquire("L", profile(6), 0)
	require.True(t, d.Admitted, d.Reason)
}

// TestBestFitAgingNeverBypassesRealScarcity: the starvation bound only
// forces past the best-fit *preference*; it must never force-admit a
// request that genuinely does not fit the live budget.
func TestBestFitAgingNeverBypassesRealScarcity(t *testing.T) {
	l := limits()
	clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	a, err := New(l, healthyProbe(), nil, Options{Now: clk.Now, StarvationBound: time.Minute},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	a.mu.Lock()
	a.waiting["L"] = waitState{lastDenied: clk.Now(), since: clk.Now(), memory: 6 * gi}
	a.reserved = 6 * gi // only 4Gi free; L's 6Gi genuinely does not fit
	a.mu.Unlock()

	clk.Advance(5 * time.Minute) // well past the starvation bound
	_, d := a.TryAcquire("L", profile(6), 0)
	require.False(t, d.Admitted)
	require.Equal(t, "memory budget: 6Gi reserved + 6Gi > 10Gi", d.Reason)
}

// TestAntiStarvationBoundedWait is the required proof: under a continuous,
// concurrent stream of smaller admissions and releases, a single large
// request is guaranteed admission within the starvation bound, never
// starved indefinitely.
func TestAntiStarvationBoundedWait(t *testing.T) {
	bound := 150 * time.Millisecond
	a, err := New(Limits{MemoryBudget: 10 * gi, MaxRunners: 100000, DataDir: "/d"}, healthyProbe(), nil,
		Options{StarvationBound: bound, WaitWindow: time.Hour}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				repo := fmt.Sprintf("small-%d-%d", w, i)
				if tk, d := a.TryAcquire(repo, profile(1), 0); d.Admitted {
					time.Sleep(time.Millisecond)
					a.Release(tk)
				}
			}
		}(w)
	}

	start := time.Now()
	deadline := start.Add(5 * time.Second)
	var admitted bool
	var large core.Ticket
	for time.Now().Before(deadline) {
		tk, d := a.TryAcquire("large", profile(8), 0)
		if d.Admitted {
			admitted, large = true, tk
			break
		}
		time.Sleep(time.Millisecond)
	}
	elapsed := time.Since(start)
	close(stop)
	wg.Wait()

	require.True(t, admitted, "the large request was starved indefinitely")
	require.LessOrEqual(t, elapsed, bound+2*time.Second,
		"the large request was not admitted within the starvation bound")
	if admitted {
		a.Release(large)
	}
}

func TestRepoCapDenialIsNotWaiting(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	_, d := h.a.TryAcquire("a", profile(6), 0)
	require.True(t, d.Admitted)
	_, d = h.a.TryAcquire("b", profile(1), 1)
	require.True(t, d.Admitted)
	_, d = h.a.TryAcquire("b", profile(1), 1)
	require.Equal(t, "repo cap 1 reached", d.Reason)
	// b is limited by its own cap, so a is not held to a fair share.
	_, d = h.a.TryAcquire("a", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)
}

func TestProbeCaching(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	for range 5 {
		h.a.TryAcquire("r", profile(1), 0)
	}
	require.Equal(t, 1, h.probe.diskCalls)
	require.Equal(t, "/data", h.probe.lastPath)

	// Disk fills up: noticed only once the cached reading expires.
	h.probe.set(func(p *fakeProbe) { p.usedPct = 90 })
	_, d := h.a.TryAcquire("r", profile(1), 0)
	require.True(t, d.Admitted)
	h.clock.Advance(2 * time.Second)
	_, d = h.a.TryAcquire("r", profile(1), 0)
	require.Equal(t, "disk 90% >= 85%", d.Reason)
	require.Equal(t, 2, h.probe.diskCalls)
}

func TestReadopt(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	// Adopted runners bypass limits, even beyond the budget.
	t1 := h.a.Readopt(core.Ticket{ID: "runner-1", RepoName: "r", Memory: 8 * gi})
	t2 := h.a.Readopt(core.Ticket{RepoName: "r", Memory: 4 * gi})
	require.Equal(t, "runner-1", t1.ID)
	require.NotEmpty(t, t2.ID)
	require.Equal(t, h.clock.Now(), t2.Granted)
	again := h.a.Readopt(core.Ticket{ID: "runner-1", RepoName: "r", Memory: 1})
	require.Equal(t, t1, again, "readopting a held ticket is a no-op")

	snap := h.a.Snapshot()
	require.Equal(t, 12*gi, snap.MemoryReserved)
	require.Equal(t, 2, snap.Runners)
	require.Equal(t, map[string]int{"r": 2}, snap.PerRepo)

	_, d := h.a.TryAcquire("r", profile(1), 0)
	require.Contains(t, d.Reason, "memory budget")
	h.a.Release(t1)
	h.a.Release(t2)
	require.Zero(t, h.a.Snapshot().MemoryReserved)
}

func TestSnapshotAndMetrics(t *testing.T) {
	p := healthyProbe()
	p.psi = core.PSI{CPU: 1, Memory: 2, IO: 3}
	h := newHarness(t, limits(), p)
	_, d := h.a.TryAcquire("a", profile(2), 0)
	require.True(t, d.Admitted)
	_, d = h.a.TryAcquire("b", profile(3), 0)
	require.True(t, d.Admitted)

	snap := h.a.Snapshot()
	snap.LastDenialAt = time.Time{}
	require.Equal(t, core.BudgetSnapshot{
		// No limiter/MemAvailableProber configured: the elastic ceiling
		// stays pinned to the floor, exactly like before this feature.
		MemoryBudget: 10 * gi, MemoryFloor: 10 * gi, MemoryCeiling: 10 * gi, MemoryCeilingMax: 10 * gi,
		MemoryReserved: 5 * gi, Runners: 2, MaxRunners: 10,
		DiskUsedPct: 40, DiskFreeBytes: 100 * gi, InodesFreePct: 90,
		PSI:     core.PSI{CPU: 1, Memory: 2, IO: 3},
		PerRepo: map[string]int{"a": 1, "b": 1},
	}, snap)
	snap.PerRepo["a"] = 99
	require.Equal(t, 1, h.a.Snapshot().PerRepo["a"], "snapshot is a copy")

	require.Equal(t, float64(10*gi), h.metric(t, "lantern_memory_budget_bytes"))
	require.Equal(t, float64(10*gi), h.metric(t, "lantern_memory_ceiling_bytes"))
	require.Equal(t, float64(5*gi), h.metric(t, "lantern_memory_reserved_bytes"))
	require.Equal(t, 0.4, h.metric(t, "lantern_disk_used_ratio"))
	require.Equal(t, 2.0, h.metric(t, "lantern_psi_some_avg10", "resource", "memory"))
	require.Equal(t, 3.0, h.metric(t, "lantern_psi_some_avg10", "resource", "io"))
}

func TestRunWakesWaiters(t *testing.T) {
	p := healthyProbe()
	p.psi.IO = 90
	clk := &fakeClock{t: time.Now()}
	a, err := New(limits(), p, nil, Options{Now: clk.Now, WakeInterval: 5 * time.Millisecond, ProbeTTL: time.Nanosecond},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()

	// Nobody waiting: no wake-ups.
	select {
	case <-a.Changed():
		t.Fatal("Changed fired with nobody waiting")
	case <-time.After(30 * time.Millisecond):
	}

	_, d := a.TryAcquire("r", profile(1), 0)
	require.Contains(t, d.Reason, "io pressure")
	select {
	case <-a.Changed():
	case <-time.After(5 * time.Second):
		t.Fatal("Changed did not fire while a repo waits")
	}

	// Pressure clears; the waiter retries on the wake-up and gets in, after
	// which wake-ups stop.
	p.set(func(p *fakeProbe) { p.psi.IO = 0 })
	clk.Advance(time.Second)
	_, d = a.TryAcquire("r", profile(1), 0)
	require.True(t, d.Admitted, d.Reason)
	// Let a tick that raced the admission land, then expect silence.
	time.Sleep(20 * time.Millisecond)
	for len(a.Changed()) > 0 {
		<-a.Changed()
	}
	time.Sleep(30 * time.Millisecond)
	require.Empty(t, a.Changed())

	cancel()
	require.NoError(t, <-done)
}

func TestConcurrentAcquireRelease(t *testing.T) {
	h := newHarness(t, Limits{MemoryBudget: 10 * gi, MaxRunners: 100, DataDir: "/d"}, healthyProbe())
	var wg sync.WaitGroup
	var mu sync.Mutex
	peak := int64(0)
	for i := range 50 {
		wg.Go(func() {
			repo := fmt.Sprintf("r%d", i%5)
			for range 20 {
				tk, d := h.a.TryAcquire(repo, profile(1), 3)
				if !d.Admitted {
					continue
				}
				snap := h.a.Snapshot()
				mu.Lock()
				peak = max(peak, snap.MemoryReserved)
				mu.Unlock()
				h.a.Release(tk)
				h.a.Release(tk)
			}
		})
	}
	wg.Wait()
	require.LessOrEqual(t, peak, 10*gi)
	snap := h.a.Snapshot()
	require.Zero(t, snap.MemoryReserved)
	require.Zero(t, snap.Runners)
	require.Empty(t, snap.PerRepo)
}

type memProbe struct {
	*fakeProbe
	used int64
	err  error
}

func (m *memProbe) SliceMemoryUsage() (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.used, m.err
}

func TestMemoryInUse(t *testing.T) {
	for _, tc := range []struct {
		name       string
		used       int64
		err        error
		reserve    int64 // Gi
		wantReason string
	}{
		{name: "room on paper and in use", used: 3 * gi, reserve: 2},
		{name: "exactly fits", used: 8 * gi, reserve: 2},
		{name: "burst jobs fill the slice", used: 9 * gi, reserve: 2, wantReason: "memory in use: 9Gi used + 2Gi > 10Gi"},
		{name: "reading unavailable: reservations only", err: errors.New("no slice"), reserve: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &memProbe{fakeProbe: healthyProbe(), used: tc.used, err: tc.err}
			clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
			reg := prometheus.NewRegistry()
			a, err := New(limits(), p, nil, Options{Now: clk.Now, Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			require.NoError(t, err)
			h := harness{a: a, clock: clk, reg: reg}

			_, dec := a.TryAcquire("repo", profile(tc.reserve), 0)
			if tc.wantReason == "" {
				require.True(t, dec.Admitted, dec.Reason)
				return
			}
			require.False(t, dec.Admitted)
			require.Equal(t, tc.wantReason, dec.Reason)
			require.Equal(t, 1.0, h.metric(t, "lantern_admission_denials_total", "reason", "memory_in_use"))
			require.Equal(t, float64(tc.used), h.metric(t, "lantern_memory_in_use_bytes"))
			require.Equal(t, tc.used, a.Snapshot().MemoryInUse)

			p.mu.Lock()
			p.used = 1 * gi
			p.mu.Unlock()
			clk.Advance(3 * time.Second)
			_, dec = a.TryAcquire("repo", profile(tc.reserve), 0)
			require.True(t, dec.Admitted, dec.Reason)
		})
	}
}

func TestMemoryInUseWithoutCapability(t *testing.T) {
	h := newHarness(t, limits(), healthyProbe())
	_, dec := h.a.TryAcquire("repo", profile(10), 0)
	require.True(t, dec.Admitted, dec.Reason)
	require.Zero(t, h.a.Snapshot().MemoryInUse)
}

// deviceProbe adds the ADR-015 device capabilities to fakeProbe.
type deviceProbe struct {
	*fakeProbe
	device     string
	resolveErr error
	busyPct    float64
	busyErr    error
}

func (d *deviceProbe) ResolveDataDevice(string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.device, d.resolveErr
}

func (d *deviceProbe) DeviceIOBusyPercent(context.Context, string) (float64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.busyPct, d.busyErr
}

func newDeviceHarness(t *testing.T, l Limits, d *deviceProbe) harness {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
	reg := prometheus.NewRegistry()
	a, err := New(l, d, nil, Options{Now: clk.Now, Registerer: reg}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	return harness{a: a, clock: clk, reg: reg}
}

// TestDeviceIOGatesOnTheResolvedDevice: when the device resolves, its own
// busy% gates admission instead of host-wide IO PSI, even when PSI itself
// would have denied (the whole point of ADR-015: PSI can be inflated by
// unrelated network-mount waits while the real local device is fine).
func TestDeviceIOGatesOnTheResolvedDevice(t *testing.T) {
	p := healthyProbe()
	p.psi.IO = 90 // host-wide PSI looks saturated (e.g. a neighbor's NFS)
	d := &deviceProbe{fakeProbe: p, device: "nvme0n1", busyPct: 10}
	l := limits()
	h := newDeviceHarness(t, l, d)

	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.True(t, dec.Admitted, "the real device is idle even though host-wide PSI is not: %s", dec.Reason)
	require.Equal(t, "nvme0n1", h.a.Snapshot().Device)
	require.Equal(t, 10.0, h.a.Snapshot().DeviceIOBusyPercent)
	require.Equal(t, 10.0, h.metric(t, "lantern_device_io_busy_percent"))
}

// TestDeviceIOBusyStillDenies is the required regression test: the device
// gate must never get LESS safe than host-wide PSI for genuine local
// contention.
func TestDeviceIOBusyStillDenies(t *testing.T) {
	p := healthyProbe()
	d := &deviceProbe{fakeProbe: p, device: "nvme0n1", busyPct: 95}
	h := newDeviceHarness(t, limits(), d)

	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.False(t, dec.Admitted)
	require.Equal(t, "device nvme0n1 busy 95.0% > 80.0%", dec.Reason)
	require.Equal(t, 1.0, h.metric(t, "lantern_admission_denials_total", "reason", reasonDeviceIOBusy))
}

// TestDeviceIOFallsBackToHostPSI: an unresolvable device (network
// filesystem, exotic setup, or simply no DeviceResolver capability) falls
// back to host-wide IO PSI, exactly like before ADR-015, and never crashes.
func TestDeviceIOFallsBackToHostPSI(t *testing.T) {
	t.Run("resolution failed", func(t *testing.T) {
		p := healthyProbe()
		p.psi.IO = 90
		d := &deviceProbe{fakeProbe: p, resolveErr: errors.New("network filesystem")}
		h := newDeviceHarness(t, limits(), d)
		_, dec := h.a.TryAcquire("repo", profile(1), 0)
		require.False(t, dec.Admitted)
		require.Contains(t, dec.Reason, "io pressure")
		require.Empty(t, h.a.Snapshot().Device)
	})
	t.Run("no DeviceResolver capability at all", func(t *testing.T) {
		p := healthyProbe()
		p.psi.IO = 90
		h := newHarness(t, limits(), p) // plain fakeProbe: no device methods
		_, dec := h.a.TryAcquire("repo", profile(1), 0)
		require.False(t, dec.Admitted)
		require.Contains(t, dec.Reason, "io pressure")
	})
	t.Run("device resolved but busy% read fails", func(t *testing.T) {
		p := healthyProbe()
		p.psi.IO = 90
		d := &deviceProbe{fakeProbe: p, device: "nvme0n1", busyErr: errors.New("diskstats read failed")}
		h := newDeviceHarness(t, limits(), d)
		_, dec := h.a.TryAcquire("repo", profile(1), 0)
		require.False(t, dec.Admitted)
		require.Contains(t, dec.Reason, "io pressure")
	})
}

// TestDeviceIODisabled: maxDeviceIOBusyPercent <= 0 disables the device
// gate but leaves host-wide PSI as the (still-fallback-named) check.
func TestDeviceIODisabled(t *testing.T) {
	l := limits()
	l.MaxDeviceIOBusyPercent = 0
	p := healthyProbe()
	d := &deviceProbe{fakeProbe: p, device: "nvme0n1", busyPct: 99}
	h := newDeviceHarness(t, l, d)
	_, dec := h.a.TryAcquire("repo", profile(1), 0)
	require.True(t, dec.Admitted, dec.Reason)
}
