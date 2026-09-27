// Package github is Lantern's REST client for one GitHub repository. It
// implements core.GitHub (preflight probes, workflow files, repo variables,
// dispatch, runner cleanup) and builds actions/scaleset clients from stored
// credentials. Personal access tokens and GitHub Apps are supported; App
// installation tokens are minted and refreshed transparently.
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fastcode/lantern/internal/core"
)

const (
	// DefaultBaseURL is the REST API root for github.com.
	DefaultBaseURL = "https://api.github.com"
	// DefaultUserAgent identifies Lantern to GitHub.
	DefaultUserAgent = "lantern-ci"

	apiVersion       = "2022-11-28"
	maxResponseBytes = 8 << 20
	defaultRetries   = 3
	retryBaseDelay   = 500 * time.Millisecond
	retryMaxDelay    = 30 * time.Second
)

// Options configures a Client.
type Options struct {
	// BaseURL is the REST API root. Default DefaultBaseURL; use APIBaseURL to
	// derive it from a Repository's spec.githubURL.
	BaseURL string
	// Repo is "owner/name".
	Repo string
	// Credential authenticates every request.
	Credential core.Credential
	// HTTPClient defaults to a client with a 30s timeout.
	HTTPClient *http.Client
	// UserAgent defaults to DefaultUserAgent.
	UserAgent string
	// MaxRetries bounds retries of 5xx responses, transport errors and
	// secondary rate limits. Default 3; negative disables retries.
	MaxRetries int
}

