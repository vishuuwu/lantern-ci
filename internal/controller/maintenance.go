package controller

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// maintenance runs periodic work: gauges, breaker health, canary timeouts,
// scheduled preflight and cache GC.
func (c *Controller) maintenance(ctx context.Context) {
	for sleep(ctx, c.clk, maintenanceInterval) {
		c.maintain(ctx)
	}
}

func (c *Controller) maintain(ctx context.Context) {
	now := c.clk.Now()
	snap := c.deps.Admitter.Snapshot()
	c.m.MemoryBudgetBytes.Set(float64(snap.MemoryBudget))
	c.m.MemoryReservedBytes.Set(float64(snap.MemoryReserved))
	c.m.DiskUsedRatio.Set(snap.DiskUsedPct / 100)
	c.m.PSISomeAvg10.WithLabelValues("cpu").Set(snap.PSI.CPU)
	c.m.PSISomeAvg10.WithLabelValues("memory").Set(snap.PSI.Memory)
	c.m.PSISomeAvg10.WithLabelValues("io").Set(snap.PSI.IO)
	if c.deps.Cache != nil {
		for repo, b := range c.deps.Cache.Usage() {
			c.m.CacheBytes.WithLabelValues(repo).Set(float64(b))
		}
	}

	var preflights []string
	var evs []*core.Event
	c.m.Runners.Reset()

	c.mu.Lock()
	names := make([]string, 0, len(c.repos))
	for name := range c.repos {
		names = append(names, name)
	}
	c.mu.Unlock()

	for _, name := range names {
		bs := c.deps.Breaker.State(name)
		open := 0.0
		if bs.Open {
			open = 1
		}
		c.m.BreakerOpen.WithLabelValues(name).Set(open)

		c.mu.Lock()
		rs := c.repos[name]
		if rs == nil {
			c.mu.Unlock()
			continue
		}
		counts := map[string]int{stateStarting: 0, stateIdle: 0, stateBusy: 0}
		for _, r := range rs.runners {
			counts[r.state]++
		}
		for st, n := range counts {
			c.m.Runners.WithLabelValues(name, st).Set(float64(n))
		}
		healthy := findCondition(rs.status.Conditions, v1alpha1.CondHealthy)
		if bs.Open && (healthy == nil || healthy.Status != v1alpha1.ConditionFalse) {
			// Breaker state can outlive us (persisted by the breaker) or be
			// opened by a path that did not report it; reflect it anyway.
			msg := fmt.Sprintf("circuit breaker open until %s (last failure: %s)", bs.RetryAt.Format(time.RFC3339), bs.LastReason)
			evs = append(evs, c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
				setCondition(&st.Conditions, cond(v1alpha1.CondHealthy, v1alpha1.ConditionFalse, "BreakerOpen", msg), now)
			}))
		}
		if !bs.Open && healthy != nil && healthy.Status == v1alpha1.ConditionFalse && healthy.Reason == "BreakerOpen" {
			evs = append(evs, c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
				setCondition(&st.Conditions, cond(v1alpha1.CondHealthy, v1alpha1.ConditionTrue, "BreakerClosed", "circuit breaker closed; runners start normally"), now)
			}))
			evs = append(evs, &core.Event{Time: now, RepoName: name, Type: core.EventNormal, Reason: "BreakerClosed", Message: "circuit breaker closed"})
		}
		evs = append(evs, c.checkCanaryLocked(rs, now))
		c.refreshCountsLocked(rs)
		registered := condStatus(rs.status.Conditions, v1alpha1.CondRunnerRegistered) == v1alpha1.ConditionTrue
		if registered && !rs.preflighting && !rs.deleting && !rs.repo.Spec.Suspend &&
			(rs.status.LastPreflight == nil || now.Sub(*rs.status.LastPreflight) >= c.set.Defaults.PreflightInterval) {
			rs.preflighting = true
			preflights = append(preflights, name)
		}
		c.mu.Unlock()
	}
	c.emit(evs...)

	for _, name := range preflights {
		c.goTracked(func() { c.periodicPreflight(ctx, name) })
	}
	c.maybeGC(ctx, snap, now)
}

