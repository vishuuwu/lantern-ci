package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/core"
)

const gib = int64(1) << 30

func scaled(v int64, f float64) int64 { return int64(float64(v) * f) }

func TestPercentile(t *testing.T) {
	for _, tc := range []struct {
		name string
		vals []int64
		q    float64
		want int64
	}{
		{"empty", nil, 0.9, 0},
		{"one", []int64{5}, 0.9, 5},
		{"ten: 9th smallest", []int64{10, 1, 9, 2, 8, 3, 7, 4, 6, 5}, 0.9, 9},
		{"one outlier in ten is ignored", []int64{1, 1, 1, 1, 1, 1, 1, 1, 1, 100}, 0.9, 1},
		{"two outliers in ten are not", []int64{1, 1, 1, 1, 1, 1, 1, 1, 100, 100}, 0.9, 100},
		{"three: the largest", []int64{3, 1, 2}, 0.9, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]int64(nil), tc.vals...)
			require.Equal(t, tc.want, percentile(tc.vals, tc.q))
			require.Equal(t, in, tc.vals, "input is not reordered")
		})
	}
}

func TestLearnedReserve(t *testing.T) {
	peak := int64(4080218931) // 3.8Gi
	for _, tc := range []struct {
		name           string
		peaks          []int64
		floor, ceiling int64
		want           int64
	}{
		{name: "nothing learned: profile reserve", floor: 2 * gib, ceiling: 6 * gib, want: 2 * gib},
		{name: "p90 x 1.15", peaks: []int64{peak}, floor: 2 * gib, ceiling: 6 * gib, want: int64(float64(peak) * 1.15)},
		{name: "p90 of ten, not the max", peaks: []int64{gib, gib, gib, gib, gib, gib, gib, gib, 3 * gib, 5 * gib}, floor: gib / 2, ceiling: 6 * gib, want: scaled(3*gib, 1.15)},
		{name: "small jobs keep the profile floor", peaks: []int64{gib / 2, gib}, floor: 2 * gib, ceiling: 6 * gib, want: 2 * gib},
		{name: "clamped to the ceiling", peaks: []int64{7 * gib}, floor: 2 * gib, ceiling: 6 * gib, want: 6 * gib},
		{name: "a profile reserve above the ceiling wins", peaks: []int64{7 * gib}, floor: 5 * gib, ceiling: 4 * gib, want: 5 * gib},
		{name: "no ceiling", peaks: []int64{10 * gib}, floor: 2 * gib, want: int64(float64(10*gib) * 1.15)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, learnedReserve(tc.peaks, tc.floor, tc.ceiling))
		})
	}
}

func TestReserveCeiling(t *testing.T) {
	c := &Controller{set: Settings{MemoryBudget: 10 * gib, MemoryMax: 7 * gib}}
	require.Equal(t, 6*gib, c.reserveCeiling(core.Profile{MemoryLimit: 7 * gib}), "never above 60% of the budget: one repo cannot block the rest")
	require.Equal(t, 3*gib, c.reserveCeiling(core.Profile{MemoryLimit: 3 * gib}), "an explicit limit fences it lower")
	require.Equal(t, 6*gib, c.reserveCeiling(core.Profile{}), "no limit: memoryMax, then 60% of the budget")
	c.set.MemoryBudget = 20 * gib
	require.Equal(t, 7*gib, c.reserveCeiling(core.Profile{}), "memoryMax below 60% of the budget")
	c.set = Settings{}
	require.Equal(t, 4*gib, c.reserveCeiling(core.Profile{MemoryLimit: 4 * gib}))
}

func TestPeakWindowKeepsLastTen(t *testing.T) {
	rs := &repoRuntime{}
	for i := 1; i <= 15; i++ {
		rs.addPeakLocked(int64(i))
	}
	rs.addPeakLocked(0) // unknown peaks are ignored
	require.Equal(t, []int64{6, 7, 8, 9, 10, 11, 12, 13, 14, 15}, rs.peaks)
}

