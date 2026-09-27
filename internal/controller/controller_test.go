package controller

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

var bg = context.Background()

func (h *harness) condition(name, typ string) v1alpha1.Condition {
	r, err := h.ctl.Get(bg, name)
	if err != nil {
		return v1alpha1.Condition{}
	}
	if c := findCondition(r.Status.Conditions, typ); c != nil {
		return *c
	}
	return v1alpha1.Condition{}
}

func (h *harness) runnerState(id string) string {
	r, _ := h.store.runner(id)
	return r.State
}

func TestBurstStartsOnlyWhatTheBudgetAdmits(t *testing.T) {
	h := newHarness(t)
	h.adm.capacity = 4
	h.ss.initialAssigned = 10
	repo := testRepo("app")
	repo.Spec.MaxConcurrentJobs = 20
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 4 }, "4 runners start")
	h.never(func() bool { return h.exe.startCount() > 4 }, "nothing starts beyond the budget")
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.PendingJobs == 6
	}, "6 jobs pending")
	require.GreaterOrEqual(t, h.store.countEvents("Waiting"), 1)

	sess := h.ss.session(-1)
	assigned := 10
	for finished := 1; finished <= 10; finished++ {
		running := h.exe.runningIDs()
		require.NotEmpty(t, running)
		id := running[0]
		sess.send(assigned, []string{id}, nil)
		assigned--
		sess.send(assigned, nil, map[string]string{id: "Succeeded"})
		h.exe.exit(id, 0, false)
		want := min(10, 4+finished)
		h.eventually(func() bool { return h.exe.startCount() == want }, "after %d finished, %d started", finished, want)
		h.eventually(func() bool { return len(h.exe.runningIDs()) == min(4, 10-finished) }, "running count")
	}
	h.never(func() bool { return h.exe.startCount() > 10 }, "no spare runners")
	h.eventually(func() bool { return h.adm.heldCount() == 0 }, "all tickets released")
	require.LessOrEqual(t, h.adm.maxHeld, 4)
	require.Zero(t, h.adm.doubleReleases())
	require.Zero(t, h.cache.doubleReleases())
	h.eventually(func() bool {
		return h.condition("app", v1alpha1.CondCanaryPassed).Status == v1alpha1.ConditionTrue
	}, "passive canary passes on first completed job")
}

func TestBreakerOpensAfterInfraFailuresAndBlocksUntilRetry(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()

	for i := 1; i <= 3; i++ {
		h.eventually(func() bool { return h.exe.startCount() == i }, "start %d", i)
		id := h.exe.startIDs()[i-1]
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "runner %d up", i)
		h.exe.exit(id, 66, true)
	}
	h.eventually(func() bool { return slices.Contains(h.alerts.keys(), "breaker/app") }, "breaker alert")
	h.never(func() bool { return h.exe.startCount() > 3 }, "breaker blocks new runners")
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseDegraded }, "phase Degraded")
	require.Equal(t, 1, h.store.countEvents("BreakerOpened"))
	// Runners that died before a job are unregistered from GitHub.
	h.eventually(func() bool {
		h.ss.mu.Lock()
		defer h.ss.mu.Unlock()
		return len(h.ss.removed) == 3
	}, "dangling registrations removed")

	h.clk.Advance(59 * time.Second)
	h.never(func() bool { return h.exe.startCount() > 3 }, "still blocked before retryAt")
	h.clk.Advance(2 * time.Second)
	h.eventually(func() bool { return h.exe.startCount() == 4 }, "starts resume at retryAt")
	require.Len(t, h.alerts.keys(), 1)
}

