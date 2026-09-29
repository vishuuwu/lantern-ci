package controller

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
)

// TestWarmPoolMinZeroMatchesTodaysBehavior guards spec.warmPool.min=0 (the
// default) against any behaviour change: no runner starts until GitHub
// reports an assigned job, exactly as before this feature existed.
func TestWarmPoolMinZeroMatchesTodaysBehavior(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app")) // warmPool left unset: Min 0
	h.start()

	h.never(func() bool { return h.exe.startCount() > 0 }, "no runner starts at zero assigned jobs with no warm pool")

	r, err := h.ctl.Get(bg, "app")
	require.NoError(t, err)
	require.Zero(t, r.Spec.WarmPool.Min)
	require.Zero(t, r.Status.WarmPoolSize)
	require.Zero(t, r.Status.WarmPoolHits)
}

// TestWarmPoolMaintainedAtMinWithZeroAssignedJobs is the core opt-in
// behaviour: idle runners are proactively started and held ready even
// though GitHub has not assigned any job yet.
func TestWarmPoolMaintainedAtMinWithZeroAssignedJobs(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 2}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 2 }, "2 warm runners start at zero assigned jobs")
	for _, id := range h.exe.startIDs() {
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "warm runner %s becomes idle", id)
	}
	h.never(func() bool { return h.exe.startCount() > 2 }, "never starts beyond min")

	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.WarmPoolSize == 2
	}, "status reports the warm pool size")
	r, err := h.ctl.Get(bg, "app")
	require.NoError(t, err)
	require.Zero(t, r.Status.PendingJobs, "warm-pool topping up never counts as jobs pending")

	spec, ok := h.exe.startSpec(h.exe.startIDs()[0])
	require.True(t, ok)
	require.Equal(t, 15*time.Minute, spec.IdleTimeout, "warm runners carry the default warmPool.ttl as their idle-timeout override")
}

// TestWarmPoolJobFillsInstantlyFromWarmRunner asserts the headline claim: a
// job assigned to an already-idle warm runner starts no new container.
func TestWarmPoolJobFillsInstantlyFromWarmRunner(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 1}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "warm runner starts")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "warm runner up")
	startsBefore := h.exe.startCount()

	h.ss.session(-1).send(1, []string{id}, nil) // GitHub assigns a job straight to the warm runner
	h.eventually(func() bool { return h.runnerState(id) == stateBusy }, "warm runner takes the job")

	require.Equal(t, startsBefore, h.exe.startCount(), "no new container was started for the job")

	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.WarmPoolHits == 1
	}, "the warm-pool hit is counted")
}

// TestWarmPoolTopsBackUpAfterAJobTakesARunner: once a warm runner finishes
// its job it is replaced, exactly like any ephemeral runner, which restores
// the idle pool to min.
func TestWarmPoolTopsBackUpAfterAJobTakesARunner(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 1}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "warm runner starts")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "warm runner up")

	sess := h.ss.session(-1)
	sess.send(1, []string{id}, nil)
	h.eventually(func() bool { return h.runnerState(id) == stateBusy }, "warm runner takes the job")

	sess.send(0, nil, map[string]string{id: "succeeded"})
	h.exe.exit(id, 0, false)

	h.eventually(func() bool { return h.exe.startCount() == 2 }, "a replacement warm runner starts")
	replacement := h.exe.startIDs()[1]
	require.NotEqual(t, id, replacement)
	h.eventually(func() bool { return h.runnerState(replacement) == stateIdle }, "the replacement becomes idle, topping the pool back up to min")
}

// TestWarmPoolMinClampedToDaemonDefault: a repository cannot request an
// unbounded pool; it is clamped to defaults.warmPoolMax (3 when unset).
func TestWarmPoolMinClampedToDaemonDefault(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 10}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 3 }, "clamped to the daemon's default warmPoolMax (3)")
	h.never(func() bool { return h.exe.startCount() > 3 }, "never exceeds the clamp")
}

