// Package admission decides whether a runner may start now. A runner is
// admitted when its memory reservation fits the CI budget (both the summed
// reservations and the slice's actual use), the data volume has room, and
// the host is not under memory, IO or CPU pressure. Denied
// repos wait in the caller's queue; Changed tells the caller when to retry.
package admission

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

// Limits are the admission thresholds, normally taken from config.Resolved.
// MemoryBudget is the FLOOR: CI is always entitled to at least this much.
// Above it, TryAcquire uses the live elastic ceiling (see elastic.go), which
// never exceeds MemoryMaxCeiling and never drops below MemoryBudget.
type Limits struct {
	MemoryBudget int64
	MaxRunners   int
	// DataDir is the path whose filesystem is checked for space.
	DataDir              string
	DiskStopPercent      float64
	DiskMinFree          int64
	MinFreeInodesPercent float64
	// PSI avg10 "some" thresholds; <= 0 disables the check.
	MaxMemoryPressure float64
	MaxIOPressure     float64
	MaxCPUPressure    float64
	// MemorySafetyMargin is kept free on the host before the elastic
	// ceiling grows further. <= 0 uses the package default (2Gi is applied
	// by config.Resolve; a zero here from a hand-built Limits just means
	// no margin).
	MemorySafetyMargin int64
	// MemoryMaxCeiling absolute-caps the elastic ceiling. <= MemoryBudget
	// disables growth: the ceiling stays pinned to the floor.
	MemoryMaxCeiling int64
	// MemoryCeilingInterval is how often the ceiling is recomputed and,
	// if it moved enough, written live. <= 0 uses defaultElasticInterval.
	MemoryCeilingInterval time.Duration
}

// LimitsFrom extracts admission limits from a resolved configuration.
func LimitsFrom(r config.Resolved) Limits {
	return Limits{
		MemoryBudget:          r.Resources.MemoryBudget,
		MaxRunners:            r.Resources.MaxRunners,
		DataDir:               r.DataDir,
		DiskStopPercent:       float64(r.Disk.StopAtPercent),
		DiskMinFree:           r.Disk.MinFree,
		MinFreeInodesPercent:  float64(r.Disk.MinFreeInodesPercent),
		MaxMemoryPressure:     r.Resources.MaxMemoryPressure,
		MaxIOPressure:         r.Resources.MaxIOPressure,
		MaxCPUPressure:        r.Resources.MaxCPUPressure,
		MemorySafetyMargin:    r.Resources.MemorySafetyMargin,
		MemoryMaxCeiling:      r.Resources.MemoryMaxCeiling,
		MemoryCeilingInterval: r.Resources.MemoryCeilingInterval,
	}
}

// Options holds optional dependencies and tunables; zero values use defaults.
type Options struct {
	Now        func() time.Time      // default time.Now
	Registerer prometheus.Registerer // metrics are registered when set
	// ProbeTTL caches disk and PSI readings. Default 2s.
	ProbeTTL time.Duration
	// WaitWindow is how long a denied repo counts as waiting. Default 2m.
	WaitWindow time.Duration
	// WakeInterval is how often Run fires Changed while repos wait, so
	// recovery from disk or pressure is noticed. Default 5s.
	WakeInterval time.Duration
}

// Admitter implements core.Admitter. It is safe for concurrent use.
type Admitter struct {
	limits  Limits
	probe   core.HostProbe
	limiter SliceLimiter
	elastic elasticParams
	now     func() time.Time
	log     *slog.Logger
	opts    Options
	m       metrics

	changed chan struct{}

	probeMu    sync.Mutex
	disk       diskReading
	psi        psiReading
	memUse     memReading
	psiFailed  bool
	diskFailed bool
	memFailed  bool

	// ceilingMu guards the live elastic ceiling, updated by tickElastic and
	// read by every TryAcquire/Snapshot. Kept separate from mu (ticket
	// state) so a slow cgroup write never blocks admission decisions.
	ceilingMu sync.RWMutex
	ceiling   int64
	degraded  bool // a non-transient limiter failure; ceiling pinned to floor

	mu           sync.Mutex
	tickets      map[string]core.Ticket
	reserved     int64
	runners      map[string]int   // per repo
	repoMemory   map[string]int64 // per repo
	waiting      map[string]time.Time
	lastDenial   string
	lastDenialAt time.Time
}

var _ core.Admitter = (*Admitter)(nil)

type diskReading struct {
	at            time.Time
	usedPct       float64
	freeBytes     int64
	inodesFreePct float64
	err           error
}

type psiReading struct {
	at  time.Time
	v   core.PSI
	err error
}

