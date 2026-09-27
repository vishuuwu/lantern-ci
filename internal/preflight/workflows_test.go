package preflight

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

func analyzeOne(t *testing.T, files map[string]string, in WorkflowInput) WorkflowReport {
	t.Helper()
	b := map[string][]byte{}
	for k, v := range files {
		b[k] = []byte(v)
	}
	if in.OurLabels == nil {
		in.OurLabels = []string{"self-hosted", "lantern"}
	}
	if in.CutoverVariable == "" {
		in.CutoverVariable = "LANTERN_RUNNER"
	}
	return AnalyzeWorkflows(b, in)
}

func jobWorkflow(runsOn string, extra string) string {
	return "on: push\njobs:\n  j:\n" + extra + "    runs-on: " + runsOn + "\n    steps:\n      - run: echo\n"
}

func TestRunsOnResolution(t *testing.T) {
	tests := []struct {
		name        string
		runsOn      string
		extra       string
		vars        map[string]string
		wantClass   JobClass
		wantTargets []string
	}{
		{"string hosted", "ubuntu-latest", "", nil, JobGitHubHosted, []string{"[ubuntu-latest]"}},
		{"list ours", "[self-hosted, lantern]", "", nil, JobLantern, []string{"[self-hosted, lantern]"}},
		{"case-insensitive", "[Self-Hosted, LANTERN]", "", nil, JobLantern, []string{"[Self-Hosted, LANTERN]"}},
		{"subset of ours", "self-hosted", "", nil, JobLantern, []string{"[self-hosted]"}},
		{"other self-hosted", "[self-hosted, gpu]", "", nil, JobOtherSelfHosted, []string{"[self-hosted, gpu]"}},
		{"group object ours", "{group: default, labels: [lantern]}", "", nil, JobLantern, []string{"group default [lantern]"}},
		{"group object other", "{group: big, labels: lantern}", "", nil, JobOtherSelfHosted, []string{"group big [lantern]"}},
		{"repo variable", "[self-hosted, '${{ vars.RUNNER }}']", "", map[string]string{"RUNNER": "lantern"}, JobLantern, []string{"[self-hosted, lantern]"}},
		{"missing variable", "${{ vars.RUNNER }}", "", map[string]string{}, JobUnresolved, []string{"unresolved: vars.RUNNER"}},
		{"variable with fallback", "${{ vars.RUNNER || 'ubuntu-latest' }}", "", map[string]string{"RUNNER": "lantern"}, JobLantern, []string{"[lantern]"}},
		{"literal", "${{ 'lantern' }}", "", nil, JobLantern, []string{"[lantern]"}},
		{"fromJSON", `${{ fromJSON('["self-hosted","lantern"]') }}`, "", nil, JobLantern, []string{"[self-hosted, lantern]"}},
		{"fork conditional", "${{ github.event.pull_request.head.repo.fork && 'ubuntu-latest' || 'lantern' }}", "", nil, JobMixed, []string{"[ubuntu-latest]", "[lantern]"}},
		{"cutover pattern", `${{ fromJSON(vars.LANTERN_RUNNER || '["ubuntu-latest"]') }}`, "", nil, JobMixed, []string{"[self-hosted, lantern]", "[ubuntu-latest]"}},
		{"cutover and-or pattern", `${{ vars.LANTERN_RUNNER && fromJSON(vars.LANTERN_RUNNER) || 'ubuntu-latest' }}`, "", nil, JobMixed, []string{"[self-hosted, lantern]", "[ubuntu-latest]"}},
		{"needs output", "${{ needs.setup.outputs.runner }}", "", nil, JobUnresolved, []string{"unresolved: needs.setup.outputs.runner"}},
		{"comparison", "${{ github.ref == 'refs/heads/main' && 'lantern' || 'ubuntu-latest' }}", "", nil, JobMixed, []string{"[lantern]", "[ubuntu-latest]"}},
		{"format", "${{ format('{0}-{1}', 'ubuntu', '24.04') }}", "", nil, JobGitHubHosted, []string{"[ubuntu-24.04]"}},
		{"matrix", "${{ matrix.os }}", "    strategy:\n      matrix:\n        os: [ubuntu-latest, lantern]\n", nil, JobMixed, []string{"[ubuntu-latest]", "[lantern]"}},
		{"matrix interpolation", "[self-hosted, 'lantern-${{ matrix.size }}']", "    strategy:\n      matrix:\n        size: [small]\n", nil, JobOtherSelfHosted, []string{"[self-hosted, lantern-small]"}},
		{"matrix include exclude",
			"${{ matrix.runner }}",
			"    strategy:\n      matrix:\n        os: [linux, mac]\n        include:\n          - os: linux\n            runner: lantern\n          - os: mac\n            runner: macos-14\n          - os: windows\n            runner: windows-latest\n        exclude:\n          - os: mac\n",
			nil, JobMixed, []string{"[lantern]", "[macos-14]", "[windows-latest]"}},
		{"dynamic matrix", "${{ matrix.os }}", "    strategy:\n      matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}\n", nil, JobUnresolved, []string{"unresolved: matrix from fromJSON(needs.plan.outputs.matrix)"}},
		{"static matrix expression", "${{ matrix.os }}", "    strategy:\n      matrix: ${{ fromJSON('{\"os\":[\"lantern\"]}') }}\n", nil, JobLantern, []string{"[lantern]"}},
		{"matrix object values", "${{ matrix.cfg.runner }}", "    strategy:\n      matrix:\n        cfg:\n          - {runner: lantern}\n", nil, JobLantern, []string{"[lantern]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := analyzeOne(t, map[string]string{"ci.yml": jobWorkflow(tt.runsOn, tt.extra)},
				WorkflowInput{Variables: tt.vars, VariablesKnown: tt.vars != nil, RunnersKnown: true})
			require.Len(t, rep.Jobs, 1)
			require.Equal(t, tt.wantClass, rep.Jobs[0].Class, "%+v", rep)
			require.ElementsMatch(t, tt.wantTargets, rep.Jobs[0].Targets)
		})
	}
}

