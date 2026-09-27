// Package preflight decides whether a repository can be onboarded onto
// Lantern, and says exactly what to fix when it cannot. It evaluates the
// onboarding conditions in order (credential, repository access,
// permissions, Actions policy, workflows); a condition whose prerequisites
// failed is reported Unknown with reason "Blocked" instead of producing
// follow-on noise. Every False condition and every warning comes with a
// v1alpha1.Finding carrying a concrete fix.
//
// RunnerRegistered and CanaryPassed are owned by the controller.
package preflight

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/github"
)

const (
	// DefaultCutoverVariable is used when spec.cutover.variable is empty.
	DefaultCutoverVariable = "LANTERN_RUNNER"
	// ExpiryWarning is how far ahead a token's expiry becomes a warning.
	ExpiryWarning = 7 * 24 * time.Hour
)

// DefaultLabels are registered when spec.labels is empty.
var DefaultLabels = []string{"self-hosted", "lantern"}

// Options configures a Preflighter.
type Options struct {
	// GitHubFactory builds a client for one repository. Required; use
	// github.Factory in production.
	GitHubFactory func(repo v1alpha1.Repository, cred core.Credential) (core.GitHub, error)
	// OurLabels returns the labels Lantern registers for repo. Default:
	// spec.labels, else DefaultLabels.
	OurLabels func(repo v1alpha1.Repository) []string
	// Now defaults to time.Now.
	Now func() time.Time
}

// Preflighter implements core.Preflighter.
type Preflighter struct {
	factory   func(v1alpha1.Repository, core.Credential) (core.GitHub, error)
	ourLabels func(v1alpha1.Repository) []string
	// inferLabels is set when OurLabels is the default, so a repository
	// without spec.labels gets labels inferred from its workflows.
	inferLabels bool
	now         func() time.Time
	log         *slog.Logger
}

var _ core.Preflighter = (*Preflighter)(nil)

