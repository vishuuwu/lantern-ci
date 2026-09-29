//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/executor"
)

// Every runner gets at most 512Mi, far below what a job would use, but
// plenty for the entrypoint, an idle inner dockerd and the stub.
func smallProfile(timeout time.Duration) core.Profile {
	return core.Profile{
		MemoryReserve: 256 * mib,
		MemoryLimit:   512 * mib,
		CPULimit:      1,
		PidsLimit:     4096,
		TmpfsSize:     64 * mib,
		Timeout:       timeout,
	}
}

func defaultProfiles() map[string]core.Profile {
	return map[string]core.Profile{
		"small": smallProfile(10 * time.Minute),
		"short": smallProfile(5 * time.Second),
	}
}

// waitJIT waits until the fake GitHub has minted n JIT configs and returns
// the runner names.
func (e *env) waitJIT(n int, within time.Duration) []string {
	e.t.Helper()
	var names []string
	eventually(e.t, within, fmt.Sprintf("%d JIT config(s)", n), func() (bool, string) {
		names = e.gh.JITRunners()
		return len(names) >= n, fmt.Sprintf("%d minted", len(names))
	})
	return names[:n]
}

// waitRunning waits for the runner's container to be running and returns
// its inspect data.
func (e *env) waitRunning(id string, within time.Duration) {
	e.t.Helper()
	eventually(e.t, within, "container "+id+" running", func() (bool, string) {
		c, err := e.docker.ContainerInspect(context.Background(), id)
		if err != nil {
			return false, err.Error()
		}
		return c.State.Running, c.State.Status
	})
}

func (e *env) waitPhase(id, phase string, within time.Duration) {
	e.t.Helper()
	eventually(e.t, within, "runner "+id+" phase "+phase, func() (bool, string) {
		ph := e.sim.Phases(id)
		return slices.Contains(ph, phase), strings.Join(ph, ",")
	})
}

func (e *env) waitReleased(within time.Duration) {
	e.t.Helper()
	eventually(e.t, within, "admission tickets released", func() (bool, string) {
		s := e.snapshot()
		return s.MemoryReserved == 0 && s.Runners == 0, fmt.Sprintf("reserved=%d runners=%d", s.MemoryReserved, s.Runners)
	})
}

func (e *env) waitLeaseFree(id string, within time.Duration) {
	e.t.Helper()
	eventually(e.t, within, "lease "+id+" returned", func() (bool, string) {
		inUse, ok := e.leaseMeta(id)
		return ok && !inUse, fmt.Sprintf("present=%v inUse=%v", ok, inUse)
	})
}

func (e *env) requireGone(id string) {
	e.t.Helper()
	require.NoDirExists(e.t, filepath.Join(e.jobsDir(), id), "job dir removed")
	_, err := e.docker.ContainerInspect(context.Background(), id)
	require.Error(e.t, err, "container %s removed", id)
}

