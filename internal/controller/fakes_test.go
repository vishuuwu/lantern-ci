package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// ---------- clock ----------

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	clk     *fakeClock
	at      time.Time
	ch      chan time.Time
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clk: c, at: c.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		t.fired = true
		t.ch <- c.now
		return t
	}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	active := !t.fired && !t.stopped
	t.stopped = true
	return active
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	keep := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped || t.fired:
		case !t.at.After(c.now):
			t.fired = true
			t.ch <- c.now
		default:
			keep = append(keep, t)
		}
	}
	c.timers = keep
}

func (c *fakeClock) pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			n++
		}
	}
	return n
}

// ---------- store ----------

type fakeStore struct {
	mu      sync.Mutex
	repos   map[string]v1alpha1.Repository
	runners map[string]core.RunnerRecord
	events  []core.Event
	runs    map[string]core.WorkflowRun
}

func newFakeStore() *fakeStore {
	return &fakeStore{repos: map[string]v1alpha1.Repository{}, runners: map[string]core.RunnerRecord{}, runs: map[string]core.WorkflowRun{}}
}

func (s *fakeStore) GetWorkflowRun(_ context.Context, repo string, runID int64) (core.WorkflowRun, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[runMetaKey(repo, runID)]
	return run, ok, nil
}

func (s *fakeStore) PutWorkflowRun(_ context.Context, repo string, run core.WorkflowRun) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.repos[repo]; !ok {
		return fmt.Errorf("workflow run %d: repository %q: %w", run.RunID, repo, core.ErrNotFound)
	}
	if run.FetchedAt.IsZero() {
		run.FetchedAt = time.Now()
	}
	s.runs[runMetaKey(repo, run.RunID)] = run
	return nil
}

func (s *fakeStore) ListWorkflowRuns(_ context.Context, repo string, runIDs []int64) (map[int64]core.WorkflowRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[int64]core.WorkflowRun{}
	for _, id := range runIDs {
		if run, ok := s.runs[runMetaKey(repo, id)]; ok {
			out[id] = run
		}
	}
	return out, nil
}

func (s *fakeStore) UpsertRepository(_ context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.repos[r.Metadata.Name]
	switch {
	case !ok:
		r.Metadata.Generation = 1
	case !reflect.DeepEqual(prev.Spec, r.Spec):
		r.Metadata.Generation = prev.Metadata.Generation + 1
	default:
		r.Metadata.Generation = prev.Metadata.Generation
	}
	s.repos[r.Metadata.Name] = r
	return r, nil
}

func (s *fakeStore) GetRepository(_ context.Context, name string) (v1alpha1.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.repos[name]
	if !ok {
		return r, core.ErrNotFound
	}
	return r, nil
}

func (s *fakeStore) ListRepositories(context.Context) ([]v1alpha1.Repository, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []v1alpha1.Repository
	for _, r := range s.repos {
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStore) DeleteRepository(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.repos[name]; !ok {
		return core.ErrNotFound
	}
	delete(s.repos, name)
	return nil
}

func (s *fakeStore) UpdateStatus(_ context.Context, name string, st v1alpha1.RepositoryStatus) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.repos[name]
	if !ok {
		return core.ErrNotFound
	}
	r.Status = st
	s.repos[name] = r
	return nil
}

func (s *fakeStore) PutRunner(_ context.Context, r core.RunnerRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.JobResult == "" { // like internal/store: a known result is final
		r.JobResult = s.runners[r.ID].JobResult
	}
	s.runners[r.ID] = r
	return nil
}

func (s *fakeStore) SetRunnerJobResult(_ context.Context, id, result string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runners[id]
	if !ok {
		return core.ErrNotFound
	}
	r.JobResult = result
	s.runners[id] = r
	return nil
}

