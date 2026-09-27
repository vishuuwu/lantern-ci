package preflight

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

func jobsByKey(res core.PreflightResult) map[string]core.JobInfo {
	out := map[string]core.JobInfo{}
	for _, j := range res.Jobs {
		out[j.Key] = j
	}
	return out
}

func TestBillyJobInfos(t *testing.T) {
	gh := healthyGitHub(loadFixtures(t, "billy"))
	gh.vars = map[string]string{"STAGING_RUNNER_LABEL": "billy-staging"}
	gh.runners = []core.GitHubRunner{{ID: 1, Name: "lhos-ci-runner-1", Status: "online", Labels: []string{"self-hosted", "Linux", "X64", "lighthouse-ci"}}}
	res := runPreflight(t, gh, testRepo("self-hosted", "lighthouse-ci"))
	require.Equal(t, []string{"self-hosted", "lighthouse-ci"}, res.Labels)

	jobs := jobsByKey(res)
	require.Len(t, jobs, 6)
	var keys []string
	for _, j := range res.Jobs {
		keys = append(keys, j.Key)
	}
	require.Equal(t, []string{
		"deploy-prod.yml:deploy", "deploy-staging.yml:deploy", "merge-gate.yml:up-to-date",
		"migration-integrity.yml:migration-integrity", "onboarding-tui-tests.yml:unit-tests", "v2-verify.yml:verify",
	}, keys, "file then line order")

	for _, k := range []string{"v2-verify.yml:verify", "migration-integrity.yml:migration-integrity"} {
		j := jobs[k]
		require.Equal(t, v1alpha1.JobClassLantern, j.Class, k)
		require.False(t, j.Deploy, k)
		require.Equal(t, []string{"self-hosted", "lighthouse-ci"}, j.RunsOn, k)
		require.Empty(t, j.Snippet, k)
		require.Contains(t, j.Message, "Runs on Lantern")
	}
	require.Equal(t, []string{"pull_request", "push"}, jobs["v2-verify.yml:verify"].Triggers)
	require.Equal(t, "v2-verify.yml", jobs["v2-verify.yml:verify"].Workflow)
	require.Equal(t, "verify", jobs["v2-verify.yml:verify"].JobID)

	for _, k := range []string{"merge-gate.yml:up-to-date", "onboarding-tui-tests.yml:unit-tests"} {
		j := jobs[k]
		require.Equal(t, v1alpha1.JobClassHosted, j.Class, k)
		require.Equal(t, []string{"ubuntu-latest"}, j.RunsOn, k)
		require.Equal(t, `runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '["ubuntu-latest"]') }}`, j.Snippet, k)
		require.Contains(t, j.Fix, "lanternctl cutover app")
		require.False(t, j.Deploy, k)
	}
	require.Equal(t, []string{"pull_request"}, jobs["merge-gate.yml:up-to-date"].Triggers)

	staging := jobs["deploy-staging.yml:deploy"]
	require.True(t, staging.Deploy)
	require.Equal(t, v1alpha1.JobClassUnserved, staging.Class)
	require.Equal(t, []string{"self-hosted", "billy-staging"}, staging.RunsOn)
	require.Contains(t, staging.Message, "no registered runner")
	require.Contains(t, staging.Fix, `"deploy-staging.yml:deploy"`)

	prod := jobs["deploy-prod.yml:deploy"]
	require.True(t, prod.Deploy, "uses environment: production")
	require.Equal(t, v1alpha1.JobClassUnresolved, prod.Class)
	require.Equal(t, []string{"self-hosted", "${{ vars.PROD_RUNNER_LABEL }}"}, prod.RunsOn)
	require.Contains(t, prod.Message, "vars.PROD_RUNNER_LABEL")
	require.Equal(t, []string{"push", "workflow_dispatch"}, prod.Triggers)

	// Every job has a message; only hosted jobs carry a snippet.
	for _, j := range res.Jobs {
		require.NotEmpty(t, j.Message, j.Key)
		require.NotNil(t, j.RunsOn, j.Key)
		require.NotNil(t, j.Triggers, j.Key)
		require.Equal(t, j.Class == v1alpha1.JobClassHosted, j.Snippet != "", j.Key)
	}
}