// New returns a Preflighter.
func New(opts Options, logger *slog.Logger) (*Preflighter, error) {
	if opts.GitHubFactory == nil {
		return nil, errors.New("preflight: GitHubFactory is required")
	}
	p := &Preflighter{factory: opts.GitHubFactory, ourLabels: opts.OurLabels, now: opts.Now, log: logger}
	if p.ourLabels == nil {
		p.inferLabels = true
		p.ourLabels = func(r v1alpha1.Repository) []string {
			if len(r.Spec.Labels) > 0 {
				return r.Spec.Labels
			}
			return DefaultLabels
		}
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.log == nil {
		p.log = slog.New(slog.DiscardHandler)
	}
	return p, nil
}

// conditionOrder lists the conditions preflight owns, in evaluation order.
var conditionOrder = []string{
	v1alpha1.CondCredentialValid,
	v1alpha1.CondRepoAccessible,
	v1alpha1.CondPermissionsSufficient,
	v1alpha1.CondActionsPolicyOK,
	v1alpha1.CondWorkflowsCompatible,
}

// run is the state of one preflight evaluation.
type run struct {
	p     *Preflighter
	repo  v1alpha1.Repository
	cred  core.Credential
	gh    core.GitHub
	now   time.Time
	log   *slog.Logger
	res   core.PreflightResult
	conds map[string]v1alpha1.Condition

	// Facts carried between checks.
	contentsReadable bool
	runnersPolicyErr error
	runnersFetched   bool
	runners          []core.GitHubRunner
	runnersErr       error
}

// listRunners fetches the repository's runners once per run.
func (r *run) listRunners(ctx context.Context) ([]core.GitHubRunner, error) {
	if !r.runnersFetched {
		r.runners, r.runnersErr = r.gh.ListRunners(ctx)
		r.runnersFetched = true
	}
	return r.runners, r.runnersErr
}

// Run evaluates every condition preflight owns. It never fails: problems
// talking to GitHub become Unknown conditions.
func (p *Preflighter) Run(ctx context.Context, repo v1alpha1.Repository, cred core.Credential) core.PreflightResult {
	r := &run{
		p:     p,
		repo:  repo,
		cred:  cred,
		now:   p.now(),
		log:   p.log.With("repo", repo.Metadata.Name),
		conds: map[string]v1alpha1.Condition{},
	}
	r.evaluate(ctx)
	for _, t := range conditionOrder {
		c, ok := r.conds[t]
		if !ok {
			c = r.condition(t, v1alpha1.ConditionUnknown, "Blocked", "not evaluated")
		}
		r.res.Conditions = append(r.res.Conditions, c)
	}
	r.log.Debug("preflight finished", "findings", len(r.res.Findings))
	return r.res
}

func (r *run) evaluate(ctx context.Context) {
	if !r.checkCredentialAndRepo(ctx) {
		return
	}
	r.checkPermissions(ctx)
	r.checkActionsPolicy(ctx)
	r.checkWorkflows(ctx)
}

func (r *run) condition(t string, s v1alpha1.ConditionStatus, reason, msg string) v1alpha1.Condition {
	return v1alpha1.Condition{
		Type:               t,
		Status:             s,
		Reason:             reason,
		Message:            msg,
		LastTransitionTime: r.now,
		ObservedGeneration: r.repo.Metadata.Generation,
	}
}

func (r *run) set(t string, s v1alpha1.ConditionStatus, reason, msg string) {
	r.conds[t] = r.condition(t, s, reason, msg)
}

// blockAfter marks every condition after t as Unknown/Blocked.
func (r *run) blockAfter(t, why string) {
	after := false
	for _, c := range conditionOrder {
		if after {
			r.set(c, v1alpha1.ConditionUnknown, "Blocked", why)
		}
		if c == t {
			after = true
		}
	}
}

func (r *run) finding(sev v1alpha1.Severity, check, code, loc, msg, fix string) {
	r.res.Findings = append(r.res.Findings, v1alpha1.Finding{
		Severity: sev, Check: check, Code: code, Location: loc, Message: msg, Fix: fix,
	})
}

// storeHint tells the user how to store a replacement credential. Fix text is
// shown both in the web console and by lanternctl, so it names both.
func (r *run) storeHint() string {
	return fmt.Sprintf("paste it in the Lantern console or run `lanternctl creds set %s`", r.cred.Ref)
}

// checkCredentialAndRepo evaluates CredentialValid and RepoAccessible. It
// reports whether later checks can run.
func (r *run) checkCredentialAndRepo(ctx context.Context) bool {
	const cc, rc = v1alpha1.CondCredentialValid, v1alpha1.CondRepoAccessible
	gh, err := r.p.factory(r.repo, r.cred)
	if err != nil {
		msg := fmt.Sprintf("credential %q cannot be used: %v", r.cred.Ref, err)
		r.set(cc, v1alpha1.ConditionFalse, "InvalidCredential", msg)
		r.finding(v1alpha1.SeverityError, cc, "InvalidCredential", "", msg,
			"Store a valid credential: "+r.storeHint()+" (a PAT needs a token; an App needs its client ID, installation ID and private key PEM).")
		r.blockAfter(cc, "credential is not valid")
		return false
	}
	r.gh = gh

	info, tok, err := gh.Probe(ctx)
	var forbidden *github.ErrForbidden
	var limited *github.ErrRateLimited
	switch {
	case err == nil:
	case errors.Is(err, github.ErrUnauthorized):
		msg := "GitHub rejected the credential (401): the token is invalid, revoked or expired"
		if r.cred.Type == "app" {
			msg = "GitHub rejected the App credential (401): wrong client ID or private key, or the installation was removed"
		}
		r.set(cc, v1alpha1.ConditionFalse, "Unauthorized", msg)
		r.finding(v1alpha1.SeverityError, cc, "Unauthorized", "", msg, "Create a new token (or App key) on GitHub, then "+r.storeHint()+".")
		r.blockAfter(cc, "credential is not valid")
		return false
	case errors.As(err, &limited):
		msg := err.Error()
		r.set(cc, v1alpha1.ConditionUnknown, "RateLimited", msg)
		r.finding(v1alpha1.SeverityWarning, cc, "RateLimited", "", msg, "Wait for the rate limit to reset; preflight retries on its next interval.")
		r.blockAfter(cc, "GitHub rate limit")
		return false
	case errors.Is(err, github.ErrNotFound):
		r.set(cc, v1alpha1.ConditionTrue, "Valid", "GitHub accepted the credential")
		msg := fmt.Sprintf("404 for %s: the repository does not exist, is not granted to this token, or the organization has not approved the token", r.repo.Spec.GitHub)
		fix, code := r.notFoundFix(), "RepoNotFound"
		if m, f, c, ok := r.diagnoseNotFound(ctx, gh); ok {
			msg, fix, code = m, f, c
		}
		r.set(rc, v1alpha1.ConditionFalse, "NotFound", msg)
		r.finding(v1alpha1.SeverityError, rc, code, r.repo.Spec.GitHub, msg, fix)
		r.blockAfter(rc, "repository is not accessible")
		return false
	case errors.As(err, &forbidden):
		r.set(cc, v1alpha1.ConditionTrue, "Valid", "GitHub accepted the credential")
		msg := fmt.Sprintf("403 for %s: %s", r.repo.Spec.GitHub, forbidden.Message)
		r.set(rc, v1alpha1.ConditionFalse, "Forbidden", msg)
		r.finding(v1alpha1.SeverityError, rc, "RepoForbidden", r.repo.Spec.GitHub, msg, r.forbiddenFix(forbidden))
		r.blockAfter(rc, "repository is not accessible")
		return false
	default:
		msg := fmt.Sprintf("could not reach GitHub: %v", err)
		r.set(cc, v1alpha1.ConditionUnknown, "ProbeFailed", msg)
		r.finding(v1alpha1.SeverityWarning, cc, "ProbeFailed", "", msg, "Check the host's network and DNS access to GitHub (and spec.githubURL); preflight retries on its next interval.")
		r.blockAfter(cc, "GitHub is unreachable")
		return false
	}
	r.res.Token, r.res.Repo = tok, info

	// CredentialValid.
	if tok.ExpiresAt != nil && tok.ExpiresAt.Sub(r.now) < ExpiryWarning {
		msg := fmt.Sprintf("token expires %s", tok.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"))
		r.set(cc, v1alpha1.ConditionTrue, "ExpiresSoon", msg)
		r.finding(v1alpha1.SeverityWarning, cc, "TokenExpiresSoon", "", msg,
			"Create a new one on GitHub, then "+r.storeHint()+". A GitHub App credential does not expire.")
	} else {
		msg := "GitHub accepted the credential (" + tok.Kind + ")"
		if tok.ExpiresAt != nil {
			msg += ", expires " + tok.ExpiresAt.UTC().Format("2006-01-02")
		}
		r.set(cc, v1alpha1.ConditionTrue, "Valid", msg)
	}

	// RepoAccessible.
	if info.FullName != "" && !strings.EqualFold(info.FullName, r.repo.Spec.GitHub) {
		r.finding(v1alpha1.SeverityWarning, rc, "RepoRenamed", r.repo.Spec.GitHub,
			fmt.Sprintf("GitHub redirected %s to %s (renamed or transferred)", r.repo.Spec.GitHub, info.FullName),
			fmt.Sprintf("Set spec.github to %q.", info.FullName))
	}
	if info.Archived {
		msg := info.FullName + " is archived, so no workflows run"
		r.set(rc, v1alpha1.ConditionFalse, "Archived", msg)
		r.finding(v1alpha1.SeverityError, rc, "RepoArchived", info.FullName, msg,
			"Unarchive it (Settings → General → Danger Zone → Unarchive this repository), or delete this Repository from Lantern.")
		return true
	}
	r.set(rc, v1alpha1.ConditionTrue, "Accessible", fmt.Sprintf("%s is accessible (%s, default branch %s)", info.FullName, info.Visibility, info.DefaultBranch))
	return true
}

// Optional GitHub client capabilities used to explain a 404; fakes may omit them.
type identityProber interface {
	Identity(ctx context.Context, owner string) (tokenLogin, ownerType string)
}
type repoLister interface {
	AccessibleRepos(ctx context.Context, limit int) ([]string, error)
}

// diagnoseNotFound turns a 404 into a specific cause by asking GitHub what
// the token can see, instead of listing every possible reason.
func (r *run) diagnoseNotFound(ctx context.Context, gh core.GitHub) (msg, fix, code string, ok bool) {
	if r.cred.Type == "app" {
		return "", "", "", false
	}
	target := r.repo.Spec.GitHub
	owner, _, _ := strings.Cut(target, "/")
	fineGrained := strings.HasPrefix(r.cred.Token, "github_pat_")
	editToken := fmt.Sprintf("On GitHub (signed in as the token's owner): Settings → Developer settings → Personal access tokens → Fine-grained tokens → open the token → Edit → Repository access → Only select repositories → add %s → Update. The change applies immediately; then run the checks again.", target)

	var login, ownerType string
	if ip, ok := gh.(identityProber); ok {
		login, ownerType = ip.Identity(ctx, owner)
	}
	if fineGrained && ownerType == "User" && login != "" && !strings.EqualFold(login, owner) {
		return fmt.Sprintf("This token belongs to %s, but %s is %s's personal account. Fine-grained tokens can only reach a personal account's private repositories when that account creates them.", login, target, owner),
			fmt.Sprintf("Sign in as %s and create the token there (resource owner %s, repository %s), or move the repository to an organization.", owner, owner, target),
			"PersonalRepoNotOwner", true
	}

	rl, ok := gh.(repoLister)
	if !ok {
		return "", "", "", false
	}
	repos, err := rl.AccessibleRepos(ctx, 200)
	if err != nil {
		return "", "", "", false
	}
	who := "This token"
	if login != "" {
		who = fmt.Sprintf("This token (owned by %s)", login)
	}
	var sameOwner, owners []string
	seen := map[string]bool{}
	for _, full := range repos {
		if strings.EqualFold(full, target) {
			return fmt.Sprintf("%s lists %s among its repositories, but GitHub returned 404 when opening it directly.", who, full),
				fmt.Sprintf("Check the spelling in spec.github (GitHub has it as %s) and run the checks again.", full), "RepoNotFound", true
		}
		o, _, _ := strings.Cut(full, "/")
		if strings.EqualFold(o, owner) {
			sameOwner = append(sameOwner, full)
		}
		if !seen[strings.ToLower(o)] {
			seen[strings.ToLower(o)] = true
			owners = append(owners, o)
		}
	}
	switch {
	case len(repos) == 0:
		return fmt.Sprintf("%s can't see any repositories, so its repository access doesn't include %s.", who, target),
			editToken, "RepoNotSelected", true
	case len(sameOwner) > 0:
		return fmt.Sprintf("%s can see %s, but not %s. %s isn't in the token's selected repositories.", who, listSome(sameOwner, 5), target, target),
			editToken, "RepoNotSelected", true
	case fineGrained:
		return fmt.Sprintf("%s only covers repositories owned by %s, not %s. A fine-grained token is tied to one resource owner, so it can't reach %s.", who, strings.Join(owners, ", "), owner, target),
			fmt.Sprintf("Create a separate token with Resource owner set to %s and %s selected, and use it for this repository.", owner, target),
			"WrongResourceOwner", true
	default:
		return fmt.Sprintf("%s can see %d repositories, none of them owned by %s, and not %s.", who, len(repos), owner, target),
			fmt.Sprintf("Use a token from an account with access to %s (a classic token needs the repo scope).", target), "RepoNotFound", true
	}
}

// listSome joins up to n names and says how many more there are.
func listSome(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:n], ", "), len(names)-n)
}