func (s *fakeStore) ListRunners(_ context.Context, activeOnly bool) ([]core.RunnerRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.RunnerRecord
	for _, r := range s.runners {
		if activeOnly && r.FinishedAt != nil {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStore) FinishRunner(_ context.Context, id string, exit core.ExitInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runners[id]
	if !ok {
		return core.ErrNotFound
	}
	t := exit.FinishedAt
	code := exit.ExitCode
	r.FinishedAt, r.ExitCode, r.Infra, r.Reason = &t, &code, exit.Infra, exit.Reason
	r.MemoryPeak, r.OOMKilled, r.MemoryPeakResident = exit.MemoryPeak, exit.OOMKilled, exit.MemoryPeakResident
	r.State = "done"
	if exit.Infra {
		r.State = "failed"
	}
	s.runners[id] = r
	return nil
}

func (s *fakeStore) AppendEvent(_ context.Context, e core.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
	return nil
}

func (s *fakeStore) ListEvents(_ context.Context, repo string, limit int) ([]core.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []core.Event
	for _, e := range s.events {
		if repo == "" || e.RepoName == repo {
			out = append(out, e)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (s *fakeStore) Close() error { return nil }

func (s *fakeStore) countEvents(reason string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.events {
		if e.Reason == reason {
			n++
		}
	}
	return n
}

func (s *fakeStore) runner(id string) (core.RunnerRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runners[id]
	return r, ok
}

// ---------- credentials ----------

type fakeCreds struct {
	mu    sync.Mutex
	creds map[string]core.Credential
}

func (f *fakeCreds) Get(ref string) (core.Credential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.creds[ref]
	if !ok {
		return c, core.ErrNotFound
	}
	return c, nil
}

func (f *fakeCreds) Set(c core.Credential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creds[c.Ref] = c
	return nil
}

func (f *fakeCreds) Delete(ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.creds, ref)
	return nil
}

func (f *fakeCreds) List() ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.creds {
		out = append(out, k)
	}
	return out, nil
}

// ---------- admitter ----------

type fakeAdmitter struct {
	mu        sync.Mutex
	capacity  int
	seq       int
	held      map[string]core.Ticket
	maxHeld   int
	released  map[string]int
	readopted []core.Ticket
	denials   int
	changed   chan struct{}
}

func newFakeAdmitter(capacity int) *fakeAdmitter {
	return &fakeAdmitter{capacity: capacity, held: map[string]core.Ticket{}, released: map[string]int{}, changed: make(chan struct{}, 1)}
}

func (a *fakeAdmitter) TryAcquire(repo string, p core.Profile, _ int) (core.Ticket, core.Decision) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.held) >= a.capacity {
		a.denials++
		return core.Ticket{}, core.Decision{Reason: "memory budget"}
	}
	a.seq++
	t := core.Ticket{ID: fmt.Sprintf("t-%d", a.seq), RepoName: repo, Memory: p.MemoryReserve}
	a.held[t.ID] = t
	a.maxHeld = max(a.maxHeld, len(a.held))
	return t, core.Decision{Admitted: true}
}

func (a *fakeAdmitter) Release(t core.Ticket) {
	a.mu.Lock()
	a.released[t.ID]++
	delete(a.held, t.ID)
	a.mu.Unlock()
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

func (a *fakeAdmitter) Readopt(t core.Ticket) core.Ticket {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.readopted = append(a.readopted, t)
	a.held[t.ID] = t
	return t
}

func (a *fakeAdmitter) Snapshot() core.BudgetSnapshot {
	a.mu.Lock()
	defer a.mu.Unlock()
	return core.BudgetSnapshot{Runners: len(a.held), MaxRunners: a.capacity}
}

func (a *fakeAdmitter) Changed() <-chan struct{} { return a.changed }

func (a *fakeAdmitter) doubleReleases() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, c := range a.released {
		if c > 1 {
			n++
		}
	}
	return n
}

func (a *fakeAdmitter) heldCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.held)
}

// ---------- breaker ----------

type fakeBreaker struct {
	mu        sync.Mutex
	clk       Clock
	threshold int
	states    map[string]*core.BreakerState
}

func newFakeBreaker(clk Clock) *fakeBreaker {
	return &fakeBreaker{clk: clk, threshold: 3, states: map[string]*core.BreakerState{}}
}

func (b *fakeBreaker) st(repo string) *core.BreakerState {
	s := b.states[repo]
	if s == nil {
		s = &core.BreakerState{}
		b.states[repo] = s
	}
	return s
}

func (b *fakeBreaker) Allow(repo string) (bool, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.st(repo)
	if s.Open && b.clk.Now().Before(s.RetryAt) {
		return false, s.RetryAt
	}
	return true, time.Time{}
}

func (b *fakeBreaker) RecordSuccess(repo string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.st(repo)
	s.Open, s.Failures = false, 0
}

func (b *fakeBreaker) RecordFailure(repo, reason string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.st(repo)
	s.Failures++
	s.LastReason = reason
	if s.Failures >= b.threshold {
		wasOpen := s.Open
		s.Open = true
		s.RetryAt = b.clk.Now().Add(time.Minute)
		if !wasOpen {
			s.OpenedCount++
			return true
		}
	}
	return false
}