func TestStartFailureReleasesExactlyOnceAndBacksOff(t *testing.T) {
	h := newHarness(t)
	h.exe.startErr = errors.New("image missing")
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "first attempt")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool {
		h.adm.mu.Lock()
		defer h.adm.mu.Unlock()
		return len(h.adm.released) == 1
	}, "ticket released")
	h.eventually(func() bool {
		h.cache.mu.Lock()
		defer h.cache.mu.Unlock()
		return len(h.cache.released) == 1
	}, "lease released")
	// A late exit report for the same runner must not release anything again.
	h.exe.exits <- core.ExitInfo{ID: id, Infra: true, ExitCode: 1}
	h.never(func() bool { return h.adm.doubleReleases() > 0 || h.cache.doubleReleases() > 0 }, "no double release")
	require.Equal(t, 1, h.brk.State("app").Failures)
	h.eventually(func() bool {
		h.ss.mu.Lock()
		defer h.ss.mu.Unlock()
		return len(h.ss.removed) == 1
	}, "JIT registration removed")

	h.never(func() bool { return h.exe.startCount() > 1 }, "no retry before start backoff")
	h.clk.Advance(3 * time.Second)
	h.eventually(func() bool { return h.exe.startCount() == 2 }, "retry after backoff")
}

func TestExitReleasesTicketAndLeaseOnce(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return len(h.exe.runningIDs()) == 1 }, "runner up")
	id := h.exe.runningIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "persisted")

	h.exe.exit(id, 1, false)
	h.exe.exits <- core.ExitInfo{ID: id, ExitCode: 1} // duplicate report
	h.eventually(func() bool {
		r, _ := h.store.runner(id)
		return r.FinishedAt != nil
	}, "runner finished")
	h.never(func() bool { return h.adm.doubleReleases() > 0 || h.cache.doubleReleases() > 0 }, "exactly once")
	h.adm.mu.Lock()
	require.Equal(t, 1, h.adm.released["t-1"])
	h.adm.mu.Unlock()
	h.cache.mu.Lock()
	require.Equal(t, 1, h.cache.released["l-1"])
	require.True(t, h.cache.healthy["l-1"])
	h.cache.mu.Unlock()
}

func TestAdoptionAfterRestart(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.exe.list = []core.RunnerHandle{
		{ID: "lnt-app-00000001", RepoName: "app", ContainerID: "c1", LeaseID: "l-9"},
		{ID: "lnt-gone-00000002", RepoName: "gone", ContainerID: "c2"},
	}
	h.store.runners["lnt-app-00000001"] = core.RunnerRecord{ID: "lnt-app-00000001", RepoName: "app", State: stateBusy, TicketMem: 123, JobName: "build", LeaseID: "l-9"}
	h.store.runners["lnt-app-00000003"] = core.RunnerRecord{ID: "lnt-app-00000003", RepoName: "app", State: stateIdle}
	h.ss.initialAssigned = 1 // the job still running on the adopted runner
	h.start()

	h.eventually(func() bool { return h.ss.sessionCount() == 1 }, "listener up")
	h.never(func() bool { return h.exe.startCount() > 0 }, "adopted runner covers the assigned job")

	h.adm.mu.Lock()
	require.Equal(t, []core.Ticket{{ID: "lnt-app-00000001", RepoName: "app", Memory: 123}}, h.adm.readopted)
	h.adm.mu.Unlock()
	h.cache.mu.Lock()
	require.Equal(t, []string{"l-9"}, h.cache.reclaimed)
	require.Equal(t, 1, h.cache.reclaimCalls)
	h.cache.mu.Unlock()
	require.True(t, h.exe.wasStopped("lnt-gone-00000002"), "unknown repo reaped")
	vanished, _ := h.store.runner("lnt-app-00000003")
	require.NotNil(t, vanished.FinishedAt, "record of vanished container closed")
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.RunningJobs == 1
	}, "adopted busy runner counted as running")

	h.exe.exit("lnt-app-00000001", 0, false)
	h.eventually(func() bool {
		h.adm.mu.Lock()
		defer h.adm.mu.Unlock()
		return h.adm.released["lnt-app-00000001"] == 1
	}, "adopted ticket released")
	h.eventually(func() bool {
		h.cache.mu.Lock()
		defer h.cache.mu.Unlock()
		return h.cache.released["l-9"] == 1
	}, "adopted lease released")
	require.Zero(t, h.adm.heldCount())
}