func TestReusableWorkflows(t *testing.T) {
	files := map[string]string{
		"ci.yml": `on: push
jobs:
  build:
    strategy:
      matrix:
        r: [lantern, gpu]
    uses: ./.github/workflows/build.yml
    with:
      runner: ${{ matrix.r }}
  defaults:
    uses: ./.github/workflows/build.yml
  remote:
    uses: acme/shared/.github/workflows/lint.yml@v1
  missing:
    uses: ./.github/workflows/nope.yml
  loop:
    uses: ./.github/workflows/a.yml
`,
		"build.yml": `on:
  workflow_call:
    inputs:
      runner:
        type: string
        default: self-hosted
jobs:
  compile:
    runs-on: [self-hosted, "${{ inputs.runner }}"]
    steps:
      - run: make
`,
		"a.yml": "on: workflow_call\njobs:\n  x:\n    uses: ./.github/workflows/b.yml\n",
		"b.yml": "on: workflow_call\njobs:\n  y:\n    uses: ./.github/workflows/a.yml\n",
	}
	rep := analyzeOne(t, files, WorkflowInput{RunnersKnown: true})

	byVia := map[string]JobReport{}
	for _, j := range rep.Jobs {
		byVia[j.File+" "+j.Job+" <- "+j.Via] = j
	}
	build := byVia["build.yml compile <- ci.yml:3 job build"]
	require.Equal(t, JobMixed, build.Class)
	require.ElementsMatch(t, []string{"[self-hosted, lantern]", "[self-hosted, gpu]"}, build.Targets)
	def := byVia["build.yml compile <- ci.yml:10 job defaults"]
	require.Equal(t, JobLantern, def.Class)
	require.Equal(t, JobRemote, byVia["ci.yml remote <- "].Class)
	require.Equal(t, JobUnresolved, byVia["ci.yml missing <- "].Class)

	codes := map[string]int{}
	for _, f := range rep.Findings {
		codes[f.Code]++
	}
	require.Equal(t, 1, codes["RemoteReusableWorkflow"])
	require.Equal(t, 1, codes["MissingReusableWorkflow"])
	require.Equal(t, 1, codes["ReusableWorkflowCycle"])
	require.Equal(t, 1, codes["NoRunnerForLabels"], "gpu has no runner")
	// Files only triggered by workflow_call are not analysed on their own.
	for _, j := range rep.Jobs {
		if j.File == "build.yml" {
			require.NotEmpty(t, j.Via)
		}
	}
}

