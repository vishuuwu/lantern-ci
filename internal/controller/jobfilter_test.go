package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/actions/scaleset"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

// billyJobs mirrors what preflight reports for a small repository.
var billyJobs = []v1alpha1.JobInfo{
	{Key: "ci.yml:tests", Workflow: "ci.yml", JobID: "tests", Class: v1alpha1.JobClassLantern},
	{Key: "ci.yml:lint", Workflow: "ci.yml", JobID: "lint", Name: "Lint code", Class: v1alpha1.JobClassLantern},
	{Key: "ci.yml:build", Workflow: "ci.yml", JobID: "build", Name: "Build ${{ matrix.os }} on ${{ matrix.arch }}", Class: v1alpha1.JobClassLantern},
	{Key: "e2e.yml:tests", Workflow: "e2e.yml", JobID: "tests", Name: "End to end", Class: v1alpha1.JobClassLantern},
	{Key: "lib.yml:inner", Workflow: "lib.yml", JobID: "inner", Class: v1alpha1.JobClassLantern},
	{Key: "dup.yml:a", Workflow: "dup.yml", JobID: "a", Name: "same", Class: v1alpha1.JobClassLantern},
	{Key: "dup.yml:b", Workflow: "dup.yml", JobID: "b", Name: "same", Class: v1alpha1.JobClassLantern},
}

const ref = "acme/app/.github/workflows/%s@refs/heads/main"

func wfRef(file string) string { return strings.Replace(ref, "%s", file, 1) }

func TestResolveJobKey(t *testing.T) {
	tests := []struct {
		name, ref, display, want string
	}{
		{"job id", wfRef("ci.yml"), "tests", "ci.yml:tests"},
		{"same id in another file", wfRef("e2e.yml"), "End to end", "e2e.yml:tests"},
		{"name wins over id", wfRef("ci.yml"), "Lint code", "ci.yml:lint"},
		{"id does not match when a name is set", wfRef("ci.yml"), "lint", ""},
		{"matrix leg", wfRef("ci.yml"), "tests (ubuntu, 20)", "ci.yml:tests"},
		{"matrix leg of named job", wfRef("ci.yml"), "Lint code (a)", "ci.yml:lint"},
		{"expression in name", wfRef("ci.yml"), "Build linux on arm64", "ci.yml:build"},
		{"reusable workflow job", wfRef("lib.yml"), "call / inner", "lib.yml:inner"},
		{"ref without refs/heads", "acme/app/.github/workflows/ci.yml@abc123", "tests", "ci.yml:tests"},
		{"unknown file", wfRef("other.yml"), "tests", ""},
		{"unknown job", wfRef("ci.yml"), "deploy", ""},
		{"prefix without parentheses", wfRef("ci.yml"), "tests2", ""},
		{"ambiguous names", wfRef("dup.yml"), "same", ""},
		{"unresolvable ref", "not-a-workflow-ref", "tests", ""},
		{"empty ref", "", "tests", ""},
		{"nested path", "acme/app/.github/workflows/sub/ci.yml@main", "tests", ""},
		{"empty display name", wfRef("ci.yml"), "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, resolveJobKey(billyJobs, tt.ref, tt.display))
		})
	}
}

func available(id int64, file, display string) *scaleset.JobAvailable {
	j := &scaleset.JobAvailable{}
	j.RunnerRequestID = id
	j.JobWorkflowRef = wfRef(file)
	j.JobDisplayName = display
	return j
}