// Client talks to the GitHub REST API on behalf of one repository.
type Client struct {
	baseURL    string
	owner      string
	name       string
	cred       core.Credential
	tokens     tokenSource
	httpClient *http.Client
	userAgent  string
	maxRetries int
	log        *slog.Logger

	// Test seams.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

var _ core.GitHub = (*Client)(nil)

var repoRe = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// New returns a Client for opts.Repo.
func New(opts Options, logger *slog.Logger) (*Client, error) {
	if !repoRe.MatchString(opts.Repo) {
		return nil, fmt.Errorf("github: invalid repository %q, want owner/name", opts.Repo)
	}
	base := strings.TrimRight(opts.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	if u, err := url.Parse(base); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("github: invalid base URL %q", opts.BaseURL)
	}
	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	ua := opts.UserAgent
	if ua == "" {
		ua = DefaultUserAgent
	}
	retries := opts.MaxRetries
	switch {
	case retries == 0:
		retries = defaultRetries
	case retries < 0:
		retries = 0
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	owner, name, _ := strings.Cut(opts.Repo, "/")
	c := &Client{
		baseURL:    base,
		owner:      owner,
		name:       name,
		cred:       opts.Credential,
		httpClient: hc,
		userAgent:  ua,
		maxRetries: retries,
		log:        logger.With("repo", opts.Repo),
		now:        time.Now,
		sleep:      sleepCtx,
	}
	switch opts.Credential.Type {
	case credTypePAT:
		if opts.Credential.Token == "" {
			return nil, fmt.Errorf("github: credential %q has no token", opts.Credential.Ref)
		}
		c.tokens = staticToken(opts.Credential.Token)
	case credTypeApp:
		if opts.Credential.AppClientID == "" || opts.Credential.InstallationID <= 0 {
			return nil, fmt.Errorf("github: App credential %q needs a client ID and an installation ID", opts.Credential.Ref)
		}
		src, err := newAppTokenSource(opts.Credential, base, ua, hc, func() time.Time { return c.now() })
		if err != nil {
			return nil, err
		}
		c.tokens = src
	default:
		return nil, fmt.Errorf("github: credential %q has unsupported type %q (want pat or app)", opts.Credential.Ref, opts.Credential.Type)
	}
	return c, nil
}

// String redacts the credential so a Client is safe to log.
func (c *Client) String() string {
	return fmt.Sprintf("github.Client{repo: %s/%s, base: %s, credential: %s (%s), secrets: REDACTED}",
		c.owner, c.name, c.baseURL, c.cred.Ref, c.cred.Type)
}

// GoString redacts the credential for %#v.
func (c *Client) GoString() string { return c.String() }

// APIBaseURL derives the REST API root from a Repository's spec.githubURL:
// "" and https://github.com map to https://api.github.com, GHE.com tenants
// (*.ghe.com) to https://api.<host>, and GitHub Enterprise Server to
// <url>/api/v3.
func APIBaseURL(githubURL string) (string, error) {
	if githubURL == "" {
		return DefaultBaseURL, nil
	}
	u, err := url.Parse(strings.TrimRight(githubURL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return "", fmt.Errorf("invalid GitHub URL %q, want e.g. https://github.example.com", githubURL)
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "github.com" || host == "www.github.com":
		return DefaultBaseURL, nil
	case host == "api.github.com":
		return DefaultBaseURL, nil
	case strings.HasSuffix(host, ".ghe.com"):
		if strings.HasPrefix(host, "api.") {
			return u.Scheme + "://" + u.Host, nil
		}
		return u.Scheme + "://api." + u.Host, nil
	default:
		if strings.HasSuffix(u.Path, "/api/v3") {
			return u.Scheme + "://" + u.Host + u.Path, nil
		}
		return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/") + "/api/v3", nil
	}
}

// response is a completed API call.
type response struct {
	status int
	header http.Header
	body   []byte
}

func (c *Client) repoPath(suffix string) string {
	return "/repos/" + url.PathEscape(c.owner) + "/" + url.PathEscape(c.name) + suffix
}

// do performs one API call with retries. path is relative to the base URL
// and may carry a query string; nextURL, when set, is an absolute pagination
// link that must stay on the API host. Non-2xx responses become typed errors.
func (c *Client) do(ctx context.Context, method, path string, in any) (*response, error) {
	var payload []byte
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, fmt.Errorf("encode %s %s: %w", method, path, err)
		}
		payload = b
	}
	target := path
	if !strings.HasPrefix(path, "http://") && !strings.HasPrefix(path, "https://") {
		target = c.baseURL + path
	} else if !strings.HasPrefix(path, c.baseURL+"/") {
		// Never send our token to a host a response pointed us at.
		return nil, fmt.Errorf("github: refusing to follow link %q outside %s", path, c.baseURL)
	}

	idempotent := method != http.MethodPost
	reauthed := false
	for attempt := 0; ; attempt++ {
		resp, err := c.once(ctx, method, target, payload)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var te *tokenError
			if errors.As(err, &te) {
				return nil, fmt.Errorf("github: authenticate as GitHub App: %w", te.err)
			}
			if idempotent && attempt < c.maxRetries {
				c.log.Debug("github request failed, retrying", "method", method, "path", path, "attempt", attempt+1, "err", err)
				if serr := c.sleep(ctx, backoff(attempt)); serr != nil {
					return nil, serr
				}
				continue
			}
			return nil, fmt.Errorf("github: %s %s: %w", method, path, err)
		}
		if resp.status >= 200 && resp.status < 300 {
			return resp, nil
		}

		apiErr := errorFromResponse(&http.Response{StatusCode: resp.status, Header: resp.header}, resp.body, method, path)

		// A cached App installation token may have been revoked; mint a new one once.
		if resp.status == http.StatusUnauthorized && !reauthed {
			if _, ok := c.tokens.(*appTokenSource); ok {
				reauthed = true
				c.tokens.invalidate()
				continue
			}
		}

		var rl *ErrRateLimited
		retryable := (resp.status >= 500 && idempotent) || (errors.As(apiErr, &rl) && rl.Secondary)
		if retryable && attempt < c.maxRetries {
			wait := backoff(attempt)
			if ra := retryAfter(resp.header, c.now()); ra > 0 {
				wait = min(ra, retryMaxDelay)
			}
			c.log.Debug("github request retrying", "method", method, "path", path, "status", resp.status, "wait", wait)
			if serr := c.sleep(ctx, wait); serr != nil {
				return nil, serr
			}
			continue
		}
		return resp, apiErr
	}
}

