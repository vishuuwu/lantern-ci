package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// scaler adapts listener callbacks to the repository runtime. It never
// blocks on I/O beyond store writes and never returns errors: an error would
// tear down the session, and none of these conditions are session problems.
type scaler struct {
	c   *Controller
	rs  *repoRuntime
	cap int
}

var _ listener.Scaler = (*scaler)(nil)

// HandleDesiredRunnerCount records the target and wakes the pump. Starting
// runners happens in the pump so admission waits never stall the long poll.
func (s *scaler) HandleDesiredRunnerCount(_ context.Context, count int) (int, error) {
	c, rs := s.c, s.rs
	c.mu.Lock()
	rs.assigned = min(max(count, 0), s.cap)
	rs.desired = min(max(rs.assigned, rs.warmMin), s.cap)
	cur := c.activeCountLocked(rs)
	c.log.Debug("desired runners", slog.String("repo", rs.name), slog.Int("assigned", rs.assigned),
		slog.Int("warmMin", rs.warmMin), slog.Int("desired", rs.desired), slog.Int("current", cur))
	c.refreshCountsLocked(rs)
	c.mu.Unlock()
	rs.kick()
	return cur, nil
}

func (s *scaler) HandleJobStarted(_ context.Context, j *scaleset.JobStarted) error {
	c, rs := s.c, s.rs
	now := c.clk.Now()
	c.mu.Lock()
	r := rs.runners[j.RunnerName]
	warmHit := false
	if r != nil {
		if r.warm && !r.warmHit {
			r.warmHit = true
			warmHit = true
			rs.status.WarmPoolHits++
		}
		r.state = stateBusy
		r.jobID = j.JobID
		r.jobName = j.JobDisplayName
		r.workflowRef = j.JobWorkflowRef
		r.workflowRunID = j.WorkflowRunID
		r.jobStartedAt = now
	}
	rs.status.LastJobAt = &now
	c.refreshCountsLocked(rs)
	c.markDirtyLocked(rs.name)
	c.mu.Unlock()

	if warmHit {
		c.m.WarmPoolHits.WithLabelValues(rs.name).Inc()
	}
	if !j.QueueTime.IsZero() && j.RunnerAssignTime.After(j.QueueTime) {
		c.m.QueueWait.WithLabelValues(rs.name).Observe(j.RunnerAssignTime.Sub(j.QueueTime).Seconds())
	}
	if r != nil {
		c.persistRunner(r.id)
	} else {
		c.log.Warn("job started on a runner Lantern does not track", slog.String("repo", rs.name), slog.String("runner", j.RunnerName))
	}
	c.log.Info("job started", slog.String("repo", rs.name), slog.String("runner", j.RunnerName), slog.String("job", j.JobDisplayName))
	return nil
}