func (r *run) notFoundFix() string {
	owner, _, _ := strings.Cut(r.repo.Spec.GitHub, "/")
	switch r.cred.Type {
	case "app":
		return fmt.Sprintf("Install the GitHub App on %s and grant it this repository (%s settings → GitHub Apps → Configure → Repository access). Check spec.github for typos.", owner, owner)
	default:
		return fmt.Sprintf("For a fine-grained token, add %s under Repository access (GitHub → Settings → Developer settings → Personal access tokens → Fine-grained tokens → Edit) and make sure the resource owner is %s; if %s is an organization, an owner may need to approve the token (Organization settings → Personal access tokens → Pending requests). Check spec.github for typos.",
			r.repo.Spec.GitHub, owner, owner)
	}
}

func (r *run) forbiddenFix(e *github.ErrForbidden) string {
	owner, _, _ := strings.Cut(r.repo.Spec.GitHub, "/")
	m := strings.ToLower(e.Message)
	switch {
	case strings.Contains(m, "saml"):
		return fmt.Sprintf("Authorize the token for SAML SSO: GitHub → Settings → Developer settings → Personal access tokens → Configure SSO → Authorize for %s.", owner)
	case strings.Contains(m, "ip allow list"):
		return fmt.Sprintf("Add this host's egress IP to %s's IP allow list (Organization settings → Authentication security → IP allow list).", owner)
	case strings.Contains(m, "lifetime") || strings.Contains(m, "forbids access via a personal access token"):
		return fmt.Sprintf("%s's token policy rejects this token; create one that satisfies it (Organization settings → Personal access tokens → Settings) or use a GitHub App.", owner)
	default:
		return "Grant the credential access to the repository; GitHub said: " + e.Message
	}
}