// checkCanaryLocked flips CanaryPassed to False once the timeout passes
// without a job completing.
func (c *Controller) checkCanaryLocked(rs *repoRuntime, now time.Time) *core.Event {
	cd := findCondition(rs.status.Conditions, v1alpha1.CondCanaryPassed)
	if cd == nil || cd.Status != v1alpha1.ConditionUnknown || rs.canarySince.IsZero() {
		return nil
	}
	timeout, err := time.ParseDuration(rs.repo.Spec.Canary.Timeout)
	if err != nil || timeout <= 0 {
		timeout = defaultCanaryTimeout
	}
	if now.Sub(rs.canarySince) < timeout {
		return nil
	}
	msg := fmt.Sprintf("no job completed on Lantern within %s of registration; check that the workflows' runs-on labels are a subset of %v",
		timeout, rs.repo.Spec.Labels)
	ev := c.updateStatusLocked(rs, func(st *v1alpha1.RepositoryStatus) {
		setCondition(&st.Conditions, cond(v1alpha1.CondCanaryPassed, v1alpha1.ConditionFalse, "Timeout", msg), now)
	})
	if ev == nil {
		ev = &core.Event{Time: now, RepoName: rs.name, Type: core.EventWarning, Reason: "CanaryTimeout", Message: msg}
	}
	return ev
}

// periodicPreflight re-validates a registered repository. When the verdict
// flips (token revoked, permission removed) the reconciler restarts so the
// listener pauses or resumes.
func (c *Controller) periodicPreflight(ctx context.Context, name string) {
	defer func() {
		c.mu.Lock()
		if rs := c.repos[name]; rs != nil {
			rs.preflighting = false
		}
		c.mu.Unlock()
	}()
	c.mu.Lock()
	rs := c.repos[name]
	if rs == nil {
		c.mu.Unlock()
		return
	}
	repo := rs.repo
	c.mu.Unlock()
	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		c.recordCredentialMissing(ctx, name, repo.Spec.CredentialRef, repo.Metadata.Generation, err)
		c.restartReconciler(name)
		return
	}
	if _, changed := c.runPreflight(ctx, repo, cred); changed {
		c.restartReconciler(name)
	}
}

// maybeGC evicts cache leases when the data volume crosses EvictAtPercent,
// aiming five points below it so GC does not run on every tick.
func (c *Controller) maybeGC(ctx context.Context, snap core.BudgetSnapshot, now time.Time) {
	if c.deps.Cache == nil || snap.DiskUsedPct < c.set.EvictAtPercent || snap.DiskUsedPct >= 100 {
		return
	}
	c.mu.Lock()
	if c.gcBusy || (!c.lastGC.IsZero() && now.Sub(c.lastGC) < c.set.CacheGCInterval) {
		c.mu.Unlock()
		return
	}
	c.gcBusy, c.lastGC = true, now
	c.mu.Unlock()

	total := float64(snap.DiskFreeBytes) / (1 - snap.DiskUsedPct/100)
	targetUsed := (c.set.EvictAtPercent - 5) / 100
	targetFree := int64(total * (1 - targetUsed))
	c.goTracked(func() {
		defer func() {
			c.mu.Lock()
			c.gcBusy = false
			c.mu.Unlock()
		}()
		freed, err := c.deps.Cache.GC(ctx, targetFree)
		if err != nil {
			c.log.Warn("cache GC", slog.Any("err", err))
			return
		}
		c.log.Info("cache GC", slog.Int64("freedBytes", freed), slog.Float64("diskUsedPct", snap.DiskUsedPct))
		if freed > 0 {
			c.event("", core.EventNormal, "CacheEvicted", "disk %.0f%% >= %.0f%%: evicted %d bytes of warm cache", snap.DiskUsedPct, c.set.EvictAtPercent, freed)
		}
	})
}