// TestHappyPath: one job runs to completion under the configured limits,
// and everything it held is returned; a second job gets the warm lease.
func TestHappyPath(t *testing.T) {
	e := newEnv(t, envConfig{Profiles: defaultProfiles(), MemoryBudget: 1024 * mib})
	e.start()
	e.apply("small", "", map[string]string{"E2E_SLEEP": "4"})
	e.waitRegistered()
	evs := e.watchContainers()

	e.gh.Enqueue(1)
	id := e.waitJIT(1, time.Minute)[0]
	e.waitRunning(id, 2*time.Minute)

	c, err := e.docker.ContainerInspect(context.Background(), id)
	require.NoError(t, err)
	hc := c.HostConfig
	require.Equal(t, 512*mib, hc.Memory, "memory limit")
	require.Equal(t, 512*mib, hc.MemorySwap, "no swap")
	require.Equal(t, 256*mib, hc.MemoryReservation, "memory reservation")
	require.Equal(t, int64(1e9), hc.NanoCPUs, "cpus")
	require.Equal(t, e.cpuset, hc.CpusetCpus, "cpuset")
	require.NotNil(t, hc.PidsLimit)
	require.Equal(t, int64(4096), *hc.PidsLimit, "pids limit")
	require.Equal(t, 500, hc.OomScoreAdj)
	require.True(t, hc.Privileged, "runtime privileged => --privileged")
	require.Contains(t, hc.Tmpfs, "/tmp")
	require.Equal(t, e.network, string(hc.NetworkMode))
	labels := c.Config.Labels
	require.Equal(t, "true", labels[executor.LabelManaged])
	require.Equal(t, "e2e-"+e.suffix, labels[executor.LabelInstance], "a production lanternd (instance default) ignores it")
	require.Equal(t, id, labels[executor.LabelRunner])
	require.Equal(t, e.repo, labels[executor.LabelRepo])
	require.Equal(t, "600", labels[executor.LabelTimeout])
	require.Equal(t, "1", labels[testLabel])
	require.NotEmpty(t, labels[executor.LabelCreated])
	leaseID := labels[executor.LabelLease]
	require.NotEmpty(t, leaseID, "job got a cache lease")
	targets := map[string]string{}
	for _, m := range c.Mounts {
		require.NotContains(t, m.Source, "docker.sock", "host docker socket must never be mounted")
		require.NotContains(t, m.Destination, "docker.sock", "host docker socket must never be mounted")
		targets[m.Destination] = m.Source
	}
	require.Equal(t, filepath.Join(e.cacheDir(), e.repo, leaseID, "docker"), targets["/var/lib/docker"], "inner docker data-root comes from the lease")
	require.Equal(t, filepath.Join(e.jobsDir(), id, "meta"), targets["/lantern"])
	require.Equal(t, filepath.Join(e.jobsDir(), id, "work"), targets["/home/runner/_work"])
	require.Contains(t, c.Config.Env, "E2E_SLEEP=4", "spec.env reaches the runner")
	require.Contains(t, c.Config.Env, "LANTERN_DOCKERD=1")

	snap := e.snapshot()
	require.Equal(t, 256*mib, snap.MemoryReserved, "ticket reserved while running")
	require.Equal(t, 1, snap.PerRepo[e.repo])
	inUse, ok := e.leaseMeta(leaseID)
	require.True(t, ok && inUse, "lease marked in use while running")

	e.waitPhase(id, "job-start", 2*time.Minute)
	eventually(t, 30*time.Second, "record busy after JobStarted", func() (bool, string) {
		r, _ := e.record(id)
		return r.State == "busy" && r.JobName == "e2e", r.State
	})

	rec := e.waitFinished(id, 3*time.Minute)
	require.Equal(t, "done", rec.State)
	require.NotNil(t, rec.ExitCode)
	require.Equal(t, 0, *rec.ExitCode, "stub proved the inner dockerd works and exited 0")
	require.False(t, rec.Infra)
	require.Equal(t, "completed", rec.Reason)
	require.Equal(t, leaseID, rec.LeaseID)
	require.Contains(t, e.sim.Phases(id), "dockerd-ready")
	e.waitReleased(10 * time.Second)
	e.requireGone(id)
	e.waitLeaseFree(leaseID, 10*time.Second)
	eventually(t, 30*time.Second, "jobs_total{succeeded} = 1", func() (bool, string) {
		v := e.metric("lantern_jobs_total", map[string]string{"repo": e.repo, "result": "succeeded"})
		return v == 1, fmt.Sprint(v)
	})
	require.Equal(t, float64(0), e.metric("lantern_cache_hits_total", map[string]string{"repo": e.repo}))

	// A second job reuses the returned lease: a warm-cache hit.
	e.gh.Enqueue(1)
	id2 := e.waitJIT(2, time.Minute)[1]
	e.waitRunning(id2, 2*time.Minute)
	c2, err := e.docker.ContainerInspect(context.Background(), id2)
	require.NoError(t, err)
	require.Equal(t, leaseID, c2.Config.Labels[executor.LabelLease], "second job reuses the warm lease")
	rec2 := e.waitFinished(id2, 3*time.Minute)
	require.Equal(t, 0, *rec2.ExitCode)
	require.False(t, rec2.Infra)
	require.Equal(t, float64(1), e.metric("lantern_cache_hits_total", map[string]string{"repo": e.repo}))
	e.waitReleased(10 * time.Second)
	e.requireGone(id2)
	e.waitLeaseFree(leaseID, 10*time.Second)

	require.Equal(t, 1, evs.Max(), "one runner at a time")
	require.Len(t, e.gh.JITRunners(), 2, "exactly one runner per job")
	require.Empty(t, e.gh.Removed(), "successful runners are not deregistered")
	require.False(t, e.inst.brk.State(e.repo).Open)
}

