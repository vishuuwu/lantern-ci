package github

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/fastcode/lantern/internal/core"
)

const (
	// WorkflowsDir is where GitHub reads workflow files from.
	WorkflowsDir = ".github/workflows"
	// MaxWorkflowFileBytes and MaxWorkflowFiles bound what preflight
	// downloads; larger files or directories are truncated with a log line.
	MaxWorkflowFileBytes = 1 << 20
	MaxWorkflowFiles     = 200
)

type contentEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Type     string `json:"type"`
	Size     int64  `json:"size"`
	Content  string `json:"content"`
	Encoding string `json:"encoding"`
}

// ListWorkflowFiles returns the .yml/.yaml files in .github/workflows at ref
// (the default branch when ref is ""), keyed by file name, e.g. "ci.yml".
// A repository without workflows yields an empty map.
func (c *Client) ListWorkflowFiles(ctx context.Context, ref string) (map[string][]byte, error) {
	var entries []contentEntry
	_, err := c.getJSON(ctx, c.contentsPath(WorkflowsDir, ref), &entries)
	if errors.Is(err, ErrNotFound) {
		return map[string][]byte{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", WorkflowsDir, err)
	}

	files := make(map[string][]byte)
	for _, e := range entries {
		ext := strings.ToLower(path.Ext(e.Name))
		if e.Type != "file" || (ext != ".yml" && ext != ".yaml") {
			continue
		}
		if e.Size > MaxWorkflowFileBytes {
			c.log.Warn("skipping oversized workflow file", "file", e.Name, "bytes", e.Size, "limit", MaxWorkflowFileBytes)
			continue
		}
		if len(files) >= MaxWorkflowFiles {
			c.log.Warn("too many workflow files, ignoring the rest", "limit", MaxWorkflowFiles)
			break
		}
		data, err := c.fileContent(ctx, e.Path, ref)
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", e.Path, err)
		}
		files[e.Name] = data
	}
	return files, nil
}

func (c *Client) contentsPath(p, ref string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	out := c.repoPath("/contents/" + strings.Join(segs, "/"))
	if ref != "" {
		out += "?ref=" + url.QueryEscape(ref)
	}
	return out
}

func (c *Client) fileContent(ctx context.Context, p, ref string) ([]byte, error) {
	var e contentEntry
	if _, err := c.getJSON(ctx, c.contentsPath(p, ref), &e); err != nil {
		return nil, err
	}
	if e.Encoding != "base64" {
		// GitHub returns encoding "none" for files over 1 MB.
		return nil, fmt.Errorf("unexpected content encoding %q", e.Encoding)
	}
	// GitHub wraps base64 content at 60 columns.
	data, err := base64.StdEncoding.DecodeString(strings.NewReplacer("\n", "", "\r", "").Replace(e.Content))
	if err != nil {
		return nil, fmt.Errorf("decode base64 content: %w", err)
	}
	if len(data) > MaxWorkflowFileBytes {
		return nil, fmt.Errorf("file is %d bytes, over the %d byte limit", len(data), MaxWorkflowFileBytes)
	}
	return data, nil
}

