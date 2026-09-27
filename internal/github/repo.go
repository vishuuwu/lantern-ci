package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/fastcode/lantern/internal/core"
)

// Token kinds reported in core.TokenInfo.Kind.
const (
	TokenClassicPAT     = "classic-pat"
	TokenFineGrainedPAT = "fine-grained-pat"
	TokenApp            = "app"
	TokenUnknown        = "unknown"
)

// Probe fetches repository metadata and facts about the token.
func (c *Client) Probe(ctx context.Context) (core.RepoInfo, core.TokenInfo, error) {
	var repo struct {
		FullName      string `json:"full_name"`
		Private       bool   `json:"private"`
		Visibility    string `json:"visibility"`
		DefaultBranch string `json:"default_branch"`
		Archived      bool   `json:"archived"`
		Fork          bool   `json:"fork"`
		Owner         struct {
			Login string `json:"login"`
			Type  string `json:"type"`
		} `json:"owner"`
	}
	resp, err := c.getJSON(ctx, c.repoPath(""), &repo)
	if err != nil {
		return core.RepoInfo{}, core.TokenInfo{}, err
	}
	vis := repo.Visibility
	if vis == "" {
		vis = "public"
		if repo.Private {
			vis = "private"
		}
	}
	info := core.RepoInfo{
		FullName:      repo.FullName,
		Private:       repo.Private,
		Visibility:    vis,
		DefaultBranch: repo.DefaultBranch,
		Archived:      repo.Archived,
		Fork:          repo.Fork,
		Owner:         repo.Owner.Login,
		OwnerIsOrg:    repo.Owner.Type == "Organization",
	}
	return info, c.tokenInfo(resp.header), nil
}

// tokenInfo derives token facts from the credential and response headers.
func (c *Client) tokenInfo(h http.Header) core.TokenInfo {
	ti := core.TokenInfo{Kind: c.tokenKind(h), RateRemain: -1}
	if _, ok := h["X-Oauth-Scopes"]; ok {
		for _, s := range strings.Split(h.Get("X-OAuth-Scopes"), ",") {
			if s = strings.TrimSpace(s); s != "" {
				ti.Scopes = append(ti.Scopes, s)
			}
		}
	}
	if v, err := strconv.Atoi(h.Get("X-RateLimit-Remaining")); err == nil {
		ti.RateRemain = v
	}
	if t, ok := parseTokenExpiration(h.Get("GitHub-Authentication-Token-Expiration")); ok {
		ti.ExpiresAt = &t
	}
	return ti
}

func (c *Client) tokenKind(h http.Header) string {
	if c.cred.Type == credTypeApp {
		return TokenApp
	}
	tok := c.cred.Token
	switch {
	case strings.HasPrefix(tok, "github_pat_"):
		return TokenFineGrainedPAT
	case strings.HasPrefix(tok, "ghp_"):
		return TokenClassicPAT
	case strings.HasPrefix(tok, "ghs_"):
		return TokenApp
	}
	// Only classic tokens (and OAuth tokens, which behave like them) get
	// an X-OAuth-Scopes header.
	if _, ok := h["X-Oauth-Scopes"]; ok {
		return TokenClassicPAT
	}
	return TokenUnknown
}

