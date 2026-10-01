package console

import (
	"fmt"
	"sort"
	"strings"

	"github.com/fastcode/lantern/internal/core"
)

// maxCommitsPerGroup bounds how many commits a group lists before the rest
// collapse into MoreCommits ("12 more commits").
const maxCommitsPerGroup = 8

// RunsTree is the pre-grouped view served by GET /api/repositories/{name}/runs:
// PR/branch/scheduled → commit → workflow run → job (docs/console/CONTRACT.md).
// Groups and their commits are newest-activity first.
type RunsTree struct {
	Groups []RunGroup `json:"groups"`
	// Ungrouped are jobs with no workflow run id yet (no job has started),
	// or whose run id has no resolved metadata yet (still being fetched in
	// the background): the flat fallback, never a blank gap.
	Ungrouped []core.RunnerRecord `json:"ungrouped"`
}

// RunGroup is the top level: a pull request, a branch (plain push), or a
// bucket for runs with no associated ref change.
type RunGroup struct {
	Kind     string `json:"kind"` // "pr" | "branch" | "scheduled" | "manual"
	Key      string `json:"key"`
	Title    string `json:"title"`
	Branch   string `json:"branch,omitempty"`
	PRNumber int    `json:"prNumber,omitempty"`
	URL      string `json:"url,omitempty"`
	// Expanded is a rendering default: the single most recently active
	// group is expanded, the rest start collapsed.
	Expanded    bool        `json:"expanded"`
	Commits     []RunCommit `json:"commits"`
	MoreCommits int         `json:"moreCommits,omitempty"`
}

// RunCommit is the second level: one commit, newest first within its group.
type RunCommit struct {
	SHA     string `json:"sha"` // short, 7 chars
	FullSHA string `json:"fullSHA"`
	Message string `json:"message"` // first line only
	URL     string `json:"url,omitempty"`
	// Expanded: only the newest commit of a group defaults open; older,
	// superseded commits default collapsed.
	Expanded bool          `json:"expanded"`
	Runs     []RunWorkflow `json:"runs"`
}

// RunWorkflow is the third level: one GitHub Actions workflow run.
type RunWorkflow struct {
	RunID      int64               `json:"runID"`
	Workflow   string              `json:"workflow"` // "ci.yml"
	Status     string              `json:"status,omitempty"`
	Conclusion string              `json:"conclusion,omitempty"`
	URL        string              `json:"url,omitempty"`
	Jobs       []core.RunnerRecord `json:"jobs"` // the leaf level, newest first
}

// BuildRunsTree groups runners (as returned by RepoRunners, newest first or
// not — this re-sorts) into the PR/branch/scheduled → commit → run → job
// hierarchy. runs carries whatever workflow-run metadata is already
// resolved, keyed by WorkflowRunID; a runner whose run id is 0 (no job
// started yet) or missing from runs falls back to Ungrouped. It is a pure
// function so the grouping logic is testable without a store or GitHub.
func BuildRunsTree(runners []core.RunnerRecord, runs map[int64]core.WorkflowRun) RunsTree {
	type runBucket struct {
		run  core.WorkflowRun
		jobs []core.RunnerRecord
	}
	buckets := map[int64]*runBucket{}
	var ungrouped []core.RunnerRecord

	for _, r := range runners {
		run, ok := runs[r.WorkflowRunID]
		if r.WorkflowRunID == 0 || !ok {
			ungrouped = append(ungrouped, r)
			continue
		}
		b := buckets[r.WorkflowRunID]
		if b == nil {
			b = &runBucket{run: run}
			buckets[r.WorkflowRunID] = b
		}
		b.jobs = append(b.jobs, r)
	}
	sortRunnersNewestFirst(ungrouped)

	type commitBucket struct {
		commit   RunCommit
		activity int64 // newest job CreatedAt, unix nanos
	}
	type groupBucket struct {
		group    RunGroup
		commits  map[string]*commitBucket // sha -> bucket
		order    []string                 // sha insertion order (stable iteration)
		activity int64
	}
	groups := map[string]*groupBucket{}
	var groupOrder []string

	for runID, b := range buckets {
		sortRunnersNewestFirst(b.jobs)
		activity := b.jobs[0].CreatedAt.UnixNano()

		gKind, gKey, gTitle, gBranch, gPRNumber, gURL := groupIdentity(b.run)
		g := groups[gKey]
		if g == nil {
			g = &groupBucket{group: RunGroup{Kind: gKind, Key: gKey, Title: gTitle, Branch: gBranch, PRNumber: gPRNumber, URL: gURL}, commits: map[string]*commitBucket{}}
			groups[gKey] = g
			groupOrder = append(groupOrder, gKey)
		}
		if activity > g.activity {
			g.activity = activity
		}

		sha := commitIdentity(b.run, runID)
		cb := g.commits[sha]
		if cb == nil {
			cb = &commitBucket{commit: newRunCommit(b.run)}
			g.commits[sha] = cb
			g.order = append(g.order, sha)
		}
		if activity > cb.activity {
			cb.activity = activity
		}
		cb.commit.Runs = append(cb.commit.Runs, RunWorkflow{
			RunID: runID, Workflow: workflowFileName(firstWorkflowRef(b.jobs)),
			Status: b.run.Status, Conclusion: b.run.Conclusion, URL: b.run.HTMLURL, Jobs: b.jobs,
		})
	}

	out := RunsTree{Ungrouped: nonNil(ungrouped)}
	sort.Slice(groupOrder, func(i, j int) bool {
		return groups[groupOrder[i]].activity > groups[groupOrder[j]].activity
	})
	for gi, key := range groupOrder {
		g := groups[key]
		sort.Slice(g.order, func(i, j int) bool { return g.commits[g.order[i]].activity > g.commits[g.order[j]].activity })
		for _, sha := range g.order {
			cb := g.commits[sha]
			sort.Slice(cb.commit.Runs, func(i, j int) bool { return cb.commit.Runs[i].RunID > cb.commit.Runs[j].RunID })
			g.group.Commits = append(g.group.Commits, cb.commit)
		}
		if len(g.group.Commits) > maxCommitsPerGroup {
			g.group.MoreCommits = len(g.group.Commits) - maxCommitsPerGroup
			g.group.Commits = g.group.Commits[:maxCommitsPerGroup]
		}
		for ci := range g.group.Commits {
			g.group.Commits[ci].Expanded = ci == 0
		}
		g.group.Expanded = gi == 0
		out.Groups = append(out.Groups, g.group)
	}
	out.Groups = nonNil(out.Groups)
	return out
}

