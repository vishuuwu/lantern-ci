package preflight

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/github"
)

type permResult struct {
	ok       bool
	accepted string
	err      error
}

// fakeGitHub is a scripted core.GitHub.
type fakeGitHub struct {
	info       core.RepoInfo
	tok        core.TokenInfo
	probeErr   error
	perms      map[string]permResult // default: granted
	policy     core.ActionsPolicy
	policyErr  error
	files      map[string][]byte
	filesErr   error
	filesRef   string
	vars       map[string]string
	varsErr    error
	runners    []core.GitHubRunner
	runnersErr error
}

var _ core.GitHub = (*fakeGitHub)(nil)

func (f *fakeGitHub) Probe(context.Context) (core.RepoInfo, core.TokenInfo, error) {
	return f.info, f.tok, f.probeErr
}

func (f *fakeGitHub) CheckPermission(_ context.Context, perm string) (bool, string, error) {
	if r, ok := f.perms[perm]; ok {
		return r.ok, r.accepted, r.err
	}
	return true, "", nil
}

func (f *fakeGitHub) ActionsPermissions(context.Context) (core.ActionsPolicy, error) {
	return f.policy, f.policyErr
}

func (f *fakeGitHub) ListWorkflowFiles(_ context.Context, ref string) (map[string][]byte, error) {
	f.filesRef = ref
	return f.files, f.filesErr
}

func (f *fakeGitHub) ListVariables(context.Context) (map[string]string, error) {
	return f.vars, f.varsErr
}
func (f *fakeGitHub) SetVariable(context.Context, string, string) error { return nil }
func (f *fakeGitHub) DeleteVariable(context.Context, string) error      { return nil }
func (f *fakeGitHub) DispatchWorkflow(context.Context, string, string) (int64, error) {
	return 0, nil
}
func (f *fakeGitHub) ListRunners(context.Context) ([]core.GitHubRunner, error) {
	return f.runners, f.runnersErr
}
func (f *fakeGitHub) DeleteRunner(context.Context, int64) error { return nil }
func (f *fakeGitHub) GetWorkflowRun(context.Context, int64) (core.WorkflowRun, error) {
	return core.WorkflowRun{}, errors.New("not implemented")
}

var testNow = time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)

func loadFixtures(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", dir, "*.yml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	files := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		require.NoError(t, err)
		files[filepath.Base(p)] = b
	}
	return files
}

func healthyGitHub(files map[string][]byte) *fakeGitHub {
	return &fakeGitHub{
		info:   core.RepoInfo{FullName: "acme/app", Visibility: "private", Private: true, DefaultBranch: "main", Owner: "acme", OwnerIsOrg: true},
		tok:    core.TokenInfo{Kind: github.TokenFineGrainedPAT, RateRemain: 5000},
		policy: core.ActionsPolicy{Enabled: true, AllowedActions: "all", ForkApproval: forkApprovalAll},
		files:  files,
		vars:   map[string]string{},
	}
}

func testRepo(labels ...string) v1alpha1.Repository {
	return v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: "app", Generation: 3},
		Spec:     v1alpha1.RepositorySpec{GitHub: "acme/app", CredentialRef: "app-pat", Labels: labels},
	}
}

func runPreflight(t *testing.T, gh *fakeGitHub, repo v1alpha1.Repository) core.PreflightResult {
	t.Helper()
	p, err := New(Options{
		GitHubFactory: func(v1alpha1.Repository, core.Credential) (core.GitHub, error) { return gh, nil },
		Now:           func() time.Time { return testNow },
	}, nil)
	require.NoError(t, err)
	res := p.Run(context.Background(), repo, core.Credential{Ref: repo.Spec.CredentialRef, Type: "pat", Token: "github_pat_x"})
	checkInvariants(t, res)
	return res
}

// checkInvariants holds for every preflight result: conditions in order,
// every False condition explained by a finding, every finding fixable.
func checkInvariants(t *testing.T, res core.PreflightResult) {
	t.Helper()
	require.Len(t, res.Conditions, len(conditionOrder))
	for i, c := range res.Conditions {
		require.Equal(t, conditionOrder[i], c.Type)
		require.Equal(t, testNow, c.LastTransitionTime)
		require.NotEmpty(t, c.Reason)
		if c.Status == v1alpha1.ConditionFalse {
			found := false
			for _, f := range res.Findings {
				if f.Check == c.Type && f.Severity == v1alpha1.SeverityError {
					found = true
				}
			}
			require.True(t, found, "condition %s is False without an error finding", c.Type)
		}
	}
	for _, f := range res.Findings {
		require.NotEmpty(t, f.Fix, "finding %s has no fix", f.Code)
		require.NotEmpty(t, f.Code)
		require.NotEmpty(t, f.Check)
	}
}