func (h *harness) eventMessages(reason string) []string {
	h.store.mu.Lock()
	defer h.store.mu.Unlock()
	var out []string
	for _, e := range h.store.events {
		if e.Reason == reason {
			out = append(out, e.Message)
		}
	}
	return out
}

// runJob starts the next runner's job and makes it exit with ex's details.
func (h *harness) runJob(t *testing.T, n int, job string, ex core.ExitInfo) string {
	t.Helper()
	h.eventually(func() bool { return h.exe.startCount() == n }, "runner %d started", n)
	id := h.exe.startIDs()[n-1]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "runner %d up", n)
	sess := h.ss.session(-1)
	sess.sendJob(1, id, job)
	h.eventually(func() bool { return h.runnerState(id) == stateBusy }, "runner %d busy", n)
	h.exe.mu.Lock()
	delete(h.exe.running, id)
	h.exe.mu.Unlock()
	ex.ID, ex.FinishedAt = id, time.Now()
	h.exe.exits <- ex
	h.eventually(func() bool { r, _ := h.store.runner(id); return r.FinishedAt != nil }, "runner %d finished", n)
	return id
}

// TestOOMKillTeachesTheReservation reproduces the production incident: a
// repository's job peaks at 3.8 GiB resident, well over the 2 GiB default
// reserve, and is OOM-killed. The event names the peaks, the runner record
// keeps them, and the next runner is admitted with p90 x 1.15 reserved.
func TestOOMKillTeachesTheReservation(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.MemoryBudget, h.ctl.set.MemoryMax = 10*gib, 7*gib
	h.ctl.set.Profiles = map[string]core.Profile{"default": {MemoryReserve: 2 * gib, MemoryLimit: 7 * gib, CPULimit: 2}}
	h.ss.initialAssigned = 1
	h.apply(testRepo("lighthouseos"))
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 1 }, "first runner")
	require.Equal(t, 2*gib, h.exe.starts[0].Profile.MemoryReserve, "nothing learned yet: the profile's reserve")
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "lighthouseos")
		return r.Status.MemoryReserve == 2*gib
	}, "status shows the profile's reserve")

	resident := int64(4080218931) // 3.8Gi
	id := h.runJob(t, 1, "verify", core.ExitInfo{ExitCode: 137, OOMKilled: true, Reason: "oom-killed",
		MemoryPeak: 7 * gib, MemoryPeakResident: resident})

	want := int64(float64(resident) * 1.15)
	h.eventually(func() bool { return len(h.eventMessages("JobOOMKilled")) == 1 }, "OOM event")
	msg := h.eventMessages("JobOOMKilled")[0]
	require.Contains(t, msg, "verify was killed at 3.8Gi resident (7Gi with page cache, limit 7Gi)")
	require.Contains(t, msg, "Lantern now reserves "+config.FormatBytes(want)+" for lighthouseos")

	rec, _ := h.store.runner(id)
	require.True(t, rec.OOMKilled)
	require.Equal(t, int64(7*gib), rec.MemoryPeak)
	require.Equal(t, resident, rec.MemoryPeakResident)

	r, err := h.ctl.Get(bg, "lighthouseos")
	require.NoError(t, err)
	require.Equal(t, want, r.Status.MemoryReserve)

	// The job is retried: the next runner reserves what was learned.
	sess := h.ss.session(-1)
	sess.send(0, nil, map[string]string{id: "Failed"})
	sess.send(1, nil, nil)
	h.eventually(func() bool { return h.exe.startCount() == 2 }, "second runner")
	h.exe.mu.Lock()
	next := h.exe.starts[1]
	h.exe.mu.Unlock()
	require.Equal(t, want, next.Profile.MemoryReserve)
	require.Equal(t, 7*gib, next.Profile.MemoryLimit, "the hard limit stays the slice cap")
	h.adm.mu.Lock()
	defer h.adm.mu.Unlock()
	var held []int64
	for _, tk := range h.adm.held {
		held = append(held, tk.Memory)
	}
	require.Equal(t, []int64{want}, held, "admission was asked for the learned reservation")
}