// TestBurstUnderBudget: four jobs, memory budget for two runners.
func TestBurstUnderBudget(t *testing.T) {
	e := newEnv(t, envConfig{Profiles: defaultProfiles(), MemoryBudget: 2*256*mib + 128*mib})
	e.start()
	e.apply("small", "", map[string]string{"E2E_SLEEP": "5"})
	e.waitRegistered()
	evs := e.watchContainers()

	e.gh.Enqueue(4)
	maxRunners := 0
	eventually(t, 6*time.Minute, "4 jobs finished", func() (bool, string) {
		s := e.snapshot()
		maxRunners = max(maxRunners, s.Runners)
		require.LessOrEqual(t, s.MemoryReserved, s.MemoryBudget, "reservations within budget")
		done := 0
		for _, r := range e.runners() {
			if r.FinishedAt != nil {
				done++
			}
		}
		return done == 4, fmt.Sprintf("%d/4 finished, %d runners admitted, budget %d/%d", done, s.Runners, s.MemoryReserved, s.MemoryBudget)
	})

	require.Equal(t, 2, evs.Max(), "never more than 2 concurrent runner containers (and the budget allows 2)")
	require.LessOrEqual(t, maxRunners, 2)
	require.Len(t, evs.Starts(), 4)
	leases := map[string]bool{}
	for _, r := range e.runners() {
		require.Equal(t, 0, *r.ExitCode, "runner %s", r.ID)
		require.False(t, r.Infra)
		leases[r.LeaseID] = true
	}
	require.Len(t, e.gh.JITRunners(), 4, "no spare runners")
	require.LessOrEqual(t, len(leases), 2, "at most 2 leases for 2 concurrent jobs: %v", leases)
	require.GreaterOrEqual(t, e.metric("lantern_admission_denials_total", map[string]string{"reason": "memory_budget"}), float64(1),
		"jobs 3 and 4 waited on the memory budget")
	require.GreaterOrEqual(t, e.metric("lantern_cache_hits_total", map[string]string{"repo": e.repo}), float64(2))
	e.waitReleased(10 * time.Second)
	eventually(t, 30*time.Second, "jobs_total{succeeded} = 4", func() (bool, string) {
		v := e.metric("lantern_jobs_total", map[string]string{"repo": e.repo, "result": "succeeded"})
		return v == 4, fmt.Sprint(v)
	})
	r, err := e.inst.ctrl.Get(context.Background(), e.repo)
	require.NoError(t, err)
	require.Equal(t, 0, r.Status.PendingJobs)
}