func cond(res core.PreflightResult, typ string) v1alpha1.Condition {
	for _, c := range res.Conditions {
		if c.Type == typ {
			return c
		}
	}
	return v1alpha1.Condition{}
}

func findingsWith(res core.PreflightResult, code string) []v1alpha1.Finding {
	var out []v1alpha1.Finding
	for _, f := range res.Findings {
		if f.Code == code {
			out = append(out, f)
		}
	}
	return out
}

func statuses(res core.PreflightResult) []v1alpha1.ConditionStatus {
	out := make([]v1alpha1.ConditionStatus, len(res.Conditions))
	for i, c := range res.Conditions {
		out[i] = c.Status
	}
	return out
}

const T, F, U = v1alpha1.ConditionTrue, v1alpha1.ConditionFalse, v1alpha1.ConditionUnknown

func TestHappyPathNotetaker(t *testing.T) {
	gh := healthyGitHub(loadFixtures(t, "notetaker"))
	res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
	require.Equal(t, []v1alpha1.ConditionStatus{T, T, T, T, T}, statuses(res))
	require.Equal(t, "main", gh.filesRef)
	require.Equal(t, int64(3), res.Conditions[0].ObservedGeneration)
	require.Equal(t, "26 of 26 jobs run on Lantern", cond(res, v1alpha1.CondWorkflowsCompatible).Message)
	require.Empty(t, res.Findings)
	require.Equal(t, "acme/app", res.Repo.FullName)
}

func TestCredentialAndRepoFailuresBlockLaterChecks(t *testing.T) {
	tests := []struct {
		name      string
		err       error
		want      []v1alpha1.ConditionStatus
		code      string
		inMessage string
		inFix     string
	}{
		{"unauthorized", github.ErrUnauthorized, []v1alpha1.ConditionStatus{F, U, U, U, U}, "Unauthorized", "invalid, revoked or expired", "lanternctl creds set app-pat"},
		{"not found", github.ErrNotFound, []v1alpha1.ConditionStatus{T, F, U, U, U}, "RepoNotFound", "not granted to this token", "Repository access"},
		{"saml", &github.ErrForbidden{Message: "Resource protected by organization SAML enforcement."}, []v1alpha1.ConditionStatus{T, F, U, U, U}, "RepoForbidden", "SAML", "Configure SSO"},
		{"rate limited", &github.ErrRateLimited{Reset: testNow.Add(time.Hour)}, []v1alpha1.ConditionStatus{U, U, U, U, U}, "RateLimited", "rate limit", "Wait"},
		{"network", errors.New("dial tcp: no route to host"), []v1alpha1.ConditionStatus{U, U, U, U, U}, "ProbeFailed", "no route", "DNS"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gh := healthyGitHub(nil)
			gh.probeErr = tt.err
			res := runPreflight(t, gh, testRepo())
			require.Equal(t, tt.want, statuses(res))
			fs := findingsWith(res, tt.code)
			require.Len(t, fs, 1)
			require.Contains(t, fs[0].Message, tt.inMessage)
			require.Contains(t, fs[0].Fix, tt.inFix)
			require.Equal(t, "Blocked", res.Conditions[len(res.Conditions)-1].Reason)
		})
	}
}

func TestFactoryErrorIsInvalidCredential(t *testing.T) {
	p, err := New(Options{GitHubFactory: func(v1alpha1.Repository, core.Credential) (core.GitHub, error) {
		return nil, errors.New("parse private key: bad PEM")
	}, Now: func() time.Time { return testNow }}, nil)
	require.NoError(t, err)
	res := p.Run(context.Background(), testRepo(), core.Credential{Ref: "x", Type: "app"})
	checkInvariants(t, res)
	require.Equal(t, []v1alpha1.ConditionStatus{F, U, U, U, U}, statuses(res))
	require.Equal(t, "InvalidCredential", res.Conditions[0].Reason)

	_, err = New(Options{}, nil)
	require.Error(t, err)
}