func TestJobFilterAcquiresOnlyAcceptedJobs(t *testing.T) {
	sel := v1alpha1.JobsSpec{
		NewJobs: v1alpha1.NewJobsAuto,
		Run:     []string{"ci.yml:tests", "e2e.yml:tests"},
		Known:   []string{"ci.yml:tests", "ci.yml:lint", "e2e.yml:tests"},
	}
	manual := sel
	manual.NewJobs = v1alpha1.NewJobsManual
	offer := []*scaleset.JobAvailable{
		available(1, "ci.yml", "tests (a)"), // selected (matrix leg)
		available(2, "ci.yml", "Lint code"), // known, unticked
		available(3, "e2e.yml", "End to end"),
		available(4, "ci.yml", "Build x on y"), // new
		available(5, "gone.yml", "mystery"),    // unresolvable -> new
	}
	tests := []struct {
		name string
		spec v1alpha1.JobsSpec
		ids  []int64 // passed to AcquireJobs
		want [][]int64
	}{
		{"no selection acquires everything", v1alpha1.JobsSpec{NewJobs: v1alpha1.NewJobsManual}, []int64{1, 2, 3, 4, 5}, [][]int64{{1, 2, 3, 4, 5}}},
		{"auto: unticked jobs are left alone", sel, []int64{1, 2, 3, 4, 5}, [][]int64{{1, 3, 4, 5}}},
		{"manual: new and unresolvable are left alone", manual, []int64{1, 2, 3, 4, 5}, [][]int64{{1, 3}}},
		{"nothing accepted skips the call", manual, []int64{2, 4}, nil},
		{"id never offered counts as new (auto)", sel, []int64{99}, [][]int64{{99}}},
		{"id never offered counts as new (manual)", manual, []int64{99}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			repo := h.ctl.defaulted(testRepo("app"))
			repo.Spec.Jobs = tt.spec
			rs := &repoRuntime{name: "app", repo: repo, status: v1alpha1.RepositoryStatus{Jobs: billyJobs}}
			sess := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 1)}
			f := h.ctl.filterJobs(rs, sess, h.ctl.log)

			sess.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: 1, JobAvailableMessages: offer}
			msg, err := f.GetMessage(context.Background(), 0, 10)
			require.NoError(t, err)
			require.Len(t, msg.JobAvailableMessages, len(offer), "messages pass through unchanged")

			got, err := f.AcquireJobs(context.Background(), tt.ids)
			require.NoError(t, err)
			require.NotNil(t, got)
			require.Equal(t, tt.want, sess.acquireCalls())
			var wantIDs []int64
			for _, c := range tt.want {
				wantIDs = append(wantIDs, c...)
			}
			if wantIDs == nil {
				wantIDs = []int64{}
			}
			require.Equal(t, wantIDs, got)
		})
	}
}

func TestJobFilterSkipEventsAreThrottled(t *testing.T) {
	h := newHarness(t)
	repo := h.ctl.defaulted(testRepo("app"))
	repo.Spec.Jobs = v1alpha1.JobsSpec{NewJobs: v1alpha1.NewJobsAuto, Run: []string{"ci.yml:tests"}, Known: []string{"ci.yml:tests", "ci.yml:lint"}}
	rs := &repoRuntime{name: "app", repo: repo, status: v1alpha1.RepositoryStatus{Jobs: billyJobs}}
	sess := &fakeSession{msgs: make(chan *scaleset.RunnerScaleSetMessage, 8)}
	f := h.ctl.filterJobs(rs, sess, h.ctl.log)

	offerLint := func(id int64) {
		sess.msgs <- &scaleset.RunnerScaleSetMessage{MessageID: int(id), JobAvailableMessages: []*scaleset.JobAvailable{available(id, "ci.yml", "Lint code")}}
		_, err := f.GetMessage(context.Background(), 0, 10)
		require.NoError(t, err)
		_, err = f.AcquireJobs(context.Background(), []int64{id})
		require.NoError(t, err)
	}
	offerLint(1)
	offerLint(2)
	require.Equal(t, 1, h.store.countEvents("JobSkipped"), "second skip within the interval is not an event")
	evs, err := h.store.ListEvents(context.Background(), "app", 10)
	require.NoError(t, err)
	require.Equal(t, "Skipped job Lint code (ci.yml:lint): not selected", evs[len(evs)-1].Message)

	h.clk.Advance(skippedEventInterval)
	offerLint(3)
	require.Equal(t, 2, h.store.countEvents("JobSkipped"))
	require.Empty(t, sess.acquireCalls(), "a rejected job is never acquired")
}