func TestSpecChangeRestartsReconciler(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready")
	require.Equal(t, 1, h.ss.sessionCount())

	// Re-applying the same spec does not restart anything.
	h.apply(testRepo("app"))
	h.never(func() bool { return h.ss.sessionCount() > 1 }, "no restart without a spec change")

	r := testRepo("app")
	r.Spec.Labels = []string{"self-hosted", "lantern", "gpu"}
	out := h.apply(r)
	require.EqualValues(t, 2, out.Metadata.Generation)
	h.eventually(func() bool { return h.ss.sessionCount() == 2 }, "new session")
	require.True(t, h.ss.session(0).isClosed(), "old session closed before the new one")
	h.ss.mu.Lock()
	require.Len(t, h.ss.updated, 1)
	require.Len(t, h.ss.updated[0].Labels, 3)
	require.Equal(t, 1, h.ss.created)
	h.ss.mu.Unlock()
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.Phase == v1alpha1.PhaseReady && r.Status.ObservedGeneration == 2
	}, "Ready at generation 2")
}

func TestRenamedScaleSetReplacesOldOne(t *testing.T) {
	h := newHarness(t)
	r := testRepo("app")
	r.Spec.Labels = []string{"self-hosted", "billy-ci"}
	r.Spec.RunnerGroup = "ci"
	h.apply(r)
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready")
	h.ss.mu.Lock()
	require.Equal(t, "billy-ci", h.ss.sets[101].Name)
	require.Equal(t, 7, h.ss.sets[101].RunnerGroupID)
	h.ss.mu.Unlock()

	r.Spec.Labels = []string{"self-hosted", "lantern-ci"}
	h.apply(r)
	h.eventually(func() bool {
		h.ss.mu.Lock()
		defer h.ss.mu.Unlock()
		return slices.Contains(h.ss.deleted, 101) && h.ss.created == 2
	}, "old scale set deleted after rename")
}

func TestDeleteDrainsRunningJobs(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 2
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return len(h.exe.runningIDs()) == 2 }, "2 runners")
	ids := h.exe.startIDs()
	for _, id := range ids {
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "runner idle")
	}
	h.ss.session(-1).send(2, []string{ids[0]}, nil)
	h.eventually(func() bool { return h.runnerState(ids[0]) == stateBusy }, "busy")

	errc := make(chan error, 1)
	go func() { errc <- h.ctl.Delete(bg, "app") }()
	h.eventually(func() bool { return h.exe.wasStopped(ids[1]) }, "idle runner stopped immediately")
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseDeleting }, "Deleting")
	h.never(func() bool { return len(errc) > 0 }, "delete waits for the busy runner")
	require.False(t, h.exe.wasStopped(ids[0]))

	h.exe.exit(ids[0], 0, false)
	select {
	case err := <-errc:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not finish")
	}
	h.ss.mu.Lock()
	require.Equal(t, []int{101}, h.ss.deleted)
	h.ss.mu.Unlock()
	require.Equal(t, []string{"app"}, h.cache.purged)
	_, err := h.ctl.Get(bg, "app")
	require.ErrorIs(t, err, core.ErrNotFound)
	require.Zero(t, h.adm.heldCount())
	require.Zero(t, h.adm.doubleReleases())
	require.True(t, h.ss.session(0).isClosed())
}