// TestPageCacheIsNotLearned reproduces the lighthouseos inflation: docker
// builds pushed memory.peak to 6.1 GiB with page cache while the job used 3
// GiB, and the repo reserved 7.3 of a 7.9 GiB budget. Only the resident peak
// counts, and a learned reserve never exceeds 60% of the budget.
func TestPageCacheIsNotLearned(t *testing.T) {
	budget := scaled(gib, 7.9)
	for _, tc := range []struct {
		name     string
		resident int64
		want     int64
	}{
		{"resident peak, not memory.peak", 3 * gib, scaled(3*gib, 1.15)},
		{"capped at 60% of the budget", 6 * gib, scaled(budget, 0.6)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.ctl.set.MemoryBudget, h.ctl.set.MemoryMax = budget, budget
			h.ctl.set.Profiles = map[string]core.Profile{"default": {MemoryReserve: 2 * gib, CPULimit: 2}}
			h.ss.initialAssigned = 1
			h.apply(testRepo("lighthouseos"))
			h.start()
			h.runJob(t, 1, "verify", core.ExitInfo{Reason: "completed", MemoryPeak: 6 * gib, MemoryPeakResident: tc.resident})
			h.eventually(func() bool {
				r, _ := h.ctl.Get(bg, "lighthouseos")
				return r.Status.MemoryReserve == tc.want
			}, "reserve learned: want %s", config.FormatBytes(tc.want))
		})
	}
}

// TestIdleRunnerPeaksAreNotLearned: runners that never ran a job say
// nothing about what the repository's jobs need.
func TestIdleRunnerPeaksAreNotLearned(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.MemoryBudget = 10 * gib
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.exe.startCount() == 1 }, "first runner")
	id := h.exe.startIDs()[0]
	h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "up")
	h.exe.mu.Lock()
	delete(h.exe.running, id)
	h.exe.mu.Unlock()
	h.exe.exits <- core.ExitInfo{ID: id, ExitCode: 143, Reason: "idle-timeout", MemoryPeak: 3 * gib, MemoryPeakResident: 3 * gib}
	h.eventually(func() bool { return h.exe.startCount() == 2 }, "replacement")
	h.exe.mu.Lock()
	defer h.exe.mu.Unlock()
	require.Equal(t, 2*gib, h.exe.starts[1].Profile.MemoryReserve)
}

// TestLearnedReservationSurvivesRestart: resident peaks are persisted in the
// runner records and reloaded at boot. Records with only a legacy
// memory.peak (from before resident sampling) are ignored.
func TestLearnedReservationSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	h.ctl.set.MemoryBudget = 10 * gib
	h.apply(testRepo("app"))
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	h.store.mu.Lock()
	for i := range 12 {
		fin := base.Add(time.Duration(i) * time.Minute)
		peak := 3 * gib
		if i < 2 { // the two oldest (large) peaks fall out of the window
			peak = 9 * gib
		}
		h.store.runners[fmt.Sprintf("r%02d", i)] = core.RunnerRecord{
			ID: fmt.Sprintf("r%02d", i), RepoName: "app", State: "done", JobName: "build",
			CreatedAt: fin, FinishedAt: &fin, MemoryPeak: 6 * gib, MemoryPeakResident: peak,
		}
	}
	for i := range 3 {
		fin := base.Add(time.Hour + time.Duration(i)*time.Minute)
		h.store.runners[fmt.Sprintf("legacy%d", i)] = core.RunnerRecord{
			ID: fmt.Sprintf("legacy%d", i), RepoName: "app", State: "done", JobName: "build",
			CreatedAt: fin, FinishedAt: &fin, MemoryPeak: 7 * gib,
		}
	}
	// No job: not learned from.
	fin := base.Add(2 * time.Hour)
	h.store.runners["idle"] = core.RunnerRecord{ID: "idle", RepoName: "app", State: "done", CreatedAt: fin, FinishedAt: &fin,
		MemoryPeak: 9 * gib, MemoryPeakResident: 9 * gib}
	h.store.mu.Unlock()

	h.ss.initialAssigned = 1
	h.start()
	want := learnedReserve([]int64{3 * gib}, 0, 0)
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return r.Status.MemoryReserve == want
	}, "status.memoryReserve restored from the last 10 resident job peaks")
	h.eventually(func() bool { return h.exe.startCount() == 1 }, "runner")
	h.exe.mu.Lock()
	defer h.exe.mu.Unlock()
	require.Equal(t, want, h.exe.starts[0].Profile.MemoryReserve)
}

