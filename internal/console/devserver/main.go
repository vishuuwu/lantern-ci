//go:build devserver

// Command devserver is a mock of the console API (docs/console/CONTRACT.md)
// for frontend work. It serves internal/console/web from disk, so edits show
// up on reload, and answers every /api route from in-memory fixtures built
// from the three real repositories in internal/preflight/testdata.
//
//	go run -tags devserver ./internal/console/devserver -addr 127.0.0.1:9481
//
// Sign in with the key "lk_dev". A token starting with "bad" fails
// verification in the wizard.
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/console"
	"github.com/fastcode/lantern/internal/core"
)

const (
	devKey     = "lk_dev"
	cookieName = "lantern_session"
	cookieVal  = "dev-session"
	gib        = int64(1) << 30
)

// ---------- wire types (mirror the contract's JSON; JobInfo/JobsSpec may not exist in Go yet) ----------

type jobInfo struct {
	Key      string   `json:"key"`
	Workflow string   `json:"workflow"`
	JobID    string   `json:"jobID"`
	Name     string   `json:"name"`
	RunsOn   []string `json:"runsOn"`
	Class    string   `json:"class"`
	Deploy   bool     `json:"deploy"`
	Triggers []string `json:"triggers"`
	Message  string   `json:"message"`
	Fix      string   `json:"fix,omitempty"`
	Snippet  string   `json:"snippet,omitempty"`
}

type jobsSpec struct {
	NewJobs string   `json:"newJobs,omitempty"`
	Run     []string `json:"run,omitempty"`
	Known   []string `json:"known,omitempty"`
}

type repoSpec struct {
	v1alpha1.RepositorySpec
	Jobs jobsSpec `json:"jobs,omitempty"`
}

type repoStatus struct {
	v1alpha1.RepositoryStatus
	Jobs    []jobInfo `json:"jobs,omitempty"`
	NewJobs []string  `json:"newJobs,omitempty"`
}

type repository struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   v1alpha1.ObjectMeta `json:"metadata"`
	Spec       repoSpec            `json:"spec"`
	Status     repoStatus          `json:"status,omitempty"`
}

type previewResp struct {
	GitHub          string               `json:"github"`
	SuggestedName   string               `json:"suggestedName"`
	SuggestedLabels []string             `json:"suggestedLabels"`
	Repo            core.RepoInfo        `json:"repo"`
	Token           core.TokenInfo       `json:"token"`
	Conditions      []v1alpha1.Condition `json:"conditions"`
	Findings        []v1alpha1.Finding   `json:"findings"`
	Jobs            []jobInfo            `json:"jobs"`
}

// ---------- fixture workflows ----------

type jobDef struct {
	id, name string
	runsOn   []string
	deploy   bool
	note     string
}

type workflowDef struct {
	file     string
	triggers []string
	jobs     []jobDef
}

var sh = []string{"self-hosted"}

func on(labels ...string) []string { return append(append([]string{}, sh...), labels...) }

var fixtures = map[string][]workflowDef{
	"lighthouse-notetaker": {
		{"ci-fleet.yml", []string{"push", "pull_request"}, []jobDef{
			{"workflows", "Every workflow job runs on the fleet behind the fork guard", on("billy-ci"), false, ""},
			{"scripts", "CI fleet — shellcheck and bats", on("billy-ci"), false, ""},
			{"environment", "CI fleet — a job container gives workflows what they rely on", on("billy-ci"), false, ""},
		}},
		{"ci.yml", []string{"push", "pull_request"}, []jobDef{
			{"changes", "Which areas this change touches", on("billy-ci"), false, ""},
			{"lint", "Lint + format", on("billy-ci"), false, ""},
			{"typecheck", "Mypy", on("billy-ci"), false, ""},
			{"secret-scan", "Gitleaks", on("billy-ci"), false, ""},
			{"tests", "Tests", on("billy-ci"), false, "pytest with Postgres service"},
			{"symlinks-stay-inside", "No symlink points outside the repository", on("billy-ci"), false, ""},
			{"meeting-bot-service", "Meeting bot — control plane", on("billy-ci"), false, ""},
			{"meeting-bot-patchers", "Meeting bot — patcher suite", on("billy-ci"), false, ""},
			{"meeting-bot-dashboard", "Meeting bot — pool dashboard renders and its image serves", on("billy-ci"), false, ""},
			{"meeting-bot-image", "Meeting bot — control-plane image honours the lock and starts", on("billy-ci"), false, ""},
			{"meeting-bot-diariser", "Meeting bot — diarisation job service (CPU path)", on("billy-ci"), false, ""},
			{"meeting-bot-diariser-image", "Meeting bot — diariser CPU image builds", on("billy-ci"), false, ""},
		}},
		{"security-scan.yml", []string{"push", "pull_request", "schedule"}, []jobDef{
			{"changes", "Which areas this change touches", on("billy-ci"), false, ""},
			{"sast", "Semgrep (SAST)", on("billy-ci"), false, ""},
			{"container-scan", "Trivy (postgres image)", on("billy-ci"), false, ""},
			{"fs-scan", "Trivy (fs)", on("billy-ci"), false, ""},
			{"licenses", "License inventory", on("billy-ci"), false, ""},
			{"sbom", "SBOM (CycloneDX)", on("billy-ci"), false, ""},
			{"service-image-scan", "Trivy (meeting-bot control plane)", on("billy-ci"), false, ""},
			{"suppression-expiry", "Accepted CVEs are still in date", on("billy-ci"), false, ""},
			{"gate", "Security gate", on("billy-ci"), false, ""},
		}},
	},
	"billy": {
		{"v2-verify.yml", []string{"pull_request", "push"}, []jobDef{{"verify", "", on("lighthouse-ci"), false, "lint, typecheck, tests, web build"}}},
		{"migration-integrity.yml", []string{"pull_request", "push"}, []jobDef{{"migration-integrity", "", on("lighthouse-ci"), false, ""}}},
		{"merge-gate.yml", []string{"pull_request"}, []jobDef{{"up-to-date", "", []string{"ubuntu-latest"}, false, ""}}},
		{"onboarding-tui-tests.yml", []string{"pull_request"}, []jobDef{{"unit-tests", "", []string{"ubuntu-latest"}, false, "Go tests, fine where it is."}}},
		{"deploy-staging.yml", []string{"push"}, []jobDef{{"deploy", "", on("billy-staging"), true, ""}}},
		{"deploy-prod.yml", []string{"push", "workflow_dispatch"}, []jobDef{{"deploy", "", on("${{ vars.PROD_RUNNER_LABEL }}"), true, ""}}},
	},
	"lighthouseos": {
		{"v2-verify.yml", []string{"pull_request", "push"}, []jobDef{{"verify", "", on("lighthouse-ci"), false, "lint, typecheck, tests, web build"}}},
		{"migration-integrity.yml", []string{"pull_request", "push"}, []jobDef{{"migration-integrity", "", on("lighthouse-ci"), false, ""}}},
		{"diarise-pytest.yml", []string{"pull_request", "push"}, []jobDef{{"pytest", "", on("lighthouse-ci"), false, ""}}},
		{"claude-review.yml", []string{"pull_request"}, []jobDef{{"review", "", on("lighthouse-ci"), false, ""}}},
		{"merge-gate.yml", []string{"pull_request"}, []jobDef{{"up-to-date", "", []string{"ubuntu-latest"}, false, ""}}},
		{"deploy-staging.yml", []string{"push"}, []jobDef{{"deploy", "", on("lighthouse-staging"), true, ""}}},
		{"deploy-prod.yml", []string{"push", "workflow_dispatch"}, []jobDef{{"deploy", "", on("lighthouse-prod"), true, ""}}},
	},
	"generic": {
		{"ci.yml", []string{"push", "pull_request"}, []jobDef{
			{"build", "Build", on("lantern"), false, ""},
			{"test", "Test", on("lantern"), false, ""},
			{"lint", "Lint", []string{"ubuntu-latest"}, false, ""},
		}},
		{"release.yml", []string{"push"}, []jobDef{{"release", "Release", []string{"ubuntu-latest"}, true, ""}}},
	},
}

