package console

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// fakeControl is an in-memory core.ConsoleControl.
type fakeControl struct {
	mu       sync.Mutex
	repos    map[string]v1alpha1.Repository
	creds    map[string]core.Credential
	runners  []core.RunnerRecord
	events   []core.Event
	previews []core.PreviewRequest
	calls    []string
	limit    int
	runs     map[int64]core.WorkflowRun // run id -> metadata, as if already cached
}

var _ core.ConsoleControl = (*fakeControl)(nil)

func newFakeControl() *fakeControl {
	return &fakeControl{repos: map[string]v1alpha1.Repository{}, creds: map[string]core.Credential{}, runs: map[int64]core.WorkflowRun{}}
}

func (f *fakeControl) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeControl) Apply(_ context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	v1alpha1.Default(&r, v1alpha1.Defaults{})
	if err := v1alpha1.Validate(r); err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("%w: %w", core.ErrInvalid, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r.Metadata.Generation = 1
	if prev, ok := f.repos[r.Metadata.Name]; ok {
		r.Metadata.Generation = prev.Metadata.Generation
		if !reflect.DeepEqual(prev.Spec, r.Spec) {
			r.Metadata.Generation++
		}
		r.Status = prev.Status
	} else {
		r.Status.Phase = v1alpha1.PhasePending
	}
	f.repos[r.Metadata.Name] = r
	return r, nil
}

func (f *fakeControl) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.repos[name]; !ok {
		return fmt.Errorf("repository %q: %w", name, core.ErrNotFound)
	}
	delete(f.repos, name)
	return nil
}

func (f *fakeControl) Get(_ context.Context, name string) (v1alpha1.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[name]
	if !ok {
		return r, fmt.Errorf("repository %q: %w", name, core.ErrNotFound)
	}
	return r, nil
}

func (f *fakeControl) List(context.Context) ([]v1alpha1.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []v1alpha1.Repository
	for _, r := range f.repos {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeControl) Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) {
	f.record("preflight " + name)
	return f.Get(ctx, name)
}

func (f *fakeControl) Cutover(context.Context, string) error  { return nil }
func (f *fakeControl) Rollback(context.Context, string) error { return nil }

func (f *fakeControl) PurgeCache(ctx context.Context, name string) error {
	f.record("purge " + name)
	_, err := f.Get(ctx, name)
	return err
}

func (f *fakeControl) SetCredential(_ context.Context, c core.Credential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creds[c.Ref] = c
	return nil
}

func (f *fakeControl) DeleteCredential(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.creds, ref)
	return nil
}

