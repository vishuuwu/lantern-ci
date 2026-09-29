// Package controller is the heart of lanternd. It implements core.Control
// and runs, per Repository, a reconciler that validates the repository with
// preflight, registers a GitHub Actions runner scale set, and keeps a
// long-poll listener session open. The listener reports how many jobs are
// assigned; a per-repository pump starts single-use JIT runners for them as
// admission, the circuit breaker and warm-cache leases allow. A single exit
// consumer returns every resource a runner held exactly once.
//
// Concurrency model: all mutable runtime state (repositories, runners,
// statuses) lives behind Controller.mu, and no I/O happens while it is held.
// Statuses are authoritative in memory while the controller runs and are
// persisted by a coalescing writer.
package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/metrics"
)

// Deps are the collaborators the controller drives. Cache, Alerter, Metrics,
// Clock and Logger are optional.
type Deps struct {
	Store     core.Store
	Creds     core.CredentialStore
	Admitter  core.Admitter
	Breaker   core.Breaker
	Executor  core.Executor
	Cache     core.CacheStore
	Alerter   core.Alerter
	Preflight core.Preflighter
	// GitHubFactory builds a REST client for one repository.
	GitHubFactory func(v1alpha1.Repository, core.Credential) (core.GitHub, error)
	// ScaleSetFactory builds an Actions service client for one repository;
	// production uses NewScaleSetFactory.
	ScaleSetFactory func(v1alpha1.Repository, core.Credential) (ScaleSetAPI, error)
	Metrics         *metrics.Metrics
	Clock           Clock
	Logger          *slog.Logger
}

// RepoDefaults apply to repositories that leave the field unset.
type RepoDefaults struct {
	Labels            []string      // default [self-hosted, lantern]
	MaxConcurrentJobs int           // default 8
	Profile           string        // default "default"
	PreflightInterval time.Duration // default 6h
	// WarmPoolMax caps spec.warmPool.min for every repository. Default 3.
	WarmPoolMax int
}

// Settings are resolved daemon settings (sizes already parsed).
type Settings struct {
	Profiles     map[string]core.Profile
	DefaultImage string
	ExtraEnv     map[string]string
	Defaults     RepoDefaults
	// CacheEnabled is the daemon-wide warm-cache switch; spec.cache.enabled
	// can only turn it off per repository.
	CacheEnabled bool
	// DataDir is informational (reported in warnings); the executor and cache
	// own the layout.
	DataDir            string
	Version            string
	RunnerGroupDefault string // default "default"

	// StopGrace is passed to Executor.Stop. Default 30s.
	StopGrace time.Duration
	// DrainTimeout bounds how long Delete waits for running jobs. Default 10m.
	DrainTimeout time.Duration
	// EvictAtPercent triggers cache GC; GC aims 5 points below it. Default 70.
	EvictAtPercent float64
	// CacheGCInterval is the minimum spacing between GC runs. Default 10m.
	CacheGCInterval time.Duration
	// SessionOwner names this daemon on the Actions service. Default hostname.
	SessionOwner string
	// Host, Runtime and Warnings are reported verbatim by Status.
	Host     core.HostFacts
	Runtime  string
	Warnings []string
	// ConsoleURL is reported by Status ("" = console disabled).
	ConsoleURL   string
	MemoryBudget int64
	MemoryMax    int64
}

const (
	maintenanceInterval  = 15 * time.Second
	admissionRetry       = 30 * time.Second // safety net if Changed() is never signalled
	awaitingCompletionTT = 2 * time.Minute
	maxInflightStarts    = 4
	sessionCloseTimeout  = 10 * time.Second
	stableRun            = 2 * time.Minute // a run this long resets backoff
	maxSessionFailures   = 5
	sessionConflictWait  = 30 * time.Second
	waitingEventInterval = 5 * time.Minute
	skippedEventInterval = 10 * time.Minute
	tokenExpiryWarning   = 7 * 24 * time.Hour
	// defaultWarmPoolMax is the fallback for Settings.Defaults.WarmPoolMax.
	defaultWarmPoolMax = 3
	// defaultWarmPoolTTL is used when spec.warmPool.min > 0 and ttl is unset
	// (defaulting in api/v1alpha1 normally fills this in first).
	defaultWarmPoolTTL = 15 * time.Minute
)

// Optional capabilities discovered by type assertion so the core contracts
// stay frozen. See docs/CONTRACT-CHANGES.md.
type (
	ticketReadopter interface {
		Readopt(core.Ticket) core.Ticket
	}
	leaseReclaimer interface {
		Reclaim(activeLeaseIDs []string) error
	}
	// repoCacheLimiter applies spec.cache.maxLeases/maxBytes; zero values
	// restore the cache's defaults.
	repoCacheLimiter interface {
		SetRepoCacheLimits(repoName string, maxLeases int, maxBytes int64)
	}
)