type memReading struct {
	at   time.Time
	used int64
	err  error
}

// SliceMemoryProber is an optional HostProbe capability (internal/hostinfo).
type SliceMemoryProber interface {
	SliceMemoryUsage() (int64, error)
}

var errNoSliceProbe = errors.New("host probe cannot read slice memory")

// New builds an Admitter over probe. limiter applies the elastic ceiling
// live to the CI slice's cgroup; nil keeps the ceiling pinned to the floor
// (today's static behavior), which is also what happens automatically if
// limiter's writes ever fail for a reason other than the slice not existing
// yet (see tickElastic).
func New(limits Limits, probe core.HostProbe, limiter SliceLimiter, opts Options, logger *slog.Logger) (*Admitter, error) {
	if limits.MemoryBudget <= 0 {
		return nil, fmt.Errorf("admission: memory budget must be positive, got %d", limits.MemoryBudget)
	}
	if limits.MaxRunners <= 0 {
		return nil, fmt.Errorf("admission: max runners must be positive, got %d", limits.MaxRunners)
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.ProbeTTL <= 0 {
		opts.ProbeTTL = 2 * time.Second
	}
	if opts.WaitWindow <= 0 {
		opts.WaitWindow = 2 * time.Minute
	}
	if opts.WakeInterval <= 0 {
		opts.WakeInterval = 5 * time.Second
	}
	a := &Admitter{
		limits:     limits,
		probe:      probe,
		limiter:    limiter,
		elastic:    newElasticParams(limits),
		ceiling:    limits.MemoryBudget,
		now:        opts.Now,
		log:        logger,
		opts:       opts,
		m:          newMetrics(),
		changed:    make(chan struct{}, 1),
		tickets:    make(map[string]core.Ticket),
		runners:    make(map[string]int),
		repoMemory: make(map[string]int64),
		waiting:    make(map[string]time.Time),
	}
	if opts.Registerer != nil {
		if err := a.m.register(opts.Registerer); err != nil {
			return nil, fmt.Errorf("admission: register metrics: %w", err)
		}
	}
	a.m.floor.Set(float64(limits.MemoryBudget))
	a.m.ceiling.Set(float64(limits.MemoryBudget))
	return a, nil
}

// TryAcquire reserves capacity for one runner of repoName with profile p.
// repoCap <= 0 means no per-repo cap. Checks run cheapest first and the
// first failing one is reported.
func (a *Admitter) TryAcquire(repoName string, p core.Profile, repoCap int) (core.Ticket, core.Decision) {
	// Probe outside the state lock: reads may touch the filesystem.
	disk := a.readDisk()
	psi := a.readPSI()
	mem := a.readMemUse()
	budget := a.liveBudget()

	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	a.pruneWaitingLocked(now)

	if code, reason := a.checkLocked(repoName, p, repoCap, disk, psi, mem, budget); code != "" {
		a.m.denials.WithLabelValues(code).Inc()
		a.lastDenial, a.lastDenialAt = reason, now
		// A repo at its own cap isn't competing for shared capacity.
		if code != reasonRepoCap {
			a.waiting[repoName] = now
		}
		a.log.Debug("admission denied", "repo", repoName, "profile", p.Name, "reason", reason)
		return core.Ticket{}, core.Decision{Reason: reason}
	}

	t := core.Ticket{ID: newTicketID(), RepoName: repoName, Memory: p.MemoryReserve, Granted: now}
	a.addLocked(t)
	delete(a.waiting, repoName)
	return t, core.Decision{Admitted: true}
}

// Denial reason codes, used as the metric label (low cardinality).
const (
	reasonMaxRunners     = "max_runners"
	reasonRepoCap        = "repo_cap"
	reasonFairShare      = "fair_share"
	reasonMemoryBudget   = "memory_budget"
	reasonMemoryInUse    = "memory_in_use"
	reasonDiskProbe      = "disk_probe"
	reasonDiskUsed       = "disk_used"
	reasonDiskFree       = "disk_free"
	reasonInodes         = "inodes"
	reasonMemoryPressure = "memory_pressure"
	reasonIOPressure     = "io_pressure"
	reasonCPUPressure    = "cpu_pressure"
)

func (a *Admitter) checkLocked(repo string, p core.Profile, repoCap int, disk diskReading, psi psiReading, mem memReading, budget int64) (code, reason string) {
	l := a.limits
	if len(a.tickets) >= l.MaxRunners {
		return reasonMaxRunners, fmt.Sprintf("max runners %d reached", l.MaxRunners)
	}
	if repoCap > 0 && a.runners[repo] >= repoCap {
		return reasonRepoCap, fmt.Sprintf("repo cap %d reached", repoCap)
	}
	if others := a.othersWaitingLocked(repo); others > 0 {
		share := budget / int64(a.contendersLocked(repo))
		if held := a.repoMemory[repo]; held >= share {
			return reasonFairShare, fmt.Sprintf("fair share: repo holds %s (share %s) while %d other repo(s) wait",
				config.FormatBytes(held), config.FormatBytes(share), others)
		}
	}
	if a.reserved+p.MemoryReserve > budget {
		return reasonMemoryBudget, fmt.Sprintf("memory budget: %s reserved + %s > %s",
			config.FormatBytes(a.reserved), config.FormatBytes(p.MemoryReserve), config.FormatBytes(budget))
	}
	// Jobs burst past their reservations; without a reading, skip like PSI.
	if mem.err == nil && mem.used+p.MemoryReserve > budget {
		return reasonMemoryInUse, fmt.Sprintf("memory in use: %s used + %s > %s",
			config.FormatBytes(mem.used), config.FormatBytes(p.MemoryReserve), config.FormatBytes(budget))
	}
	if disk.err != nil {
		// Fail closed: without disk facts a new job could fill the volume.
		return reasonDiskProbe, fmt.Sprintf("disk check failed: %v", disk.err)
	}
	if l.DiskStopPercent > 0 && disk.usedPct >= l.DiskStopPercent {
		return reasonDiskUsed, fmt.Sprintf("disk %.0f%% >= %.0f%%", disk.usedPct, l.DiskStopPercent)
	}
	if l.DiskMinFree > 0 && disk.freeBytes < l.DiskMinFree {
		return reasonDiskFree, fmt.Sprintf("disk free %s < %s", config.FormatBytes(disk.freeBytes), config.FormatBytes(l.DiskMinFree))
	}
	if l.MinFreeInodesPercent > 0 && disk.inodesFreePct < l.MinFreeInodesPercent {
		return reasonInodes, fmt.Sprintf("inodes free %.1f%% < %.0f%%", disk.inodesFreePct, l.MinFreeInodesPercent)
	}
	// Without PSI support (old kernel, psi=0) pressure checks are skipped
	// rather than blocking CI forever; readPSI logs the failure.
	if psi.err == nil {
		for _, c := range []struct {
			code, name string
			v, max     float64
		}{
			{reasonMemoryPressure, "memory", psi.v.Memory, l.MaxMemoryPressure},
			{reasonIOPressure, "io", psi.v.IO, l.MaxIOPressure},
			{reasonCPUPressure, "cpu", psi.v.CPU, l.MaxCPUPressure},
		} {
			if c.max > 0 && c.v > c.max {
				return c.code, fmt.Sprintf("%s pressure %.1f > %g", c.name, c.v, c.max)
			}
		}
	}
	return "", ""
}

func (a *Admitter) othersWaitingLocked(repo string) int {
	n := len(a.waiting)
	if _, self := a.waiting[repo]; self {
		n--
	}
	return n
}

// contendersLocked counts distinct repos that hold or want capacity,
// including repo itself.
func (a *Admitter) contendersLocked(repo string) int {
	set := map[string]struct{}{repo: {}}
	for r, n := range a.runners {
		if n > 0 {
			set[r] = struct{}{}
		}
	}
	for r := range a.waiting {
		set[r] = struct{}{}
	}
	return len(set)
}

func (a *Admitter) pruneWaitingLocked(now time.Time) {
	for r, at := range a.waiting {
		if now.Sub(at) > a.opts.WaitWindow {
			delete(a.waiting, r)
		}
	}
}

func (a *Admitter) addLocked(t core.Ticket) {
	a.tickets[t.ID] = t
	a.reserved += t.Memory
	a.runners[t.RepoName]++
	a.repoMemory[t.RepoName] += t.Memory
	a.m.reserved.Set(float64(a.reserved))
}

// Release returns a ticket's reservation. Releasing an unknown or already
// released ticket is a no-op.
func (a *Admitter) Release(t core.Ticket) {
	a.mu.Lock()
	held, ok := a.tickets[t.ID]
	if ok {
		delete(a.tickets, t.ID)
		a.reserved -= held.Memory
		a.repoMemory[held.RepoName] -= held.Memory
		if a.runners[held.RepoName]--; a.runners[held.RepoName] <= 0 {
			delete(a.runners, held.RepoName)
			delete(a.repoMemory, held.RepoName)
		}
		a.m.reserved.Set(float64(a.reserved))
	}
	a.mu.Unlock()
	if ok {
		a.notify()
	}
}

// Readopt restores the reservation of a runner that survived a daemon
// restart. It bypasses every limit: the runner is already running. A ticket
// without an ID gets one; readopting a held ID is a no-op. It returns the
// ticket to release later.
func (a *Admitter) Readopt(t core.Ticket) core.Ticket {
	if t.ID == "" {
		t.ID = newTicketID()
	}
	if t.Granted.IsZero() {
		t.Granted = a.now()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if held, ok := a.tickets[t.ID]; ok {
		return held
	}
	a.addLocked(t)
	return t
}

// Changed fires (coalesced, never blocking the sender) when capacity may
// have freed up.
func (a *Admitter) Changed() <-chan struct{} { return a.changed }

func (a *Admitter) notify() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

// Run refreshes host readings and, while any repo is waiting, fires Changed
// every WakeInterval so waiters re-check after disk or pressure recovers. It
// also recomputes the elastic memory ceiling every MemoryCeilingInterval and,
// when it moved enough, writes it live to the slice's cgroup. It returns when
// ctx is done.
func (a *Admitter) Run(ctx context.Context) error {
	tick := time.NewTicker(a.opts.WakeInterval)
	defer tick.Stop()
	elasticTick := time.NewTicker(a.elastic.interval)
	defer elasticTick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-elasticTick.C:
			a.tickElastic()
			continue
		case <-tick.C:
		}
		a.readDisk()
		a.readPSI()
		a.readMemUse()
		a.mu.Lock()
		a.pruneWaitingLocked(a.now())
		waiting := len(a.waiting) > 0
		a.mu.Unlock()
		if waiting {
			a.notify()
		}
	}
}