func (b *fakeBreaker) State(repo string) core.BreakerState {
	b.mu.Lock()
	defer b.mu.Unlock()
	return *b.st(repo)
}

// ---------- executor ----------

type fakeExecutor struct {
	mu       sync.Mutex
	starts   []core.RunnerSpec
	startErr error
	running  map[string]bool
	stopped  []string
	removed  map[string]int
	list     []core.RunnerHandle
	exits    chan core.ExitInfo
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{running: map[string]bool{}, removed: map[string]int{}, exits: make(chan core.ExitInfo, 256)}
}

func (e *fakeExecutor) Preflight(context.Context) error { return nil }

func (e *fakeExecutor) Start(_ context.Context, spec core.RunnerSpec) (core.RunnerHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.starts = append(e.starts, spec)
	if e.startErr != nil {
		return core.RunnerHandle{}, e.startErr
	}
	e.running[spec.ID] = true
	h := core.RunnerHandle{ID: spec.ID, RepoName: spec.RepoName, ContainerID: "c-" + spec.ID, StartedAt: time.Now()}
	if spec.Lease != nil {
		h.LeaseID = spec.Lease.ID
	}
	return h, nil
}

// Stop simulates the container exiting because we stopped it.
func (e *fakeExecutor) Stop(_ context.Context, id string, _ time.Duration) error {
	e.mu.Lock()
	e.stopped = append(e.stopped, id)
	wasRunning := e.running[id]
	delete(e.running, id)
	e.mu.Unlock()
	if wasRunning {
		e.exits <- core.ExitInfo{ID: id, ExitCode: 143, Reason: "stopped"}
	}
	return nil
}

func (e *fakeExecutor) Remove(_ context.Context, id string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.removed[id]++
	return nil
}

func (e *fakeExecutor) List(context.Context) ([]core.RunnerHandle, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, h := range e.list {
		e.running[h.ID] = true
	}
	return slices.Clone(e.list), nil
}

func (e *fakeExecutor) Exits() <-chan core.ExitInfo { return e.exits }

func (e *fakeExecutor) Run(ctx context.Context) error {
	<-ctx.Done()
	return nil
}

// exit makes a running runner exit as the executor would report it.
func (e *fakeExecutor) exit(id string, code int, infra bool) {
	e.mu.Lock()
	delete(e.running, id)
	e.mu.Unlock()
	e.exits <- core.ExitInfo{ID: id, ExitCode: code, Infra: infra, Reason: fmt.Sprintf("exit %d", code), FinishedAt: time.Now()}
}

func (e *fakeExecutor) startIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var ids []string
	for _, s := range e.starts {
		ids = append(ids, s.ID)
	}
	return ids
}

func (e *fakeExecutor) startCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.starts)
}

func (e *fakeExecutor) runningIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var ids []string
	for _, s := range e.starts {
		if e.running[s.ID] {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func (e *fakeExecutor) wasStopped(id string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Contains(e.stopped, id)
}

func (e *fakeExecutor) stoppedCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.stopped)
}

// startSpec returns the RunnerSpec Start was called with for id, if any.
func (e *fakeExecutor) startSpec(id string) (core.RunnerSpec, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.starts {
		if s.ID == id {
			return s, true
		}
	}
	return core.RunnerSpec{}, false
}

// ---------- cache ----------

type fakeCache struct {
	mu           sync.Mutex
	seq          int
	released     map[string]int
	healthy      map[string]bool
	purged       []string
	reclaimed    []string
	reclaimCalls int
	gcTargets    []int64
	limits       map[string][2]int64
	pruned       []string
}

func newFakeCache() *fakeCache {
	return &fakeCache{released: map[string]int{}, healthy: map[string]bool{}}
}

func (c *fakeCache) Acquire(_ context.Context, repo string) (*core.Lease, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	return &core.Lease{ID: fmt.Sprintf("l-%d", c.seq), RepoName: repo, Fresh: c.seq == 1}, nil
}

func (c *fakeCache) Release(_ context.Context, l *core.Lease, healthy bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released[l.ID]++
	c.healthy[l.ID] = healthy
	return nil
}

func (c *fakeCache) ReleasePruned(_ context.Context, l *core.Lease) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.released[l.ID]++
	c.pruned = append(c.pruned, l.ID)
	return nil
}

func (c *fakeCache) Purge(_ context.Context, repo string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.purged = append(c.purged, repo)
	return nil
}