func TestDeleteStopsBusyRunnersAfterDrainTimeout(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return len(h.exe.runningIDs()) == 1 }, "runner up")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "idle")
	h.ss.session(-1).send(1, []string{id}, nil)
	h.eventually(func() bool { return h.runnerState(id) == stateBusy }, "busy")

	errc := make(chan error, 1)
	go func() { errc <- h.ctl.Delete(bg, "app") }()
	h.never(func() bool { return h.exe.wasStopped(id) }, "busy runner not stopped before the timeout")
	h.eventually(func() bool {
		h.clk.Advance(time.Minute)
		return h.exe.wasStopped(id)
	}, "stopped after drain timeout")
	select {
	case err := <-errc:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("delete did not finish")
	}
	require.Equal(t, 1, h.store.countEvents("DrainTimeout"))
}

func TestSuspendStopsListenerButKeepsJobs(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return len(h.exe.runningIDs()) == 1 }, "runner up")

	r := testRepo("app")
	r.Spec.Suspend = true
	h.apply(r)
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseSuspended }, "Suspended")
	h.eventually(func() bool { return h.ss.session(0).isClosed() }, "session closed")
	h.never(func() bool { return h.ss.sessionCount() > 1 || h.exe.stoppedCount() > 0 }, "no session, running jobs untouched")

	r.Spec.Suspend = false
	h.apply(r)
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady && h.ss.sessionCount() == 2 }, "resumed")
}

func TestCutoverAndRollback(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready")

	require.NoError(t, h.ctl.Cutover(bg, "app"))
	h.gh.mu.Lock()
	require.Equal(t, `["self-hosted","lantern"]`, h.gh.vars["LANTERN_RUNNER"])
	h.gh.mu.Unlock()
	r, err := h.ctl.Get(bg, "app")
	require.NoError(t, err)
	require.True(t, r.Status.CutoverActive)

	require.NoError(t, h.ctl.Rollback(bg, "app"))
	h.gh.mu.Lock()
	_, ok := h.gh.vars["LANTERN_RUNNER"]
	h.gh.mu.Unlock()
	require.False(t, ok)
	r, _ = h.ctl.Get(bg, "app")
	require.False(t, r.Status.CutoverActive)
}

func TestCutoverWorksBeforeRun(t *testing.T) {
	h := newHarness(t)
	r := testRepo("app")
	r.Spec.Cutover.Variable = "USE_LANTERN"
	h.apply(r)
	require.NoError(t, h.ctl.Cutover(bg, "app"))
	require.Equal(t, `["self-hosted","lantern"]`, h.gh.vars["USE_LANTERN"])
	stored, _ := h.store.GetRepository(bg, "app")
	require.True(t, stored.Status.CutoverActive)
}

func TestListenerErrorsBackOffWithoutHotLoop(t *testing.T) {
	h := newHarness(t)
	h.ss.sessionErr = errors.New("503 service unavailable")
	h.apply(testRepo("app"))
	h.start()

	h.eventually(func() bool { return h.ss.attempts() == 1 }, "first attempt")
	// Each backoff step: min << n with ±20% jitter (1s, 2s, 4s, 8s).
	for i, step := range []time.Duration{1250 * time.Millisecond, 2450 * time.Millisecond, 4850 * time.Millisecond, 9650 * time.Millisecond} {
		n := i + 1
		h.eventually(func() bool { return h.clk.pending() >= 2 }, "sleeping on backoff")
		h.never(func() bool { return h.ss.attempts() > n }, "no retry while the clock is frozen (attempt %d)", n)
		h.clk.Advance(step)
		h.eventually(func() bool { return h.ss.attempts() == n+1 }, "attempt %d after %s", n+1, step)
	}
	c := h.condition("app", v1alpha1.CondRunnerRegistered)
	require.Equal(t, v1alpha1.ConditionFalse, c.Status)
	require.Equal(t, "SessionError", c.Reason)
	require.Equal(t, v1alpha1.PhasePending, h.phase("app"))

	// After maxSessionFailures the outer loop re-runs preflight, also on backoff.
	runs := h.pre.runCount()
	h.eventually(func() bool { return h.clk.pending() >= 2 }, "outer backoff")
	h.never(func() bool { return h.pre.runCount() > runs }, "outer loop waits")
	h.clk.Advance(2500 * time.Millisecond)
	h.eventually(func() bool { return h.pre.runCount() == runs+1 && h.ss.attempts() == 6 }, "full reconcile retried")
}