func (s *scaler) HandleJobCompleted(_ context.Context, j *scaleset.JobCompleted) error {
	c, rs := s.c, s.rs
	now := c.clk.Now()
	result := normalizeResult(j.Result)
	var dur time.Duration
	switch {
	case !j.FinishTime.IsZero() && j.FinishTime.After(j.RunnerAssignTime) && !j.RunnerAssignTime.IsZero():
		dur = j.FinishTime.Sub(j.RunnerAssignTime)
	}

	c.mu.Lock()
	if r := rs.runners[j.RunnerName]; r != nil {
		r.completed = true
		r.result = result
		if dur == 0 && !r.jobStartedAt.IsZero() {
			dur = now.Sub(r.jobStartedAt)
		}
	}
	delete(rs.awaiting, j.RunnerName)
	// The listener delivers the lower assigned count only after all
	// completions of a message are handled. Anticipate it, otherwise the
	// pump sees one runner fewer against the old target and starts a spare.
	rs.assigned = max(rs.assigned-1, 0)
	rs.desired = min(max(rs.assigned, rs.warmMin), s.cap)
	rs.status.LastJobAt = &now
	var phaseEv, canaryEv *core.Event
	if canaryPasses(result) && condStatus(rs.status.Conditions, v1alpha1.CondCanaryPassed) != v1alpha1.ConditionTrue {
		msg := fmt.Sprintf("job %q completed (%s) on Lantern runner %s", j.JobDisplayName, result, j.RunnerName)
		phaseEv = c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
			setCondition(&st.Conditions, cond(v1alpha1.CondCanaryPassed, v1alpha1.ConditionTrue, "JobCompleted", msg), now)
		})
		canaryEv = &core.Event{Time: now, RepoName: rs.name, Type: core.EventNormal, Reason: "CanaryPassed", Message: msg}
	}
	c.refreshCountsLocked(rs)
	c.markDirtyLocked(rs.name)
	c.mu.Unlock()
	c.recordJobResult(rs.name, j.RunnerName, result)
	rs.kick()

	c.m.JobsTotal.WithLabelValues(rs.name, result).Inc()
	if dur > 0 {
		c.m.JobDuration.WithLabelValues(rs.name).Observe(dur.Seconds())
	}
	typ := core.EventNormal
	if result != "succeeded" {
		typ = core.EventWarning
	}
	c.emit(phaseEv, canaryEv, &core.Event{
		Time: now, RepoName: rs.name, Type: typ, Reason: "JobCompleted",
		Message: fmt.Sprintf("job %q (%s) %s on %s after %s", j.JobDisplayName, j.JobWorkflowRef, result, j.RunnerName, dur.Round(time.Second)),
	})
	return nil
}

func normalizeResult(r string) string {
	r = strings.ToLower(strings.TrimSpace(r))
	if r == "" {
		return "unknown"
	}
	return r
}

// canaryPasses: a job that ran to a verdict proves the runner path works; a
// failed test is the repo's business. Cancelled or abandoned jobs prove
// nothing.
func canaryPasses(result string) bool {
	return result == "succeeded" || result == "failed"
}

// activeCountLocked counts runners that can still take or are running a
// job, plus runners that exited mid-job whose JobCompleted has not arrived
// yet (otherwise desired, still counting that job, would trigger a spare).
func (c *Controller) activeCountLocked(rs *repoRuntime) int {
	now := c.clk.Now()
	n := 0
	for _, r := range rs.runners {
		if !r.completed {
			n++
		}
	}
	for name, exp := range rs.awaiting {
		if now.After(exp) {
			delete(rs.awaiting, name)
			continue
		}
		n++
	}
	return n
}

func (c *Controller) refreshCountsLocked(rs *repoRuntime) {
	running, warmIdle := 0, 0
	for _, r := range rs.runners {
		if r.state == stateBusy && !r.completed {
			running++
		}
		if r.warm && r.state == stateIdle && !r.completed {
			warmIdle++
		}
	}
	// PendingJobs reflects real GitHub demand only (rs.assigned), never the
	// warm pool topping itself up to spec.warmPool.min: a repo that just
	// registered a min=3 pool at zero jobs shows 0 pending, not 3.
	pending := max(rs.assigned-c.activeCountLocked(rs), 0)
	if rs.status.RunningJobs != running || rs.status.PendingJobs != pending || rs.status.WarmPoolSize != warmIdle {
		rs.status.RunningJobs, rs.status.PendingJobs, rs.status.WarmPoolSize = running, pending, warmIdle
		c.markDirtyLocked(rs.name)
	}
}

type pumpConfig struct {
	repo       v1alpha1.Repository
	api        ScaleSetAPI
	scaleSetID int
	profile    core.Profile
	cap        int
	image      string
	env        map[string]string
	cache      bool
	// warmTTL is the resolved spec.warmPool.ttl, applied as the idle-timeout
	// override of a warm-started runner (0 when the pool is disabled).
	warmTTL time.Duration
}