// TestInfraFailureOpensBreaker: the real runner rejects the fake JIT config,
// the entrypoint exits 66, and after two such failures the breaker holds
// new runners back until its retry time.
func TestInfraFailureOpensBreaker(t *testing.T) {
	const backoff = 30 * time.Second
	e := newEnv(t, envConfig{
		Profiles: defaultProfiles(), MemoryBudget: 1024 * mib,
		BreakerThreshold: 2, BreakerBackoff: []time.Duration{backoff, 2 * backoff},
	})
	e.start()
	e.apply("small", runnerImage, nil)
	e.waitRegistered()
	evs := e.watchContainers()

	e.gh.Enqueue(1)
	eventually(t, 4*time.Minute, "breaker open", func() (bool, string) {
		st := e.inst.brk.State(e.repo)
		return st.Open, fmt.Sprintf("failures=%d reason=%q", st.Failures, st.LastReason)
	})
	openedAt := time.Now()
	ok, retryAt := e.inst.brk.Allow(e.repo)
	require.False(t, ok)
	require.WithinDuration(t, openedAt.Add(backoff), retryAt, 5*time.Second)

	// A runner already in flight when the breaker opens (JIT minted, container
	// starting) is allowed to finish. Let such a straggler finish before
	// measuring.
	// A JIT config is minted before the container and its record exist, so
	// wait on the fake GitHub's list rather than the store's.
	eventually(t, 2*time.Minute, "all runners so far finished", func() (bool, string) {
		n := 0
		for _, id := range e.gh.JITRunners() {
			if r, ok := e.record(id); !ok || r.FinishedAt == nil {
				n++
			}
		}
		return n == 0 && len(e.containers()) == 0, fmt.Sprintf("%d unfinished, %d containers", n, len(e.containers()))
	})
	failed := e.gh.JITRunners()
	require.GreaterOrEqual(t, len(failed), 2)
	require.LessOrEqual(t, len(failed), 3, "at most one straggler past the threshold")
	st := e.inst.brk.State(e.repo)
	require.True(t, st.Open)
	require.Equal(t, len(failed), st.Failures)
	require.Equal(t, "register-failed", st.LastReason)
	_, retryAt2 := e.inst.brk.Allow(e.repo)
	require.Equal(t, retryAt, retryAt2, "stragglers do not extend the open period")
	for _, id := range failed {
		rec := e.waitFinished(id, 30*time.Second)
		require.Equal(t, 66, *rec.ExitCode, "entrypoint: registration failure")
		require.True(t, rec.Infra)
		require.Equal(t, "register-failed", rec.Reason)
		require.Equal(t, "failed", rec.State)
		ph := e.sim.Phases(id)
		require.NotContains(t, ph, "job-start")
	}
	eventually(t, 30*time.Second, "JIT registrations removed on GitHub", func() (bool, string) {
		removed := e.gh.Removed()
		for _, id := range failed {
			if !slices.Contains(removed, e.gh.RunnerID(id)) {
				return false, fmt.Sprintf("removed=%v", removed)
			}
		}
		return true, ""
	})
	require.Equal(t, float64(1), e.metric("lantern_breaker_open", map[string]string{"repo": e.repo}))
	r, err := e.inst.ctrl.Get(context.Background(), e.repo)
	require.NoError(t, err)
	healthy := v1alpha1.FindCondition(r.Status.Conditions, v1alpha1.CondHealthy)
	require.NotNil(t, healthy)
	require.Equal(t, v1alpha1.ConditionFalse, healthy.Status)
	require.Equal(t, "BreakerOpen", healthy.Reason)
	e.waitReleased(10 * time.Second)

	// Nothing starts while the breaker is open, although the job is still
	// assigned.
	starts := len(evs.Starts())
	require.Equal(t, len(failed), starts)
	require.Less(t, time.Until(retryAt), backoff)
	require.Greater(t, time.Until(retryAt), 5*time.Second, "enough of the open period left to observe")
	for time.Until(retryAt) > time.Second {
		require.Len(t, e.gh.JITRunners(), len(failed), "no JIT config minted while the breaker is open")
		require.Len(t, evs.Starts(), starts, "no container started while the breaker is open")
		require.Equal(t, 0, e.snapshot().Runners)
		time.Sleep(250 * time.Millisecond)
	}
	// Half-open at retryAt: one probe runner is allowed.
	eventually(t, 45*time.Second, "half-open probe runner after retryAt", func() (bool, string) {
		return len(e.gh.JITRunners()) == len(failed)+1, fmt.Sprintf("%d JIT configs", len(e.gh.JITRunners()))
	})
	require.False(t, time.Now().Before(retryAt), "probe started only after retryAt")
	// Let the probe's start finish before the test stops the controller:
	// a container create cut off by shutdown can leak (see README).
	probe := e.gh.JITRunners()[len(failed)]
	eventually(t, time.Minute, "probe runner recorded", func() (bool, string) {
		_, ok := e.record(probe)
		return ok, "no record yet"
	})
}