// liveBudget is the ceiling TryAcquire admits against right now: the floor,
// or higher when the elastic ceiling has grown.
func (a *Admitter) liveBudget() int64 {
	a.ceilingMu.RLock()
	defer a.ceilingMu.RUnlock()
	return a.ceiling
}

// tickElastic recomputes the elastic ceiling from live free memory and, if
// it moved past the hysteresis band, writes memory.high/memory.max to the
// slice's cgroup. Any failure other than the slice not existing yet (no jobs
// running) permanently disables growth for this process: the ceiling reverts
// to the floor and stays there, exactly like before this feature existed.
func (a *Admitter) tickElastic() {
	if a.limiter == nil {
		return
	}
	mp, ok := a.probe.(MemAvailableProber)
	if !ok {
		return
	}
	a.ceilingMu.RLock()
	degraded := a.degraded
	cur := a.ceiling
	a.ceilingMu.RUnlock()
	if degraded {
		return
	}

	avail, err := mp.MemAvailable()
	if err != nil {
		a.log.Warn("MemAvailable unavailable; elastic ceiling unchanged", "err", err)
		return
	}
	floor := a.limits.MemoryBudget
	next := computeCeiling(floor, avail, a.elastic.safetyMargin, a.elastic.maxCeiling)
	if !crossedHysteresis(cur, next) {
		return
	}

	err = a.limiter.SetLimits(next, liveMax(next, a.elastic.highMaxSlack))
	a.ceilingMu.Lock()
	defer a.ceilingMu.Unlock()
	switch {
	case err == nil:
		a.ceiling = next
		a.m.ceiling.Set(float64(next))
	case errors.Is(err, fs.ErrNotExist):
		// No jobs running yet: nothing to squeeze, and the write will
		// succeed once the slice's cgroup exists. Still safe to admit
		// against the higher ceiling in the meantime.
		a.ceiling = next
		a.m.ceiling.Set(float64(next))
	default:
		// Permission denied or some other non-transient failure: the
		// limiter already logged it once. Revert and stop trying.
		a.degraded = true
		a.ceiling = floor
		a.m.ceiling.Set(float64(floor))
	}
}