// pump starts runners while fewer exist than desired. It sleeps until woken
// by a desired-count change, freed admission capacity, a runner exit or
// start completion, or a deadline (breaker retry, start backoff, admission
// safety retry).
func (c *Controller) pump(ctx context.Context, rs *repoRuntime, pc pumpConfig) {
	for {
		next := c.pumpOnce(ctx, rs, pc)
		var timerC <-chan time.Time
		var t Timer
		if !next.IsZero() {
			t = c.clk.NewTimer(max(next.Sub(c.clk.Now()), time.Millisecond))
			timerC = t.C()
		}
		select {
		case <-ctx.Done():
		case <-rs.wake:
		case <-timerC:
		}
		if t != nil {
			t.Stop()
		}
		if ctx.Err() != nil {
			return
		}
	}
}

// pumpOnce starts as many runners as currently allowed and returns when the
// pump should re-check without being woken (zero: only on wake).
func (c *Controller) pumpOnce(ctx context.Context, rs *repoRuntime, pc pumpConfig) time.Time {
	name := rs.name
	for ctx.Err() == nil {
		now := c.clk.Now()
		c.mu.Lock()
		cur, want, assigned := c.activeCountLocked(rs), rs.desired, rs.assigned
		c.refreshCountsLocked(rs)
		if cur >= want || rs.deleting {
			rs.waitReason = ""
			next := earliest(rs.awaiting)
			c.mu.Unlock()
			return next
		}
		if rs.inflight >= maxInflightStarts {
			c.mu.Unlock()
			return time.Time{}
		}
		if now.Before(rs.startRetryAt) {
			at := rs.startRetryAt
			c.mu.Unlock()
			return at
		}
		c.log.Debug("pump: want more runners", slog.String("repo", name), slog.Int("current", cur), slog.Int("desired", want), slog.Int("awaiting", len(rs.awaiting)))
		c.mu.Unlock()

		if ok, retryAt := c.deps.Breaker.Allow(name); !ok {
			c.noteWaiting(rs, fmt.Sprintf("circuit breaker open until %s", retryAt.Format(time.RFC3339)))
			if retryAt.Before(now) {
				retryAt = now.Add(admissionRetry)
			}
			return retryAt
		}
		// This slot is warm (spec.warmPool topping up) when the runners we
		// already have already cover every scaleset-reported assigned job;
		// otherwise it is needed for real, queued demand. Warm slots are
		// strictly lower priority: see evictWarmRunner.
		isWarm := cur >= assigned

		c.mu.Lock()
		profile := c.effectiveProfileLocked(rs, pc.profile)
		c.mu.Unlock()
		ticket, dec := c.deps.Admitter.TryAcquire(name, profile, pc.cap)
		if !dec.Admitted {
			if isWarm {
				c.noteWarmDegraded(rs, dec.Reason)
			} else {
				c.noteWaiting(rs, dec.Reason)
				// A real job needs to start but the budget is full; evict an
				// idle warm runner (any repo, this one preferred) rather than
				// leaving the job queued behind warm capacity it doesn't
				// need yet. The freed ticket wakes the pump via Changed().
				c.evictWarmRunner(ctx, name)
			}
			return now.Add(admissionRetry)
		}

		r := &runner{
			id: newRunnerID(name), repo: name, state: stateStarting,
			ticket: ticket, hasTicket: true, createdAt: now, profile: profile, warm: isWarm,
		}
		c.mu.Lock()
		if rs.deleting || c.repos[name] != rs {
			c.mu.Unlock()
			c.deps.Admitter.Release(ticket)
			return time.Time{}
		}
		c.runners[r.id] = r
		rs.runners[r.id] = r
		rs.inflight++
		rs.waitReason = ""
		c.refreshCountsLocked(rs)
		c.mu.Unlock()

		// Starts run concurrently (bounded by maxInflightStarts) so a burst
		// is not serialised behind JIT round-trips and container creation.
		// They use the daemon context: a spec change must not abort a start
		// halfway, while shutdown should.
		runCtx := c.runCtx
		c.goTracked(func() { c.startRunner(runCtx, rs, r, pc) })
	}
	return time.Time{}
}

func earliest(m map[string]time.Time) time.Time {
	var t time.Time
	for _, v := range m {
		if t.IsZero() || v.Before(t) {
			t = v
		}
	}
	return t
}

