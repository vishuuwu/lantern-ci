//go:build e2e

package e2e

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/google/uuid"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/controller"
	"github.com/fastcode/lantern/internal/core"
)

// fakeActions is an in-process stand-in for GitHub's Actions service (the
// scale-set API plus its message queue). Tests enqueue assigned jobs; the
// simulator in harness_test.go reports JobStarted/JobCompleted as the runner
// containers reach those phases, like the real service does when a runner
// picks up and finishes a job.
type fakeActions struct {
	mu        sync.Mutex
	scaleSet  *scaleset.RunnerScaleSet
	assigned  int
	nextMsgID int
	nextRunID int
	queue     []*scaleset.RunnerScaleSetMessage
	wake      chan struct{}
	jit       []string         // runner names JIT configs were generated for, in order
	jitIDs    map[string]int64 // runner name -> GitHub runner id
	removed   []int64          // RemoveRunner calls
	sessions  int              // sessions created
	open      int              // sessions currently open
}

var _ controller.ScaleSetAPI = (*fakeActions)(nil)

// fakeJIT is not a base64 JIT config: the real runner rejects it before
// contacting GitHub, which is exactly the registration failure scenario 3
// needs; the stub run.sh ignores it.
const fakeJIT = "e2e-not-a-jit-config"

func newFakeActions() *fakeActions {
	return &fakeActions{wake: make(chan struct{}, 1), jitIDs: map[string]int64{}, nextRunID: 1000}
}

// Enqueue assigns n more jobs to the scale set.
func (f *fakeActions) Enqueue(n int) {
	f.mu.Lock()
	f.assigned += n
	f.pushLocked(&scaleset.RunnerScaleSetMessage{})
	f.mu.Unlock()
}

func (f *fakeActions) jobStarted(runner string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	f.pushLocked(&scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{
		RunnerName: runner, RunnerID: int(f.jitIDs[runner]),
		JobMessageBase: scaleset.JobMessageBase{
			JobID: "job-" + runner, JobDisplayName: "e2e", JobWorkflowRef: "acme/e2e/.github/workflows/ci.yml@refs/heads/main",
			QueueTime: now.Add(-time.Second), RunnerAssignTime: now,
		},
	}}})
}

func (f *fakeActions) jobCompleted(runner, result string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.assigned = max(f.assigned-1, 0)
	f.pushLocked(&scaleset.RunnerScaleSetMessage{JobCompletedMessages: []*scaleset.JobCompleted{{
		Result: result, RunnerName: runner, RunnerID: int(f.jitIDs[runner]),
		JobMessageBase: scaleset.JobMessageBase{JobID: "job-" + runner, JobDisplayName: "e2e", FinishTime: time.Now()},
	}}})
}

func (f *fakeActions) pushLocked(m *scaleset.RunnerScaleSetMessage) {
	f.nextMsgID++
	m.MessageID = f.nextMsgID
	// Statistics are stamped at delivery so they always reflect the
	// assignment after every earlier message, as on the real service.
	f.queue = append(f.queue, m)
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *fakeActions) JITRunners() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.jit...)
}

func (f *fakeActions) Removed() []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int64(nil), f.removed...)
}

func (f *fakeActions) RunnerID(name string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.jitIDs[name]
}

func (f *fakeActions) OpenSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.open
}

func (f *fakeActions) GetRunnerScaleSet(_ context.Context, _ int, name string) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.scaleSet == nil || f.scaleSet.Name != name {
		return nil, nil
	}
	c := *f.scaleSet
	return &c, nil
}

func (f *fakeActions) CreateRunnerScaleSet(_ context.Context, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *rs
	c.ID = 7
	f.scaleSet = &c
	out := c
	return &out, nil
}

func (f *fakeActions) UpdateRunnerScaleSet(_ context.Context, id int, rs *scaleset.RunnerScaleSet) (*scaleset.RunnerScaleSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := *rs
	c.ID = id
	f.scaleSet = &c
	out := c
	return &out, nil
}

func (f *fakeActions) DeleteRunnerScaleSet(context.Context, int) error {
	f.mu.Lock()
	f.scaleSet = nil
	f.mu.Unlock()
	return nil
}

func (f *fakeActions) GetRunnerGroupByName(_ context.Context, name string) (*scaleset.RunnerGroup, error) {
	return &scaleset.RunnerGroup{ID: 1, Name: name, IsDefault: true}, nil
}

func (f *fakeActions) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextRunID++
	f.jit = append(f.jit, s.Name)
	f.jitIDs[s.Name] = int64(f.nextRunID)
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: f.nextRunID, Name: s.Name, RunnerScaleSetID: scaleSetID},
		EncodedJITConfig: fakeJIT,
	}, nil
}

func (f *fakeActions) GetRunnerByName(_ context.Context, name string) (*scaleset.RunnerReference, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.jitIDs[name]
	if !ok {
		return nil, nil
	}
	return &scaleset.RunnerReference{ID: int(id), Name: name}, nil
}

func (f *fakeActions) RemoveRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	f.removed = append(f.removed, id)
	f.mu.Unlock()
	return nil
}

func (f *fakeActions) MessageSessionClient(_ context.Context, scaleSetID int, owner string) (controller.SessionClient, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.open > 0 {
		return nil, errors.New("409 TaskAgentSessionConflict: a session for this scale set already exists")
	}
	f.sessions++
	f.open++
	return &fakeSession{f: f, id: uuid.New(), owner: owner, stats: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: f.assigned}}, nil
}

