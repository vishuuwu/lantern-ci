package controller

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// TestWorkflowRunsFetchesLazilyAndCaches is the "run-metadata fetch+cache"
// test called for in the task: WorkflowRuns never blocks on GitHub (a miss
// returns immediately with nothing for that id), a background worker
// resolves it, and the next call sees the cached result.
func TestWorkflowRunsFetchesLazilyAndCaches(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready")
	ctx := context.Background()

	h.gh.mu.Lock()
	h.gh.runs = map[int64]core.WorkflowRun{
		42: {RunID: 42, HeadSHA: "abc123", HeadBranch: "main", Event: "push", DisplayTitle: "Bump deps", Status: "completed", Conclusion: "success"},
	}
	h.gh.mu.Unlock()

	// Unresolved: the first call never blocks on GitHub and returns nothing
	// for a run id it has not cached yet.
	got, err := h.ctl.WorkflowRuns(ctx, "app", []int64{42})
	require.NoError(t, err)
	require.Empty(t, got)

	// The background worker resolves and caches it; a later call sees it.
	h.eventually(func() bool {
		got, err := h.ctl.WorkflowRuns(ctx, "app", []int64{42})
		return err == nil && got[42].HeadSHA == "abc123"
	}, "workflow run metadata was never fetched and cached")
	got, err = h.ctl.WorkflowRuns(ctx, "app", []int64{42})
	require.NoError(t, err)
	require.Equal(t, "Bump deps", got[42].DisplayTitle)
	require.True(t, got[42].Terminal())

	// Calling again for an already-cached, terminal run id does not refetch
	// (removing it from the fake GitHub's map would otherwise 404 it away).
	h.gh.mu.Lock()
	delete(h.gh.runs, 42)
	h.gh.mu.Unlock()
	got, err = h.ctl.WorkflowRuns(ctx, "app", []int64{42})
	require.NoError(t, err)
	require.Equal(t, "abc123", got[42].HeadSHA, "a terminal run is cached forever, never refetched")

	// A run id of 0 (no job yet) and an unknown repository degrade cleanly.
	got, err = h.ctl.WorkflowRuns(ctx, "app", []int64{0})
	require.NoError(t, err)
	require.Empty(t, got)
	_, err = h.ctl.WorkflowRuns(ctx, "nope", []int64{42})
	require.ErrorIs(t, err, core.ErrNotFound)
}

// TestWorkflowRunsRefetchesNonTerminal covers a run still in progress: it is
// cached but re-enqueued on the next call rather than treated as final.
func TestWorkflowRunsRefetchesNonTerminal(t *testing.T) {
	h := newHarness(t)
	h.apply(testRepo("app"))
	h.start()
	h.eventually(func() bool { return h.phase("app") == v1alpha1.PhaseReady }, "Ready")
	ctx := context.Background()

	h.gh.mu.Lock()
	h.gh.runs = map[int64]core.WorkflowRun{7: {RunID: 7, HeadSHA: "s1", Status: "in_progress"}}
	h.gh.mu.Unlock()

	h.eventually(func() bool {
		got, err := h.ctl.WorkflowRuns(ctx, "app", []int64{7})
		return err == nil && got[7].HeadSHA == "s1"
	}, "in-progress run was never fetched")

	// GitHub now reports it finished; WorkflowRuns re-enqueues it because the
	// cached copy was not terminal, and the next poll sees the update.
	h.gh.mu.Lock()
	h.gh.runs[7] = core.WorkflowRun{RunID: 7, HeadSHA: "s1", Status: "completed", Conclusion: "failure"}
	h.gh.mu.Unlock()
	h.eventually(func() bool {
		got, err := h.ctl.WorkflowRuns(ctx, "app", []int64{7})
		return err == nil && got[7].Terminal() && got[7].Conclusion == "failure"
	}, "non-terminal run was never refreshed")
}