// Labels served by runners registered elsewhere on GitHub.
var elsewhereLabels = map[string]string{"lighthouse-prod": "lighthouse-prod-01", "lighthouse-staging": "lighthouse-staging-01"}

var hostedRe = regexp.MustCompile(`^(ubuntu|windows|macos)-`)
var exprRe = regexp.MustCompile(`\$\{\{\s*([^}]+?)\s*\}\}`)

func classify(wf workflowDef, j jobDef, labels []string) jobInfo {
	ji := jobInfo{
		Key: wf.file + ":" + j.id, Workflow: wf.file, JobID: j.id, Name: j.name,
		RunsOn: j.runsOn, Deploy: j.deploy, Triggers: wf.triggers,
	}
	have := map[string]bool{}
	for _, l := range labels {
		have[l] = true
	}
	raw := strings.Join(j.runsOn, ", ")
	switch {
	case exprRe.MatchString(raw):
		v := exprRe.FindStringSubmatch(raw)[1]
		ji.Class = "unresolved"
		ji.Message = fmt.Sprintf("Label comes from `%s`, which isn't set on the repo.", v)
		ji.Fix = fmt.Sprintf("Set the repository variable `%s` on GitHub, then run the checks again.", strings.TrimPrefix(v, "vars."))
	case len(j.runsOn) == 1 && hostedRe.MatchString(j.runsOn[0]):
		ji.Class = "hosted"
		ji.Message = "runs on GitHub's machines today."
		ji.Snippet = fmt.Sprintf("- runs-on: %s\n+ runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '\"%s\"') }}", j.runsOn[0], j.runsOn[0])
	default:
		all := true
		missing := ""
		for _, l := range j.runsOn {
			if !have[l] {
				all = false
				if l != "self-hosted" {
					missing = l
				}
			}
		}
		switch {
		case all:
			ji.Class = "lantern"
			ji.Message = j.note
		case elsewhereLabels[missing] != "":
			ji.Class = "elsewhere"
			ji.Message = fmt.Sprintf("Served today by runner `%s` with label `%s`.", elsewhereLabels[missing], missing)
		default:
			ji.Class = "unserved"
			ji.Message = fmt.Sprintf("Needs label `%s`, which no runner has, so today it waits 24 h and fails.", missing)
		}
	}
	if j.note != "" && ji.Class != "lantern" && ji.Class != "unresolved" {
		ji.Message = j.note
	}
	return ji
}

func jobsFor(key string, labels []string) []jobInfo {
	wfs, ok := fixtures[key]
	if !ok {
		wfs = fixtures["generic"]
	}
	var out []jobInfo
	for _, wf := range wfs {
		for _, j := range wf.jobs {
			out = append(out, classify(wf, j, labels))
		}
	}
	return out
}

func inferLabels(key string) []string {
	wfs, ok := fixtures[key]
	if !ok {
		wfs = fixtures["generic"]
	}
	count := map[string]int{}
	best, bestN := "", 0
	for _, wf := range wfs {
		for _, j := range wf.jobs {
			if len(j.runsOn) < 2 || j.runsOn[0] != "self-hosted" || j.deploy || exprRe.MatchString(strings.Join(j.runsOn, ",")) {
				continue
			}
			k := strings.Join(j.runsOn, ",")
			count[k]++
			if count[k] > bestN {
				best, bestN = k, count[k]
			}
		}
	}
	if best == "" {
		return []string{"self-hosted", "lantern"}
	}
	return strings.Split(best, ",")
}

func lanternKeys(jobs []jobInfo) []string {
	var out []string
	for _, j := range jobs {
		if j.Class == "lantern" {
			out = append(out, j.Key)
		}
	}
	return out
}

// ---------- server state ----------

type server struct {
	mu       sync.Mutex
	web      string
	repos    map[string]*repository
	creds    map[string]bool
	runners  []core.RunnerRecord
	events   []core.Event
	status   core.SystemStatus
	previews map[string][]jobInfo // github → last preview jobs
	// runs is per-repository workflow-run metadata, keyed by run id:
	// RunnerRecord.WorkflowRunID -> core.WorkflowRun, exactly what
	// Controller.WorkflowRuns would resolve for real.
	runs map[string]map[int64]core.WorkflowRun
}

func ptr[T any](v T) *T { return &v }

func cond(t string, s v1alpha1.ConditionStatus, reason, msg string, at time.Time) v1alpha1.Condition {
	return v1alpha1.Condition{Type: t, Status: s, Reason: reason, Message: msg, LastTransitionTime: at}
}