// requiredPermissions are probed for PermissionsSufficient.
var requiredPermissions = []string{"administration:write", "actions:read", "contents:read"}

func (r *run) checkPermissions(ctx context.Context) {
	const pc = v1alpha1.CondPermissionsSufficient
	var missing, unknown []string
	for _, perm := range requiredPermissions {
		ok, accepted, err := r.gh.CheckPermission(ctx, perm)
		var forbidden *github.ErrForbidden
		switch {
		case err == nil && ok:
			if perm == "contents:read" {
				r.contentsReadable = true
			}
		case err == nil:
			missing = append(missing, perm)
			msg := fmt.Sprintf("missing %s", permDisplay(perm))
			if accepted != "" && accepted != perm {
				msg += fmt.Sprintf(" (GitHub accepts %s)", accepted)
			}
			r.finding(v1alpha1.SeverityError, pc, "MissingPermission", r.repo.Spec.GitHub, msg, r.permissionFix(perm))
		case errors.As(err, &forbidden) && forbidden.IsPolicy():
			// Handled as an Actions policy problem, not a token problem.
			r.runnersPolicyErr = err
			if perm == "contents:read" {
				r.contentsReadable = true
			}
		default:
			unknown = append(unknown, perm)
			r.log.Debug("permission check failed", "permission", perm, "err", err)
		}
	}

	// Variables are needed only for cutover/rollback.
	if ok, _, err := r.gh.CheckPermission(ctx, "variables:read"); err == nil && !ok {
		r.finding(v1alpha1.SeverityWarning, pc, "CutoverPermission", r.repo.Spec.GitHub,
			"missing Variables: Read and write, which `lanternctl cutover` and `rollback` need to toggle the repository variable",
			r.permissionFix("variables:write"))
	}

	switch {
	case len(missing) > 0:
		names := make([]string, len(missing))
		for i, m := range missing {
			names[i] = permDisplay(m)
		}
		r.set(pc, v1alpha1.ConditionFalse, "MissingPermissions", "missing "+strings.Join(names, ", "))
	case len(unknown) > 0:
		msg := "could not verify " + strings.Join(unknown, ", ")
		r.set(pc, v1alpha1.ConditionUnknown, "CheckFailed", msg)
		r.finding(v1alpha1.SeverityWarning, pc, "PermissionCheckFailed", r.repo.Spec.GitHub, msg, "Check GitHub connectivity; preflight retries on its next interval.")
	default:
		r.set(pc, v1alpha1.ConditionTrue, "Sufficient", "credential has "+strings.Join(requiredPermissions, ", "))
	}
}