func sortRunnersNewestFirst(rs []core.RunnerRecord) {
	sort.SliceStable(rs, func(i, j int) bool { return rs[i].CreatedAt.After(rs[j].CreatedAt) })
}

func firstWorkflowRef(jobs []core.RunnerRecord) string {
	for _, j := range jobs {
		if j.WorkflowRef != "" {
			return j.WorkflowRef
		}
	}
	return ""
}

// workflowFileName extracts "ci.yml" from
// "owner/repo/.github/workflows/ci.yml@refs/heads/main".
func workflowFileName(ref string) string {
	if ref == "" {
		return ""
	}
	noRef, _, _ := strings.Cut(ref, "@")
	parts := strings.Split(noRef, "/")
	return parts[len(parts)-1]
}

// groupIdentity decides the top-level bucket for a resolved workflow run:
// a pull request, a plain branch push, or a scheduled/manual/other bucket
// for a run with no associated ref change.
func groupIdentity(wr core.WorkflowRun) (kind, key, title, branch string, prNumber int, url string) {
	switch {
	case wr.PRNumber > 0:
		title = wr.PRTitle
		if title == "" {
			title = wr.DisplayTitle
		}
		return "pr", fmt.Sprintf("pr-%d", wr.PRNumber), title, wr.HeadBranch, wr.PRNumber, wr.PRURL
	case wr.Event == "push" && wr.HeadBranch != "":
		return "branch", "branch-" + wr.HeadBranch, wr.HeadBranch, wr.HeadBranch, 0, ""
	case wr.Event == "schedule":
		return "scheduled", "scheduled", "Scheduled", "", 0, ""
	case wr.Event == "workflow_dispatch":
		return "manual", "manual", "Manual", "", 0, ""
	case wr.HeadBranch != "":
		// An event we don't special-case (e.g. "release") but that still
		// names a branch: treat it like a push to that branch.
		return "branch", "branch-" + wr.HeadBranch, wr.HeadBranch, wr.HeadBranch, 0, ""
	default:
		return "scheduled", "scheduled-" + wr.Event, humanizeEvent(wr.Event), "", 0, ""
	}
}

func humanizeEvent(event string) string {
	if event == "" {
		return "Other"
	}
	s := strings.ReplaceAll(event, "_", " ")
	return strings.ToUpper(s[:1]) + s[1:]
}

// commitIdentity returns the commit this run belongs to: HeadSHA when
// GitHub reported one, otherwise a per-run placeholder so distinct runs
// never collapse into a single fabricated commit.
func commitIdentity(wr core.WorkflowRun, runID int64) string {
	if wr.HeadSHA != "" {
		return wr.HeadSHA
	}
	return fmt.Sprintf("unknown-%d", runID)
}

func newRunCommit(wr core.WorkflowRun) RunCommit {
	c := RunCommit{FullSHA: wr.HeadSHA, Message: wr.CommitMessage}
	if c.Message == "" {
		c.Message = wr.DisplayTitle
	}
	if wr.HeadSHA != "" {
		c.SHA = shortSHA(wr.HeadSHA)
		if base := repoBaseURL(wr.HTMLURL); base != "" {
			c.URL = base + "/commit/" + wr.HeadSHA
		}
	} else {
		c.SHA = "unresolved"
	}
	return c
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// repoBaseURL strips "/actions/runs/{id}" off a run's html_url to get the
// repository's own GitHub URL, e.g. "https://github.com/acme/widgets".
func repoBaseURL(runHTMLURL string) string {
	if i := strings.Index(runHTMLURL, "/actions/runs/"); i >= 0 {
		return runHTMLURL[:i]
	}
	return ""
}
