package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

// consumeExits is the only place that retires a started runner.
func (c *Controller) consumeExits(ctx context.Context) {
	ch := c.deps.Executor.Exits()
	for {
		select {
		case <-ctx.Done():
			return
		case ex, ok := <-ch:
			if !ok {
				return
			}
			c.handleExit(ex)
		}
	}
}

func (c *Controller) handleExit(ex core.ExitInfo) {
	now := c.clk.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	log := c.log.With(slog.String("runner", ex.ID), slog.String("repo", ex.RepoName))

	c.mu.Lock()
	r := c.runners[ex.ID]
	var rs *repoRuntime
	var api ScaleSetAPI
	var opened bool
	var eff core.Profile // the repo's profile with its reservation as learned now
	reason := ex.Reason
	if ex.Infra && reason == "" {
		reason = fmt.Sprintf("exit code %d", ex.ExitCode)
	}
	if r != nil {
		delete(c.runners, ex.ID)
		// Record the outcome before anything below wakes the pump (exitSig,
		// ticket release): a pump woken first would see a stale Allow() and
		// start one more runner into an opening breaker.
		if ex.Infra {
			opened = c.deps.Breaker.RecordFailure(r.repo, reason)
		} else {
			c.deps.Breaker.RecordSuccess(r.repo)
		}
		if rs = c.repos[r.repo]; rs != nil {
			delete(rs.runners, ex.ID)
			// A runner that ran (or may have run) a job whose JobCompleted
			// has not arrived still counts toward desired; see activeCountLocked.
			ranJob := r.state == stateBusy || (!ex.Infra && ex.ExitCode == 0)
			if ranJob && !r.completed {
				rs.awaiting[ex.ID] = now.Add(awaitingCompletionTT)
			}
			if r.state == stateBusy {
				fin := now
				rs.status.LastJobAt = &fin
			}
			// An idle runner's peak says nothing about the repo's jobs.
			if r.state == stateBusy || r.jobName != "" {
				rs.addPeakLocked(ex.MemoryPeakResident)
			}
			if p, err := c.profileFor(rs.repo); err == nil {
				eff = c.effectiveProfileLocked(rs, p)
			}
			c.refreshCountsLocked(rs)
			close(rs.exitSig)
			rs.exitSig = make(chan struct{})
			api = rs.api
		}
	}
	c.mu.Unlock()

	if r == nil {
		// Start failure already cleaned up, or a container we never adopted.
		if err := c.deps.Executor.Remove(ctx, ex.ID); err != nil {
			log.Debug("removing untracked runner", slog.Any("err", err))
		}
		return
	}

	if r.hasTicket {
		c.deps.Admitter.Release(r.ticket)
	}
	if r.lease != nil {
		if prunableOutOfDisk(ex) && c.pruneLease(r.lease) {
			log.Info("runner ran out of disk before dockerd started; lease kept with its docker data-root emptied", slog.String("lease", r.lease.ID))
		} else {
			// A lease used by a job that died of infra trouble or OOM may hold a
			// half-written docker data-root; the cache deletes unhealthy leases.
			c.releaseLease(r.lease, !ex.Infra && !ex.OOMKilled)
		}
	}
	if err := c.deps.Executor.Remove(ctx, ex.ID); err != nil {
		log.Warn("removing runner container", slog.Any("err", err))
	}
	if ex.FinishedAt.IsZero() {
		ex.FinishedAt = now
	}
	c.runnerMu.Lock()
	if err := c.deps.Store.FinishRunner(ctx, ex.ID, ex); err != nil {
		log.Warn("recording runner exit", slog.Any("err", err))
	}
	c.runnerMu.Unlock()

	name := r.repo
	if ex.Infra {
		when := "before its job started"
		if r.state == stateBusy {
			when = fmt.Sprintf("while running job %q", r.jobName)
			if !r.completed {
				c.m.JobsTotal.WithLabelValues(name, "infra_error").Inc()
			}
		}
		c.event(name, core.EventWarning, "RunnerFailed", "runner %s failed %s: %s (exit %d)", ex.ID, when, reason, ex.ExitCode)
		if r.state != stateBusy && api != nil {
			// A runner that never picked up a job may still be registered.
			c.goTracked(func() { c.removeRegistration(api, r) })
		}
		if opened {
			c.breakerOpened(name, reason)
		}
	} else if ex.OOMKilled {
		c.event(name, core.EventWarning, "JobOOMKilled", "%s", oomMessage(name, r, ex, eff))
	}
	log.Info("runner exited", slog.Int("code", ex.ExitCode), slog.Bool("infra", ex.Infra), slog.Bool("oom", ex.OOMKilled))
	if rs != nil {
		rs.kick()
	}
}