func TestJobInfoClasses(t *testing.T) {
	files := map[string][]byte{
		"ci.yml": []byte(`on: [push, pull_request]
jobs:
  tests:
    name: Unit tests
    runs-on: [self-hosted, lantern]
    steps: [{run: echo}]
  build:
    strategy:
      matrix:
        os: [a, b]
    name: Build ${{ matrix.os }}
    runs-on: [self-hosted, lantern]
    steps: [{run: echo}]
  gpu:
    runs-on: [self-hosted, gpu]
    steps: [{run: echo}]
  grouped:
    runs-on: {group: big, labels: [linux]}
    steps: [{run: echo}]
  skipme:
    runs-on: [self-hosted, gpu]
    steps: [{run: echo}]
  remote:
    uses: other/repo/.github/workflows/x.yml@main
`),
		"release.yml": []byte(`on: {workflow_dispatch: {}}
jobs:
  publish:
    runs-on: [self-hosted, lantern]
    steps: [{run: echo}]
`),
	}
	gh := healthyGitHub(files)
	gh.runners = []core.GitHubRunner{{Name: "gpu-box", Status: "online", Labels: []string{"self-hosted", "gpu"}}}
	repo := testRepo("self-hosted", "lantern")
	repo.Spec.IgnoreJobs = []string{"ci.yml:skipme"}
	res := runPreflight(t, gh, repo)
	jobs := jobsByKey(res)

	require.Equal(t, v1alpha1.JobClassLantern, jobs["ci.yml:tests"].Class)
	require.Equal(t, "Unit tests", jobs["ci.yml:tests"].Name)
	require.Equal(t, "Build ${{ matrix.os }}", jobs["ci.yml:build"].Name)
	require.Equal(t, v1alpha1.JobClassElsewhere, jobs["ci.yml:gpu"].Class)
	require.Contains(t, jobs["ci.yml:gpu"].Message, "gpu-box")
	require.Equal(t, v1alpha1.JobClassElsewhere, jobs["ci.yml:grouped"].Class)
	require.Equal(t, v1alpha1.JobClassIgnored, jobs["ci.yml:skipme"].Class)
	require.Equal(t, v1alpha1.JobClassUnresolved, jobs["ci.yml:remote"].Class)
	require.Contains(t, jobs["ci.yml:remote"].Message, "other/repo")
	require.True(t, jobs["release.yml:publish"].Deploy, "release in file name")
	require.Equal(t, v1alpha1.JobClassLantern, jobs["release.yml:publish"].Class)
	require.Equal(t, []string{"pull_request", "push"}, jobs["ci.yml:tests"].Triggers)

	gh.runners[0].Status = "offline"
	res = runPreflight(t, gh, repo)
	require.Equal(t, v1alpha1.JobClassUnserved, jobsByKey(res)["ci.yml:gpu"].Class)
	require.Contains(t, jobsByKey(res)["ci.yml:gpu"].Message, "offline")
}

func TestReusableWorkflowJobsUseCalleeKey(t *testing.T) {
	files := map[string][]byte{
		"ci.yml": []byte(`on: push
jobs:
  call:
    uses: ./.github/workflows/lib.yml
`),
		"lib.yml": []byte(`on: workflow_call
jobs:
  inner:
    runs-on: [self-hosted, lantern]
    steps: [{run: echo}]
`),
	}
	res := runPreflight(t, healthyGitHub(files), testRepo("self-hosted", "lantern"))
	require.Len(t, res.Jobs, 1)
	require.Equal(t, "lib.yml:inner", res.Jobs[0].Key)
	require.Equal(t, []string{"push"}, res.Jobs[0].Triggers, "triggers come from the calling workflow")
}

func TestLabelInference(t *testing.T) {
	t.Run("billy infers its CI label set", func(t *testing.T) {
		require.Equal(t, []string{"self-hosted", "lighthouse-ci"},
			InferLabels(loadFixtures(t, "billy"), map[string]string{"STAGING_RUNNER_LABEL": "billy-staging"}))
	})
	t.Run("hosted only falls back to defaults", func(t *testing.T) {
		files := map[string][]byte{"ci.yml": []byte("on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps: [{run: echo}]\n")}
		require.Equal(t, []string{"self-hosted", "lantern"}, InferLabels(files, nil))
	})
	t.Run("most common wins, self-hosted first", func(t *testing.T) {
		files := map[string][]byte{"ci.yml": []byte(`on: push
jobs:
  a: {runs-on: [self-hosted, small], steps: [{run: echo}]}
  b: {runs-on: [big, self-hosted], steps: [{run: echo}]}
  c: {runs-on: [big, self-hosted], steps: [{run: echo}]}
  deploy: {runs-on: [self-hosted, prod], steps: [{run: echo}]}
  d: {runs-on: [self-hosted], steps: [{run: echo}]}
`)}
		require.Equal(t, []string{"self-hosted", "big"}, InferLabels(files, nil))
	})
	t.Run("preflight without spec.labels infers", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "billy"))
		res := runPreflight(t, gh, testRepo())
		require.Equal(t, []string{"self-hosted", "lighthouse-ci"}, res.Labels)
		require.Equal(t, v1alpha1.JobClassLantern, jobsByKey(res)["v2-verify.yml:verify"].Class)
	})
	t.Run("custom OurLabels disables inference", func(t *testing.T) {
		p, err := New(Options{
			GitHubFactory: func(v1alpha1.Repository, core.Credential) (core.GitHub, error) {
				return healthyGitHub(loadFixtures(t, "billy")), nil
			},
			OurLabels: func(v1alpha1.Repository) []string { return []string{"self-hosted", "x"} },
			Now:       func() time.Time { return testNow },
		}, nil)
		require.NoError(t, err)
		res := p.Run(context.Background(), testRepo(), core.Credential{Ref: "r", Type: "pat", Token: "t"})
		require.Equal(t, []string{"self-hosted", "x"}, res.Labels)
	})
	t.Run("workflows unreadable leave jobs nil", func(t *testing.T) {
		gh := healthyGitHub(nil)
		gh.filesErr = errors.New("boom")
		res := runPreflight(t, gh, testRepo())
		require.Nil(t, res.Jobs)
		require.Nil(t, res.Labels)
	})
	t.Run("no workflows is an empty list", func(t *testing.T) {
		res := runPreflight(t, healthyGitHub(map[string][]byte{}), testRepo())
		require.NotNil(t, res.Jobs)
		require.Empty(t, res.Jobs)
	})
}