// Controller implements core.Control.
type Controller struct {
	deps  Deps
	set   Settings
	log   *slog.Logger
	clk   Clock
	m     *metrics.Metrics
	owner string

	startedAt time.Time

	mu      sync.Mutex
	running bool
	runCtx  context.Context
	repos   map[string]*repoRuntime
	runners map[string]*runner
	dirty   map[string]struct{}
	gcBusy  bool
	lastGC  time.Time

	statusKick chan struct{}
	statusMu   sync.Mutex // serialises status snapshots+writes
	runnerMu   sync.Mutex // serialises runner record snapshots+writes
	wg         sync.WaitGroup
}

var _ core.Control = (*Controller)(nil)

// repoRuntime is the live state of one repository. Fields are guarded by
// Controller.mu unless noted.
type repoRuntime struct {
	name     string
	repo     v1alpha1.Repository // latest stored spec+metadata
	status   v1alpha1.RepositoryStatus
	deleting bool

	// reconciler lifecycle
	gen    int64
	cancel context.CancelFunc
	done   chan struct{}

	// scaling
	desired int // max(assigned, warmMin), clamped to cap: the pump's target
	// assigned is the scaleset-reported job demand alone (what desired used
	// to be before spec.warmPool); status.PendingJobs is derived from it so
	// warm-pool topping-up never reads as jobs waiting.
	assigned      int
	warmMin       int           // resolved+clamped spec.warmPool.min; 0 = disabled
	warmTTL       time.Duration // resolved spec.warmPool.ttl
	runners       map[string]*runner
	awaiting      map[string]time.Time // runner names that exited mid-job; completion not yet seen
	inflight      int
	startFailures int
	startRetryAt  time.Time
	api           ScaleSetAPI // last registered client, for runner cleanup
	wake          chan struct{}
	exitSig       chan struct{} // closed and replaced whenever a runner exits

	waitReason        string
	waitEventAt       time.Time
	warmDegradeReason string
	warmDegradeAt     time.Time // throttles "warm pool short of min" events
	canarySince       time.Time
	canaryGen         int64 // generation a dispatch canary was sent for
	defaultBranch     string
	preflighting      bool
	skipEventAt       map[string]time.Time // job -> last "Skipped job" event

	peaks []int64 // memory peaks of the last jobs, oldest first
}

type runner struct {
	id, repo     string
	state        string // starting|idle|busy
	completed    bool   // JobCompleted seen
	result       string
	ticket       core.Ticket
	hasTicket    bool
	profile      core.Profile // as admitted: reserve raised to the learned one
	lease        *core.Lease
	containerID  string
	ghRunnerID   int64
	createdAt    time.Time
	startedAt    time.Time
	jobStartedAt time.Time
	jobID        string
	jobName      string
	workflowRef  string
	// warm is true when this runner was started to fill spec.warmPool.min
	// rather than to cover a scaleset-reported assigned job (decided once,
	// at creation, from the active count vs assigned demand at that
	// moment). It is lower priority than a non-warm runner for admission:
	// see evictWarmRunner.
	warm bool
	// warmHit is set the first time a warm runner is assigned a job, so a
	// redelivered JobStarted message cannot double-count the hit.
	warmHit bool
}

const (
	stateStarting = "starting"
	stateIdle     = "idle"
	stateBusy     = "busy"
)

func (r *runner) record() core.RunnerRecord {
	rec := core.RunnerRecord{
		ID: r.id, RepoName: r.repo, ContainerID: r.containerID, State: r.state,
		JobID: r.jobID, JobName: r.jobName, WorkflowRef: r.workflowRef, CreatedAt: r.createdAt,
	}
	if r.completed {
		rec.JobResult = r.result
	}
	if r.hasTicket {
		rec.TicketMem = r.ticket.Memory
	}
	if r.lease != nil {
		rec.LeaseID = r.lease.ID
	}
	if !r.startedAt.IsZero() {
		t := r.startedAt
		rec.StartedAt = &t
	}
	return rec
}

