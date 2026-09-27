package controller

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/core"
)

var _ core.ConsoleControl = (*Controller)(nil)

// TokenCredentialRef is the credential a console-supplied token is stored
// under for repository name.
func TokenCredentialRef(name string) string { return name + "-token" }

// Preview runs preflight for a repository that is not stored. With
// req.Token the credential exists only in memory for this call; nothing is
// persisted and no reconciler starts.
func (c *Controller) Preview(ctx context.Context, req core.PreviewRequest) (core.PreviewResult, error) {
	ghRepo, baseURL, err := ParseRepoURL(req.URL)
	if err != nil {
		return core.PreviewResult{}, fmt.Errorf("url: %v: %w", err, core.ErrInvalid)
	}
	_, repoName, _ := strings.Cut(ghRepo, "/")
	name := SuggestName(repoName)

	var cred core.Credential
	token := strings.TrimSpace(req.Token)
	switch {
	case token != "" && req.CredentialRef != "":
		return core.PreviewResult{}, fmt.Errorf("give either token or credentialRef, not both: %w", core.ErrInvalid)
	case token != "":
		// Named like the credential Create would store, so findings that
		// suggest `lanternctl creds set` name the right ref.
		cred = core.Credential{Ref: TokenCredentialRef(name), Type: "pat", Token: token}
	case req.CredentialRef != "":
		cred, err = c.deps.Creds.Get(req.CredentialRef)
		if err != nil {
			return core.PreviewResult{}, fmt.Errorf("credential %q: %w", req.CredentialRef, err)
		}
		cred.Ref = req.CredentialRef
	default:
		return core.PreviewResult{}, fmt.Errorf("a token or credentialRef is required: %w", core.ErrInvalid)
	}

	repo := c.defaulted(v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: name},
		Spec: v1alpha1.RepositorySpec{
			GitHub: ghRepo, GitHubURL: baseURL, CredentialRef: cred.Ref,
			Labels: slices.Clone(req.Labels),
		},
	})
	if err := c.validate(repo); err != nil {
		return core.PreviewResult{}, err
	}
	if len(req.Labels) == 0 {
		repo.Spec.Labels = nil // preflight infers them from the workflows
	}

	res := c.deps.Preflight.Run(ctx, repo, cred)
	if err := ctx.Err(); err != nil {
		return core.PreviewResult{}, err
	}
	labels := res.Labels
	if len(labels) == 0 {
		labels = repo.Spec.Labels
	}
	if len(labels) == 0 {
		labels = slices.Clone(c.set.Defaults.Labels)
	}
	out := core.PreviewResult{
		GitHub:          ghRepo,
		GitHubURL:       baseURL,
		SuggestedName:   name,
		SuggestedLabels: labels,
		Repo:            res.Repo,
		Token:           res.Token,
		Conditions:      nonNil(res.Conditions),
		Findings:        nonNil(res.Findings),
		Jobs:            nonNil(res.Jobs),
	}
	return out, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

// ParseRepoURL accepts "https://github.com/o/r", "github.com/o/r",
// "git@github.com:o/r.git" or "o/r" (extra path segments such as /tree/main
// are ignored) and returns "o/r" and the server base URL.
func ParseRepoURL(s string) (ghRepo, baseURL string, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", "", fmt.Errorf("required")
	}
	host := ""
	scheme := "https"
	switch {
	case strings.Contains(s, "://"):
		u, perr := url.Parse(s)
		if perr != nil || u.Host == "" {
			return "", "", fmt.Errorf("%q is not a repository URL", s)
		}
		if u.Scheme == "http" {
			scheme = "http"
		} else if u.Scheme != "https" {
			return "", "", fmt.Errorf("%q: only http(s) URLs are supported", s)
		}
		host, s = u.Host, u.Path
	case strings.HasPrefix(s, "git@"):
		h, p, ok := strings.Cut(strings.TrimPrefix(s, "git@"), ":")
		if !ok {
			return "", "", fmt.Errorf("%q is not a repository URL", s)
		}
		host, s = h, p
	default:
		first, rest, _ := strings.Cut(s, "/")
		if strings.Contains(first, ".") {
			host, s = first, rest
		}
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '/' })
	if len(parts) < 2 {
		return "", "", fmt.Errorf("%q does not name a repository (want owner/name)", s)
	}
	ghRepo = parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
	if err := v1alpha1.ValidateGitHubRepo(ghRepo); err != nil {
		return "", "", err
	}
	switch strings.ToLower(host) {
	case "", "github.com", "www.github.com":
		baseURL = v1alpha1.DefaultGitHubURL
	default:
		baseURL = scheme + "://" + host
	}
	return ghRepo, baseURL, nil
}