// permDisplay renders "administration:write" as GitHub's UI does.
func permDisplay(perm string) string {
	name, level, _ := strings.Cut(perm, ":")
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	switch level {
	case "write":
		level = "Read and write"
	case "read":
		level = "Read-only"
	}
	return name + ": " + level
}

func (r *run) permissionFix(perm string) string {
	name, level, _ := strings.Cut(permDisplay(perm), ": ")
	switch r.res.Token.Kind {
	case github.TokenFineGrainedPAT:
		return fmt.Sprintf("Edit the token (GitHub → Settings → Developer settings → Personal access tokens → Fine-grained tokens → Edit) and under Repository permissions set %q to %q.", name, level)
	case github.TokenClassicPAT:
		if !hasScope(r.res.Token.Scopes, "repo") {
			return "Regenerate the classic token with the `repo` scope (GitHub → Settings → Developer settings → Personal access tokens (classic)), then " + r.storeHint() + "."
		}
		if strings.HasPrefix(perm, "administration") {
			return fmt.Sprintf("The token's owner needs the Admin role on %s (repository Settings → Collaborators and teams); or use a GitHub App.", r.repo.Spec.GitHub)
		}
		return fmt.Sprintf("The token's owner needs access to %s with %s.", r.repo.Spec.GitHub, permDisplay(perm))
	case github.TokenApp:
		return fmt.Sprintf("In the GitHub App's settings (Permissions & events → Repository permissions) set %q to %q, then accept the new permissions on the installation (owner settings → GitHub Apps → Configure).", name, level)
	default:
		return fmt.Sprintf("Grant the credential %s on %s.", permDisplay(perm), r.repo.Spec.GitHub)
	}
}

func hasScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

const forkApprovalAll = "all_external_contributors"

const forkApprovalFix = "Settings → Actions → General → \"Approval for running fork pull request workflows from contributors\" → select \"Require approval for all external contributors\"."

func (r *run) checkActionsPolicy(ctx context.Context) {
	const ac = v1alpha1.CondActionsPolicyOK
	loc := r.repo.Spec.GitHub
	var failed, unknown []string

	pol, err := r.gh.ActionsPermissions(ctx)
	if err != nil {
		msg := fmt.Sprintf("could not read Actions settings: %v", err)
		r.set(ac, v1alpha1.ConditionUnknown, "CheckFailed", msg)
		r.finding(v1alpha1.SeverityWarning, ac, "ActionsSettingsUnreadable", loc, msg, "Check GitHub connectivity; preflight retries on its next interval.")
		return
	}
	unreadable := map[string]bool{}
	for _, f := range pol.Unknown {
		unreadable[f] = true
	}

	if _, lerr := r.listRunners(ctx); lerr != nil {
		var forbidden *github.ErrForbidden
		if errors.As(lerr, &forbidden) && forbidden.IsPolicy() {
			r.runnersPolicyErr = lerr
		}
	}
	if r.runnersPolicyErr != nil {
		failed = append(failed, "RunnersDisabledByPolicy")
		owner, _, _ := strings.Cut(r.repo.Spec.GitHub, "/")
		r.finding(v1alpha1.SeverityError, ac, "RunnersDisabledByPolicy", loc,
			"an organization or enterprise policy disables repository-level self-hosted runners: "+r.runnersPolicyErr.Error(),
			fmt.Sprintf("Ask an owner of %s to allow them (Organization settings → Actions → Runners → \"Allow repository-level self-hosted runners\", for all or selected repositories including this one).", owner))
	}

	if unreadable[github.PolicyFieldActions] {
		unknown = append(unknown, "Actions permissions")
	} else {
		if !pol.Enabled {
			failed = append(failed, "ActionsDisabled")
			r.finding(v1alpha1.SeverityError, ac, "ActionsDisabled", loc, "GitHub Actions is disabled for this repository",
				"Enable it: Settings → Actions → General → Actions permissions → \"Allow all actions and reusable workflows\" (or a narrower option other than \"Disable actions\").")
		}
		if pol.AllowedActions == "local_only" {
			r.finding(v1alpha1.SeverityWarning, ac, "LocalActionsOnly", loc,
				"only actions defined in this repository may run, so workflows using e.g. actions/checkout fail regardless of runner",
				"If that is unintended: Settings → Actions → General → Actions permissions → \"Allow all actions and reusable workflows\" or \"Allow … and select non-… actions\".")
		}
	}

	r.checkForkPolicy(pol, unreadable, &failed, &unknown)

	if len(unknown) > 0 {
		r.finding(v1alpha1.SeverityWarning, ac, "ActionsSettingsUnreadable", loc,
			"could not read "+strings.Join(unknown, ", "),
			r.permissionFix("administration:read"))
	}
	switch {
	case len(failed) > 0:
		r.set(ac, v1alpha1.ConditionFalse, failed[0], "Actions policy blocks Lantern: "+strings.Join(failed, ", "))
	case len(unknown) > 0:
		r.set(ac, v1alpha1.ConditionUnknown, "Unreadable", "could not read "+strings.Join(unknown, ", "))
	default:
		r.set(ac, v1alpha1.ConditionTrue, "OK", "Actions enabled, repository runners allowed, fork policy satisfied")
	}
}