// fakeSession long-polls the fake's message queue.
type fakeSession struct {
	f      *fakeActions
	id     uuid.UUID
	owner  string
	stats  *scaleset.RunnerScaleSetStatistic
	closed bool
}

func (s *fakeSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{
		SessionID: s.id, OwnerName: s.owner, RunnerScaleSet: &scaleset.RunnerScaleSet{ID: 7},
		MessageQueueURL: "https://fake.invalid/queue", MessageQueueAccessToken: "fake", Statistics: s.stats,
	}
}

// GetMessage returns the next queued message, or nil after a short poll so
// the listener re-evaluates the desired count like it does on the real
// service's empty long-poll response.
func (s *fakeSession) GetMessage(ctx context.Context, lastMessageID, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		s.f.mu.Lock()
		for len(s.f.queue) > 0 && s.f.queue[0].MessageID <= lastMessageID {
			s.f.queue = s.f.queue[1:]
		}
		if len(s.f.queue) > 0 {
			m := *s.f.queue[0]
			// The service reports the assignment as of the moment of
			// delivery, after all queued changes: use the count that
			// includes every message up to and including this one.
			m.Statistics = &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: s.f.assignedAfterLocked(m.MessageID)}
			s.f.mu.Unlock()
			return &m, nil
		}
		s.f.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, nil
		case <-s.f.wake:
		}
	}
}

// assignedAfterLocked is the assigned count once every queued message up to
// id has been processed. Completions later in the queue have already been
// subtracted from f.assigned, so add them back.
func (f *fakeActions) assignedAfterLocked(id int) int {
	n := f.assigned
	for _, m := range f.queue {
		if m.MessageID > id {
			n += len(m.JobCompletedMessages)
		}
	}
	return n
}

// DeleteMessage acknowledges a message; it is never delivered again, not
// even to a later session.
func (s *fakeSession) DeleteMessage(_ context.Context, id int) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	for i, m := range s.f.queue {
		if m.MessageID == id {
			s.f.queue = append(s.f.queue[:i], s.f.queue[i+1:]...)
			break
		}
	}
	return nil
}

func (s *fakeSession) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) { return ids, nil }

func (s *fakeSession) Close(context.Context) error {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.f.open--
	}
	return nil
}

// fakeGitHub is the REST surface; nothing in these scenarios depends on it
// beyond succeeding.
type fakeGitHub struct{}

var _ core.GitHub = fakeGitHub{}

func (fakeGitHub) Probe(context.Context) (core.RepoInfo, core.TokenInfo, error) {
	return core.RepoInfo{FullName: "acme/e2e", Private: true, Visibility: "private", DefaultBranch: "main", Owner: "acme", OwnerIsOrg: true},
		core.TokenInfo{Kind: "fine-grained-pat", RateRemain: 5000}, nil
}
func (fakeGitHub) CheckPermission(context.Context, string) (bool, string, error) {
	return true, "", nil
}
func (fakeGitHub) ActionsPermissions(context.Context) (core.ActionsPolicy, error) {
	return core.ActionsPolicy{Enabled: true, AllowedActions: "all", ForkApproval: "all_external_contributors"}, nil
}
func (fakeGitHub) ListWorkflowFiles(context.Context, string) (map[string][]byte, error) {
	return map[string][]byte{}, nil
}
func (fakeGitHub) ListVariables(context.Context) (map[string]string, error) {
	return map[string]string{}, nil
}
func (fakeGitHub) SetVariable(context.Context, string, string) error               { return nil }
func (fakeGitHub) DeleteVariable(context.Context, string) error                    { return nil }
func (fakeGitHub) DispatchWorkflow(context.Context, string, string) (int64, error) { return 1, nil }
func (fakeGitHub) ListRunners(context.Context) ([]core.GitHubRunner, error)        { return nil, nil }
func (fakeGitHub) DeleteRunner(context.Context, int64) error                       { return nil }
func (fakeGitHub) GetWorkflowRun(_ context.Context, runID int64) (core.WorkflowRun, error) {
	return core.WorkflowRun{
		RunID: runID, HeadSHA: "e2e0000000000000000000000000000000000ff", HeadBranch: "main",
		CommitMessage: "e2e test commit", Event: "push", DisplayTitle: "e2e test commit",
		HTMLURL: "https://github.com/acme/e2e/actions/runs/1", Status: "completed", Conclusion: "success",
		FetchedAt: time.Now(),
	}, nil
}

// fakePreflight reports every onboarding condition True.
type fakePreflight struct{}

var _ core.Preflighter = fakePreflight{}

func (fakePreflight) Run(_ context.Context, _ v1alpha1.Repository, _ core.Credential) core.PreflightResult {
	var conds []v1alpha1.Condition
	for _, t := range []string{
		v1alpha1.CondCredentialValid, v1alpha1.CondRepoAccessible, v1alpha1.CondPermissionsSufficient,
		v1alpha1.CondActionsPolicyOK, v1alpha1.CondWorkflowsCompatible,
	} {
		conds = append(conds, v1alpha1.Condition{Type: t, Status: v1alpha1.ConditionTrue, Reason: "E2E", Message: "fake preflight"})
	}
	return core.PreflightResult{
		Conditions: conds,
		Token:      core.TokenInfo{Kind: "fine-grained-pat", RateRemain: 5000},
		Repo:       core.RepoInfo{FullName: "acme/e2e", DefaultBranch: "main"},
	}
}