// SuggestName turns a GitHub repository name into a valid metadata.name.
func SuggestName(repo string) string {
	var sb strings.Builder
	dash := false
	for _, r := range strings.ToLower(repo) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			sb.WriteRune(r)
			dash = false
		} else if !dash && sb.Len() > 0 {
			sb.WriteByte('-')
			dash = true
		}
	}
	name := strings.Trim(sb.String(), "-")
	if len(name) > v1alpha1.MaxNameLength {
		name = strings.TrimRight(name[:v1alpha1.MaxNameLength], "-")
	}
	if name == "" {
		name = "repo"
	}
	return name
}

// SetRepoToken stores token as the repository's PAT and re-runs preflight.
// It replaces the repository's credential in place, unless another
// repository shares that credential: then the token is stored as
// "<name>-token" and spec.credentialRef is pointed at it, so replacing one
// repository's token never changes another's.
func (c *Controller) SetRepoToken(ctx context.Context, name, token string) (v1alpha1.Repository, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return v1alpha1.Repository{}, fmt.Errorf("token is required: %w", core.ErrInvalid)
	}
	repo, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("repository %q: %w", name, err)
	}
	ref := repo.Spec.CredentialRef
	all, err := c.deps.Store.ListRepositories(ctx)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("listing repositories: %w", err)
	}
	for _, other := range all {
		if other.Metadata.Name != name && other.Spec.CredentialRef == ref {
			ref = TokenCredentialRef(name)
			break
		}
	}
	if err := c.SetCredential(ctx, core.Credential{Ref: ref, Type: "pat", Token: token}); err != nil {
		return v1alpha1.Repository{}, err
	}
	if ref != repo.Spec.CredentialRef {
		repo.Spec.CredentialRef = ref
		if _, err := c.Apply(ctx, repo); err != nil {
			return v1alpha1.Repository{}, err
		}
	}
	c.event(name, core.EventNormal, "TokenReplaced", "token replaced (credential %q)", ref)
	return c.Preflight(ctx, name)
}

// Suspend sets spec.suspend: running jobs finish, no new jobs are accepted.
func (c *Controller) Suspend(ctx context.Context, name string) (v1alpha1.Repository, error) {
	return c.setSuspend(ctx, name, true)
}

// Resume clears spec.suspend.
func (c *Controller) Resume(ctx context.Context, name string) (v1alpha1.Repository, error) {
	return c.setSuspend(ctx, name, false)
}

func (c *Controller) setSuspend(ctx context.Context, name string, suspend bool) (v1alpha1.Repository, error) {
	repo, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("repository %q: %w", name, err)
	}
	if repo.Spec.Suspend == suspend {
		return c.Get(ctx, name)
	}
	repo.Spec.Suspend = suspend
	return c.Apply(ctx, repo)
}

// PatchJobs replaces spec.jobs.
func (c *Controller) PatchJobs(ctx context.Context, name string, jobs v1alpha1.JobsSpec) (v1alpha1.Repository, error) {
	repo, err := c.deps.Store.GetRepository(ctx, name)
	if err != nil {
		return v1alpha1.Repository{}, fmt.Errorf("repository %q: %w", name, err)
	}
	repo.Spec.Jobs = jobs
	return c.Apply(ctx, repo)
}

// RepoRunners returns up to limit runner records of one repository, newest
// first, finished ones included. limit <= 0 returns all.
func (c *Controller) RepoRunners(ctx context.Context, name string, limit int) ([]core.RunnerRecord, error) {
	if _, err := c.deps.Store.GetRepository(ctx, name); err != nil {
		return nil, fmt.Errorf("repository %q: %w", name, err)
	}
	runners, err := c.Runners(ctx, name)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(runners, func(a, b core.RunnerRecord) int { return b.CreatedAt.Compare(a.CreatedAt) })
	if limit > 0 && len(runners) > limit {
		runners = runners[:limit]
	}
	return runners, nil
}