func okConds(at time.Time, workflows int, full bool) []v1alpha1.Condition {
	c := []v1alpha1.Condition{
		cond(v1alpha1.CondCredentialValid, "True", "TokenValid", "Token accepted.", at),
		cond(v1alpha1.CondRepoAccessible, "True", "Accessible", "Repository reachable.", at),
		cond(v1alpha1.CondPermissionsSufficient, "True", "Granted", "Administration read and write, Actions read, Contents read.", at),
		cond(v1alpha1.CondActionsPolicyOK, "True", "Allowed", "Organisation policy permits repository-level runners, and pull requests from forks need approval.", at),
		cond(v1alpha1.CondWorkflowsCompatible, "True", "Compatible", fmt.Sprintf("Read %d workflow files from `.github/workflows`.", workflows), at),
	}
	if full {
		c = append(c,
			cond(v1alpha1.CondRunnerRegistered, "True", "Registered", "Scale set registered with GitHub.", at),
			cond(v1alpha1.CondCanaryPassed, "True", "JobCompleted", "First job on Lantern ran to a verdict.", at),
			cond(v1alpha1.CondHealthy, "True", "BreakerClosed", "No infrastructure failures.", at),
			cond(v1alpha1.CondReady, "True", "Ready", "Accepting jobs.", at))
	}
	return c
}

var cutoverFinding = v1alpha1.Finding{
	Severity: v1alpha1.SeverityWarning, Check: v1alpha1.CondPermissionsSufficient, Code: "CutoverPermission",
	Message: "Variables · read and write is missing. Only needed to move GitHub-hosted jobs onto Lantern.",
	Fix:     "on GitHub, edit the token › Repository permissions › Variables › Read and write.",
}