func (c *fakeCache) GC(_ context.Context, target int64) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gcTargets = append(c.gcTargets, target)
	return 0, nil
}

func (c *fakeCache) Usage() map[string]int64 { return map[string]int64{} }

func (c *fakeCache) SetRepoCacheLimits(repo string, maxLeases int, maxBytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limits == nil {
		c.limits = map[string][2]int64{}
	}
	c.limits[repo] = [2]int64{int64(maxLeases), maxBytes}
}

func (c *fakeCache) limitsOf(repo string) ([2]int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l, ok := c.limits[repo]
	return l, ok
}

func (c *fakeCache) Reclaim(ids []string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reclaimCalls++
	c.reclaimed = append(c.reclaimed, ids...)
	return nil
}

func (c *fakeCache) doubleReleases() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, v := range c.released {
		if v > 1 {
			n++
		}
	}
	return n
}

// ---------- alerter, preflight, github ----------

type fakeAlerter struct {
	mu     sync.Mutex
	alerts []core.Alert
}

func (a *fakeAlerter) Alert(_ context.Context, al core.Alert) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.alerts = append(a.alerts, al)
}

func (a *fakeAlerter) keys() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, al := range a.alerts {
		out = append(out, al.Key)
	}
	return out
}

type fakePreflighter struct {
	mu      sync.Mutex
	runs    int
	failing string // condition type to report False, "" for none
	expires *time.Time
	// unreachable reports CredentialValid Unknown with no token facts, as
	// preflight does when GitHub cannot be reached.
	unreachable bool
	jobs        []core.JobInfo // reported as PreflightResult.Jobs
	labels      []string       // reported as PreflightResult.Labels
	lastRepo    v1alpha1.Repository
	lastCred    core.Credential
}

func (p *fakePreflighter) Run(_ context.Context, repo v1alpha1.Repository, cred core.Credential) core.PreflightResult {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.runs++
	p.lastRepo, p.lastCred = repo, cred
	var res core.PreflightResult
	for _, t := range []string{v1alpha1.CondCredentialValid, v1alpha1.CondRepoAccessible, v1alpha1.CondPermissionsSufficient, v1alpha1.CondActionsPolicyOK, v1alpha1.CondWorkflowsCompatible} {
		c := cond(t, v1alpha1.ConditionTrue, "OK", "ok")
		if t == p.failing {
			c = cond(t, v1alpha1.ConditionFalse, "Broken", "fix it")
		}
		if p.unreachable {
			c = cond(t, v1alpha1.ConditionUnknown, "ProbeFailed", "GitHub unreachable")
		}
		res.Conditions = append(res.Conditions, c)
	}
	if p.unreachable {
		return res
	}
	res.Token.Kind = "fine-grained-pat"
	res.Token.ExpiresAt = p.expires
	res.Repo.DefaultBranch = "main"
	res.Jobs = slices.Clone(p.jobs)
	res.Labels = slices.Clone(p.labels)
	return res
}

func (p *fakePreflighter) setFailing(t string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failing = t
}

func (p *fakePreflighter) runCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runs
}

type fakeGitHub struct {
	mu      sync.Mutex
	vars    map[string]string
	runners []core.GitHubRunner
	deleted []int64
	runs    map[int64]core.WorkflowRun
}

func (g *fakeGitHub) Probe(context.Context) (core.RepoInfo, core.TokenInfo, error) {
	return core.RepoInfo{}, core.TokenInfo{}, nil
}
func (g *fakeGitHub) CheckPermission(context.Context, string) (bool, string, error) {
	return true, "", nil
}
func (g *fakeGitHub) ActionsPermissions(context.Context) (core.ActionsPolicy, error) {
	return core.ActionsPolicy{}, nil
}
func (g *fakeGitHub) ListWorkflowFiles(context.Context, string) (map[string][]byte, error) {
	return nil, nil
}
func (g *fakeGitHub) ListVariables(context.Context) (map[string]string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return maps(g.vars), nil
}
func (g *fakeGitHub) SetVariable(_ context.Context, name, value string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.vars[name] = value
	return nil
}
func (g *fakeGitHub) DeleteVariable(_ context.Context, name string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.vars, name)
	return nil
}
func (g *fakeGitHub) DispatchWorkflow(context.Context, string, string) (int64, error) { return 1, nil }
func (g *fakeGitHub) ListRunners(context.Context) ([]core.GitHubRunner, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.runners), nil
}
func (g *fakeGitHub) DeleteRunner(_ context.Context, id int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deleted = append(g.deleted, id)
	return nil
}
func (g *fakeGitHub) GetWorkflowRun(_ context.Context, runID int64) (core.WorkflowRun, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	run, ok := g.runs[runID]
	if !ok {
		return core.WorkflowRun{}, fmt.Errorf("run %d: %w", runID, core.ErrNotFound)
	}
	return run, nil
}