// DispatchWorkflow triggers workflow_dispatch on workflow (file name or ID)
// at ref (the default branch when ""). It returns the run ID when GitHub
// reports it; 0 means the dispatch was accepted but the run could not be
// identified yet, and callers should watch for it.
func (c *Client) DispatchWorkflow(ctx context.Context, workflow, ref string) (int64, error) {
	if workflow == "" {
		return 0, errors.New("github: dispatch: workflow is required")
	}
	if ref == "" {
		info, _, err := c.Probe(ctx)
		if err != nil {
			return 0, fmt.Errorf("dispatch %s: resolve default branch: %w", workflow, err)
		}
		ref = info.DefaultBranch
	}
	started := c.now()
	wfPath := c.repoPath("/actions/workflows/" + url.PathEscape(workflow))
	resp, err := c.do(ctx, http.MethodPost, wfPath+"/dispatches", map[string]any{
		"ref":                ref,
		"return_run_details": true,
	})
	if err != nil {
		return 0, fmt.Errorf("dispatch %s at %s: %w", workflow, ref, err)
	}
	if resp.status == http.StatusOK && len(resp.body) > 0 {
		var out struct {
			WorkflowRunID int64 `json:"workflow_run_id"`
		}
		if json.Unmarshal(resp.body, &out) == nil && out.WorkflowRunID != 0 {
			return out.WorkflowRunID, nil
		}
	}
	// Older API versions and GHES answer 204 without run details: find the
	// run we just created. Runs appear asynchronously, so poll briefly.
	for attempt := 0; attempt < 3; attempt++ {
		id, err := c.findDispatchedRun(ctx, wfPath, ref, started)
		if err != nil || id != 0 {
			return id, err
		}
		if err := c.sleep(ctx, 2*time.Second); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// GetWorkflowRun fetches GET /repos/{o}/{r}/actions/runs/{runID}: the commit,
// branch, pull request and status context a scaleset job message does not
// carry. Only the first line of the commit message is kept.
func (c *Client) GetWorkflowRun(ctx context.Context, runID int64) (core.WorkflowRun, error) {
	if runID == 0 {
		return core.WorkflowRun{}, errors.New("github: get workflow run: run id is 0")
	}
	var run struct {
		HeadSHA      string `json:"head_sha"`
		HeadBranch   string `json:"head_branch"`
		Event        string `json:"event"`
		DisplayTitle string `json:"display_title"`
		HTMLURL      string `json:"html_url"`
		Status       string `json:"status"`
		Conclusion   string `json:"conclusion"`
		HeadCommit   struct {
			Message string `json:"message"`
		} `json:"head_commit"`
		PullRequests []struct {
			Number int    `json:"number"`
			URL    string `json:"url"` // API URL; html_url is not sent per-PR
		} `json:"pull_requests"`
	}
	path := c.repoPath("/actions/runs/" + strconv.FormatInt(runID, 10))
	if _, err := c.getJSON(ctx, path, &run); err != nil {
		return core.WorkflowRun{}, fmt.Errorf("get workflow run %d: %w", runID, err)
	}
	out := core.WorkflowRun{
		RunID: runID, HeadSHA: run.HeadSHA, HeadBranch: run.HeadBranch,
		CommitMessage: firstLine(run.HeadCommit.Message), Event: run.Event,
		DisplayTitle: run.DisplayTitle, HTMLURL: run.HTMLURL,
		Status: run.Status, Conclusion: run.Conclusion, FetchedAt: c.now(),
	}
	if len(run.PullRequests) > 0 {
		pr := run.PullRequests[0]
		out.PRNumber = pr.Number
		out.PRTitle = run.DisplayTitle // GitHub's run listing/display title is the PR title for pull_request events
		out.PRURL = fmt.Sprintf("https://github.com/%s/%s/pull/%d", c.owner, c.name, pr.Number)
	}
	return out, nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func (c *Client) findDispatchedRun(ctx context.Context, wfPath, ref string, since time.Time) (int64, error) {
	var out struct {
		WorkflowRuns []struct {
			ID        int64     `json:"id"`
			CreatedAt time.Time `json:"created_at"`
		} `json:"workflow_runs"`
	}
	q := url.Values{"event": {"workflow_dispatch"}, "branch": {ref}, "per_page": {"5"}}
	if _, err := c.getJSON(ctx, wfPath+"/runs?"+q.Encode(), &out); err != nil {
		return 0, fmt.Errorf("find dispatched run: %w", err)
	}
	// Allow for clock skew between us and GitHub.
	cutoff := since.Add(-time.Minute)
	for _, r := range out.WorkflowRuns {
		if !r.CreatedAt.Before(cutoff) {
			return r.ID, nil
		}
	}
	return 0, nil
}