func (c *Controller) removeRegistration(api ScaleSetAPI, r *runner) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c.mu.Lock()
	id := r.ghRunnerID
	c.mu.Unlock()
	if id == 0 {
		ref, err := api.GetRunnerByName(ctx, r.id)
		if err != nil || ref == nil {
			return
		}
		id = int64(ref.ID)
	}
	if err := api.RemoveRunner(ctx, id); err != nil {
		c.log.Debug("removing runner registration", slog.String("runner", r.id), slog.Any("err", err))
	}
}

// adopt rebuilds runner state from containers that survived a daemon
// restart, re-reserving their admission tickets and cache leases, and reaps
// containers of repositories that no longer exist.
func (c *Controller) adopt(ctx context.Context, repos []v1alpha1.Repository) error {
	handles, err := c.deps.Executor.List(ctx)
	if err != nil {
		return fmt.Errorf("listing runner containers for adoption: %w", err)
	}
	records, err := c.deps.Store.ListRunners(ctx, true)
	if err != nil {
		c.log.Warn("listing runner records; adopting without job details", slog.Any("err", err))
	}
	recByID := make(map[string]core.RunnerRecord, len(records))
	for _, rec := range records {
		recByID[rec.ID] = rec
	}
	known := make(map[string]v1alpha1.Repository, len(repos))
	for _, r := range repos {
		known[r.Metadata.Name] = r
	}
	readopter, canReadopt := c.deps.Admitter.(ticketReadopter)
	if !canReadopt && len(handles) > 0 {
		c.log.Warn("admitter cannot re-adopt tickets; adopted runners are not counted against the memory budget")
	}

	now := c.clk.Now()
	seen := map[string]bool{}
	var leaseIDs []string
	adopted, reaped := 0, 0
	for _, h := range handles {
		seen[h.ID] = true
		repo, ok := known[h.RepoName]
		if !ok {
			c.reap(ctx, h)
			reaped++
			continue
		}
		rec, hasRec := recByID[h.ID]
		mem := rec.TicketMem
		if mem == 0 {
			if p, err := c.profileFor(repo); err == nil {
				mem = p.MemoryReserve
			}
		}
		r := &runner{
			id: h.ID, repo: h.RepoName, state: stateIdle, containerID: h.ContainerID,
			createdAt: h.StartedAt, startedAt: h.StartedAt,
			ticket: core.Ticket{ID: h.ID, RepoName: h.RepoName, Memory: mem, Granted: h.StartedAt},
		}
		if hasRec {
			r.createdAt = rec.CreatedAt
			r.jobID, r.jobName, r.workflowRef = rec.JobID, rec.JobName, rec.WorkflowRef
			if rec.State == stateBusy {
				r.state = stateBusy
			}
			if rec.JobResult != "" {
				// Keep the recorded result: a later persist must not drop it.
				r.completed, r.result = true, rec.JobResult
			}
		}
		if canReadopt {
			r.ticket = readopter.Readopt(r.ticket)
			r.hasTicket = true
		}
		leaseID := h.LeaseID
		if leaseID == "" && hasRec {
			leaseID = rec.LeaseID
		}
		if leaseID != "" {
			r.lease = &core.Lease{ID: leaseID, RepoName: h.RepoName}
			leaseIDs = append(leaseIDs, leaseID)
		}
		c.mu.Lock()
		c.runners[r.id] = r
		if rs := c.repos[r.repo]; rs != nil {
			rs.runners[r.id] = r
			c.refreshCountsLocked(rs)
		}
		c.mu.Unlock()
		adopted++
	}
	// Always reclaim, even with no adopted leases: the cache keeps leases
	// that were in use at the last shutdown until told which survived.
	if rc, ok := c.deps.Cache.(leaseReclaimer); ok {
		if err := rc.Reclaim(leaseIDs); err != nil {
			c.log.Warn("reclaiming cache leases", slog.Any("err", err))
		}
	}

	// Records whose container vanished while we were down (host reboot).
	for _, rec := range records {
		if seen[rec.ID] {
			continue
		}
		c.runnerMu.Lock()
		err := c.deps.Store.FinishRunner(ctx, rec.ID, core.ExitInfo{
			ID: rec.ID, RepoName: rec.RepoName, ContainerID: rec.ContainerID, ExitCode: -1,
			Reason: "container disappeared while lanternd was down", FinishedAt: now,
		})
		c.runnerMu.Unlock()
		if err != nil {
			c.log.Warn("closing vanished runner record", slog.String("runner", rec.ID), slog.Any("err", err))
		}
	}
	if adopted > 0 || reaped > 0 {
		c.event("", core.EventNormal, "RunnersAdopted", "adopted %d running runner(s), reaped %d orphan(s)", adopted, reaped)
		c.log.Info("adoption complete", slog.Int("adopted", adopted), slog.Int("reaped", reaped))
	}
	return nil
}