func newServer(web string) *server {
	now := time.Now()
	s := &server{web: web, repos: map[string]*repository{}, creds: map[string]bool{}, previews: map[string][]jobInfo{}}
	mk := func(name, gh, ref string, labels []string, key string) *repository {
		jobs := jobsFor(key, labels)
		r := &repository{APIVersion: v1alpha1.APIVersion, Kind: v1alpha1.KindRepo,
			Metadata: v1alpha1.ObjectMeta{Name: name, Generation: 3, CreationTimestamp: ptr(now.Add(-30 * 24 * time.Hour))},
			Spec: repoSpec{RepositorySpec: v1alpha1.RepositorySpec{GitHub: gh, CredentialRef: ref, Labels: labels, Profile: "default"},
				Jobs: jobsSpec{NewJobs: "auto"}},
		}
		r.Status.Jobs = jobs
		r.Status.LastPreflight = ptr(now.Add(-47 * time.Minute))
		s.repos[name] = r
		s.creds[ref] = true
		return r
	}

	nt := mk("lighthouse-notetaker", "stencilman/lighthouse-notetaker", "lighthouse-notetaker-token", on("billy-ci"), "lighthouse-notetaker")
	keys := lanternKeys(nt.Status.Jobs)
	// Everything was ticked at onboarding except the two slow supply-chain jobs;
	// meeting-bot-diariser-image was added to ci.yml later (shows "New").
	for _, k := range keys {
		if k == "security-scan.yml:licenses" || k == "security-scan.yml:sbom" {
			continue
		}
		if k != "ci.yml:meeting-bot-diariser-image" {
			nt.Spec.Jobs.Run = append(nt.Spec.Jobs.Run, k)
		}
	}
	for _, k := range keys {
		if k != "ci.yml:meeting-bot-diariser-image" {
			nt.Spec.Jobs.Known = append(nt.Spec.Jobs.Known, k)
		}
	}
	nt.Status.NewJobs = []string{"ci.yml:meeting-bot-diariser-image"}
	nt.Status.Phase = v1alpha1.PhaseReady
	nt.Status.Conditions = okConds(now.Add(-47*time.Minute), 3, true)
	nt.Status.RunningJobs = 3
	nt.Status.LastJobAt = ptr(now.Add(-2 * time.Minute))
	nt.Status.TokenExpiresAt = ptr(now.Add(81*24*time.Hour + time.Hour))
	nt.Spec.Cache.MaxBytes = "40Gi"

	b := mk("billy", "FastCodeAI/Billy", "billy-token", on("lighthouse-ci"), "billy")
	b.Spec.Jobs.Run = lanternKeys(b.Status.Jobs)
	b.Spec.Jobs.Known = lanternKeys(b.Status.Jobs)
	b.Spec.IgnoreJobs = []string{"deploy-staging.yml:deploy", "deploy-prod.yml:deploy"}
	b.Status.Phase = v1alpha1.PhaseBlocked
	b.Status.Conditions = okConds(now.Add(-12*time.Minute), 6, false)
	b.Status.Conditions[3] = cond(v1alpha1.CondActionsPolicyOK, "False", "ForkApprovalTooWeak", "Pull requests from first-time contributors run without approval.", now.Add(-12*time.Minute))
	b.Status.Findings = []v1alpha1.Finding{
		{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondActionsPolicyOK, Code: "ForkApprovalTooWeak", Location: "FastCodeAI/Billy",
			Message: "Fork pull requests from returning contributors run without a maintainer's approval.",
			Fix:     "Settings → Actions → General → \"Approval for running fork pull request workflows from contributors\" → select \"Require approval for all external contributors\". Or set spec.forkPolicy: allow to accept the risk."},
		cutoverFinding,
		{Severity: v1alpha1.SeverityWarning, Check: v1alpha1.CondCredentialValid, Code: "TokenExpiresSoon", Message: "The token expires in 6 days.", Fix: "Create a new token and replace it under Settings › Access tokens."},
	}
	b.Status.RunningJobs = 1
	b.Status.PendingJobs = 1
	b.Status.LastJobAt = ptr(now.Add(-9 * time.Minute))
	b.Status.TokenExpiresAt = ptr(now.Add(6*24*time.Hour + time.Hour))

	lo := mk("lighthouseos", "stencilman/lighthouseOS", "lighthouseos-app", on("lighthouse-ci"), "lighthouseos")
	lo.Spec.IgnoreJobs = []string{"deploy-staging.yml:deploy", "deploy-prod.yml:deploy"}
	lo.Status.Phase = v1alpha1.PhasePending
	lo.Status.Conditions = okConds(now.Add(-time.Minute), 7, false)[:2]
	lo.Status.Conditions = append(lo.Status.Conditions,
		cond(v1alpha1.CondPermissionsSufficient, "Unknown", "Checking", "Checking permissions…", now),
		cond(v1alpha1.CondRunnerRegistered, "Unknown", "Waiting", "Registers after the checks pass.", now))
	s.creds["ci-shared-token"] = true

	// runners
	mkRun := func(id, repo, job, wf, state string, created, started, finished time.Duration, code *int, infra bool, reason string) {
		r := core.RunnerRecord{ID: id, RepoName: repo, State: state, JobName: job, TicketMem: 2 * gib,
			CreatedAt: now.Add(-created), Infra: infra, Reason: reason, ExitCode: code}
		if wf != "" {
			r.WorkflowRef = s.repos[repo].Spec.GitHub + "/.github/workflows/" + wf + "@refs/heads/main"
		}
		if started > 0 {
			r.StartedAt = ptr(now.Add(-started))
		}
		if finished > 0 {
			r.FinishedAt = ptr(now.Add(-finished))
		}
		if state == "busy" || state == "idle" || state == "starting" {
			r.ContainerID = strings.Repeat(id[len(id)-4:], 4)
		}
		s.runners = append(s.runners, r)
	}
	zero, one, sixtyFive := 0, 1, 65
	m, sec := time.Minute, time.Second
	mkRun("lnt-notetaker-a0c6e912", "lighthouse-notetaker", "Meeting bot — control plane", "ci.yml", "busy", 3*m, 3*m-178*sec, 0, nil, false, "")
	mkRun("lnt-notetaker-5b1f22c0", "lighthouse-notetaker", "Semgrep (SAST)", "security-scan.yml", "busy", 90*sec, 86*sec, 0, nil, false, "")
	mkRun("lnt-notetaker-e41d9a07", "lighthouse-notetaker", "", "", "idle", 20*sec, 0, 0, nil, false, "")
	mkRun("lnt-notetaker-7c1e04aa", "lighthouse-notetaker", "Tests", "ci.yml", "done", 9*m, 9*m-4*sec, 2*m+48*sec, &zero, false, "")
	mkRun("lnt-notetaker-19b2d3f0", "lighthouse-notetaker", "Mypy", "ci.yml", "done", 12*m, 12*m-3*sec, 10*m+17*sec, &zero, false, "")
	mkRun("lnt-notetaker-55e1b7c3", "lighthouse-notetaker", "Trivy (fs)", "security-scan.yml", "failed", 20*m, 20*m-5*sec, 17*m+52*sec, &one, false, "exit code 1")
	mkRun("lnt-notetaker-0d9a4be1", "lighthouse-notetaker", "Gitleaks", "ci.yml", "done", 25*m, 25*m-4*sec, 24*m+18*sec, &zero, false, "")
	mkRun("lnt-billy-3fa2c1d0", "billy", "verify", "v2-verify.yml", "busy", 6*m, 6*m-11*sec, 0, nil, false, "")
	mkRun("lnt-billy-81c0e5aa", "billy", "", "", "failed", 40*m, 0, 39*m, &sixtyFive, true, "dockerd failed to start within 60s")
	mkRun("lnt-lighthouseos-ddfc698b", "lighthouseos", "", "", "failed", 5*m, 0, 3*m, &sixtyFive, true,
		"starting container: Error response from daemon: failed to create task for container: failed to create shim task: OCI runtime create failed: failed to pre-register with sysbox-fs: rpc error: code = Internal desc = Initialization error for container-id 4b81e8e47538b2374e1c664eba07070743e9147d4827bfabfeff620e885ee84c: unknown")
	mkRun("lnt-lighthouseos-7a02c4e9", "lighthouseos", "", "", "failed", 8*m, 0, 7*m, &sixtyFive, true, "starting container: OCI runtime create failed")
	mkRun("lnt-billy-2d7f0b11", "billy", "migration-integrity", "migration-integrity.yml", "done", 55*m, 55*m-6*sec, 49*m, &zero, false, "")
	mkRun("lnt-notetaker-9f0a3b21", "lighthouse-notetaker", "SBOM (CycloneDX)", "security-scan.yml", "done", 45*m, 45*m-8*sec, 42*m, &zero, false, "")
	// GitHub's verdicts. Mypy failed its checks although the runner exited
	// cleanly; the infra failure never got a job, so it has none.
	for id, res := range map[string]string{
		"lnt-notetaker-7c1e04aa": "succeeded", "lnt-notetaker-19b2d3f0": "failed",
		"lnt-notetaker-55e1b7c3": "failed", "lnt-notetaker-0d9a4be1": "canceled",
		"lnt-billy-2d7f0b11": "skipped", "lnt-notetaker-9f0a3b21": "succeeded",
	} {
		for i := range s.runners {
			if s.runners[i].ID == id {
				s.runners[i].JobResult = res
			}
		}
	}

	// Workflow-run ids, and the PR/commit/run metadata they resolve to: see
	// docs/console/CONTRACT.md's "Runs tab grouping". lighthouse-notetaker
	// exercises a PR with two commits (the newer one superseding the
	// older's CI run) plus a scheduled run with no ref change; billy
	// exercises a plain push to main. lnt-billy-81c0e5aa and lighthouseos's
	// runners never got a job, so they are left with run id 0 on purpose:
	// the console's flat "not yet linked to a run" fallback.
	for id, runID := range map[string]int64{
		"lnt-notetaker-a0c6e912": 9001, "lnt-notetaker-5b1f22c0": 9002,
		"lnt-notetaker-7c1e04aa": 9003, "lnt-notetaker-19b2d3f0": 9003, "lnt-notetaker-0d9a4be1": 9003,
		"lnt-notetaker-55e1b7c3": 9004,
		"lnt-notetaker-9f0a3b21": 9005,
		"lnt-billy-3fa2c1d0":     9101,
		"lnt-billy-2d7f0b11":     9102,
	} {
		for i := range s.runners {
			if s.runners[i].ID == id {
				s.runners[i].WorkflowRunID = runID
			}
		}
	}
	notetakerGH := s.repos["lighthouse-notetaker"].Spec.GitHub
	billyGH := s.repos["billy"].Spec.GitHub
	s.runs = map[string]map[int64]core.WorkflowRun{
		"lighthouse-notetaker": {
			9001: {RunID: 9001, HeadSHA: "f1e2d3c4b5a6978877665544332211009988776", HeadBranch: "fix-meeting-bot-flake",
				PRNumber: 128, PRTitle: "Fix flaky meeting-bot test", PRURL: "https://github.com/" + notetakerGH + "/pull/128",
				Event: "pull_request", CommitMessage: "Retry the control-plane health check instead of asserting on the first poll",
				DisplayTitle: "Fix flaky meeting-bot test", HTMLURL: "https://github.com/" + notetakerGH + "/actions/runs/9001",
				Status: "in_progress"},
			9002: {RunID: 9002, HeadSHA: "f1e2d3c4b5a6978877665544332211009988776", HeadBranch: "fix-meeting-bot-flake",
				PRNumber: 128, PRTitle: "Fix flaky meeting-bot test", PRURL: "https://github.com/" + notetakerGH + "/pull/128",
				Event: "pull_request", CommitMessage: "Retry the control-plane health check instead of asserting on the first poll",
				DisplayTitle: "Fix flaky meeting-bot test", HTMLURL: "https://github.com/" + notetakerGH + "/actions/runs/9002",
				Status: "in_progress"},
			9003: {RunID: 9003, HeadSHA: "a9b8c7d6e5f4039281726354453627180990011", HeadBranch: "fix-meeting-bot-flake",
				PRNumber: 128, PRTitle: "Fix flaky meeting-bot test", PRURL: "https://github.com/" + notetakerGH + "/pull/128",
				Event: "pull_request", CommitMessage: "Fix flaky meeting-bot test",
				DisplayTitle: "Fix flaky meeting-bot test", HTMLURL: "https://github.com/" + notetakerGH + "/actions/runs/9003",
				Status: "completed", Conclusion: "failure"},
			9004: {RunID: 9004, HeadSHA: "a9b8c7d6e5f4039281726354453627180990011", HeadBranch: "fix-meeting-bot-flake",
				PRNumber: 128, PRTitle: "Fix flaky meeting-bot test", PRURL: "https://github.com/" + notetakerGH + "/pull/128",
				Event: "pull_request", CommitMessage: "Fix flaky meeting-bot test",
				DisplayTitle: "Fix flaky meeting-bot test", HTMLURL: "https://github.com/" + notetakerGH + "/actions/runs/9004",
				Status: "completed", Conclusion: "failure"},
			9005: {RunID: 9005, HeadSHA: "deadbeefcafebabe00112233445566778899aabb", HeadBranch: "main",
				Event: "schedule", CommitMessage: "Merge pull request #127 from stencilman/update-deps",
				DisplayTitle: "security-scan.yml nightly", HTMLURL: "https://github.com/" + notetakerGH + "/actions/runs/9005",
				Status: "completed", Conclusion: "success"},
		},
		"billy": {
			9101: {RunID: 9101, HeadSHA: "c0ffee1234567890abcdef1234567890abcdef12", HeadBranch: "main",
				Event: "push", CommitMessage: "Add migration integrity check for v2 tables",
				DisplayTitle: "Add migration integrity check for v2 tables", HTMLURL: "https://github.com/" + billyGH + "/actions/runs/9101",
				Status: "in_progress"},
			9102: {RunID: 9102, HeadSHA: "c0ffee1234567890abcdef1234567890abcdef12", HeadBranch: "main",
				Event: "push", CommitMessage: "Add migration integrity check for v2 tables",
				DisplayTitle: "Add migration integrity check for v2 tables", HTMLURL: "https://github.com/" + billyGH + "/actions/runs/9102",
				Status: "completed", Conclusion: "success"},
		},
	}

	ev := func(ago time.Duration, repo string, t core.EventType, reason, msg string) {
		s.events = append(s.events, core.Event{Time: now.Add(-ago), RepoName: repo, Type: t, Reason: reason, Message: msg})
	}
	ev(1*m, "lighthouseos", core.EventNormal, "PreflightStarted", "checks started")
	ev(2*m, "lighthouse-notetaker", core.EventNormal, "JobCompleted", "Tests passed on lnt-notetaker-7c1e04aa")
	ev(4*m, "billy", core.EventWarning, "AdmissionDenied", "verify waiting: memory budget")
	ev(12*m, "billy", core.EventWarning, "PreflightFailed", "fork pull requests run without approval")
	ev(18*m, "lighthouse-notetaker", core.EventWarning, "RunnerFailed", "Trivy (fs) runner exited with code 1")
	ev(39*m, "billy", core.EventWarning, "RunnerFailed", "runner lnt-billy-81c0e5aa failed before job-start: dockerd failed to start within 60s (exit 65)")
	ev(3*time.Hour, "lighthouse-notetaker", core.EventNormal, "CanaryPassed", "First job on Lantern passed. Canary check complete.")
	ev(3*time.Hour+29*m, "lighthouse-notetaker", core.EventNormal, "Registered", "Registered runner set billy-ci with GitHub.")
	ev(5*time.Hour, "", core.EventNormal, "Started", "lanternd 0.1.0-dev started")

	// lighthouseos: a runtime that cannot start containers. Long unbreakable
	// container IDs and error chains, repeated failures (collapsed into one
	// row by the console), a breaker, and enough history for "Show more".
	const cid = "4b81e8e47538b2374e1c664eba07070743e9147d4827bfabfeff620e885ee84c"
	sysboxErr := func(runner string) string {
		return "runner " + runner + ": starting container: start runner " + runner + ": Error response from daemon: " +
			"failed to create task for container: failed to create shim task: OCI runtime create failed: " +
			"failed to pre-register with sysbox-fs: failed to register container with sysbox-fs: " +
			"rpc error: code = Internal desc = Initialization error for container-id " + cid + ": unknown"
	}
	ev(2*m, "lighthouseos", core.EventWarning, "BreakerOpened", "3 infrastructure failures in 10m; new runners paused until "+now.Add(8*m).Format("15:04")+". Last: "+sysboxErr("lnt-lighthouseos-ddfc698b"))
	for i := 3; i <= 5; i++ { // identical, consecutive: shown once as ×3
		ev(time.Duration(i)*m, "lighthouseos", core.EventWarning, "RunnerFailed", sysboxErr("lnt-lighthouseos-ddfc698b"))
	}
	ev(6*m, "lighthouseos", core.EventNormal, "RunnerCreated", "created runner lnt-lighthouseos-ddfc698b (container "+cid+")")
	ev(7*m, "lighthouseos", core.EventWarning, "RunnerFailed", sysboxErr("lnt-lighthouseos-7a02c4e9"))
	ev(8*m, "lighthouseos", core.EventWarning, "ContainerRemoveFailed", "removing "+cid+cid[:32]+": context deadline exceeded")
	ev(9*m, "lighthouseos", core.EventNormal, "PhaseChanged", "Pending → Degraded")
	for i := 0; i < 24; i++ {
		ev(time.Duration(15+i*7)*m, "lighthouseos", core.EventNormal, "JobCompleted",
			fmt.Sprintf("job %q finished on lnt-lighthouseos-%08x in %dm %02ds", []string{"build", "unit-tests", "lint", "e2e"}[i%4], 0x1f00a3c+i*7919, 3+i%5, (i*17)%60))
	}

	s.status = core.SystemStatus{
		Version: "0.1.0-dev", StartedAt: now.Add(-5 * time.Hour), Runtime: "runc (privileged dind)",
		Host: core.HostFacts{NumCPU: 16, MemTotal: 30 * gib, OtherMemoryMin: 116 * gib / 10, CgroupV2: true, SystemdCgroup: true,
			DockerRuntimes: []string{"runc"}, DataDirFS: "ext4", KernelVersion: "6.17.0-41-generic", DataDirBytes: 180 * gib},
		Budget: core.BudgetSnapshot{MemoryBudget: 66 * gib / 10, MemoryReserved: 51 * gib / 10, Runners: 4, MaxRunners: 8,
			DiskUsedPct: 38, DiskFreeBytes: 112 * gib, InodesFreePct: 91, PSI: core.PSI{CPU: 3, Memory: 0, IO: 12},
			LastDenial: "memory budget", LastDenialAt: now.Add(-4 * time.Minute), PerRepo: map[string]int{"lighthouse-notetaker": 3, "billy": 1}},
		Breakers: map[string]core.BreakerState{"billy": {Open: false, Failures: 1, LastReason: "dockerd failed to start within 60s"}},
		Cache:    map[string]int64{"lighthouse-notetaker": 21 * gib, "billy": 6 * gib},
		Warnings: []string{"sysbox is not installed, so runners use privileged Docker-in-Docker."},
	}
	return s
}