func TestTokenExpiry(t *testing.T) {
	soon := testNow.Add(5 * 24 * time.Hour)
	gh := healthyGitHub(loadFixtures(t, "notetaker"))
	gh.tok.ExpiresAt = &soon
	res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
	c := cond(res, v1alpha1.CondCredentialValid)
	require.Equal(t, T, c.Status)
	require.Equal(t, "ExpiresSoon", c.Reason)
	require.Contains(t, c.Message, "2026-10-02")
	require.Len(t, findingsWith(res, "TokenExpiresSoon"), 1)

	later := testNow.Add(60 * 24 * time.Hour)
	gh.tok.ExpiresAt = &later
	res = runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
	require.Equal(t, "Valid", cond(res, v1alpha1.CondCredentialValid).Reason)
	require.Empty(t, findingsWith(res, "TokenExpiresSoon"))
}

func TestArchivedAndRenamed(t *testing.T) {
	gh := healthyGitHub(loadFixtures(t, "notetaker"))
	gh.info.Archived = true
	gh.info.FullName = "acme/app-renamed"
	res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
	require.Equal(t, F, cond(res, v1alpha1.CondRepoAccessible).Status)
	require.Contains(t, findingsWith(res, "RepoArchived")[0].Fix, "Unarchive")
	require.Contains(t, findingsWith(res, "RepoRenamed")[0].Fix, `"acme/app-renamed"`)
}

func TestPermissions(t *testing.T) {
	t.Run("fine-grained missing administration", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.perms = map[string]permResult{"administration:write": {ok: false, accepted: "administration:write"}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		c := cond(res, v1alpha1.CondPermissionsSufficient)
		require.Equal(t, F, c.Status)
		require.Equal(t, "missing Administration: Read and write", c.Message)
		f := findingsWith(res, "MissingPermission")
		require.Len(t, f, 1)
		require.Contains(t, f[0].Fix, `set "Administration" to "Read and write"`)
		require.Equal(t, T, cond(res, v1alpha1.CondWorkflowsCompatible).Status, "workflows only need contents")
	})
	t.Run("classic without repo scope", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.tok = core.TokenInfo{Kind: github.TokenClassicPAT, Scopes: []string{"read:org"}}
		gh.perms = map[string]permResult{"actions:read": {ok: false}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		require.Contains(t, findingsWith(res, "MissingPermission")[0].Fix, "`repo` scope")
	})
	t.Run("app", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.tok = core.TokenInfo{Kind: github.TokenApp}
		gh.perms = map[string]permResult{"administration:write": {ok: false}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		require.Contains(t, findingsWith(res, "MissingPermission")[0].Fix, "Permissions & events")
	})
	t.Run("contents missing blocks workflows", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.perms = map[string]permResult{"contents:read": {ok: false}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		require.Equal(t, F, cond(res, v1alpha1.CondPermissionsSufficient).Status)
		w := cond(res, v1alpha1.CondWorkflowsCompatible)
		require.Equal(t, U, w.Status)
		require.Equal(t, "Blocked", w.Reason)
	})
	t.Run("variables only warn", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.perms = map[string]permResult{"variables:read": {ok: false}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		require.Equal(t, T, cond(res, v1alpha1.CondPermissionsSufficient).Status)
		f := findingsWith(res, "CutoverPermission")
		require.Len(t, f, 1)
		require.Equal(t, v1alpha1.SeverityWarning, f[0].Severity)
		require.Contains(t, f[0].Fix, `"Variables" to "Read and write"`)
	})
	t.Run("check errors are unknown", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "notetaker"))
		gh.perms = map[string]permResult{"actions:read": {err: errors.New("timeout")}}
		res := runPreflight(t, gh, testRepo("self-hosted", "billy-ci"))
		require.Equal(t, U, cond(res, v1alpha1.CondPermissionsSufficient).Status)
	})
}