// noteWaiting records why jobs are pending and emits a throttled event.
func (c *Controller) noteWaiting(rs *repoRuntime, reason string) {
	now := c.clk.Now()
	c.mu.Lock()
	emit := reason != rs.waitReason || now.Sub(rs.waitEventAt) >= waitingEventInterval
	if emit {
		rs.waitReason, rs.waitEventAt = reason, now
	}
	pending := rs.status.PendingJobs
	c.mu.Unlock()
	if emit {
		c.event(rs.name, core.EventNormal, "Waiting", "Waiting: %s (%d job(s) pending)", reason, pending)
	}
}

// noteWarmDegraded records that spec.warmPool.min could not be fully
// admitted and emits a throttled event, so a repo whose pool is
// permanently short of budget logs once, not on every pump cycle.
func (c *Controller) noteWarmDegraded(rs *repoRuntime, reason string) {
	now := c.clk.Now()
	c.mu.Lock()
	emit := reason != rs.warmDegradeReason || now.Sub(rs.warmDegradeAt) >= waitingEventInterval
	if emit {
		rs.warmDegradeReason, rs.warmDegradeAt = reason, now
	}
	size, wantMin := rs.status.WarmPoolSize, rs.warmMin
	c.mu.Unlock()
	if emit {
		c.event(rs.name, core.EventWarning, "WarmPoolDegraded",
			"warm pool short of spec.warmPool.min (%d of %d idle): %s", size, wantMin, reason)
	}
}

// evictWarmRunner stops one idle warm runner to free its admission ticket
// for a real job, preferring an excess warm runner of preferRepo (oldest
// first) before another repository's. It only ever touches warm, idle,
// still-ticketed runners: a runner already covering an assigned job is
// never evicted. The stop is asynchronous (the ticket frees once the exit
// is processed and wakes every pump via Admitter.Changed()), so this does
// not itself guarantee the caller's retry succeeds immediately.
func (c *Controller) evictWarmRunner(ctx context.Context, preferRepo string) bool {
	c.mu.Lock()
	var victim *runner
	better := func(a *runner) bool {
		if victim == nil {
			return true
		}
		aPref, vPref := a.repo == preferRepo, victim.repo == preferRepo
		if aPref != vPref {
			return aPref
		}
		return a.createdAt.Before(victim.createdAt)
	}
	for _, r := range c.runners {
		if r.state != stateIdle || !r.warm || r.completed || !r.hasTicket {
			continue
		}
		if better(r) {
			victim = r
		}
	}
	var id string
	if victim != nil {
		id = victim.id
	}
	c.mu.Unlock()
	if id == "" {
		return false
	}
	c.log.Info("evicting idle warm-pool runner to admit a job", slog.String("runner", id), slog.String("forRepo", preferRepo))
	if err := c.deps.Executor.Stop(ctx, id, 0); err != nil {
		c.log.Warn("evicting warm-pool runner", slog.String("runner", id), slog.Any("err", err))
		return false
	}
	return true
}