// parseTokenExpiration accepts the formats GitHub has used for
// GitHub-Authentication-Token-Expiration.
func parseTokenExpiration(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700", time.RFC3339} {
		if t, err := time.Parse(layout, v); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// permissionProbe is a harmless request that succeeds only when the token
// holds a permission.
type permissionProbe struct {
	method string
	path   string // relative to /repos/{owner}/{repo}
	// notFoundGranted treats 404 as granted: the endpoint was reachable and
	// merely found nothing (e.g. a repo without .github/workflows).
	notFoundGranted bool
}

// permissionProbes documents how each permission is checked:
//
//	metadata:read         GET  /repos/{r}
//	actions:read          GET  /repos/{r}/actions/workflows?per_page=1
//	administration:read   GET  /repos/{r}/actions/runners?per_page=1
//	administration:write  POST /repos/{r}/actions/runners/registration-token
//	                      (mints a registration token that is never used
//	                      and expires after one hour; nothing is registered)
//	contents:read         GET  /repos/{r}/contents/.github/workflows
//	                      (404 = directory missing, permission granted)
//	variables:read        GET  /repos/{r}/actions/variables?per_page=1
//
// variables:write and actions:write cannot be checked without changing the
// repository (writing a variable, dispatching a workflow), so they return
// ErrUnverifiable: variables:write is checked lazily at cutover and
// actions:write when a dispatch canary runs.
var permissionProbes = map[string]permissionProbe{
	"metadata:read":        {http.MethodGet, "", false},
	"actions:read":         {http.MethodGet, "/actions/workflows?per_page=1", false},
	"administration:read":  {http.MethodGet, "/actions/runners?per_page=1", false},
	"administration:write": {http.MethodPost, "/actions/runners/registration-token", false},
	"contents:read":        {http.MethodGet, "/contents/.github/workflows", true},
	"variables:read":       {http.MethodGet, "/actions/variables?per_page=1", false},
}

var unverifiablePermissions = map[string]bool{
	"variables:write": true,
	"actions:write":   true,
}

// CheckPermission reports whether the token holds perm ("name:level"). When
// it does not, the second result is the permission GitHub says it accepts
// (from X-Accepted-GitHub-Permissions) or perm itself. A 403 caused by an
// organization policy rather than a permission is returned as *ErrForbidden.
func (c *Client) CheckPermission(ctx context.Context, perm string) (bool, string, error) {
	perm = strings.ToLower(strings.TrimSpace(perm))
	if unverifiablePermissions[perm] {
		return false, "", fmt.Errorf("check %s: %w", perm, ErrUnverifiable)
	}
	probe, ok := permissionProbes[perm]
	if !ok {
		return false, "", fmt.Errorf("github: no probe for permission %q", perm)
	}
	_, err := c.do(ctx, probe.method, c.repoPath(probe.path), nil)
	if err == nil {
		return true, "", nil
	}
	var fe *ErrForbidden
	switch {
	case errors.As(err, &fe):
		if fe.IsPolicy() {
			return false, "", err
		}
		missing := fe.MissingPermission
		if missing == "" {
			missing = perm
		}
		return false, missing, nil
	case errors.Is(err, ErrNotFound) && probe.notFoundGranted:
		return true, "", nil
	}
	return false, "", err
}

// Fields reported in core.ActionsPolicy.Unknown when they could not be read.
const (
	PolicyFieldActions            = "actions-permissions"
	PolicyFieldForkApproval       = "fork-pr-contributor-approval"
	PolicyFieldWorkflowPermission = "workflow-permissions"
)

// ActionsPermissions reads the repository's Actions settings. Settings the
// token may not read (403/404) are listed in Unknown instead of failing.
func (c *Client) ActionsPermissions(ctx context.Context) (core.ActionsPolicy, error) {
	var pol core.ActionsPolicy

	var perms struct {
		Enabled            bool   `json:"enabled"`
		AllowedActions     string `json:"allowed_actions"`
		SHAPinningRequired bool   `json:"sha_pinning_required"`
	}
	if ok, err := c.optionalGet(ctx, "/actions/permissions", &perms); err != nil {
		return pol, err
	} else if ok {
		pol.Enabled = perms.Enabled
		pol.AllowedActions = perms.AllowedActions
		pol.SHAPinningRequired = perms.SHAPinningRequired
	} else {
		pol.Unknown = append(pol.Unknown, PolicyFieldActions)
	}

	var fork struct {
		ApprovalPolicy string `json:"approval_policy"`
	}
	if ok, err := c.optionalGet(ctx, "/actions/permissions/fork-pr-contributor-approval", &fork); err != nil {
		return pol, err
	} else if ok {
		pol.ForkApproval = fork.ApprovalPolicy
	} else {
		pol.Unknown = append(pol.Unknown, PolicyFieldForkApproval)
	}

	var wf struct {
		DefaultWorkflowPermissions   string `json:"default_workflow_permissions"`
		CanApprovePullRequestReviews bool   `json:"can_approve_pull_request_reviews"`
	}
	if ok, err := c.optionalGet(ctx, "/actions/permissions/workflow", &wf); err != nil {
		return pol, err
	} else if ok {
		pol.DefaultWorkflowPerms = wf.DefaultWorkflowPermissions
		pol.CanApprovePRReviews = wf.CanApprovePullRequestReviews
	} else {
		pol.Unknown = append(pol.Unknown, PolicyFieldWorkflowPermission)
	}
	return pol, nil
}

// optionalGet GETs a repo sub-resource, reporting false instead of an error
// when it is forbidden, absent, or not applicable. GitHub answers 422 for
// settings that don't apply to this repository, e.g. the fork PR approval
// setting of a private repository.
func (c *Client) optionalGet(ctx context.Context, suffix string, out any) (bool, error) {
	_, err := c.getJSON(ctx, c.repoPath(suffix), out)
	var fe *ErrForbidden
	var ae *APIError
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &fe), errors.Is(err, ErrNotFound),
		errors.As(err, &ae) && ae.StatusCode == http.StatusUnprocessableEntity:
		c.log.Debug("actions setting not readable", "path", suffix, "err", err)
		return false, nil
	default:
		return false, err
	}
}

// Identity answers who a 404 involves: the token's own login and the repo
// owner's account type ("User" or "Organization"). Preflight uses it to
// explain the personal-account restriction on fine-grained tokens. Either
// value is "" when GitHub doesn't say (e.g. App tokens have no /user).
func (c *Client) Identity(ctx context.Context, owner string) (tokenLogin, ownerType string) {
	var me struct {
		Login string `json:"login"`
	}
	if _, err := c.getJSON(ctx, "/user", &me); err == nil {
		tokenLogin = me.Login
	}
	var o struct {
		Type string `json:"type"`
	}
	if _, err := c.getJSON(ctx, "/users/"+url.PathEscape(owner), &o); err == nil {
		ownerType = o.Type
	}
	return tokenLogin, ownerType
}

// AccessibleRepos lists the repositories this token can see ("owner/name"),
// at most limit of them. For a fine-grained token that is exactly its
// repository selection (plus public repos when it has public access), which
// turns a bare 404 into "the token can see X and Y, not Z".
func (c *Client) AccessibleRepos(ctx context.Context, limit int) ([]string, error) {
	var out []string
	next := "/user/repos?per_page=100&sort=full_name"
	for next != "" && len(out) < limit {
		var page []struct {
			FullName string `json:"full_name"`
		}
		resp, err := c.getJSON(ctx, next, &page)
		if err != nil {
			return out, fmt.Errorf("list accessible repositories: %w", err)
		}
		for _, r := range page {
			if len(out) == limit {
				break
			}
			out = append(out, r.FullName)
		}
		next = nextLink(resp.header)
	}
	return out, nil
}