func (f *fakeControl) ListCredentials(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for ref := range f.creds {
		out = append(out, ref)
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeControl) Runners(_ context.Context, repo string) ([]core.RunnerRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []core.RunnerRecord
	for _, r := range f.runners {
		if repo == "" || r.RepoName == repo {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeControl) Events(_ context.Context, repo string, limit int) ([]core.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.limit = limit
	var out []core.Event
	for _, e := range f.events {
		if repo == "" || e.RepoName == repo {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeControl) Status(context.Context) (core.SystemStatus, error) {
	return core.SystemStatus{Version: "v-test", Runtime: "privileged", ConsoleURL: "http://127.0.0.1:9480",
		Budget: core.BudgetSnapshot{MemoryBudget: 6 << 30}}, nil
}

func (f *fakeControl) Preview(_ context.Context, req core.PreviewRequest) (core.PreviewResult, error) {
	f.mu.Lock()
	f.previews = append(f.previews, req)
	f.mu.Unlock()
	if req.URL == "" {
		return core.PreviewResult{}, fmt.Errorf("url: required: %w", core.ErrInvalid)
	}
	exp := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return core.PreviewResult{
		GitHub: "acme/billy", GitHubURL: "https://github.com", SuggestedName: "billy",
		SuggestedLabels: []string{"self-hosted", "lighthouse-ci"},
		Repo:            core.RepoInfo{FullName: "acme/billy", Private: true, Visibility: "private", DefaultBranch: "main", Owner: "acme", OwnerIsOrg: true},
		Token:           core.TokenInfo{Kind: "fine-grained-pat", ExpiresAt: &exp, RateRemain: 4999},
		Conditions: []v1alpha1.Condition{{Type: v1alpha1.CondCredentialValid, Status: v1alpha1.ConditionTrue, Reason: "Valid",
			Message: "GitHub accepted the credential (fine-grained-pat)", LastTransitionTime: exp}},
		Findings: []v1alpha1.Finding{{Severity: v1alpha1.SeverityWarning, Check: v1alpha1.CondWorkflowsCompatible, Code: "HostedLabel",
			Location: "merge-gate.yml:27 job up-to-date", Message: "runs on [ubuntu-latest], so it stays on GitHub-hosted runners", Fix: "Leave it ..."}},
		Jobs: []core.JobInfo{
			{Key: "v2-verify.yml:verify", Workflow: "v2-verify.yml", JobID: "verify", RunsOn: []string{"self-hosted", "lighthouse-ci"},
				Class: v1alpha1.JobClassLantern, Triggers: []string{"pull_request", "push"}, Message: "Runs on Lantern: [self-hosted, lighthouse-ci]."},
			{Key: "merge-gate.yml:up-to-date", Workflow: "merge-gate.yml", JobID: "up-to-date", RunsOn: []string{"ubuntu-latest"},
				Class: v1alpha1.JobClassHosted, Triggers: []string{"pull_request"},
				Message: "Runs on GitHub-hosted runners ([ubuntu-latest]); Lantern never edits the repository.",
				Fix:     "To move it to Lantern, change its runs-on to the line shown and commit it; it keeps running on GitHub until `lanternctl cutover billy` sets vars.LANTERN_RUNNER.",
				Snippet: `runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '["ubuntu-latest"]') }}`},
		},
	}, nil
}

func (f *fakeControl) SetRepoToken(ctx context.Context, name, token string) (v1alpha1.Repository, error) {
	r, err := f.Get(ctx, name)
	if err != nil {
		return r, err
	}
	if err := f.SetCredential(ctx, core.Credential{Ref: r.Spec.CredentialRef, Type: "pat", Token: token}); err != nil {
		return r, err
	}
	return f.Preflight(ctx, name)
}

func (f *fakeControl) setSuspend(ctx context.Context, name string, v bool) (v1alpha1.Repository, error) {
	r, err := f.Get(ctx, name)
	if err != nil {
		return r, err
	}
	r.Spec.Suspend = v
	return f.Apply(ctx, r)
}

func (f *fakeControl) Suspend(ctx context.Context, name string) (v1alpha1.Repository, error) {
	return f.setSuspend(ctx, name, true)
}

func (f *fakeControl) Resume(ctx context.Context, name string) (v1alpha1.Repository, error) {
	return f.setSuspend(ctx, name, false)
}

func (f *fakeControl) RepoRunners(ctx context.Context, name string, limit int) ([]core.RunnerRecord, error) {
	if _, err := f.Get(ctx, name); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.limit = limit
	f.mu.Unlock()
	out, _ := f.Runners(ctx, name)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeControl) PatchJobs(ctx context.Context, name string, jobs v1alpha1.JobsSpec) (v1alpha1.Repository, error) {
	r, err := f.Get(ctx, name)
	if err != nil {
		return r, err
	}
	r.Spec.Jobs = jobs
	return f.Apply(ctx, r)
}

func (f *fakeControl) WorkflowRuns(ctx context.Context, name string, runIDs []int64) (map[int64]core.WorkflowRun, error) {
	if _, err := f.Get(ctx, name); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[int64]core.WorkflowRun{}
	for _, id := range runIDs {
		if run, ok := f.runs[id]; ok {
			out[id] = run
		}
	}
	return out, nil
}