func TestSessionConflictWaitsForOldSession(t *testing.T) {
	h := newHarness(t)
	h.ss.sessionErr = errors.New("request failed(status=\"409 Conflict\"): TaskAgentSessionConflictException")
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.ss.attempts() == 1 }, "first attempt")
	h.eventually(func() bool { return h.condition("app", v1alpha1.CondRunnerRegistered).Reason == "SessionConflict" }, "conflict reported")
	h.eventually(func() bool { return h.clk.pending() >= 2 }, "sleeping")
	h.clk.Advance(20 * time.Second)
	h.never(func() bool { return h.ss.attempts() > 1 }, "conflicts wait at least ~30s")
	h.ss.mu.Lock()
	h.ss.sessionErr = nil
	h.ss.mu.Unlock()
	h.clk.Advance(20 * time.Second)
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "session acquired")
}

func TestBlockedPreflightThenFixed(t *testing.T) {
	h := newHarness(t)
	h.pre.setFailing(v1alpha1.CondPermissionsSufficient)
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseBlocked }, "Blocked")
	h.never(func() bool { return h.ss.sessionCount() > 0 }, "no listener while blocked")
	h.ss.mu.Lock()
	require.Zero(t, h.ss.created)
	h.ss.mu.Unlock()
	r, _ := h.ctl.Get(bg, "app")
	require.Equal(t, v1alpha1.ConditionFalse, findCondition(r.Status.Conditions, v1alpha1.CondReady).Status)

	h.pre.setFailing("")
	out, err := h.ctl.Preflight(bg, "app")
	require.NoError(t, err)
	require.Equal(t, v1alpha1.ConditionTrue, findCondition(out.Status.Conditions, v1alpha1.CondPermissionsSufficient).Status)
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready after fix")
}

func TestSetCredentialRestartsBlockedRepository(t *testing.T) {
	h := newHarness(t)
	require.NoError(t, h.creds.Delete("tok"))
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool {
		return h.condition("app", v1alpha1.CondCredentialValid).Reason == "CredentialNotFound"
	}, "credential missing reported")
	require.Equal(t, v1alpha1.PhaseBlocked, h.phase("app"))

	require.NoError(t, h.ctl.SetCredential(bg, core.Credential{Ref: "tok", Type: "pat", Token: "y"}))
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready after creds set")
}

func TestTokenExpiryAlerts(t *testing.T) {
	h := newHarness(t)
	exp := h.clk.Now().Add(3 * 24 * time.Hour)
	h.pre.expires = &exp
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return slices.Contains(h.alerts.keys(), "token-expiry/tok") }, "expiry alert")
	r, _ := h.ctl.Get(bg, "app")
	require.Equal(t, exp, *r.Status.TokenExpiresAt)

	// A preflight that could not read the token (GitHub unreachable) must not
	// erase the known expiry from status.
	h.pre.mu.Lock()
	h.pre.unreachable = true
	h.pre.mu.Unlock()
	r, err := h.ctl.Preflight(bg, "app")
	require.NoError(t, err)
	require.NotNil(t, r.Status.TokenExpiresAt)
	require.Equal(t, exp, *r.Status.TokenExpiresAt)
}

func TestShutdownLeavesJobContainersRunning(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return len(h.exe.runningIDs()) == 1 }, "runner up")
	h.cache.mu.Lock()
	require.Equal(t, 1, h.cache.reclaimCalls, "cache told which leases survived even when none did")
	h.cache.mu.Unlock()
	h.stop()
	require.Zero(t, h.exe.stoppedCount())
	require.True(t, h.ss.session(0).isClosed())
	h.exe.mu.Lock()
	require.Empty(t, h.exe.removed)
	h.exe.mu.Unlock()
	stored, _ := h.store.GetRepository(bg, "app")
	require.Equal(t, v1alpha1.PhaseReady, stored.Status.Phase, "status flushed on shutdown")
}