// sendJob reports that runner started a job with a display name.
func (s *fakeSession) sendJob(assigned int, runner, job string) {
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.mu.Unlock()
	js := &scaleset.JobStarted{RunnerName: runner}
	js.JobDisplayName = job
	s.msgs <- &scaleset.RunnerScaleSetMessage{
		MessageID:          id,
		Statistics:         &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned},
		JobStartedMessages: []*scaleset.JobStarted{js},
	}
}

func TestPrunableOutOfDisk(t *testing.T) {
	for _, tc := range []struct {
		name string
		ex   core.ExitInfo
		want bool
	}{
		{"dockerd never started", core.ExitInfo{Infra: true, Reason: "out-of-disk", ExitCode: 67, LastPhase: "boot"}, true},
		{"no phase file", core.ExitInfo{Infra: true, Reason: "out-of-disk", ExitCode: 67}, true},
		{"entrypoint pruned and still full", core.ExitInfo{Infra: true, Reason: "out-of-disk", ExitCode: 67, LastPhase: "dockerd-ready"}, false},
		{"other infra failure", core.ExitInfo{Infra: true, Reason: "dockerd-failed", ExitCode: 65, LastPhase: "boot"}, false},
		{"job finished", core.ExitInfo{Reason: "completed", LastPhase: "job-done"}, false},
	} {
		require.Equal(t, tc.want, prunableOutOfDisk(tc.ex), tc.name)
	}
}

// TestOutOfDiskLeaseHandling: a lease whose runner ran out of disk before
// dockerd started is pruned and kept; after dockerd started (the entrypoint
// already pruned) it is deleted as before.
func TestOutOfDiskLeaseHandling(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 1
	h.apply(testRepo("app"))
	h.start()

	exit := func(n int, lastPhase string) string {
		h.eventually(func() bool { return h.exe.startCount() == n }, "runner %d", n)
		id := h.exe.startIDs()[n-1]
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "runner %d up", n)
		h.exe.mu.Lock()
		lease := h.exe.starts[n-1].Lease
		delete(h.exe.running, id)
		h.exe.mu.Unlock()
		require.NotNil(t, lease)
		h.exe.exits <- core.ExitInfo{ID: id, ExitCode: 67, Infra: true, Reason: "out-of-disk", LastPhase: lastPhase}
		h.eventually(func() bool {
			h.cache.mu.Lock()
			defer h.cache.mu.Unlock()
			return h.cache.released[lease.ID] == 1
		}, "lease %d released", n)
		return lease.ID
	}

	first := exit(1, "boot")
	h.cache.mu.Lock()
	require.Equal(t, []string{first}, h.cache.pruned)
	h.cache.mu.Unlock()

	second := exit(2, "dockerd-ready")
	require.Zero(t, h.cache.doubleReleases())
	h.cache.mu.Lock()
	defer h.cache.mu.Unlock()
	require.Equal(t, []string{first}, h.cache.pruned, "not pruned again")
	require.False(t, h.cache.healthy[second], "deleted as unhealthy")
}
