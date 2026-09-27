package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// hardBlocking lists preflight conditions that stop a repository from
// registering runners while False. WorkflowsCompatible is deliberately absent:
// a job on ubuntu-latest is a finding, not a reason to refuse other jobs.
var hardBlocking = []string{
	v1alpha1.CondCredentialValid,
	v1alpha1.CondRepoAccessible,
	v1alpha1.CondPermissionsSufficient,
	v1alpha1.CondActionsPolicyOK,
}

// controllerOwned conditions are never taken from a preflight result.
var controllerOwned = []string{
	v1alpha1.CondRunnerRegistered,
	v1alpha1.CondCanaryPassed,
	v1alpha1.CondHealthy,
	v1alpha1.CondReady,
}

func findCondition(conds []v1alpha1.Condition, typ string) *v1alpha1.Condition {
	for i := range conds {
		if conds[i].Type == typ {
			return &conds[i]
		}
	}
	return nil
}

func condStatus(conds []v1alpha1.Condition, typ string) v1alpha1.ConditionStatus {
	if c := findCondition(conds, typ); c != nil {
		return c.Status
	}
	return v1alpha1.ConditionUnknown
}

// setCondition upserts c, keeping LastTransitionTime when the status did not
// change (metav1.Condition semantics).
func setCondition(conds *[]v1alpha1.Condition, c v1alpha1.Condition, now time.Time) {
	if cur := findCondition(*conds, c.Type); cur != nil {
		if cur.Status == c.Status {
			c.LastTransitionTime = cur.LastTransitionTime
		} else {
			c.LastTransitionTime = now
		}
		*cur = c
		return
	}
	c.LastTransitionTime = now
	*conds = append(*conds, c)
}

func cond(typ string, st v1alpha1.ConditionStatus, reason, msg string) v1alpha1.Condition {
	return v1alpha1.Condition{Type: typ, Status: st, Reason: reason, Message: msg}
}

// blockingCondition returns the first hard-blocking condition that is False.
func blockingCondition(st v1alpha1.RepositoryStatus) *v1alpha1.Condition {
	for _, t := range hardBlocking {
		if c := findCondition(st.Conditions, t); c != nil && c.Status == v1alpha1.ConditionFalse {
			return c
		}
	}
	return nil
}

func computePhase(spec v1alpha1.RepositorySpec, st v1alpha1.RepositoryStatus, deleting bool) v1alpha1.Phase {
	switch {
	case deleting:
		return v1alpha1.PhaseDeleting
	case spec.Suspend:
		return v1alpha1.PhaseSuspended
	case blockingCondition(st) != nil:
		return v1alpha1.PhaseBlocked
	case condStatus(st.Conditions, v1alpha1.CondRunnerRegistered) != v1alpha1.ConditionTrue:
		return v1alpha1.PhasePending
	case condStatus(st.Conditions, v1alpha1.CondHealthy) == v1alpha1.ConditionFalse:
		return v1alpha1.PhaseDegraded
	default:
		return v1alpha1.PhaseReady
	}
}

// finalizeStatus recomputes Phase and the Ready summary condition and returns
// the phase-transition event, if any.
func finalizeStatus(name string, spec v1alpha1.RepositorySpec, st *v1alpha1.RepositoryStatus, deleting bool, now time.Time) *core.Event {
	old := st.Phase
	st.NewJobs = newJobKeys(spec.Jobs, st.Jobs)
	st.Phase = computePhase(spec, *st, deleting)
	ready := cond(v1alpha1.CondReady, v1alpha1.ConditionFalse, string(st.Phase), readyMessage(*st))
	if st.Phase == v1alpha1.PhaseReady {
		ready = cond(v1alpha1.CondReady, v1alpha1.ConditionTrue, "Ready", "listener running, accepting jobs")
	}
	setCondition(&st.Conditions, ready, now)
	if old == st.Phase {
		return nil
	}
	typ := core.EventNormal
	if st.Phase == v1alpha1.PhaseBlocked || st.Phase == v1alpha1.PhaseDegraded {
		typ = core.EventWarning
	}
	from := old
	if from == "" {
		from = "None"
	}
	return &core.Event{
		Time: now, RepoName: name, Type: typ, Reason: "PhaseChanged",
		Message: fmt.Sprintf("%s -> %s: %s", from, st.Phase, readyMessage(*st)),
	}
}

func readyMessage(st v1alpha1.RepositoryStatus) string {
	switch st.Phase {
	case v1alpha1.PhaseReady:
		return "listener running, accepting jobs"
	case v1alpha1.PhaseSuspended:
		return "spec.suspend is set; running jobs finish, no new jobs are accepted"
	case v1alpha1.PhaseDeleting:
		return "repository is being deleted"
	case v1alpha1.PhaseBlocked:
		if c := blockingCondition(st); c != nil {
			return fmt.Sprintf("%s: %s", c.Type, c.Message)
		}
	case v1alpha1.PhaseDegraded:
		if c := findCondition(st.Conditions, v1alpha1.CondHealthy); c != nil {
			return c.Message
		}
	case v1alpha1.PhasePending:
		if c := findCondition(st.Conditions, v1alpha1.CondRunnerRegistered); c != nil && c.Message != "" {
			return c.Message
		}
		return "waiting for preflight and scale set registration"
	}
	return string(st.Phase)
}