func (c *Client) once(ctx context.Context, method, target string, payload []byte) (*response, error) {
	tok, err := c.tokens.token(ctx)
	if err != nil {
		return nil, &tokenError{err}
	}
	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	setCommonHeaders(req, c.userAgent)
	req.Header.Set("Authorization", "Bearer "+tok)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	return &response{status: resp.StatusCode, header: resp.Header, body: b}, nil
}

// tokenError marks a failure to obtain a token, which is never retried here:
// the App token source already reports typed, final errors.
type tokenError struct{ err error }

func (e *tokenError) Error() string { return e.err.Error() }
func (e *tokenError) Unwrap() error { return e.err }

func (c *Client) getJSON(ctx context.Context, path string, out any) (*response, error) {
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return resp, err
	}
	if out != nil {
		if err := json.Unmarshal(resp.body, out); err != nil {
			return resp, fmt.Errorf("github: decode GET %s: %w", path, err)
		}
	}
	return resp, nil
}

func setCommonHeaders(req *http.Request, ua string) {
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", ua)
}

// errorFromResponse maps a non-2xx response to a typed error.
func errorFromResponse(resp *http.Response, body []byte, method, path string) error {
	msg := errorMessage(body)
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", method, path, ErrNotFound)
	case http.StatusForbidden, http.StatusTooManyRequests:
		if rl := rateLimitError(resp.StatusCode, resp.Header, msg); rl != nil {
			return rl
		}
		if resp.StatusCode == http.StatusForbidden {
			return &ErrForbidden{
				MissingPermission: normalizeAcceptedPermissions(resp.Header.Get("X-Accepted-GitHub-Permissions")),
				Message:           msg,
			}
		}
	}
	return &APIError{StatusCode: resp.StatusCode, Method: method, Path: path, Message: msg}
}

func errorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// rateLimitError recognises primary (remaining == 0) and secondary limits,
// following GitHub's documented signals.
func rateLimitError(status int, h http.Header, msg string) *ErrRateLimited {
	reset := time.Time{}
	if v, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil && v > 0 {
		reset = time.Unix(v, 0)
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		return &ErrRateLimited{Reset: reset}
	}
	lower := strings.ToLower(msg)
	if h.Get("Retry-After") != "" || strings.Contains(lower, "secondary rate limit") || strings.Contains(lower, "abuse") || status == http.StatusTooManyRequests {
		if ra, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
			reset = time.Now().Add(time.Duration(ra) * time.Second)
		}
		return &ErrRateLimited{Reset: reset, Secondary: true}
	}
	return nil
}

func retryAfter(h http.Header, now time.Time) time.Duration {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if h.Get("X-RateLimit-Remaining") == "0" {
		if v, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			return time.Unix(v, 0).Sub(now)
		}
	}
	return 0
}

// backoff is exponential with full jitter.
func backoff(attempt int) time.Duration {
	d := retryBaseDelay << attempt
	if d <= 0 || d > retryMaxDelay {
		d = retryMaxDelay
	}
	return time.Duration(rand.Int64N(int64(d))) + retryBaseDelay/2
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// normalizeAcceptedPermissions turns "administration=write; actions=read,contents=read"
// into "administration:write or actions:read+contents:read".
func normalizeAcceptedPermissions(h string) string {
	if strings.TrimSpace(h) == "" {
		return ""
	}
	var alts []string
	for _, alt := range strings.Split(h, ";") {
		var perms []string
		for _, p := range strings.Split(alt, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			perms = append(perms, strings.Replace(p, "=", ":", 1))
		}
		if len(perms) > 0 {
			alts = append(alts, strings.Join(perms, "+"))
		}
	}
	return strings.Join(alts, " or ")
}

var linkNextRe = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

// nextLink returns the rel="next" URL of a paginated response, or "".
func nextLink(h http.Header) string {
	for _, v := range h.Values("Link") {
		if m := linkNextRe.FindStringSubmatch(v); m != nil {
			return m[1]
		}
	}
	return ""
}