func TestIgnoreJobs(t *testing.T) {
	files := map[string]string{
		"deploy.yml": jobWorkflow("[self-hosted, prod]", ""),
		"ci.yml":     "on: push\njobs:\n  a:\n    runs-on: [self-hosted, x]\n    steps: [{run: echo}]\n  B:\n    runs-on: [self-hosted, y]\n    steps: [{run: echo}]\n",
	}
	rep := analyzeOne(t, files, WorkflowInput{RunnersKnown: true, IgnoreJobs: []string{"deploy.yml:*", "ci.yml:b"}})
	classes := map[string]JobClass{}
	for _, j := range rep.Jobs {
		classes[j.File+":"+j.Job] = j.Class
	}
	require.Equal(t, map[string]JobClass{"ci.yml:a": JobOtherSelfHosted, "ci.yml:B": JobIgnored, "deploy.yml:j": JobIgnored}, classes)
	require.Len(t, rep.Findings, 1)
	require.Equal(t, v1alpha1.SeverityError, rep.Findings[0].Severity)
}

func TestServedChecks(t *testing.T) {
	files := map[string]string{"ci.yml": jobWorkflow("[self-hosted, gpu]", "")}
	tests := []struct {
		name    string
		runners []core.GitHubRunner
		known   bool
		code    string
	}{
		{"online", []core.GitHubRunner{{Name: "g1", Status: "online", Labels: []string{"self-hosted", "GPU", "linux"}}}, true, "ServedElsewhere"},
		{"offline", []core.GitHubRunner{{Name: "g1", Status: "offline", Labels: []string{"self-hosted", "gpu"}}}, true, "RunnerOffline"},
		{"nobody", []core.GitHubRunner{{Name: "c1", Status: "online", Labels: []string{"self-hosted", "cpu"}}}, true, "NoRunnerForLabels"},
		{"unknown", nil, false, "RunnersUnknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := analyzeOne(t, files, WorkflowInput{Runners: tt.runners, RunnersKnown: tt.known})
			require.Len(t, rep.Findings, 1)
			require.Equal(t, tt.code, rep.Findings[0].Code)
			if tt.code != "ServedElsewhere" {
				require.Contains(t, rep.Findings[0].Fix, "add gpu to spec.labels")
			}
		})
	}
}

func TestLintWarningsDoNotBlock(t *testing.T) {
	// An undefined job in needs: is an actionlint error but not a syntax
	// error, so it is surfaced as a warning.
	src := "on: push\njobs:\n  a:\n    needs: [ghost]\n    runs-on: [self-hosted, lantern]\n    steps:\n      - run: echo\n"
	rep := analyzeOne(t, map[string]string{"ci.yml": src}, WorkflowInput{RunnersKnown: true})
	require.Zero(t, rep.Errors())
	require.NotEmpty(t, rep.Findings)
	require.Equal(t, "WorkflowLint", rep.Findings[0].Code)
	require.Regexp(t, `^ci\.yml:\d+:\d+$`, rep.Findings[0].Location)
	require.Equal(t, 1, rep.LanternJobs())
}