func maps(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ---------- scale set ----------

type fakeScaleSet struct {
	mu              sync.Mutex
	nextID          int
	sets            map[int]*scaleset.RunnerScaleSet
	created         int
	updated         []scaleset.RunnerScaleSet
	deleted         []int
	removed         []int64
	jitSeq          int
	sessionErr      error
	sessionAttempts int
	sessions        []*fakeSession
	initialAssigned int
}

func newFakeScaleSet() *fakeScaleSet {
	return &fakeScaleSet{nextID: 100, sets: map[int]*scaleset.RunnerScaleSet{}}
}

func (f *fakeScaleSet) GetRunnerScaleSet(_ context.Context, groupID int, name string) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.sets {
		if s.Name == name && s.RunnerGroupID == groupID {
			cp := *s
			return &cp, nil
		}
	}
	return nil, nil
}

func (f *fakeScaleSet) CreateRunnerScaleSet(_ context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	cp := *rs
	cp.ID = f.nextID
	f.sets[cp.ID] = &cp
	f.created++
	out := cp
	return &out, nil
}

func (f *fakeScaleSet) UpdateRunnerScaleSet(_ context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.sets[id]
	if !ok {
		return nil, errors.New("404 not found")
	}
	cur.Labels = rs.Labels
	f.updated = append(f.updated, *rs)
	out := *cur
	return &out, nil
}

func (f *fakeScaleSet) DeleteRunnerScaleSet(_ context.Context, id int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.sets, id)
	f.deleted = append(f.deleted, id)
	return nil
}

func (f *fakeScaleSet) GetRunnerGroupByName(_ context.Context, name string) (*scaleset.RunnerGroup, error) {
	return &scaleset.RunnerGroup{ID: 7, Name: name}, nil
}

func (f *fakeScaleSet) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jitSeq++
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: f.jitSeq, Name: s.Name},
		EncodedJITConfig: "jit-" + s.Name,
	}, nil
}

func (f *fakeScaleSet) GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error) {
	return nil, nil
}

func (f *fakeScaleSet) RemoveRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, id)
	return nil
}

func (f *fakeScaleSet) MessageSessionClient(_ context.Context, _ int, _ string) (SessionClient, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessionAttempts++
	if f.sessionErr != nil {
		return nil, f.sessionErr
	}
	s := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 64)}
	s.stats = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: f.initialAssigned}
	f.sessions = append(f.sessions, s)
	return s, nil
}

func (f *fakeScaleSet) attempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessionAttempts
}

func (f *fakeScaleSet) session(i int) *fakeSession {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i < 0 {
		i += len(f.sessions)
	}
	if i < 0 || i >= len(f.sessions) {
		return nil
	}
	return f.sessions[i]
}

func (f *fakeScaleSet) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

type fakeSession struct {
	mu       sync.Mutex
	msgs     chan *scaleset.RunnerScaleSetMessage
	stats    *scaleset.RunnerScaleSetStatistic
	closed   bool
	nextID   int
	acquired [][]int64 // every AcquireJobs call
}

func (s *fakeSession) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case m := <-s.msgs:
		return m, nil
	}
}

func (s *fakeSession) DeleteMessage(context.Context, int) error { return nil }

func (s *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acquired = append(s.acquired, slices.Clone(ids))
	return ids, nil
}

func (s *fakeSession) acquireCalls() [][]int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.acquired)
}

func (s *fakeSession) Session() scaleset.RunnerScaleSetSession {
	var sess scaleset.RunnerScaleSetSession
	sess.SessionID[0] = 1
	sess.Statistics = s.stats
	return sess
}