func TestStaleRunnersRemovedOnStart(t *testing.T) {
	h := newHarness(t)
	h.gh.runners = []core.GitHubRunner{
		{ID: 1, Name: "lnt-app-deadbeef", Status: "offline"},
		{ID: 2, Name: "lnt-app-cafecafe", Status: "online"},
		{ID: 3, Name: "someone-else", Status: "offline"},
	}
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool {
		h.gh.mu.Lock()
		defer h.gh.mu.Unlock()
		return slices.Equal(h.gh.deleted, []int64{1})
	}, "only offline lnt-* runners deleted")
}

func TestApplyDefaultsAndValidation(t *testing.T) {
	h := newHarness(t)
	out := h.apply(testRepo("app"))
	require.Equal(t, []string{"self-hosted", "lantern"}, out.Spec.Labels)
	require.Equal(t, "default", out.Spec.Profile)
	require.Equal(t, "default", out.Spec.RunnerGroup)
	require.Equal(t, v1alpha1.ForkPolicyDeny, out.Spec.ForkPolicy)
	require.Equal(t, "LANTERN_RUNNER", out.Spec.Cutover.Variable)
	require.Equal(t, v1alpha1.CanaryPassive, out.Spec.Canary.Mode)
	require.Equal(t, v1alpha1.APIVersion, out.APIVersion)
	h.cache.mu.Lock()
	require.Zero(t, h.cache.reclaimCalls, "nothing reclaimed before Run")
	h.cache.mu.Unlock()

	_, err := h.ctl.Apply(bg, testRepo("app"))
	require.NoError(t, err, "re-applying the defaulted object is valid")

	tests := []struct {
		name   string
		mutate func(*v1alpha1.Repository)
	}{
		{"bad name", func(r *v1alpha1.Repository) { r.Metadata.Name = "Bad_Name" }},
		{"bad github", func(r *v1alpha1.Repository) { r.Spec.GitHub = "no-slash" }},
		{"no credential", func(r *v1alpha1.Repository) { r.Spec.CredentialRef = "" }},
		{"only self-hosted", func(r *v1alpha1.Repository) { r.Spec.Labels = []string{"self-hosted"} }},
		{"unknown profile", func(r *v1alpha1.Repository) { r.Spec.Profile = "huge" }},
		{"dispatch without workflow", func(r *v1alpha1.Repository) { r.Spec.Canary.Mode = v1alpha1.CanaryDispatch }},
		{"reserved env", func(r *v1alpha1.Repository) { r.Spec.Env = map[string]string{"ACTIONS_RUNNER_INPUT_JITCONFIG": "x"} }},
		{"bad fork policy", func(r *v1alpha1.Repository) { r.Spec.ForkPolicy = "sometimes" }},
		{"negative cap", func(r *v1alpha1.Repository) { r.Spec.MaxConcurrentJobs = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := testRepo("app2")
			tt.mutate(&r)
			_, err := h.ctl.Apply(bg, r)
			require.ErrorIs(t, err, core.ErrInvalid)
			var verr *v1alpha1.ValidationError
			require.ErrorAs(t, err, &verr)
			require.NotEmpty(t, verr.Errors)
		})
	}
}

func TestRunnerIDFormat(t *testing.T) {
	re := regexp.MustCompile(`^lnt-[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?-[0-9a-f]{8}$`)
	for _, repo := range []string{"app", "lighthouse-notetaker-extra-long-name", "UPPER_case", "x-"} {
		id := newRunnerID(repo)
		require.Regexp(t, re, id, repo)
		require.LessOrEqual(t, len(id), 4+20+1+8)
	}
	require.NotEqual(t, newRunnerID("a"), newRunnerID("a"))
}