// startRunner acquires a lease, mints a JIT config and starts the container.
// Ownership of the ticket and lease stays with the runner entry in c.runners:
// whoever removes the entry (this function on failure, or the exit consumer)
// releases them, which guarantees exactly-once release.
func (c *Controller) startRunner(ctx context.Context, rs *repoRuntime, r *runner, pc pumpConfig) {
	name := rs.name
	defer func() {
		c.mu.Lock()
		rs.inflight--
		c.mu.Unlock()
		rs.kick()
	}()

	var lease *core.Lease
	if pc.cache {
		l, err := c.deps.Cache.Acquire(ctx, name)
		switch {
		case err != nil:
			c.log.Warn("cache lease unavailable; starting without warm cache", slog.String("repo", name), slog.Any("err", err))
		case l != nil:
			lease = l
		}
	}
	c.mu.Lock()
	_, alive := c.runners[r.id]
	if alive {
		r.lease = lease
	}
	c.mu.Unlock()
	if !alive {
		if lease != nil {
			c.releaseLease(lease, true)
		}
		return
	}

	jit, err := pc.api.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: r.id, WorkFolder: "_work"}, pc.scaleSetID)
	if err != nil {
		c.startFailed(ctx, rs, r, pc, "generating JIT config", err, false)
		return
	}
	if jit == nil || jit.EncodedJITConfig == "" {
		c.startFailed(ctx, rs, r, pc, "generating JIT config", errors.New("empty JIT config"), false)
		return
	}
	c.mu.Lock()
	if jit.Runner != nil {
		r.ghRunnerID = int64(jit.Runner.ID)
	}
	c.mu.Unlock()

	var idleTimeout time.Duration
	if r.warm {
		idleTimeout = pc.warmTTL
	}
	h, err := c.deps.Executor.Start(ctx, core.RunnerSpec{
		ID: r.id, RepoName: name, GitHub: pc.repo.Spec.GitHub, JITConfig: jit.EncodedJITConfig,
		Image: pc.image, Profile: r.profile, Lease: lease, Env: pc.env, IdleTimeout: idleTimeout,
	})
	if err != nil {
		c.startFailed(ctx, rs, r, pc, "starting container", err, true)
		return
	}

	c.mu.Lock()
	_, alive = c.runners[r.id]
	if alive {
		if r.state == stateStarting { // JobStarted may already have arrived
			r.state = stateIdle
		}
		r.containerID = h.ContainerID
		r.startedAt = h.StartedAt
		if r.startedAt.IsZero() {
			r.startedAt = c.clk.Now()
		}
		rs.startFailures = 0
		rs.startRetryAt = time.Time{}
	}
	c.mu.Unlock()
	if alive {
		c.persistRunner(r.id)
		c.log.Info("runner started", slog.String("repo", name), slog.String("runner", r.id), slog.Bool("warmCache", lease != nil && !lease.Fresh))
	}
}

// startFailed undoes a partial start. If the exit consumer already claimed
// the runner (the container died instantly), it owns the cleanup.
func (c *Controller) startFailed(ctx context.Context, rs *repoRuntime, r *runner, pc pumpConfig, stage string, err error, containerMayExist bool) {
	name := rs.name
	shuttingDown := ctx.Err() != nil
	c.mu.Lock()
	_, owned := c.runners[r.id]
	if owned {
		delete(c.runners, r.id)
		delete(rs.runners, r.id)
		if !shuttingDown {
			// Set before the ticket is released: the release wakes the pump,
			// which must already see the backoff.
			rs.startFailures++
			rs.startRetryAt = c.clk.Now().Add(startBackoff(rs.startFailures))
		}
		c.refreshCountsLocked(rs)
	}
	ghID := r.ghRunnerID
	lease := r.lease
	c.mu.Unlock()
	if !owned {
		return
	}

	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	c.deps.Admitter.Release(r.ticket)
	if lease != nil {
		c.releaseLease(lease, true)
	}
	if containerMayExist {
		if rmErr := c.deps.Executor.Remove(cleanup, r.id); rmErr != nil {
			c.log.Warn("removing partially started runner", slog.String("runner", r.id), slog.Any("err", rmErr))
		}
	}
	if ghID != 0 {
		// The JIT config registered a runner; drop it so it does not linger offline.
		if rmErr := pc.api.RemoveRunner(cleanup, ghID); rmErr != nil {
			c.log.Debug("removing JIT registration", slog.String("runner", r.id), slog.Any("err", rmErr))
		}
	}
	if shuttingDown {
		return // not an infrastructure failure
	}

	reason := fmt.Sprintf("%s: %v", stage, err)
	opened := c.deps.Breaker.RecordFailure(name, reason)
	c.log.Warn("runner start failed", slog.String("repo", name), slog.String("runner", r.id), slog.String("stage", stage), slog.Any("err", err))
	c.event(name, core.EventWarning, "RunnerStartFailed", "runner %s: %s", r.id, reason)
	if opened {
		c.breakerOpened(name, reason)
	}
}