func TestActionsPolicy(t *testing.T) {
	policyErr := &github.ErrForbidden{Message: "Repository level self-hosted runners are disabled on this repository by the organization policy"}
	tests := []struct {
		name   string
		mutate func(gh *fakeGitHub, repo *v1alpha1.Repository)
		want   v1alpha1.ConditionStatus
		codes  []string
	}{
		{"ok", func(*fakeGitHub, *v1alpha1.Repository) {}, T, nil},
		{"actions disabled", func(gh *fakeGitHub, _ *v1alpha1.Repository) { gh.policy.Enabled = false }, F, []string{"ActionsDisabled"}},
		{"local only", func(gh *fakeGitHub, _ *v1alpha1.Repository) { gh.policy.AllowedActions = "local_only" }, T, []string{"LocalActionsOnly"}},
		{"runners disabled by org policy", func(gh *fakeGitHub, _ *v1alpha1.Repository) {
			gh.runnersErr = policyErr
			gh.perms = map[string]permResult{"administration:write": {err: policyErr}}
		}, F, []string{"RunnersDisabledByPolicy"}},
		{"public, weak approval, deny", func(gh *fakeGitHub, _ *v1alpha1.Repository) {
			gh.info.Visibility = "public"
			gh.policy.ForkApproval = "first_time_contributors"
		}, F, []string{"ForkApprovalTooWeak"}},
		{"public, weak approval, require-approval", func(gh *fakeGitHub, repo *v1alpha1.Repository) {
			gh.info.Visibility = "public"
			gh.policy.ForkApproval = "first_time_contributors_new_to_github"
			repo.Spec.ForkPolicy = v1alpha1.ForkPolicyRequireApproval
		}, F, []string{"ForkApprovalTooWeak"}},
		{"public, weak approval, allow", func(gh *fakeGitHub, repo *v1alpha1.Repository) {
			gh.info.Visibility = "public"
			gh.policy.ForkApproval = "first_time_contributors"
			repo.Spec.ForkPolicy = v1alpha1.ForkPolicyAllow
		}, T, []string{"ForkPRsRunWithoutApproval"}},
		{"private repo ignores fork approval", func(gh *fakeGitHub, _ *v1alpha1.Repository) { gh.policy.ForkApproval = "" }, T, nil},
		{"public, approval unreadable", func(gh *fakeGitHub, _ *v1alpha1.Repository) {
			gh.info.Visibility = "public"
			gh.policy.ForkApproval = ""
			gh.policy.Unknown = []string{github.PolicyFieldForkApproval}
		}, U, []string{"ActionsSettingsUnreadable"}},
		{"settings unreadable", func(gh *fakeGitHub, _ *v1alpha1.Repository) {
			gh.policy = core.ActionsPolicy{Unknown: []string{github.PolicyFieldActions}}
		}, U, []string{"ActionsSettingsUnreadable"}},
		{"api error", func(gh *fakeGitHub, _ *v1alpha1.Repository) { gh.policyErr = errors.New("boom") }, U, []string{"ActionsSettingsUnreadable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gh := healthyGitHub(loadFixtures(t, "notetaker"))
			repo := testRepo("self-hosted", "billy-ci")
			tt.mutate(gh, &repo)
			res := runPreflight(t, gh, repo)
			require.Equal(t, tt.want, cond(res, v1alpha1.CondActionsPolicyOK).Status)
			var codes []string
			for _, f := range res.Findings {
				if f.Check == v1alpha1.CondActionsPolicyOK {
					codes = append(codes, f.Code)
				}
			}
			require.Equal(t, tt.codes, codes)
		})
	}
}

func TestBillyWorkflows(t *testing.T) {
	gh := healthyGitHub(loadFixtures(t, "billy"))
	gh.vars = map[string]string{"STAGING_RUNNER_LABEL": "billy-staging"}
	gh.runners = []core.GitHubRunner{{ID: 1, Name: "lhos-ci-runner-1", Status: "online", Labels: []string{"self-hosted", "Linux", "X64", "lighthouse-ci"}}}
	repo := testRepo("self-hosted", "lighthouse-ci")
	res := runPreflight(t, gh, repo)

	// A deploy job with no runner is a warning about the repo's deploy
	// setup (Lantern never runs deploys), so it doesn't fail the check.
	w := cond(res, v1alpha1.CondWorkflowsCompatible)
	require.Equal(t, T, w.Status)

	require.Empty(t, findingsWith(res, "NoRunnerForLabels"))
	staging := findingsWith(res, "DeployRunnerMissing")
	require.Len(t, staging, 1)
	require.Equal(t, v1alpha1.SeverityWarning, staging[0].Severity)
	require.Contains(t, staging[0].Fix, "Runners registered to another repository can't serve it")
	require.Equal(t, "deploy-staging.yml:20 job deploy", staging[0].Location)
	require.Contains(t, staging[0].Message, "[self-hosted, billy-staging]")
	require.Contains(t, staging[0].Message, "24h")
	require.Contains(t, staging[0].Fix, `"deploy-staging.yml:deploy"`)

	hosted := findingsWith(res, "HostedLabel")
	require.Len(t, hosted, 2)
	require.Equal(t, "merge-gate.yml:27 job up-to-date", hosted[0].Location)
	require.Equal(t, v1alpha1.SeverityWarning, hosted[0].Severity)
	require.Contains(t, hosted[0].Fix, "vars.LANTERN_RUNNER")
	require.Contains(t, hosted[0].Fix, "lanternctl cutover app")

	prod := findingsWith(res, "UnresolvedRunsOn")
	require.Len(t, prod, 1)
	require.Contains(t, prod[0].Message, "vars.PROD_RUNNER_LABEL")
	require.Contains(t, prod[0].Message, "organization or environment variable")

	// The shadowing old fleet is pointed out.
	require.Len(t, findingsWith(res, "CompetingRunners"), 1)

	// Deploy jobs are intentionally served elsewhere.
	repo.Spec.IgnoreJobs = []string{"deploy-staging.yml:deploy", "deploy-prod.yml:*"}
	res = runPreflight(t, gh, repo)
	w = cond(res, v1alpha1.CondWorkflowsCompatible)
	require.Equal(t, T, w.Status)
	require.Equal(t, "2 of 4 jobs run on Lantern", w.Message)
}