// New validates deps and applies defaults to settings.
func New(deps Deps, set Settings) (*Controller, error) {
	var missing []string
	for name, ok := range map[string]bool{
		"Store": deps.Store != nil, "Creds": deps.Creds != nil, "Admitter": deps.Admitter != nil,
		"Breaker": deps.Breaker != nil, "Executor": deps.Executor != nil, "Preflight": deps.Preflight != nil,
		"GitHubFactory": deps.GitHubFactory != nil, "ScaleSetFactory": deps.ScaleSetFactory != nil,
	} {
		if !ok {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("controller: missing dependencies: %s", strings.Join(missing, ", "))
	}
	if deps.Clock == nil {
		deps.Clock = RealClock()
	}
	if deps.Logger == nil {
		deps.Logger = slog.New(slog.DiscardHandler)
	}
	if deps.Metrics == nil {
		deps.Metrics = metrics.New(nil)
	}
	if len(set.Defaults.Labels) == 0 {
		set.Defaults.Labels = v1alpha1.DefaultLabels()
	}
	if set.Defaults.MaxConcurrentJobs <= 0 {
		set.Defaults.MaxConcurrentJobs = 8
	}
	if set.Defaults.Profile == "" {
		set.Defaults.Profile = v1alpha1.DefaultProfile
	}
	if set.Defaults.PreflightInterval <= 0 {
		set.Defaults.PreflightInterval = 6 * time.Hour
	}
	if set.Defaults.WarmPoolMax <= 0 {
		set.Defaults.WarmPoolMax = defaultWarmPoolMax
	}
	if set.RunnerGroupDefault == "" {
		set.RunnerGroupDefault = defaultRunnerGroup
	}
	if set.StopGrace <= 0 {
		set.StopGrace = 30 * time.Second
	}
	if set.DrainTimeout <= 0 {
		set.DrainTimeout = 10 * time.Minute
	}
	if set.EvictAtPercent <= 0 {
		set.EvictAtPercent = 70
	}
	if set.CacheGCInterval <= 0 {
		set.CacheGCInterval = 10 * time.Minute
	}
	if set.SessionOwner == "" {
		h, err := os.Hostname()
		if err != nil || h == "" {
			h = "lantern"
		}
		set.SessionOwner = h
	}
	return &Controller{
		deps:       deps,
		set:        set,
		log:        deps.Logger,
		clk:        deps.Clock,
		m:          deps.Metrics,
		owner:      set.SessionOwner,
		startedAt:  deps.Clock.Now(),
		repos:      map[string]*repoRuntime{},
		runners:    map[string]*runner{},
		dirty:      map[string]struct{}{},
		statusKick: make(chan struct{}, 1),
	}, nil
}

// Run adopts surviving runner containers, starts one reconciler per stored
// repository and blocks until ctx ends. It also runs Executor.Run; callers
// must not run the executor themselves. Running job containers are left
// alone on shutdown so the next boot adopts them.
func (c *Controller) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c.mu.Lock()
	if c.running || c.runCtx != nil {
		c.mu.Unlock()
		return errors.New("controller: Run called twice")
	}
	c.running = true
	c.runCtx = ctx
	c.mu.Unlock()

	repos, err := c.deps.Store.ListRepositories(ctx)
	if err != nil {
		c.stopRunning()
		return fmt.Errorf("listing repositories: %w", err)
	}
	c.mu.Lock()
	for _, r := range repos {
		c.newRuntimeLocked(r)
	}
	c.mu.Unlock()
	c.seedPeaks(ctx)

	if err := c.adopt(ctx, repos); err != nil {
		c.stopRunning()
		return err
	}

	execErr := make(chan error, 1)
	c.goTracked(func() { c.consumeExits(ctx) })
	c.goTracked(func() {
		if err := c.deps.Executor.Run(ctx); err != nil && ctx.Err() == nil {
			execErr <- err
		}
	})
	c.goTracked(func() { c.fanOutAdmission(ctx) })
	c.goTracked(func() { c.statusWriter(ctx) })
	c.goTracked(func() { c.maintenance(ctx) })

	c.mu.Lock()
	for _, rs := range c.repos {
		c.startReconcilerLocked(rs)
	}
	c.mu.Unlock()
	c.log.Info("controller running", slog.Int("repositories", len(repos)))

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-execErr:
		runErr = fmt.Errorf("executor: %w", err)
		c.log.Error("executor stopped; shutting down controller", slog.Any("err", err))
	}
	cancel()
	c.stopRunning()
	c.wg.Wait()
	c.flushStatus()
	c.log.Info("controller stopped")
	return runErr
}

func (c *Controller) stopRunning() {
	c.mu.Lock()
	c.running = false
	c.mu.Unlock()
}

// fanOutAdmission turns the single coalesced Changed() channel into a wake-up
// for every repository pump; a plain shared receive would wake only one.
func (c *Controller) fanOutAdmission(ctx context.Context) {
	ch := c.deps.Admitter.Changed()
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ch:
			if !ok {
				return
			}
			c.mu.Lock()
			for _, rs := range c.repos {
				rs.kick()
			}
			c.mu.Unlock()
		}
	}
}