func TestBackoffGrowsAndCaps(t *testing.T) {
	b := backoff{min: time.Second, max: 10 * time.Second}
	var last time.Duration
	for i := 0; i < 10; i++ {
		d := b.next()
		require.LessOrEqual(t, d, 12*time.Second)
		require.GreaterOrEqual(t, d, 800*time.Millisecond)
		if i < 3 {
			require.Greater(t, d, last*6/10)
		}
		last = d
	}
	b.reset()
	require.LessOrEqual(t, b.next(), 1200*time.Millisecond)
}

func TestStatusReportsBreakersAndWarnings(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.Runtime = "privileged"
	// The executor reports the privileged fallback through Settings.Warnings;
	// Status must not add a second copy of the same fact.
	h.ctl.set.Warnings = []string{"runners use privileged Docker-in-Docker; install sysbox for unprivileged isolation"}
	h.apply(testRepo("app"))
	for range 3 {
		h.brk.RecordFailure("app", "dockerd failed")
	}
	st, err := h.ctl.Status(bg)
	require.NoError(t, err)
	require.True(t, st.Breakers["app"].Open)
	require.Len(t, st.Warnings, 2)
	privileged := 0
	for _, w := range st.Warnings {
		if strings.Contains(strings.ToLower(w), "privileged") {
			privileged++
		}
	}
	require.Equal(t, 1, privileged, "privileged runtime reported more than once: %q", st.Warnings)
}

func TestSettingsFromConfig(t *testing.T) {
	cfg, warnings, err := config.Resolve(config.Config{}, core.HostFacts{NumCPU: 8, MemTotal: 32 << 30, CgroupV2: true})
	require.NoError(t, err)
	s := SettingsFromConfig(cfg, core.HostFacts{NumCPU: 8}, warnings, "v1")
	require.Contains(t, s.Profiles, "default")
	require.NotEmpty(t, s.DefaultImage)
	require.Equal(t, []string{"self-hosted", "lantern"}, s.Defaults.Labels)
	require.InDelta(t, 70, s.EvictAtPercent, 0.001)

	_, err = New(Deps{}, s)
	require.ErrorContains(t, err, "missing dependencies")
}

// CacheStore.GC frees the given number of bytes, so the controller must pass
// the gap to its target, not the free space it wants to end up with.
func TestCacheGCAsksOnlyForTheGapToTarget(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.EvictAtPercent = 70
	const gib = int64(1) << 30
	// 100 GiB volume, 72% used: 28 GiB free; the target (65% used) is 35 GiB
	// free, so 7 GiB must go.
	h.ctl.maybeGC(bg, core.BudgetSnapshot{DiskUsedPct: 72, DiskFreeBytes: 28 * gib}, h.clk.Now())
	h.ctl.wg.Wait()
	h.cache.mu.Lock()
	defer h.cache.mu.Unlock()
	require.Len(t, h.cache.gcTargets, 1)
	require.InDelta(t, 7*gib, h.cache.gcTargets[0], float64(gib)/100)
}

// spec.cache.maxLeases/maxBytes reach the cache (they were once validated
// and then silently ignored), and are reset when the repository goes away.
func TestSpecCacheLimitsReachTheCache(t *testing.T) {
	h := newHarness(t)
	r := testRepo("app")
	r.Spec.Cache = v1alpha1.CacheSpec{MaxLeases: 2, MaxBytes: "10Gi"}
	h.apply(r)
	h.start()
	h.eventually(func() bool {
		l, ok := h.cache.limitsOf("app")
		return ok && l == [2]int64{2, 10 << 30}
	}, "spec.cache limits applied")

	require.NoError(t, h.ctl.Delete(bg, "app"))
	l, _ := h.cache.limitsOf("app")
	require.Equal(t, [2]int64{0, 0}, l)
}
