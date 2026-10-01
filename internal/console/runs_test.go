package console

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

func rr(id string, runID int64, createdAt time.Time) core.RunnerRecord {
	return core.RunnerRecord{ID: id, RepoName: "app", State: "done", JobName: "tests",
		WorkflowRef: "acme/app/.github/workflows/ci.yml@refs/heads/main", CreatedAt: createdAt, WorkflowRunID: runID}
}

func TestBuildRunsTreePullRequestMultiCommit(t *testing.T) {
	t0 := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	runners := []core.RunnerRecord{
		rr("j1", 100, t0),                // latest commit, latest run
		rr("j2", 99, t0.Add(-time.Hour)), // superseded commit's run
	}
	runs := map[int64]core.WorkflowRun{
		100: {RunID: 100, HeadSHA: "cccccc1111111111", HeadBranch: "fix-flaky", PRNumber: 9, PRTitle: "Fix the flaky test",
			PRURL: "https://github.com/acme/app/pull/9", Event: "pull_request", CommitMessage: "Address review comments",
			HTMLURL: "https://github.com/acme/app/actions/runs/100", Status: "completed", Conclusion: "success"},
		99: {RunID: 99, HeadSHA: "bbbbbb2222222222", HeadBranch: "fix-flaky", PRNumber: 9, PRTitle: "Fix the flaky test",
			PRURL: "https://github.com/acme/app/pull/9", Event: "pull_request", CommitMessage: "Fix the flaky test",
			HTMLURL: "https://github.com/acme/app/actions/runs/99", Status: "completed", Conclusion: "failure"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1)
	g := tree.Groups[0]
	require.Equal(t, "pr", g.Kind)
	require.Equal(t, "pr-9", g.Key)
	require.Equal(t, 9, g.PRNumber)
	require.Equal(t, "Fix the flaky test", g.Title)
	require.Equal(t, "https://github.com/acme/app/pull/9", g.URL)
	require.True(t, g.Expanded)
	require.Len(t, g.Commits, 2)

	require.Equal(t, "cccccc1", g.Commits[0].SHA)
	require.Equal(t, "Address review comments", g.Commits[0].Message)
	require.True(t, g.Commits[0].Expanded, "newest commit defaults expanded")
	require.Equal(t, "https://github.com/acme/app/commit/cccccc1111111111", g.Commits[0].URL)

	require.Equal(t, "bbbbbb2", g.Commits[1].SHA)
	require.False(t, g.Commits[1].Expanded, "superseded commit defaults collapsed")
	require.Equal(t, "https://github.com/acme/app/actions/runs/99", g.Commits[1].Runs[0].URL)
	require.Empty(t, tree.Ungrouped)
}

func TestBuildRunsTreePushToBranch(t *testing.T) {
	t0 := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	runners := []core.RunnerRecord{rr("j1", 200, t0)}
	runs := map[int64]core.WorkflowRun{
		200: {RunID: 200, HeadSHA: "deadbeef00", HeadBranch: "main", Event: "push", CommitMessage: "Bump version",
			DisplayTitle: "Bump version", HTMLURL: "https://github.com/acme/app/actions/runs/200", Status: "in_progress"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1)
	g := tree.Groups[0]
	require.Equal(t, "branch", g.Kind)
	require.Equal(t, "branch-main", g.Key)
	require.Equal(t, "main", g.Title)
	require.Equal(t, "main", g.Branch)
	require.Zero(t, g.PRNumber)
	require.Len(t, g.Commits, 1)
	require.Equal(t, "Bump version", g.Commits[0].Message)
	require.Equal(t, "in_progress", g.Commits[0].Runs[0].Status)
}

func TestBuildRunsTreeScheduledNoRef(t *testing.T) {
	t0 := time.Date(2026, 9, 30, 3, 0, 0, 0, time.UTC)
	runners := []core.RunnerRecord{rr("j1", 300, t0)}
	runs := map[int64]core.WorkflowRun{
		300: {RunID: 300, HeadSHA: "aaaaaaa1", HeadBranch: "main", Event: "schedule", DisplayTitle: "security-scan.yml nightly",
			HTMLURL: "https://github.com/acme/app/actions/runs/300", Status: "completed", Conclusion: "success"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1)
	g := tree.Groups[0]
	require.Equal(t, "scheduled", g.Kind)
	require.Equal(t, "scheduled", g.Key)
	require.Equal(t, "Scheduled", g.Title)
	require.Zero(t, g.PRNumber)
	require.Empty(t, g.Branch)
}

func TestBuildRunsTreeManualDispatch(t *testing.T) {
	runners := []core.RunnerRecord{rr("j1", 301, time.Now())}
	runs := map[int64]core.WorkflowRun{
		301: {RunID: 301, Event: "workflow_dispatch", Status: "completed", Conclusion: "success"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1)
	require.Equal(t, "manual", tree.Groups[0].Kind)
	require.Equal(t, "Manual", tree.Groups[0].Title)
}

func TestBuildRunsTreeUnresolvedAndNoRunID(t *testing.T) {
	t0 := time.Now()
	runners := []core.RunnerRecord{
		rr("resolved", 400, t0),
		rr("unresolved", 401, t0.Add(-time.Minute)), // run id set, metadata not cached yet
		{ID: "pending", RepoName: "app", State: "idle", CreatedAt: t0.Add(-2 * time.Minute)}, // no job started: run id 0
	}
	runs := map[int64]core.WorkflowRun{
		400: {RunID: 400, HeadSHA: "ffffff1", HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success",
			HTMLURL: "https://github.com/acme/app/actions/runs/400"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1, "only the resolved run forms a group")
	require.Len(t, tree.Ungrouped, 2)
	ids := []string{tree.Ungrouped[0].ID, tree.Ungrouped[1].ID}
	require.ElementsMatch(t, []string{"unresolved", "pending"}, ids)
}

func TestBuildRunsTreeGroupsAndCommitsSortedNewestFirst(t *testing.T) {
	t0 := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	runners := []core.RunnerRecord{
		rr("old-branch-job", 1, t0.Add(-time.Hour)),
		rr("new-pr-job", 2, t0),
	}
	runs := map[int64]core.WorkflowRun{
		1: {RunID: 1, HeadSHA: "11111111", HeadBranch: "main", Event: "push", Status: "completed", Conclusion: "success",
			HTMLURL: "https://github.com/acme/app/actions/runs/1"},
		2: {RunID: 2, HeadSHA: "22222222", HeadBranch: "feature", PRNumber: 3, PRTitle: "Add feature", Event: "pull_request",
			Status: "completed", Conclusion: "success", HTMLURL: "https://github.com/acme/app/actions/runs/2"},
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 2)
	require.Equal(t, "pr-3", tree.Groups[0].Key, "most recently active group first")
	require.True(t, tree.Groups[0].Expanded)
	require.Equal(t, "branch-main", tree.Groups[1].Key)
	require.False(t, tree.Groups[1].Expanded, "only the top group defaults expanded")
}

func TestBuildRunsTreeMoreCommitsTruncation(t *testing.T) {
	t0 := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	var runners []core.RunnerRecord
	runs := map[int64]core.WorkflowRun{}
	for i := int64(0); i < 10; i++ {
		runners = append(runners, rr("j", i+1, t0.Add(-time.Duration(i)*time.Hour)))
		runs[i+1] = core.WorkflowRun{RunID: i + 1, HeadSHA: string(rune('a' + i)), HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success"}
	}
	tree := BuildRunsTree(runners, runs)
	require.Len(t, tree.Groups, 1)
	require.Len(t, tree.Groups[0].Commits, maxCommitsPerGroup)
	require.Equal(t, 10-maxCommitsPerGroup, tree.Groups[0].MoreCommits)
}

func TestWorkflowFileName(t *testing.T) {
	require.Equal(t, "ci.yml", workflowFileName("acme/app/.github/workflows/ci.yml@refs/heads/main"))
	require.Equal(t, "", workflowFileName(""))
}