// TestDaemonRestartAdoption: lanternd stops while a job runs; the container
// keeps running and the next instance adopts it and cleans up afterwards.
func TestDaemonRestartAdoption(t *testing.T) {
	e := newEnv(t, envConfig{Profiles: defaultProfiles(), MemoryBudget: 1024 * mib})
	e.start()
	e.apply("small", "", map[string]string{"E2E_SLEEP": "25"})
	e.waitRegistered()

	e.gh.Enqueue(1)
	id := e.waitJIT(1, time.Minute)[0]
	e.waitPhase(id, "job-start", 2*time.Minute)
	var rec core.RunnerRecord
	eventually(t, 30*time.Second, "record busy", func() (bool, string) {
		rec, _ = e.record(id)
		return rec.State == "busy", rec.State
	})
	leaseID := rec.LeaseID
	require.NotEmpty(t, leaseID)
	require.Equal(t, 256*mib, rec.TicketMem)

	e.stop() // lanternd stops; jobs keep running
	require.Equal(t, 0, e.gh.OpenSessions(), "session closed on shutdown")
	c, err := e.docker.ContainerInspect(context.Background(), id)
	require.NoError(t, err)
	require.True(t, c.State.Running, "runner survives the daemon stop")
	inUse, ok := e.leaseMeta(leaseID)
	require.True(t, ok && inUse, "lease stays in use across the restart")

	e.start()
	eventually(t, 30*time.Second, "runner adopted", func() (bool, string) {
		s := e.snapshot()
		return s.MemoryReserved == 256*mib && s.PerRepo[e.repo] == 1, fmt.Sprintf("reserved=%d perRepo=%v", s.MemoryReserved, s.PerRepo)
	})
	adopted, ok := e.record(id)
	require.True(t, ok)
	require.Nil(t, adopted.FinishedAt)
	require.Equal(t, c.ID, adopted.ContainerID)
	inUse, ok = e.leaseMeta(leaseID)
	require.True(t, ok && inUse, "adopted lease is kept, not reclaimed")
	e.waitRegistered()

	rec = e.waitFinished(id, 3*time.Minute)
	require.Equal(t, 0, *rec.ExitCode)
	require.False(t, rec.Infra)
	require.Equal(t, "completed", rec.Reason)
	e.waitReleased(10 * time.Second)
	e.requireGone(id)
	e.waitLeaseFree(leaseID, 10*time.Second)
	// The adopted runner's job ends the assignment; no replacement starts.
	eventually(t, 30*time.Second, "assignment drained", func() (bool, string) {
		r, err := e.inst.ctrl.Get(context.Background(), e.repo)
		if err != nil {
			return false, err.Error()
		}
		return r.Status.PendingJobs == 0 && r.Status.RunningJobs == 0, fmt.Sprintf("pending=%d running=%d", r.Status.PendingJobs, r.Status.RunningJobs)
	})
	require.Len(t, e.gh.JITRunners(), 1, "adoption does not start a duplicate runner")
	require.Len(t, e.containers(), 0)
}