func copyStatus(st v1alpha1.RepositoryStatus) v1alpha1.RepositoryStatus {
	st.Conditions = slices.Clone(st.Conditions)
	st.Findings = slices.Clone(st.Findings)
	st.Jobs = slices.Clone(st.Jobs)
	st.NewJobs = slices.Clone(st.NewJobs)
	return st
}

// newJobKeys lists Lantern-compatible job keys absent from spec.jobs.known.
// Without a selection (known empty) nothing counts as new.
func newJobKeys(spec v1alpha1.JobsSpec, jobs []v1alpha1.JobInfo) []string {
	if len(spec.Known) == 0 {
		return nil
	}
	var out []string
	for _, j := range jobs {
		if j.Class != v1alpha1.JobClassLantern {
			continue
		}
		if !slices.ContainsFunc(spec.Known, func(k string) bool { return strings.EqualFold(k, j.Key) }) {
			out = append(out, j.Key)
		}
	}
	return out
}

// mutateStatus applies fn to the repository's status. When the controller
// runs, the in-memory status is authoritative and persisted asynchronously;
// otherwise the stored status is read, modified and written back.
func (c *Controller) mutateStatus(ctx context.Context, name string, fn func(st *v1alpha1.RepositoryStatus)) error {
	c.mu.Lock()
	if rs := c.repos[name]; rs != nil {
		ev := c.updateStatusLocked(rs, fn)
		c.mu.Unlock()
		c.emit(ev)
		return nil
	}
	c.mu.Unlock()

	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	repo, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return fmt.Errorf("loading repository %q: %w", name, err)
	}
	st := repo.Status
	fn(&st)
	ev := finalizeStatus(name, repo.Spec, &st, false, c.clk.Now())
	if err := c.deps.Store.UpdateStatus(ctx, name, st); err != nil {
		return fmt.Errorf("updating status of %q: %w", name, err)
	}
	c.emit(ev)
	return nil
}

// updateStatusLocked mutates rs.status, recomputes derived fields and marks
// it for persistence. c.mu must be held.
func (c *Controller) updateStatusLocked(rs *repoRuntime, fn func(st *v1alpha1.RepositoryStatus)) *core.Event {
	fn(&rs.status)
	ev := finalizeStatus(rs.name, rs.repo.Spec, &rs.status, rs.deleting, c.clk.Now())
	c.markDirtyLocked(rs.name)
	return ev
}

func (c *Controller) markDirtyLocked(name string) {
	c.dirty[name] = struct{}{}
	select {
	case c.statusKick <- struct{}{}:
	default:
	}
}

// statusWriter persists dirty statuses. Coalescing keeps hot paths (job
// started/finished) from blocking on SQLite.
func (c *Controller) statusWriter(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.statusKick:
			c.flushStatus()
		}
	}
}

func (c *Controller) flushStatus() {
	c.statusMu.Lock()
	defer c.statusMu.Unlock()

	type item struct {
		name string
		st   v1alpha1.RepositoryStatus
	}
	c.mu.Lock()
	items := make([]item, 0, len(c.dirty))
	for name := range c.dirty {
		if rs := c.repos[name]; rs != nil {
			items = append(items, item{name, copyStatus(rs.status)})
		}
	}
	clear(c.dirty)
	c.mu.Unlock()

	for _, it := range items {
		ctx, cancel := c.storeCtx()
		err := c.deps.Store.UpdateStatus(ctx, it.name, it.st)
		cancel()
		if err != nil && !errors.Is(err, core.ErrNotFound) {
			c.log.Error("persisting repository status", slog.String("repo", it.name), slog.Any("err", err))
		}
	}
}

// storeCtx bounds background store writes that must not inherit a cancelled
// request or shutdown context.
func (c *Controller) storeCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 10*time.Second)
}

// emit appends events to the store. Call without c.mu held.
func (c *Controller) emit(evs ...*core.Event) {
	for _, e := range evs {
		if e == nil {
			continue
		}
		if e.Time.IsZero() {
			e.Time = c.clk.Now()
		}
		ctx, cancel := c.storeCtx()
		err := c.deps.Store.AppendEvent(ctx, *e)
		cancel()
		if err != nil {
			c.log.Warn("appending event", slog.String("repo", e.RepoName), slog.String("reason", e.Reason), slog.Any("err", err))
		}
	}
}

func (c *Controller) event(repo string, typ core.EventType, reason, format string, args ...any) {
	c.emit(&core.Event{Time: c.clk.Now(), RepoName: repo, Type: typ, Reason: reason, Message: fmt.Sprintf(format, args...)})
}