// ---------- HTTP plumbing ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if v != nil {
		_ = json.NewEncoder(w).Encode(v)
	}
}

func writeErr(w http.ResponseWriter, code int, c, msg string) {
	writeJSON(w, code, map[string]string{"error": msg, "code": c})
}

func authed(r *http.Request) bool {
	if c, err := r.Cookie(cookieName); err == nil && c.Value == cookieVal {
		return true
	}
	return r.Header.Get("Authorization") == "Bearer "+devKey
}

func mutating(m string) bool {
	return m == http.MethodPost || m == http.MethodPut || m == http.MethodPatch || m == http.MethodDelete
}

func secHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' https://fonts.googleapis.com; font-src 'self' https://fonts.gstatic.com; img-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	secHeaders(w)
	start := time.Now()
	defer func() {
		slog.Info("req", "method", r.Method, "path", r.URL.Path, "took", time.Since(start).Round(time.Millisecond))
	}()
	if !strings.HasPrefix(r.URL.Path, "/api/") {
		s.static(w, r)
		return
	}
	if mutating(r.Method) && r.Header.Get("X-Lantern-Console") != "1" {
		writeErr(w, http.StatusForbidden, "csrf", "missing X-Lantern-Console header")
		return
	}
	if r.URL.Path == "/api/session" && r.Method == http.MethodPost {
		s.signIn(w, r)
		return
	}
	if !authed(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "sign in required")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.api(w, r)
}