func (c *Controller) reap(ctx context.Context, h core.RunnerHandle) {
	log := c.log.With(slog.String("runner", h.ID), slog.String("repo", h.RepoName))
	log.Warn("reaping runner of unknown repository")
	if err := c.deps.Executor.Stop(ctx, h.ID, c.set.StopGrace); err != nil {
		log.Warn("stopping orphan runner", slog.Any("err", err))
	}
	if err := c.deps.Executor.Remove(ctx, h.ID); err != nil {
		log.Warn("removing orphan runner", slog.Any("err", err))
	}
	c.runnerMu.Lock()
	defer c.runnerMu.Unlock()
	_ = c.deps.Store.FinishRunner(ctx, h.ID, core.ExitInfo{
		ID: h.ID, RepoName: h.RepoName, ContainerID: h.ContainerID, ExitCode: -1,
		Reason: "reaped: repository is no longer managed", FinishedAt: c.clk.Now(),
	})
}

func oomMessage(repo string, r *runner, ex core.ExitInfo, eff core.Profile) string {
	job := r.jobName
	if job == "" {
		job = "the job on " + ex.ID
	}
	limit := r.profile.MemoryLimit
	if limit == 0 {
		limit = eff.MemoryLimit
	}
	var b strings.Builder
	var details []string
	switch {
	case ex.MemoryPeakResident > 0:
		fmt.Fprintf(&b, "%s was killed at %s resident", job, config.FormatBytes(ex.MemoryPeakResident))
		if ex.MemoryPeak > 0 {
			details = append(details, config.FormatBytes(ex.MemoryPeak)+" with page cache")
		}
	case ex.MemoryPeak > 0:
		fmt.Fprintf(&b, "%s was killed at %s with page cache", job, config.FormatBytes(ex.MemoryPeak))
	default:
		fmt.Fprintf(&b, "%s was killed (peak unknown)", job)
	}
	if limit > 0 {
		details = append(details, "limit "+config.FormatBytes(limit))
	}
	if len(details) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(details, ", "))
	}
	b.WriteString(" by the out-of-memory killer")
	if eff.MemoryReserve > 0 {
		fmt.Fprintf(&b, "; Lantern now reserves %s for %s", config.FormatBytes(eff.MemoryReserve), repo)
	}
	if limit > 0 && ex.MemoryPeak > 0 && ex.MemoryPeak < limit*9/10 {
		b.WriteString("; the CI slice as a whole was out of memory")
	}
	return b.String()
}

// Mirrors executor.ReasonOutOfDisk and PhaseBoot (SPEC.md protocol).
const (
	exitReasonOutOfDisk = "out-of-disk"
	phaseBoot           = "boot"
)

// prunableOutOfDisk: exit 67 before dockerd-ready means the entrypoint never
// got to prune the data-root, so the lease is emptied and kept, not deleted.
func prunableOutOfDisk(ex core.ExitInfo) bool {
	return ex.Infra && ex.Reason == exitReasonOutOfDisk && (ex.LastPhase == "" || ex.LastPhase == phaseBoot)
}

type leasePruner interface {
	ReleasePruned(ctx context.Context, l *core.Lease) error
}

func (c *Controller) pruneLease(l *core.Lease) bool {
	p, ok := c.deps.Cache.(leasePruner)
	if !ok || l == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.ReleasePruned(ctx, l); err != nil {
		c.log.Warn("pruning cache lease", slog.String("lease", l.ID), slog.String("repo", l.RepoName), slog.Any("err", err))
	}
	return true
}