// Snapshot reports the current budget and host readings.
func (a *Admitter) Snapshot() core.BudgetSnapshot {
	disk := a.readDisk()
	psi := a.readPSI()
	mem := a.readMemUse()
	budget := a.liveBudget()
	a.mu.Lock()
	defer a.mu.Unlock()
	return core.BudgetSnapshot{
		MemoryBudget:     budget,
		MemoryFloor:      a.limits.MemoryBudget,
		MemoryCeiling:    budget,
		MemoryCeilingMax: a.elastic.maxCeiling,
		MemoryReserved:   a.reserved,
		MemoryInUse:      mem.used,
		Runners:          len(a.tickets),
		MaxRunners:       a.limits.MaxRunners,
		DiskUsedPct:      disk.usedPct,
		DiskFreeBytes:    disk.freeBytes,
		InodesFreePct:    disk.inodesFreePct,
		PSI:              psi.v,
		LastDenial:       a.lastDenial,
		LastDenialAt:     a.lastDenialAt,
		PerRepo:          maps.Clone(a.runners),
	}
}

func (a *Admitter) readDisk() diskReading {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	now := a.now()
	if !a.disk.at.IsZero() && now.Sub(a.disk.at) < a.opts.ProbeTTL {
		return a.disk
	}
	used, free, inodes, err := a.probe.Disk(a.limits.DataDir)
	a.disk = diskReading{at: now, usedPct: used, freeBytes: free, inodesFreePct: inodes, err: err}
	// Log transitions only; the reading refreshes every ProbeTTL.
	switch {
	case err != nil && !a.diskFailed:
		a.log.Warn("disk probe failed; admission paused", "path", a.limits.DataDir, "err", err)
	case err == nil && a.diskFailed:
		a.log.Info("disk probe recovered", "path", a.limits.DataDir)
	}
	a.diskFailed = err != nil
	if err == nil {
		a.m.diskUsed.Set(used / 100)
	}
	return a.disk
}