func (s *server) static(w http.ResponseWriter, r *http.Request) {
	clean := path.Clean("/" + r.URL.Path)
	p := filepath.Join(s.web, filepath.FromSlash(clean))
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeFile(w, r, p)
		return
	}
	if path.Ext(clean) != "" && clean != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFile(w, r, filepath.Join(s.web, "index.html"))
}

func (s *server) signIn(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key      string `json:"key"`
		Remember bool   `json:"remember"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "body must be JSON {key, remember}")
		return
	}
	if body.Key != devKey {
		writeErr(w, http.StatusUnauthorized, "bad_key", "that key is not valid")
		return
	}
	c := &http.Cookie{Name: cookieName, Value: cookieVal, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode}
	if body.Remember {
		c.MaxAge = 7 * 24 * 3600
	}
	http.SetCookie(w, c)
	w.WriteHeader(http.StatusNoContent)
}

func limit(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || n <= 0 || n > 500 {
		return 50
	}
	return n
}

func (s *server) api(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/api")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/session" && r.Method == http.MethodDelete:
		http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		w.WriteHeader(http.StatusNoContent)
	case p == "/status" && r.Method == http.MethodGet:
		s.status.Budget.Runners = len(s.active(""))
		writeJSON(w, 200, s.status)
	case p == "/repositories" && r.Method == http.MethodGet:
		out := make([]*repository, 0, len(s.repos))
		for _, x := range s.repos {
			out = append(out, x)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Metadata.Name < out[j].Metadata.Name })
		writeJSON(w, 200, out)
	case p == "/repositories" && r.Method == http.MethodPost:
		s.upsert(w, r)
	case p == "/preview" && r.Method == http.MethodPost:
		s.preview(w, r)
	case p == "/runners" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.active(""))
	case p == "/events" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.eventsFor("", limit(r)))
	case p == "/credentials" && r.Method == http.MethodGet:
		out := []string{}
		for k := range s.creds {
			out = append(out, k)
		}
		sort.Strings(out)
		writeJSON(w, 200, out)
	case len(parts) >= 2 && parts[0] == "repositories":
		s.repoRoute(w, r, parts[1], strings.Join(parts[2:], "/"))
	default:
		writeErr(w, http.StatusNotFound, "not_found", "no route "+r.Method+" "+r.URL.Path)
	}
}

func (s *server) active(repo string) []core.RunnerRecord {
	out := []core.RunnerRecord{}
	for _, x := range s.runners {
		if (repo == "" || x.RepoName == repo) && x.State != "done" && x.State != "failed" {
			out = append(out, x)
		}
	}
	return out
}

func (s *server) eventsFor(repo string, n int) []core.Event {
	out := []core.Event{}
	for _, e := range s.events {
		if repo == "" || e.RepoName == repo {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func (s *server) event(repo string, t core.EventType, reason, msg string) {
	s.events = append(s.events, core.Event{Time: time.Now(), RepoName: repo, Type: t, Reason: reason, Message: msg})
}

func (s *server) repoRoute(w http.ResponseWriter, r *http.Request, name, rest string) {
	repo, ok := s.repos[name]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", fmt.Sprintf("repository %q not found", name))
		return
	}
	switch {
	case rest == "" && r.Method == http.MethodGet:
		writeJSON(w, 200, repo)
	case rest == "" && r.Method == http.MethodDelete:
		delete(s.repos, name)
		s.event(name, core.EventNormal, "Deleted", "repository deleted")
		w.WriteHeader(http.StatusNoContent)
	case rest == "jobs" && r.Method == http.MethodPatch:
		var js jobsSpec
		if err := json.NewDecoder(r.Body).Decode(&js); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
		if js.NewJobs != "" && js.NewJobs != "auto" && js.NewJobs != "manual" {
			writeErr(w, http.StatusBadRequest, "invalid", "newJobs must be auto or manual")
			return
		}
		repo.Spec.Jobs = js
		repo.Metadata.Generation++
		repo.Status.NewJobs = newJobs(repo)
		s.event(name, core.EventNormal, "JobsChanged", fmt.Sprintf("job selection saved: %d on Lantern", len(js.Run)))
		writeJSON(w, 200, repo)
	case rest == "token" && r.Method == http.MethodPut:
		var body struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Token == "" {
			writeErr(w, http.StatusBadRequest, "invalid", "body must be {token}")
			return
		}
		time.Sleep(600 * time.Millisecond)
		if strings.HasPrefix(body.Token, "bad") {
			writeErr(w, http.StatusBadRequest, "invalid", "GitHub rejected the token (401 Bad credentials)")
			return
		}
		ref := repo.Spec.CredentialRef
		if ref == "" {
			ref = name + "-token"
			repo.Spec.CredentialRef = ref
		}
		s.creds[ref] = true
		now := time.Now()
		for _, x := range s.repos {
			if x.Spec.CredentialRef == ref {
				x.Status.TokenExpiresAt = ptr(now.Add(90 * 24 * time.Hour))
				x.Status.LastPreflight = ptr(now)
				x.Status.Findings = without(x.Status.Findings, "TokenExpiresSoon")
			}
		}
		s.event(name, core.EventNormal, "CredentialReplaced", "token replaced; checks ran again")
		writeJSON(w, 200, repo)
	case rest == "preflight" && r.Method == http.MethodPost:
		time.Sleep(800 * time.Millisecond)
		repo.Status.LastPreflight = ptr(time.Now())
		s.event(name, core.EventNormal, "PreflightStarted", "checks ran")
		writeJSON(w, 200, repo)
	case (rest == "suspend" || rest == "resume") && r.Method == http.MethodPost:
		repo.Spec.Suspend = rest == "suspend"
		if repo.Spec.Suspend {
			repo.Status.Phase = v1alpha1.PhaseSuspended
		} else {
			repo.Status.Phase = v1alpha1.PhaseReady
		}
		s.event(name, core.EventNormal, strings.ToUpper(rest[:1])+rest[1:]+"ed", rest+"d from the console")
		writeJSON(w, 200, repo)
	case rest == "cache/purge" && r.Method == http.MethodPost:
		delete(s.status.Cache, name)
		s.event(name, core.EventNormal, "CachePurged", "warm cache cleared")
		w.WriteHeader(http.StatusNoContent)
	case rest == "runners" && r.Method == http.MethodGet:
		out := []core.RunnerRecord{}
		for _, x := range s.runners {
			if x.RepoName == name {
				out = append(out, x)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
		if n := limit(r); len(out) > n {
			out = out[:n]
		}
		writeJSON(w, 200, out)
	case rest == "runs" && r.Method == http.MethodGet:
		out := []core.RunnerRecord{}
		for _, x := range s.runners {
			if x.RepoName == name {
				out = append(out, x)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
		if n := limit(r); len(out) > n {
			out = out[:n]
		}
		writeJSON(w, 200, console.BuildRunsTree(out, s.runs[name]))
	case rest == "events" && r.Method == http.MethodGet:
		writeJSON(w, 200, s.eventsFor(name, limit(r)))
	default:
		writeErr(w, http.StatusNotFound, "not_found", "no route "+r.Method+" "+r.URL.Path)
	}
}

func without(fs []v1alpha1.Finding, code string) []v1alpha1.Finding {
	var out []v1alpha1.Finding
	for _, f := range fs {
		if f.Code != code {
			out = append(out, f)
		}
	}
	return out
}

func newJobs(r *repository) []string {
	known := map[string]bool{}
	for _, k := range r.Spec.Jobs.Known {
		known[k] = true
	}
	var out []string
	if len(known) == 0 {
		return nil
	}
	for _, k := range lanternKeys(r.Status.Jobs) {
		if !known[k] {
			out = append(out, k)
		}
	}
	return out
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	ghURLRe  = regexp.MustCompile(`^(?:https?://)?(?:www\.)?github\.com/([^/\s]+)/([^/\s?#]+?)(?:\.git)?(?:[/?#].*)?$`)
	ghPairRe = regexp.MustCompile(`^([A-Za-z0-9-]+)/([A-Za-z0-9._-]+?)(?:\.git)?$`)
	ghSSHRe  = regexp.MustCompile(`^(?:ssh://)?git@github\.com[:/]([^/\s]+)/([^/\s]+?)(?:\.git)?/?$`)
)

func parseGitHub(s string) (string, string, error) {
	s = strings.TrimSpace(s)
	if m := ghURLRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2], nil
	}
	if m := ghSSHRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2], nil
	}
	if m := ghPairRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2], nil
	}
	return "", "", errors.New("not a GitHub repository")
}