func (rs *repoRuntime) kick() {
	select {
	case rs.wake <- struct{}{}:
	default:
	}
}

func (c *Controller) newRuntimeLocked(r v1alpha1.Repository) *repoRuntime {
	if rs := c.repos[r.Metadata.Name]; rs != nil {
		return rs
	}
	rs := &repoRuntime{
		name:     r.Metadata.Name,
		repo:     r,
		status:   copyStatus(r.Status),
		runners:  map[string]*runner{},
		awaiting: map[string]time.Time{},
		wake:     make(chan struct{}, 1),
		exitSig:  make(chan struct{}),
	}
	// Counters describe live state; stale values from the last run are wrong.
	rs.status.RunningJobs, rs.status.PendingJobs = 0, 0
	c.repos[rs.name] = rs
	return rs
}

// startReconcilerLocked (re)starts rs's reconciler. The new goroutine waits
// for its predecessor to finish so two listeners never share a scale set.
func (c *Controller) startReconcilerLocked(rs *repoRuntime) {
	if !c.running || rs.deleting {
		return
	}
	if rs.cancel != nil {
		rs.cancel()
	}
	prev := rs.done
	ctx, cancel := context.WithCancel(c.runCtx)
	done := make(chan struct{})
	rs.cancel, rs.done, rs.gen = cancel, done, rs.repo.Metadata.Generation
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		defer close(done)
		if prev != nil {
			<-prev
		}
		c.reconcileLoop(ctx, rs)
	}()
}

func (c *Controller) restartReconciler(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if rs := c.repos[name]; rs != nil {
		c.startReconcilerLocked(rs)
	}
}

// goTracked runs f as part of the controller's lifetime. Only call it from a
// goroutine that is itself tracked (or while running), so wg.Add never races
// with a Wait on a zero counter.
func (c *Controller) goTracked(f func()) {
	c.wg.Add(1)
	go func() { defer c.wg.Done(); f() }()
}

func (c *Controller) profileFor(repo v1alpha1.Repository) (core.Profile, error) {
	p, ok := c.set.Profiles[repo.Spec.Profile]
	if !ok {
		return core.Profile{}, fmt.Errorf("profile %q is not defined in the daemon config", repo.Spec.Profile)
	}
	p.Name = repo.Spec.Profile
	return p, nil
}

func (c *Controller) repoCap(repo v1alpha1.Repository) int {
	if repo.Spec.MaxConcurrentJobs > 0 {
		return repo.Spec.MaxConcurrentJobs
	}
	return c.set.Defaults.MaxConcurrentJobs
}

// warmPoolFor resolves spec.warmPool for repo, clamped to
// defaults.WarmPoolMax and the repository's own concurrency cap. min <= 0
// disables the pool (the default: today's behaviour, byte for byte).
func (c *Controller) warmPoolFor(repo v1alpha1.Repository, cap int) (min int, ttl time.Duration) {
	min = repo.Spec.WarmPool.Min
	if min <= 0 {
		return 0, 0
	}
	if max := c.set.Defaults.WarmPoolMax; max > 0 && min > max {
		min = max
	}
	if cap > 0 && min > cap {
		min = cap
	}
	ttl = defaultWarmPoolTTL
	if repo.Spec.WarmPool.TTL != "" {
		if d, err := time.ParseDuration(repo.Spec.WarmPool.TTL); err == nil && d > 0 {
			ttl = d
		}
	}
	return min, ttl
}

func (c *Controller) cacheEnabled(repo v1alpha1.Repository) bool {
	if c.deps.Cache == nil || !c.set.CacheEnabled {
		return false
	}
	return repo.Spec.Cache.Enabled == nil || *repo.Spec.Cache.Enabled
}

// applyCacheLimits hands spec.cache's pool size and byte cap to the cache.
// Validation already rejected unparseable sizes.
func (c *Controller) applyCacheLimits(repo v1alpha1.Repository) {
	cl, ok := c.deps.Cache.(repoCacheLimiter)
	if !ok {
		return
	}
	var maxBytes int64
	if repo.Spec.Cache.MaxBytes != "" {
		b, err := v1alpha1.ParseBytes(repo.Spec.Cache.MaxBytes)
		if err != nil {
			c.log.Warn("ignoring spec.cache.maxBytes", slog.String("repo", repo.Metadata.Name), slog.Any("err", err))
		} else {
			maxBytes = b
		}
	}
	cl.SetRepoCacheLimits(repo.Metadata.Name, repo.Spec.Cache.MaxLeases, maxBytes)
}

func (c *Controller) alert(a core.Alert) {
	if c.deps.Alerter == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.deps.Alerter.Alert(ctx, a)
}
