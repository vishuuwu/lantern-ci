// Package client is a typed Go client for the lanternd control API served
// on a unix socket (see internal/api).
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api/wire"
	"github.com/fastcode/lantern/internal/core"
)

// DefaultSocket is where lanternd listens unless configured otherwise.
const DefaultSocket = "/run/lantern/lantern.sock"

// ErrUnavailable means the daemon could not be reached: the socket is
// missing, nobody listens on it, or it may not be opened. The underlying
// error stays in the chain (e.g. errors.Is(err, fs.ErrPermission)).
var ErrUnavailable = errors.New("lanternd is not reachable")

// APIError is a non-2xx response from the daemon. errors.Is maps its code
// onto core.ErrNotFound, core.ErrInvalid and core.ErrConflict.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    []v1alpha1.FieldError
}

func (e *APIError) Error() string { return e.Message }

// Is lets callers test API errors against the core sentinels.
func (e *APIError) Is(target error) bool {
	switch target {
	case core.ErrNotFound:
		return e.Code == wire.CodeNotFound
	case core.ErrInvalid:
		return e.Code == wire.CodeInvalid
	case core.ErrConflict:
		return e.Code == wire.CodeConflict
	}
	return false
}

// Client talks to lanternd. It is safe for concurrent use.
type Client struct {
	socket string
	hc     *http.Client
}

// New returns a client for the daemon listening on socketPath. Requests are
// bounded by their context only: preflight can legitimately take a while.
func New(socketPath string) *Client {
	var d net.Dialer
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns: 2,
	}
	return &Client{socket: socketPath, hc: &http.Client{Transport: tr}}
}

// Socket returns the socket path this client dials.
func (c *Client) Socket() string { return c.socket }

// Apply creates or updates a repository and reports what changed.
func (c *Client) Apply(ctx context.Context, r v1alpha1.Repository) (wire.ApplyResponse, error) {
	var out wire.ApplyResponse
	err := c.do(ctx, http.MethodPost, "/v1/repositories", nil, r, &out)
	return out, err
}

// List returns all repositories.
func (c *Client) List(ctx context.Context) ([]v1alpha1.Repository, error) {
	var out wire.List[v1alpha1.Repository]
	err := c.do(ctx, http.MethodGet, "/v1/repositories", nil, nil, &out)
	return out.Items, err
}

// Get returns one repository.
func (c *Client) Get(ctx context.Context, name string) (v1alpha1.Repository, error) {
	var out v1alpha1.Repository
	err := c.do(ctx, http.MethodGet, repoPath(name, ""), nil, nil, &out)
	return out, err
}

// Delete removes a repository.
func (c *Client) Delete(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, repoPath(name, ""), nil, nil, nil)
}

// Preflight re-runs the onboarding checks synchronously and returns the
// updated repository.
func (c *Client) Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) {
	var out v1alpha1.Repository
	err := c.do(ctx, http.MethodPost, repoPath(name, "/preflight"), nil, nil, &out)
	return out, err
}

// Cutover sets the repository's cutover variable so jobs target Lantern.
func (c *Client) Cutover(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, repoPath(name, "/cutover"), nil, nil, nil)
}

// Rollback deletes the cutover variable so jobs go back to GitHub.
func (c *Client) Rollback(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, repoPath(name, "/rollback"), nil, nil, nil)
}

// PurgeCache deletes the repository's warm cache leases.
func (c *Client) PurgeCache(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodPost, repoPath(name, "/cache/purge"), nil, nil, nil)
}

// Runners lists runners of one repository, or of all when name is "".
func (c *Client) Runners(ctx context.Context, name string) ([]core.RunnerRecord, error) {
	p := "/v1/runners"
	if name != "" {
		p = repoPath(name, "/runners")
	}
	var out wire.List[core.RunnerRecord]
	err := c.do(ctx, http.MethodGet, p, nil, nil, &out)
	return out.Items, err
}

// Events returns the newest limit events (oldest first) of one repository,
// or of all when name is "". limit <= 0 uses the server default.
func (c *Client) Events(ctx context.Context, name string, limit int) ([]core.Event, error) {
	p := "/v1/events"
	if name != "" {
		p = repoPath(name, "/events")
	}
	q := url.Values{}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	var out wire.List[core.Event]
	err := c.do(ctx, http.MethodGet, p, q, nil, &out)
	return out.Items, err
}

// Status returns daemon-wide status.
func (c *Client) Status(ctx context.Context) (core.SystemStatus, error) {
	var out core.SystemStatus
	err := c.do(ctx, http.MethodGet, "/v1/status", nil, nil, &out)
	return out, err
}

// SetCredential stores (or replaces) a credential. It cannot be read back.
func (c *Client) SetCredential(ctx context.Context, cred core.Credential) error {
	return c.do(ctx, http.MethodPut, "/v1/credentials/"+url.PathEscape(cred.Ref), nil, cred, nil)
}

// ListCredentials returns the stored credential refs.
func (c *Client) ListCredentials(ctx context.Context) ([]string, error) {
	var out wire.List[string]
	err := c.do(ctx, http.MethodGet, "/v1/credentials", nil, nil, &out)
	return out.Items, err
}

// DeleteCredential removes a credential.
func (c *Client) DeleteCredential(ctx context.Context, ref string) error {
	return c.do(ctx, http.MethodDelete, "/v1/credentials/"+url.PathEscape(ref), nil, nil, nil)
}

// ConsoleKey returns the web console's API key.
func (c *Client) ConsoleKey(ctx context.Context) (string, error) {
	var out wire.ConsoleKey
	err := c.do(ctx, http.MethodGet, "/v1/console/key", nil, nil, &out)
	return out.Key, err
}

// RotateConsoleKey replaces the web console's API key, signing out every
// console session, and returns the new key.
func (c *Client) RotateConsoleKey(ctx context.Context) (string, error) {
	var out wire.ConsoleKey
	err := c.do(ctx, http.MethodPost, "/v1/console/key/rotate", nil, nil, &out)
	return out.Key, err
}

func repoPath(name, suffix string) string {
	return "/v1/repositories/" + url.PathEscape(name) + suffix
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		body = bytes.NewReader(b)
	}
	// The host is ignored by the unix dialer but must be a valid name.
	u := url.URL{Scheme: "http", Host: "lanternd", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return fmt.Errorf("%w at %s: %w", ErrUnavailable, c.socket, op.Err)
		}
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return decodeError(resp)
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s %s: decode response: %w", method, path, err)
	}
	return nil
}

func decodeError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var we wire.Error
	if json.Unmarshal(raw, &we) != nil || we.Error == "" {
		msg := strings.TrimSpace(string(raw))
		if msg == "" {
			msg = resp.Status
		}
		return &APIError{StatusCode: resp.StatusCode, Code: wire.CodeInternal, Message: msg}
	}
	return &APIError{StatusCode: resp.StatusCode, Code: we.Code, Message: we.Error, Details: we.Details}
}
