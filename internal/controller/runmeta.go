package controller

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

const (
	// runMetaQueueSize bounds how many distinct (repo, run id) fetches can
	// be pending at once; beyond it a request is dropped (and can be
	// re-enqueued on the next console poll) rather than growing unbounded.
	runMetaQueueSize = 256
	// runMetaWorkers bounds concurrent GetWorkflowRun calls across every
	// repository, so a burst of unresolved run ids can never turn into an
	// unbounded burst of GitHub requests.
	runMetaWorkers      = 4
	runMetaFetchTimeout = 30 * time.Second
)

// workflowRunStore is an optional Store capability: cache GitHub workflow
// run metadata keyed by (repo, run id). internal/store implements it; a
// Store that does not degrades to "nothing is ever cached", same pattern as
// jobResultSetter.
type workflowRunStore interface {
	GetWorkflowRun(ctx context.Context, repo string, runID int64) (core.WorkflowRun, bool, error)
	PutWorkflowRun(ctx context.Context, repo string, run core.WorkflowRun) error
	ListWorkflowRuns(ctx context.Context, repo string, runIDs []int64) (map[int64]core.WorkflowRun, error)
}

type runMetaRequest struct {
	repoName string
	runID    int64
}

func runMetaKey(repoName string, runID int64) string {
	return repoName + "/" + strconv.FormatInt(runID, 10)
}

// WorkflowRuns implements core.ConsoleControl: it returns whatever metadata
// is already cached for runIDs and enqueues a bounded, deduplicated
// background fetch for every id that is missing or was last seen
// non-terminal (still queued or in progress) — a terminal run (status
// "completed") is cached forever and never refetched. It never calls GitHub
// itself and so never blocks a console request on GitHub's latency or rate
// limits; a run not yet in the result will appear once a later call lands
// after the fetch.
func (c *Controller) WorkflowRuns(ctx context.Context, name string, runIDs []int64) (map[int64]core.WorkflowRun, error) {
	if _, err := c.deps.Store.GetRepository(ctx, name); err != nil {
		return nil, fmt.Errorf("repository %q: %w", name, err)
	}
	wrs, ok := c.deps.Store.(workflowRunStore)
	if !ok {
		return map[int64]core.WorkflowRun{}, nil
	}
	cached, err := wrs.ListWorkflowRuns(ctx, name, runIDs)
	if err != nil {
		return nil, fmt.Errorf("workflow runs of %s: %w", name, err)
	}
	seen := map[int64]bool{}
	for _, id := range runIDs {
		if id == 0 || seen[id] {
			continue
		}
		seen[id] = true
		if run, ok := cached[id]; ok && run.Terminal() {
			continue
		}
		c.enqueueRunMeta(name, id)
	}
	return cached, nil
}

// enqueueRunMeta schedules a background fetch of (repoName, runID), unless
// one is already pending, and silently drops it if the queue is full: the
// next console poll that still wants it will try again.
func (c *Controller) enqueueRunMeta(repoName string, runID int64) {
	key := runMetaKey(repoName, runID)
	c.runMetaMu.Lock()
	if c.runMetaInflight[key] {
		c.runMetaMu.Unlock()
		return
	}
	c.runMetaInflight[key] = true
	c.runMetaMu.Unlock()

	select {
	case c.runMetaQueue <- runMetaRequest{repoName: repoName, runID: runID}:
	default:
		c.runMetaMu.Lock()
		delete(c.runMetaInflight, key)
		c.runMetaMu.Unlock()
		c.log.Debug("workflow-run metadata queue full, dropping fetch", slog.String("repo", repoName), slog.Int64("runID", runID))
	}
}

// runMetaLoop is one of runMetaWorkers workers draining c.runMetaQueue until
// ctx (the daemon's Run context) ends.
func (c *Controller) runMetaLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case req := <-c.runMetaQueue:
			c.fetchRunMeta(ctx, req)
		}
	}
}

// fetchRunMeta resolves one (repo, run id) against GitHub and caches it.
// Any failure (repository gone, bad credential, GitHub error) is logged at
// debug and dropped: the console's flat/ungrouped fallback covers it, and
// the next poll will ask again.
func (c *Controller) fetchRunMeta(ctx context.Context, req runMetaRequest) {
	defer func() {
		c.runMetaMu.Lock()
		delete(c.runMetaInflight, runMetaKey(req.repoName, req.runID))
		c.runMetaMu.Unlock()
	}()

	c.mu.Lock()
	rs := c.repos[req.repoName]
	var repo v1alpha1.Repository
	if rs != nil {
		repo = rs.repo
	}
	c.mu.Unlock()
	if rs == nil {
		return
	}

	wrs, ok := c.deps.Store.(workflowRunStore)
	if !ok {
		return
	}

	cred, err := c.deps.Creds.Get(repo.Spec.CredentialRef)
	if err != nil {
		c.log.Debug("workflow-run metadata: resolving credential", slog.String("repo", req.repoName), slog.Any("err", err))
		return
	}
	gh, err := c.deps.GitHubFactory(repo, cred)
	if err != nil {
		c.log.Debug("workflow-run metadata: building GitHub client", slog.String("repo", req.repoName), slog.Any("err", err))
		return
	}

	fetchCtx, cancel := context.WithTimeout(ctx, runMetaFetchTimeout)
	run, err := gh.GetWorkflowRun(fetchCtx, req.runID)
	cancel()
	if err != nil {
		c.log.Debug("fetching workflow run metadata", slog.String("repo", req.repoName), slog.Int64("runID", req.runID), slog.Any("err", err))
		return
	}

	storeCtx, cancel2 := c.storeCtx()
	defer cancel2()
	if err := wrs.PutWorkflowRun(storeCtx, req.repoName, run); err != nil {
		c.log.Warn("caching workflow run metadata", slog.String("repo", req.repoName), slog.Int64("runID", req.runID), slog.Any("err", err))
	}
}