func TestLighthouseOSWorkflows(t *testing.T) {
	gh := healthyGitHub(loadFixtures(t, "lighthouseos"))
	gh.runners = []core.GitHubRunner{
		{Name: "prod-deployer", Status: "online", Labels: []string{"self-hosted", "lighthouse-prod"}},
		{Name: "staging-deployer", Status: "offline", Labels: []string{"self-hosted", "lighthouse-staging"}},
		{Name: "lnt-lighthouseos-0a1b2c3d", Status: "online", Labels: []string{"self-hosted", "lighthouse-ci"}},
	}
	res := runPreflight(t, gh, testRepo("self-hosted", "lighthouse-ci"))
	require.Equal(t, T, cond(res, v1alpha1.CondWorkflowsCompatible).Status)
	require.Equal(t, "deploy-prod.yml:39 job deploy", findingsWith(res, "ServedElsewhere")[0].Location)
	require.Equal(t, "deploy-staging.yml:29 job deploy", findingsWith(res, "RunnerOffline")[0].Location)
	require.Len(t, findingsWith(res, "HostedLabel"), 1)
	require.Empty(t, findingsWith(res, "CompetingRunners"), "Lantern's own runners do not compete")
}

func TestWorkflowConditionEdgeCases(t *testing.T) {
	t.Run("no workflows", func(t *testing.T) {
		gh := healthyGitHub(map[string][]byte{})
		res := runPreflight(t, gh, testRepo())
		require.Equal(t, "NoWorkflows", cond(res, v1alpha1.CondWorkflowsCompatible).Reason)
	})
	t.Run("no job lands on lantern", func(t *testing.T) {
		gh := healthyGitHub(map[string][]byte{"ci.yml": []byte("on: push\njobs:\n  a:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n")})
		res := runPreflight(t, gh, testRepo())
		c := cond(res, v1alpha1.CondWorkflowsCompatible)
		require.Equal(t, F, c.Status)
		require.Equal(t, "NoJobsOnLantern", c.Reason)
		require.Contains(t, findingsWith(res, "NoJobsOnLantern")[0].Message, "[self-hosted, lantern]")
	})
	t.Run("fetch error", func(t *testing.T) {
		gh := healthyGitHub(nil)
		gh.filesErr = errors.New("boom")
		res := runPreflight(t, gh, testRepo())
		require.Equal(t, "FetchFailed", cond(res, v1alpha1.CondWorkflowsCompatible).Reason)
	})
	t.Run("syntax error", func(t *testing.T) {
		gh := healthyGitHub(map[string][]byte{
			"ci.yml":     []byte("on: push\njobs:\n  a:\n    runs-on: [self-hosted, lantern]\n    steps:\n      - run: echo\n"),
			"broken.yml": []byte("on: push\njobs:\n  b:\n    runs-on: [self-hosted, lantern]\n    stepz:\n      - run: echo\n"),
		})
		res := runPreflight(t, gh, testRepo())
		require.Equal(t, F, cond(res, v1alpha1.CondWorkflowsCompatible).Status)
		f := findingsWith(res, "WorkflowSyntax")
		require.NotEmpty(t, f)
		require.True(t, strings.HasPrefix(f[0].Location, "broken.yml:"), f[0].Location)
	})
	t.Run("runners and variables unreadable", func(t *testing.T) {
		gh := healthyGitHub(loadFixtures(t, "billy"))
		gh.runnersErr = &github.ErrForbidden{Message: "Resource not accessible by personal access token"}
		gh.varsErr = &github.ErrForbidden{Message: "Resource not accessible by personal access token"}
		res := runPreflight(t, gh, testRepo("self-hosted", "lighthouse-ci"))
		require.Equal(t, T, cond(res, v1alpha1.CondWorkflowsCompatible).Status)
		unresolved := findingsWith(res, "UnresolvedRunsOn")
		require.Len(t, unresolved, 2)
		require.Contains(t, unresolved[0].Message, "could not be read")
	})
}