// TestListenerNeverAcquiresRejectedJobs runs the real listener against the
// fake session: jobs rejected by spec.jobs never reach AcquireJobs.
func TestListenerNeverAcquiresRejectedJobs(t *testing.T) {
	h := newHarness(t)
	h.pre.jobs = []core.JobInfo{
		{Key: "ci.yml:tests", Workflow: "ci.yml", JobID: "tests", Class: v1alpha1.JobClassLantern},
		{Key: "ci.yml:lint", Workflow: "ci.yml", JobID: "lint", Class: v1alpha1.JobClassLantern},
	}
	repo := testRepo("app")
	repo.Spec.Jobs = v1alpha1.JobsSpec{NewJobs: v1alpha1.NewJobsManual, Run: []string{"ci.yml:tests"}, Known: []string{"ci.yml:tests", "ci.yml:lint"}}
	h.apply(repo)
	h.start()
	h.eventually(func() bool { return h.ss.session(0) != nil }, "session opened")
	h.eventually(func() bool {
		r, _ := h.ctl.Get(bg, "app")
		return len(r.Status.Jobs) == 2
	}, "preflight jobs stored in status")

	sess := h.ss.session(0)
	sess.msgs <- &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{},
		JobAvailableMessages: []*scaleset.JobAvailable{
			available(10, "ci.yml", "tests"),
			available(11, "ci.yml", "lint"),
			available(12, "ci.yml", "brand-new"),
		},
	}
	h.eventually(func() bool { return len(sess.acquireCalls()) == 1 }, "acquire called")
	require.Equal(t, [][]int64{{10}}, sess.acquireCalls())
	h.eventually(func() bool { return h.store.countEvents("JobSkipped") == 2 }, "two skip events")

	sess.msgs <- &scaleset.RunnerScaleSetMessage{
		MessageID:            2,
		Statistics:           &scaleset.RunnerScaleSetStatistic{},
		JobAvailableMessages: []*scaleset.JobAvailable{available(13, "ci.yml", "lint")},
	}
	h.never(func() bool { return len(sess.acquireCalls()) > 1 }, "a message with only rejected jobs acquires nothing")
}

func TestNewJobsAndJobsInStatus(t *testing.T) {
	h := newHarness(t)
	h.pre.jobs = []core.JobInfo{
		{Key: "ci.yml:tests", Workflow: "ci.yml", JobID: "tests", Class: v1alpha1.JobClassLantern},
		{Key: "ci.yml:added", Workflow: "ci.yml", JobID: "added", Class: v1alpha1.JobClassLantern},
		{Key: "ci.yml:hosted", Workflow: "ci.yml", JobID: "hosted", Class: v1alpha1.JobClassHosted},
	}
	repo := testRepo("app")
	h.apply(repo)
	got, err := h.ctl.Preflight(bg, "app")
	require.NoError(t, err)
	require.Len(t, got.Status.Jobs, 3)
	require.Empty(t, got.Status.NewJobs, "no selection made: nothing is new")

	got, err = h.ctl.PatchJobs(bg, "app", v1alpha1.JobsSpec{Run: []string{"ci.yml:tests"}, Known: []string{"ci.yml:tests"}})
	require.NoError(t, err)
	require.Equal(t, v1alpha1.NewJobsAuto, got.Spec.Jobs.NewJobs, "defaulted")
	got, err = h.ctl.Preflight(bg, "app")
	require.NoError(t, err)
	require.Equal(t, []string{"ci.yml:added"}, got.Status.NewJobs)

	// A preflight that cannot read the workflows keeps the last job list.
	h.pre.mu.Lock()
	h.pre.jobs = nil
	h.pre.mu.Unlock()
	got, err = h.ctl.Preflight(bg, "app")
	require.NoError(t, err)
	require.Len(t, got.Status.Jobs, 3)

	_, err = h.ctl.PatchJobs(bg, "app", v1alpha1.JobsSpec{Run: []string{"not a key"}})
	require.ErrorIs(t, err, core.ErrInvalid)
}