func (s *fakeSession) Close(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// send delivers one message with the given assigned count and job events.
func (s *fakeSession) send(assigned int, started []string, completed map[string]string) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.mu.Unlock()
	m := &scaleset.RunnerScaleSetMessage{MessageID: id, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
	now := time.Now()
	for _, r := range started {
		js := &scaleset.JobStarted{RunnerName: r}
		js.JobDisplayName = "job-" + r
		js.QueueTime = now.Add(-5 * time.Second)
		js.RunnerAssignTime = now
		m.JobStartedMessages = append(m.JobStartedMessages, js)
	}
	for r, result := range completed {
		jc := &scaleset.JobCompleted{RunnerName: r, Result: result}
		jc.JobDisplayName = "job-" + r
		m.JobCompletedMessages = append(m.JobCompletedMessages, jc)
	}
	s.msgs <- m
}

// ---------- harness ----------

type harness struct {
	t      *testing.T
	clk    *fakeClock
	store  *fakeStore
	creds  *fakeCreds
	adm    *fakeAdmitter
	brk    *fakeBreaker
	exe    *fakeExecutor
	cache  *fakeCache
	alerts *fakeAlerter
	pre    *fakePreflighter
	gh     *fakeGitHub
	ss     *fakeScaleSet
	ctl    *Controller
	cancel context.CancelFunc
	done   chan error
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	clk := newFakeClock()
	h := &harness{
		t: t, clk: clk, store: newFakeStore(),
		creds:  &fakeCreds{creds: map[string]core.Credential{"tok": {Ref: "tok", Type: "pat", Token: "x"}}},
		adm:    newFakeAdmitter(100),
		brk:    newFakeBreaker(clk),
		exe:    newFakeExecutor(),
		cache:  newFakeCache(),
		alerts: &fakeAlerter{},
		pre:    &fakePreflighter{},
		gh:     &fakeGitHub{vars: map[string]string{}},
		ss:     newFakeScaleSet(),
	}
	ctl, err := New(Deps{
		Store: h.store, Creds: h.creds, Admitter: h.adm, Breaker: h.brk, Executor: h.exe,
		Cache: h.cache, Alerter: h.alerts, Preflight: h.pre,
		GitHubFactory:   func(v1alpha1.Repository, core.Credential) (core.GitHub, error) { return h.gh, nil },
		ScaleSetFactory: func(v1alpha1.Repository, core.Credential) (ScaleSetAPI, error) { return h.ss, nil },
		Clock:           clk,
		Logger:          testLogger(t),
	}, Settings{
		Profiles:     map[string]core.Profile{"default": {MemoryReserve: 2 << 30, MemoryLimit: 4 << 30, CPULimit: 2}},
		DefaultImage: "runner:test",
		CacheEnabled: true,
		SessionOwner: "test-host",
		StopGrace:    time.Second,
		DrainTimeout: 5 * time.Minute,
	})
	require.NoError(t, err)
	h.ctl = ctl
	t.Cleanup(h.stop)
	return h
}

func (h *harness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.done = make(chan error, 1)
	go func() { h.done <- h.ctl.Run(ctx) }()
}

func (h *harness) stop() {
	if h.cancel == nil {
		return
	}
	h.cancel()
	h.cancel = nil
	select {
	case err := <-h.done:
		require.NoError(h.t, err)
	case <-time.After(10 * time.Second):
		h.t.Fatal("controller did not stop")
	}
}

func (h *harness) apply(r v1alpha1.Repository) v1alpha1.Repository {
	h.t.Helper()
	out, err := h.ctl.Apply(context.Background(), r)
	require.NoError(h.t, err)
	return out
}

func (h *harness) phase(name string) v1alpha1.Phase {
	r, err := h.ctl.Get(context.Background(), name)
	if err != nil {
		return ""
	}
	return r.Status.Phase
}

func (h *harness) eventually(cond func() bool, msg string, args ...any) {
	h.t.Helper()
	require.Eventually(h.t, cond, 5*time.Second, 2*time.Millisecond, fmt.Sprintf(msg, args...))
}

// never asserts cond stays false for a short real-time window; with the fake
// clock frozen this proves nothing is spinning or waiting on wall time.
func (h *harness) never(cond func() bool, msg string, args ...any) {
	h.t.Helper()
	require.Never(h.t, cond, 150*time.Millisecond, 5*time.Millisecond, fmt.Sprintf(msg, args...))
}

func testRepo(name string) v1alpha1.Repository {
	return v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: name},
		Spec: v1alpha1.RepositorySpec{
			GitHub:        "acme/" + name,
			CredentialRef: "tok",
		},
	}
}

// testLogger discards logs unless LANTERN_TEST_LOG is set.
func testLogger(t *testing.T) *slog.Logger {
	if os.Getenv("LANTERN_TEST_LOG") == "" {
		return nil
	}
	return slog.New(slog.NewTextHandler(t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug}))
}