// checkForkPolicy compares spec.forkPolicy with the repository's visibility
// and its fork PR approval setting. Only public repositories accept pull
// requests from arbitrary forks.
func (r *run) checkForkPolicy(pol core.ActionsPolicy, unreadable map[string]bool, failed, unknown *[]string) {
	const ac = v1alpha1.CondActionsPolicyOK
	if r.res.Repo.Visibility != "public" {
		return
	}
	policy := r.repo.Spec.ForkPolicy
	if policy == "" {
		policy = v1alpha1.ForkPolicyDeny
	}
	loc := r.repo.Spec.GitHub
	if unreadable[github.PolicyFieldForkApproval] {
		if policy != v1alpha1.ForkPolicyAllow {
			*unknown = append(*unknown, "fork pull request approval setting")
		}
		return
	}
	if pol.ForkApproval == forkApprovalAll {
		return
	}
	setting := pol.ForkApproval
	if setting == "" {
		setting = "not set"
	}
	switch policy {
	case v1alpha1.ForkPolicyAllow:
		r.finding(v1alpha1.SeverityWarning, ac, "ForkPRsRunWithoutApproval", loc,
			fmt.Sprintf("public repository: some fork pull requests run on Lantern without maintainer approval (approval setting: %s); accepted because spec.forkPolicy is allow", setting),
			"To require approval anyway: "+forkApprovalFix)
	default:
		*failed = append(*failed, "ForkApprovalTooWeak")
		r.finding(v1alpha1.SeverityError, ac, "ForkApprovalTooWeak", loc,
			fmt.Sprintf("public repository: fork pull requests from some contributors would run on Lantern without approval (approval setting: %s), which spec.forkPolicy %q forbids", setting, policy),
			forkApprovalFix+" Or set spec.forkPolicy: allow to accept the risk.")
	}
}

// labels returns the labels to check the workflows against. A repository
// without spec.labels (an onboarding preview; stored repositories are always
// defaulted) gets labels inferred from its workflows.
func (r *run) labels(files map[string][]byte, vars map[string]string) []string {
	if len(r.repo.Spec.Labels) == 0 && r.p.inferLabels {
		if files == nil {
			return append([]string(nil), DefaultLabels...)
		}
		return InferLabels(files, vars)
	}
	return r.p.ourLabels(r.repo)
}