func fixtureKey(repo string) string {
	k := strings.ToLower(repo)
	if _, ok := fixtures[k]; ok {
		return k
	}
	return "generic"
}

func (s *server) preview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		URL           string   `json:"url"`
		Token         string   `json:"token"`
		CredentialRef string   `json:"credentialRef"`
		Labels        []string `json:"labels"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "body must be JSON")
		return
	}
	owner, name, err := parseGitHub(body.URL)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", fmt.Sprintf("%q is not a GitHub repository link", body.URL))
		return
	}
	if body.Token == "" && body.CredentialRef == "" {
		writeErr(w, http.StatusBadRequest, "invalid", "token or credentialRef is required")
		return
	}
	if body.CredentialRef != "" && !s.creds[body.CredentialRef] {
		writeErr(w, http.StatusBadRequest, "invalid", fmt.Sprintf("credential %q not found", body.CredentialRef))
		return
	}
	s.mu.Unlock()
	time.Sleep(900 * time.Millisecond) // feel the loading state
	s.mu.Lock()

	gh := owner + "/" + name
	key := fixtureKey(name)
	labels := body.Labels
	if len(labels) == 0 {
		labels = inferLabels(key)
	}
	now := time.Now()
	resp := previewResp{
		GitHub: gh, SuggestedName: strings.Trim(regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(strings.ToLower(name), "-"), "-"),
		SuggestedLabels: labels, Conditions: []v1alpha1.Condition{}, Findings: []v1alpha1.Finding{}, Jobs: []jobInfo{},
	}
	if strings.HasPrefix(body.Token, "bad") {
		resp.Conditions = []v1alpha1.Condition{
			cond(v1alpha1.CondCredentialValid, "False", "Unauthorized", "GitHub rejected the token (401 Bad credentials).", now),
			cond(v1alpha1.CondRepoAccessible, "Unknown", "NotChecked", "Checked once the token works.", now),
		}
		resp.Findings = []v1alpha1.Finding{{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondCredentialValid, Code: "Unauthorized",
			Message: "The token was not accepted.", Fix: "Copy the whole token (it starts with `github_pat_`), or create a new one with the guide."}}
		writeJSON(w, 200, resp)
		return
	}
	jobs := jobsFor(key, labels)
	wfCount := len(fixtures[key])
	resp.Jobs = jobs
	resp.Conditions = okConds(now, wfCount, false)
	resp.Findings = append(resp.Findings, cutoverFinding)
	resp.Repo = core.RepoInfo{FullName: gh, Private: true, Visibility: "private", DefaultBranch: "main", Owner: owner, OwnerIsOrg: owner == "FastCodeAI"}
	resp.Token = core.TokenInfo{Kind: "fine-grained-pat", ExpiresAt: ptr(now.Add(90 * 24 * time.Hour)), RateRemain: 4990}
	if body.CredentialRef != "" {
		resp.Token.ExpiresAt = ptr(now.Add(40 * 24 * time.Hour))
	}
	if len(lanternKeys(jobs)) == 0 {
		resp.Conditions[4] = cond(v1alpha1.CondWorkflowsCompatible, "False", "NoJobsOnLantern", "No job's runs-on matches the runner labels.", now)
		resp.Findings = append(resp.Findings, v1alpha1.Finding{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondWorkflowsCompatible, Code: "NoJobsOnLantern",
			Location: gh, Message: fmt.Sprintf("No job runs on [%s].", strings.Join(labels, ", ")), Fix: "Pick labels that your jobs' `runs-on` uses, or leave them empty to infer."})
	}
	s.previews[gh] = jobs
	writeJSON(w, 200, resp)
}

func (s *server) upsert(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Repository repository `json:"repository"`
		Token      string     `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "body must be {repository, token}")
		return
	}
	in := body.Repository
	name := in.Metadata.Name
	if !nameRe.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "invalid", "metadata.name must be lowercase letters, numbers and dashes")
		return
	}
	if in.Spec.GitHub == "" {
		writeErr(w, http.StatusBadRequest, "invalid", "spec.github is required")
		return
	}
	if body.Token != "" {
		ref := name + "-token"
		s.creds[ref] = true
		in.Spec.CredentialRef = ref
	}
	if in.Spec.CredentialRef == "" || !s.creds[in.Spec.CredentialRef] {
		writeErr(w, http.StatusBadRequest, "invalid", "spec.credentialRef must name a saved credential, or send a token")
		return
	}
	now := time.Now()
	existing, ok := s.repos[name]
	result := "created"
	if ok {
		result = "configured"
		if existing.Spec.GitHub != in.Spec.GitHub {
			writeErr(w, http.StatusConflict, "conflict", fmt.Sprintf("%s already exists for %s", name, existing.Spec.GitHub))
			return
		}
		in.Status = existing.Status
		in.Metadata.CreationTimestamp = existing.Metadata.CreationTimestamp
		in.Metadata.Generation = existing.Metadata.Generation + 1
	} else {
		in.Metadata.CreationTimestamp = ptr(now)
		in.Metadata.Generation = 1
		jobs := s.previews[in.Spec.GitHub]
		if jobs == nil {
			_, n, _ := parseGitHub(in.Spec.GitHub)
			jobs = jobsFor(fixtureKey(n), in.Spec.Labels)
		}
		in.Status.Jobs = jobs
		in.Status.Conditions = okConds(now, 3, false)
		in.Status.Conditions = append(in.Status.Conditions, cond(v1alpha1.CondRunnerRegistered, "True", "Registered", "Scale set registered with GitHub.", now),
			cond(v1alpha1.CondCanaryPassed, "Unknown", "Waiting", "Waiting for the first job.", now))
		in.Status.Findings = []v1alpha1.Finding{cutoverFinding}
		in.Status.LastPreflight = ptr(now)
		in.Status.TokenExpiresAt = ptr(now.Add(90 * 24 * time.Hour))
		in.Status.Phase = v1alpha1.PhaseReady
	}
	if in.APIVersion == "" {
		in.APIVersion = v1alpha1.APIVersion
	}
	if in.Kind == "" {
		in.Kind = v1alpha1.KindRepo
	}
	if in.Spec.Suspend {
		in.Status.Phase = v1alpha1.PhaseSuspended
	} else if in.Status.Phase == v1alpha1.PhaseSuspended {
		in.Status.Phase = v1alpha1.PhaseReady
	}
	in.Status.NewJobs = newJobs(&in)
	s.repos[name] = &in
	s.event(name, core.EventNormal, "Applied", "repository "+result+" from the console")
	writeJSON(w, 200, map[string]any{"result": result, "repository": &in})
}

func main() {
	addr := flag.String("addr", "127.0.0.1:9481", "listen address")
	web := flag.String("web", "internal/console/web", "directory with the console's static files")
	flag.Parse()
	if _, err := os.Stat(filepath.Join(*web, "index.html")); err != nil {
		fmt.Fprintf(os.Stderr, "devserver: %s/index.html not found; run from the repository root or pass -web: %v\n", *web, err)
		os.Exit(1)
	}
	s := newServer(*web)
	slog.Info("lantern console devserver", "url", "http://"+*addr+"/", "key", devKey)
	srv := &http.Server{Addr: *addr, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(os.Stderr, "devserver: %v\n", err)
		os.Exit(1)
	}
}