// startBackoff spaces consecutive start failures (2s, 4s, ... 1m) so a
// failing dependency cannot turn the pump into a hot loop before the
// breaker opens.
func startBackoff(failures int) time.Duration {
	d := 2 * time.Second
	for i := 1; i < failures && d < time.Minute; i++ {
		d *= 2
	}
	return min(d, time.Minute)
}

func (c *Controller) releaseLease(l *core.Lease, healthy bool) {
	if c.deps.Cache == nil || l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := c.deps.Cache.Release(ctx, l, healthy); err != nil {
		c.log.Warn("releasing cache lease", slog.String("lease", l.ID), slog.String("repo", l.RepoName), slog.Any("err", err))
	}
}

// breakerOpened reports an opened breaker once: condition, metric, event
// and alert.
func (c *Controller) breakerOpened(name, reason string) {
	st := c.deps.Breaker.State(name)
	msg := fmt.Sprintf("%d consecutive infrastructure failures (last: %s); new runners paused until %s",
		st.Failures, reason, st.RetryAt.Format(time.RFC3339))
	c.mu.Lock()
	var ev *core.Event
	if rs := c.repos[name]; rs != nil {
		ev = c.updateStatusLocked(rs, func(s *v1alpha1.RepositoryStatus) {
			setCondition(&s.Conditions, cond(v1alpha1.CondHealthy, v1alpha1.ConditionFalse, "BreakerOpen", msg), c.clk.Now())
		})
	}
	c.mu.Unlock()
	c.emit(ev)
	c.event(name, core.EventWarning, "BreakerOpened", "%s", msg)
	c.alert(core.Alert{
		Key: "breaker/" + name, Severity: "critical", RepoName: name,
		Title: "Lantern: runners paused for " + name,
		Text:  msg + ". Check `lanternctl describe repo " + name + "` and the runner events.",
	})
}

// jobResultSetter is an optional Store capability: set the job result of a
// runner record without touching anything else (internal/store implements it).
type jobResultSetter interface {
	SetRunnerJobResult(ctx context.Context, id, result string) error
}

// recordJobResult persists a JobCompleted result. A tracked runner is written
// whole (its record carries the result); a runner that already exited, whose
// completion arrived late, gets only its result set, so the finished record
// is not resurrected. Under runnerMu this is ordered with FinishRunner, which
// leaves the result alone.
func (c *Controller) recordJobResult(repo, id, result string) {
	c.runnerMu.Lock()
	defer c.runnerMu.Unlock()
	c.mu.Lock()
	r := c.runners[id]
	var rec core.RunnerRecord
	if r != nil {
		rec = r.record()
	}
	c.mu.Unlock()
	ctx, cancel := c.storeCtx()
	defer cancel()
	if r != nil {
		if err := c.deps.Store.PutRunner(ctx, rec); err != nil {
			c.log.Warn("persisting runner", slog.String("runner", id), slog.Any("err", err))
		}
		return
	}
	setter, ok := c.deps.Store.(jobResultSetter)
	if !ok {
		return
	}
	if err := setter.SetRunnerJobResult(ctx, id, result); err != nil {
		lvl := slog.LevelWarn
		if errors.Is(err, core.ErrNotFound) {
			lvl = slog.LevelDebug // not a runner of ours, or already pruned
		}
		c.log.Log(ctx, lvl, "recording job result", slog.String("repo", repo), slog.String("runner", id), slog.Any("err", err))
	}
}

// persistRunner writes the runner's current record. runnerMu orders the
// snapshot and write so a stale snapshot can never overwrite a newer one or
// resurrect a finished runner.
func (c *Controller) persistRunner(id string) {
	c.runnerMu.Lock()
	defer c.runnerMu.Unlock()
	c.mu.Lock()
	r := c.runners[id]
	if r == nil {
		c.mu.Unlock()
		return
	}
	rec := r.record()
	c.mu.Unlock()
	ctx, cancel := c.storeCtx()
	defer cancel()
	if err := c.deps.Store.PutRunner(ctx, rec); err != nil {
		c.log.Warn("persisting runner", slog.String("runner", id), slog.Any("err", err))
	}
}