func (r *run) checkWorkflows(ctx context.Context) {
	const wc = v1alpha1.CondWorkflowsCompatible
	if !r.contentsReadable {
		r.set(wc, v1alpha1.ConditionUnknown, "Blocked", "workflow files cannot be read without Contents: Read-only")
		return
	}
	files, err := r.gh.ListWorkflowFiles(ctx, r.res.Repo.DefaultBranch)
	if err != nil {
		msg := fmt.Sprintf("could not fetch workflow files: %v", err)
		r.set(wc, v1alpha1.ConditionUnknown, "FetchFailed", msg)
		r.finding(v1alpha1.SeverityWarning, wc, "WorkflowFetchFailed", r.repo.Spec.GitHub, msg, "Check GitHub connectivity; preflight retries on its next interval.")
		return
	}
	r.res.Jobs = []core.JobInfo{}
	if len(files) == 0 {
		r.res.Labels = r.labels(nil, nil)
		msg := fmt.Sprintf("no workflow files in .github/workflows on %s", r.res.Repo.DefaultBranch)
		r.set(wc, v1alpha1.ConditionFalse, "NoWorkflows", msg)
		r.finding(v1alpha1.SeverityError, wc, "NoWorkflows", r.repo.Spec.GitHub, msg,
			fmt.Sprintf("Add a workflow whose jobs use `runs-on: [%s]`.", strings.Join(r.res.Labels, ", ")))
		return
	}

	in := WorkflowInput{
		RepoName:        r.repo.Metadata.Name,
		RunnerGroup:     r.repo.Spec.RunnerGroup,
		CutoverVariable: r.repo.Spec.Cutover.Variable,
		IgnoreJobs:      r.repo.Spec.IgnoreJobs,
	}
	if in.CutoverVariable == "" {
		in.CutoverVariable = DefaultCutoverVariable
	}
	if runners, err := r.listRunners(ctx); err == nil {
		in.Runners, in.RunnersKnown = runners, true
	}
	if vars, err := r.gh.ListVariables(ctx); err == nil {
		in.Variables, in.VariablesKnown = vars, true
	}
	in.OurLabels = r.labels(files, in.Variables)
	r.res.Labels = in.OurLabels

	rep := AnalyzeWorkflows(files, in)
	r.res.Jobs = rep.Infos
	r.res.Findings = append(r.res.Findings, groupJobFindings(rep.Findings)...)
	total := 0
	for _, j := range rep.Jobs {
		if j.Class != JobIgnored {
			total++
		}
	}
	switch {
	case rep.Errors() > 0:
		r.set(wc, v1alpha1.ConditionFalse, "Incompatible",
			fmt.Sprintf("%d workflow problem(s) need fixing; %d of %d jobs run on Lantern", rep.Errors(), rep.LanternJobs(), total))
	case rep.LanternJobs() == 0:
		msg := fmt.Sprintf("none of %d jobs selects Lantern's labels [%s]", total, strings.Join(in.OurLabels, ", "))
		r.set(wc, v1alpha1.ConditionFalse, "NoJobsOnLantern", msg)
		r.finding(v1alpha1.SeverityError, wc, "NoJobsOnLantern", r.repo.Spec.GitHub, msg,
			fmt.Sprintf("Set spec.labels to the self-hosted labels your workflows already use, or change a job to `runs-on: ${{ fromJSON(vars.%s || '[\"ubuntu-latest\"]') }}` and run `lanternctl cutover %s`.", in.CutoverVariable, r.repo.Metadata.Name))
	default:
		r.set(wc, v1alpha1.ConditionTrue, "Compatible", fmt.Sprintf("%d of %d jobs run on Lantern", rep.LanternJobs(), total))
	}
}

// ignoreKeyRE matches the per-job part of a fix, e.g. `add "ci.yml:lint" to`.
var ignoreKeyRE = regexp.MustCompile(`add "[^"]+" to spec\.ignoreJobs`)

// groupJobFindings folds identical per-job findings (same severity, code and
// message) into one that names the jobs, so 26 jobs sharing one problem read
// as one problem, not 26. Per-job detail stays available in Jobs.
func groupJobFindings(in []v1alpha1.Finding) []v1alpha1.Finding {
	type key struct {
		sev           v1alpha1.Severity
		code, message string
	}
	groups := map[key][]v1alpha1.Finding{}
	var order []key
	for _, f := range in {
		k := key{f.Severity, f.Code, f.Message}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], f)
	}
	out := make([]v1alpha1.Finding, 0, len(order))
	for _, k := range order {
		fs := groups[k]
		// Only "needs <labels>" findings are phrased so that grouping reads
		// naturally; the rest stay per job.
		if len(fs) == 1 || !strings.HasPrefix(k.message, "needs ") {
			out = append(out, fs...)
			continue
		}
		g := fs[0]
		locs := make([]string, len(fs))
		for i, f := range fs {
			locs[i] = f.Location
		}
		g.Location = listSome(locs, 4)
		msg := "need " + strings.TrimPrefix(g.Message, "needs ")
		msg = strings.ReplaceAll(msg, ", so it ", ", so they ")
		g.Message = fmt.Sprintf("%d jobs %s", len(fs), msg)
		g.Fix = ignoreKeyRE.ReplaceAllString(g.Fix, "add these jobs to spec.ignoreJobs")
		out = append(out, g)
	}
	return out
}