// TestWarmPoolMinClampedToRepoCap: the pool also never exceeds the
// repository's own concurrency cap.
func TestWarmPoolMinClampedToRepoCap(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.MaxConcurrentJobs = 1
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 3}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "clamped to spec.maxConcurrentJobs")
	h.never(func() bool { return h.exe.startCount() > 1 }, "never exceeds maxConcurrentJobs")
}

// TestWarmPoolDegradesGracefullyWhenBudgetIsShort: when the budget cannot
// fit min, Lantern starts as many warm runners as fit, logs once and keeps
// retrying without spamming events or erroring out.
func TestWarmPoolDegradesGracefullyWhenBudgetIsShort(t *testing.T) {
	h := newHarness(t)
	h.adm.capacity = 1
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 3}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "starts as many warm runners as the budget admits")
	h.never(func() bool { return h.exe.startCount() > 1 }, "never starts more than the budget allows")
	h.eventually(func() bool { return h.store.countEvents("WarmPoolDegraded") == 1 }, "logs the degrade once")

	// Several retry cycles pass with the budget still short: still one event.
	h.clk.Advance(2 * time.Minute)
	h.never(func() bool { return h.exe.startCount() > 1 }, "still short of min")
	require.Equal(t, 1, h.store.countEvents("WarmPoolDegraded"), "throttled, not spammed")
	require.Zero(t, h.store.countEvents("BreakerOpened"), "a short warm pool never opens the breaker or errors out")
}

// TestWarmPoolEvictsIdleWarmRunnerForRealJob: warm runners are strictly
// lower priority than a real, assigned job. When the budget is fully held
// by idle warm runners and real demand needs a runner, Lantern evicts a
// warm one instead of leaving the job queued.
func TestWarmPoolEvictsIdleWarmRunnerForRealJob(t *testing.T) {
	h := newHarness(t)
	h.adm.capacity = 2
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 2}
	repo.Spec.MaxConcurrentJobs = 5
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 2 }, "2 warm runners fill the whole budget")
	for _, id := range h.exe.startIDs() {
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "warm runner %s up", id)
	}

	// 3 real jobs are queued at once: more demand than the budget could
	// admit even ignoring the warm pool entirely.
	h.ss.session(-1).send(3, nil, nil)

	h.eventually(func() bool { return h.exe.stoppedCount() >= 1 }, "an idle warm runner is evicted to make room")
	h.eventually(func() bool { return h.exe.startCount() >= 3 }, "the real job is admitted instead of staying queued behind warm capacity")
	require.Zero(t, h.store.countEvents("WarmPoolDegraded"), "denying a real job's runner never logs a warm-pool degrade event")
	require.LessOrEqual(t, h.adm.heldCount(), 2, "the shared budget is never exceeded")
}

// TestWarmPoolTTLReplenishesAfterIdleReap: a warm runner that the executor
// reaps for sitting idle past spec.warmPool.ttl (see internal/executor's
// IdleTimeout, which RunnerSpec.IdleTimeout overrides per runner) is
// replaced, exactly like any other exit, so a repo that goes quiet still
// cycles its warm containers instead of holding one forever.
func TestWarmPoolTTLReplenishesAfterIdleReap(t *testing.T) {
	h := newHarness(t)
	repo := testRepo("app")
	repo.Spec.WarmPool = v1alpha1.WarmPoolSpec{Min: 1, TTL: "2m"}
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "warm runner starts")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "warm runner up")

	spec, ok := h.exe.startSpec(id)
	require.True(t, ok)
	require.Equal(t, 2*time.Minute, spec.IdleTimeout, "the repo's warmPool.ttl reaches the executor as this runner's idle-timeout override")

	// Nothing was ever queued for it: simulate the executor's watchdog
	// reaping it once idle-timeout (ttl) elapses. Not an infra failure.
	h.exe.exit(id, 143, false)

	h.eventually(func() bool { return h.exe.startCount() == 2 }, "the pool tops itself back up with a fresh warm runner")
	require.Zero(t, h.store.countEvents("BreakerOpened"), "an idle-timeout reap of a warm runner never opens the breaker")
}