// diagGitHub adds the optional 404-diagnosis probes to the fake.
type diagGitHub struct {
	*fakeGitHub
	login, ownerType string
	repos            []string
}

func (g diagGitHub) Identity(context.Context, string) (string, string) { return g.login, g.ownerType }
func (g diagGitHub) AccessibleRepos(context.Context, int) ([]string, error) {
	return g.repos, nil
}

func TestNotFoundIsDiagnosedFromWhatTheTokenSees(t *testing.T) {
	run := func(g diagGitHub) v1alpha1.Finding {
		t.Helper()
		gh := healthyGitHub(nil)
		gh.probeErr = github.ErrNotFound
		g.fakeGitHub = gh
		p, err := New(Options{
			GitHubFactory: func(v1alpha1.Repository, core.Credential) (core.GitHub, error) { return g, nil },
			Now:           func() time.Time { return testNow },
		}, nil)
		require.NoError(t, err)
		res := p.Run(context.Background(), testRepo(), core.Credential{Ref: "app-pat", Type: "pat", Token: "github_pat_x"})
		checkInvariants(t, res)
		fs := findingsWith(res, res.Findings[0].Code)
		require.Len(t, fs, 1)
		return fs[0]
	}
	tests := []struct {
		name          string
		g             diagGitHub
		code, msg, fx string
	}{
		{"collaborator on personal repo", diagGitHub{login: "bishal", ownerType: "User"},
			"PersonalRepoNotOwner", "belongs to bishal, but acme/app is acme's personal account", "Sign in as acme"},
		{"repo not selected", diagGitHub{login: "acme", ownerType: "User", repos: []string{"acme/other", "acme/web"}},
			"RepoNotSelected", "can see acme/other, acme/web, but not acme/app", "add acme/app"},
		{"no repos at all", diagGitHub{login: "acme", ownerType: "User"},
			"RepoNotSelected", "can't see any repositories", "Only select repositories"},
		{"wrong resource owner", diagGitHub{login: "acme", ownerType: "Organization", repos: []string{"FastCodeAI/Billy"}},
			"WrongResourceOwner", "only covers repositories owned by FastCodeAI, not acme", "Resource owner set to acme"},
		{"listed but 404", diagGitHub{login: "acme", ownerType: "User", repos: []string{"acme/App"}},
			"RepoNotFound", "lists acme/App among its repositories", "spelling"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := run(tt.g)
			require.Equal(t, tt.code, f.Code)
			require.Contains(t, f.Message, tt.msg)
			require.Contains(t, f.Fix, tt.fx)
		})
	}
}

func TestGroupJobFindings(t *testing.T) {
	msg := "needs [self-hosted, billy-ci], which no registered runner provides, so it will queue for up to 24h and then fail"
	var in []v1alpha1.Finding
	for _, j := range []string{"ci.yml:34 job changes", "ci.yml:63 job lint", "ci.yml:95 job typecheck", "ci.yml:118 job secret-scan", "ci.yml:134 job tests", "ci.yml:202 job symlinks"} {
		in = append(in, v1alpha1.Finding{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondWorkflowsCompatible, Code: "NoRunnerForLabels", Location: j,
			Message: msg, Fix: `Register a runner with these labels, add billy-ci to spec.labels if Lantern should run it, or add "ci.yml:lint" to spec.ignoreJobs if it is served elsewhere.`})
	}
	other := v1alpha1.Finding{Severity: v1alpha1.SeverityWarning, Code: "HostedLabel", Location: "merge-gate.yml:3 job up-to-date", Message: "stays on GitHub-hosted"}
	out := groupJobFindings(append(in, other))

	require.Len(t, out, 2)
	require.Equal(t, "6 jobs need [self-hosted, billy-ci], which no registered runner provides, so they will queue for up to 24h and then fail", out[0].Message)
	require.Equal(t, "ci.yml:34 job changes, ci.yml:63 job lint, ci.yml:95 job typecheck, ci.yml:118 job secret-scan and 2 more", out[0].Location)
	require.Contains(t, out[0].Fix, "add these jobs to spec.ignoreJobs")
	require.Equal(t, other, out[1])
}