func (a *Admitter) readPSI() psiReading {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	now := a.now()
	if !a.psi.at.IsZero() && now.Sub(a.psi.at) < a.opts.ProbeTTL {
		return a.psi
	}
	v, err := a.probe.PSI()
	a.psi = psiReading{at: now, v: v, err: err}
	switch {
	case err != nil && !a.psiFailed:
		a.log.Warn("PSI unavailable; pressure checks skipped", "err", err)
	case err == nil && a.psiFailed:
		a.log.Info("PSI available again")
	}
	a.psiFailed = err != nil
	if err == nil {
		a.m.psi.WithLabelValues("cpu").Set(v.CPU)
		a.m.psi.WithLabelValues("memory").Set(v.Memory)
		a.m.psi.WithLabelValues("io").Set(v.IO)
	}
	return a.psi
}

func (a *Admitter) readMemUse() memReading {
	a.probeMu.Lock()
	defer a.probeMu.Unlock()
	now := a.now()
	if !a.memUse.at.IsZero() && now.Sub(a.memUse.at) < a.opts.ProbeTTL {
		return a.memUse
	}
	var used int64
	err := errNoSliceProbe
	if mp, ok := a.probe.(SliceMemoryProber); ok {
		used, err = mp.SliceMemoryUsage()
	}
	a.memUse = memReading{at: now, used: used, err: err}
	switch {
	case err != nil && !a.memFailed:
		a.log.Warn("CI slice memory use unavailable; admission counts reservations only", "err", err)
	case err == nil && a.memFailed:
		a.log.Info("CI slice memory use available again")
	}
	a.memFailed = err != nil
	if err == nil {
		a.m.inUse.Set(float64(used))
	}
	return a.memUse
}

func newTicketID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails on Linux
	return hex.EncodeToString(b[:])
}

type metrics struct {
	denials  *prometheus.CounterVec
	reserved prometheus.Gauge
	inUse    prometheus.Gauge
	floor    prometheus.Gauge
	ceiling  prometheus.Gauge
	diskUsed prometheus.Gauge
	psi      *prometheus.GaugeVec
}

func newMetrics() metrics {
	return metrics{
		denials: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "lantern", Name: "admission_denials_total",
			Help: "Runner admissions denied, by reason.",
		}, []string{"reason"}),
		reserved: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "memory_reserved_bytes",
			Help: "Sum of memory reservations of admitted runners.",
		}),
		inUse: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "memory_in_use_bytes",
			Help: "Memory the CI slice actually uses (memory.current minus inactive page cache).",
		}),
		floor: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "memory_budget_bytes",
			Help: "Static admission floor (resources.memoryBudget): CI is always entitled to at least this much.",
		}),
		ceiling: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "memory_ceiling_bytes",
			Help: "Live admission ceiling TryAcquire enforces now (the floor, or higher when elastic growth is active).",
		}),
		diskUsed: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "disk_used_ratio",
			Help: "Used fraction of the data volume (0-1).",
		}),
		psi: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "lantern", Name: "psi_some_avg10",
			Help: "Pressure stall information: avg10 \"some\" percentage.",
		}, []string{"resource"}),
	}
}

func (m metrics) register(r prometheus.Registerer) error {
	for _, c := range []prometheus.Collector{m.denials, m.reserved, m.inUse, m.floor, m.ceiling, m.diskUsed, m.psi} {
		if err := r.Register(c); err != nil {
			return err
		}
	}
	return nil
}
