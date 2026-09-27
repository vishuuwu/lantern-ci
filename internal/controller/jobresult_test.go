package controller

import (
	"testing"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"
)

func (h *harness) jobsTotal(repo, result string) float64 {
	var m dto.Metric
	require.NoError(h.t, h.ctl.m.JobsTotal.WithLabelValues(repo, result).Write(&m))
	return m.GetCounter().GetValue()
}

// The GitHub result of each job lands on the runner record whether the
// completion arrives before the runner exits or after FinishRunner.
func TestJobResultRecordedOnRunner(t *testing.T) {
	h := newHarness(t)
	h.ss.initialAssigned = 2
	repo := testRepo("app")
	repo.Spec.MaxConcurrentJobs = 2
	h.apply(repo)
	h.start()

	h.eventually(func() bool { return h.exe.startCount() == 2 }, "2 runners start")
	ids := h.exe.startIDs()
	early, late := ids[0], ids[1]
	for _, id := range ids {
		h.eventually(func() bool { return h.runnerState(id) == stateIdle }, "runner %s up", id)
	}
	sess := h.ss.session(-1)
	sess.send(2, []string{early, late}, nil)
	h.eventually(func() bool { return h.runnerState(early) == stateBusy && h.runnerState(late) == stateBusy }, "jobs started")

	// Completion first, then the exit: FinishRunner must keep the result.
	sess.send(1, nil, map[string]string{early: "Failed"})
	h.eventually(func() bool { r, _ := h.store.runner(early); return r.JobResult == "failed" }, "result persisted on completion")
	h.exe.exit(early, 0, false)
	h.eventually(func() bool { return h.runnerState(early) == "done" }, "early runner finished")
	r, _ := h.store.runner(early)
	require.Equal(t, "failed", r.JobResult)

	// Exit first, completion later: the finished record still gets it.
	h.exe.exit(late, 0, false)
	h.eventually(func() bool { return h.runnerState(late) == "done" }, "late runner finished")
	sess.send(0, nil, map[string]string{late: "Canceled"})
	h.eventually(func() bool { r, _ := h.store.runner(late); return r.JobResult == "canceled" }, "late result persisted")
	r, _ = h.store.runner(late)
	require.NotNil(t, r.FinishedAt, "late completion must not resurrect the record")

	require.InDelta(t, 1, h.jobsTotal("app", "failed"), 0)
	require.InDelta(t, 1, h.jobsTotal("app", "canceled"), 0)
}