// TestJobTimeout: a job exceeding the profile timeout is stopped by the
// watchdog and recorded as a timeout, not an infrastructure failure.
func TestJobTimeout(t *testing.T) {
	e := newEnv(t, envConfig{Profiles: defaultProfiles(), MemoryBudget: 1024 * mib, StopGrace: 5 * time.Second})
	e.start()
	e.apply("short", "", map[string]string{"E2E_SLEEP": "60"})
	e.waitRegistered()

	e.gh.Enqueue(1)
	id := e.waitJIT(1, time.Minute)[0]
	e.waitRunning(id, 2*time.Minute)
	c, err := e.docker.ContainerInspect(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, "5", c.Config.Labels[executor.LabelTimeout])
	e.waitPhase(id, "job-start", 2*time.Minute)

	// Watchdog period (15s) + timeout (5s) + stop grace, with slack.
	rec := e.waitFinished(id, 90*time.Second)
	require.Equal(t, "timeout", rec.Reason)
	require.False(t, rec.Infra, "a timeout is not an infrastructure failure")
	require.NotNil(t, rec.StartedAt)
	require.Less(t, rec.FinishedAt.Sub(*rec.StartedAt), 55*time.Second, "stopped well before the 60s job would end")
	require.NotNil(t, rec.ExitCode)
	t.Logf("timed-out runner exit code %s", strconv.Itoa(*rec.ExitCode))
	e.waitReleased(10 * time.Second)
	e.requireGone(id)
	if rec.LeaseID != "" {
		e.waitLeaseFree(rec.LeaseID, 10*time.Second)
	}
	st := e.inst.brk.State(e.repo)
	require.False(t, st.Open)
	require.Equal(t, 0, st.Failures, "timeouts do not feed the breaker")
}

// applyWarmPool is apply plus spec.warmPool; a separate helper so the other
// scenarios' Apply calls stay untouched.
func (e *env) applyWarmPool(profile string, env map[string]string, warmPool v1alpha1.WarmPoolSpec) {
	e.t.Helper()
	require.NotNil(e.t, e.inst)
	_, err := e.inst.ctrl.Apply(context.Background(), v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: e.repo},
		Spec: v1alpha1.RepositorySpec{
			GitHub:            "acme/" + e.repo,
			CredentialRef:     credRef,
			Labels:            []string{"self-hosted", "lantern-e2e-" + e.suffix},
			Profile:           profile,
			MaxConcurrentJobs: 4,
			Image:             stubImage,
			Env:               env,
			Canary:            v1alpha1.CanarySpec{Mode: v1alpha1.CanaryOff},
			WarmPool:          warmPool,
		},
	})
	require.NoError(e.t, err)
}

// TestWarmPool: spec.warmPool.min starts an idle, registered runner before
// any job is queued; a job enqueued afterwards lands on it without a new
// container starting; the pool then tops itself back up.
func TestWarmPool(t *testing.T) {
	e := newEnv(t, envConfig{Profiles: defaultProfiles(), MemoryBudget: 1024 * mib})
	e.start()
	e.applyWarmPool("small", map[string]string{"E2E_SLEEP": "2"}, v1alpha1.WarmPoolSpec{Min: 1, TTL: "10m"})
	e.waitRegistered()

	// The warm runner starts on its own, before any job is queued.
	id := e.waitJIT(1, time.Minute)[0]
	e.waitRunning(id, 2*time.Minute)
	eventually(t, 30*time.Second, "warm runner idle", func() (bool, string) {
		r, ok := e.record(id)
		return ok && r.State == "idle", fmt.Sprintf("record present=%v state=%s", ok, r.State)
	})

	c, err := e.docker.ContainerInspect(context.Background(), id)
	require.NoError(t, err)
	require.Equal(t, "600", c.Config.Labels[executor.LabelIdleTimeout], "the repository's warmPool.ttl reaches the container")

	// A job is queued now; the already-running warm runner takes it.
	e.gh.Enqueue(1)
	e.waitPhase(id, "job-start", 2*time.Minute)
	require.Len(t, e.gh.JITRunners(), 1, "no new container was started for the job")

	rec := e.waitFinished(id, 3*time.Minute)
	require.NotNil(t, rec.ExitCode)
	require.Equal(t, 0, *rec.ExitCode)
	require.False(t, rec.Infra)

	// The pool tops itself back up with a fresh warm runner once the one
	// that took the job is replaced.
	e.waitJIT(2, time.Minute)

	eventually(t, 30*time.Second, "warm-pool hit counted", func() (bool, string) {
		v := e.metric("lantern_warm_pool_hits_total", map[string]string{"repo": e.repo})
		return v == 1, fmt.Sprint(v)
	})
}
