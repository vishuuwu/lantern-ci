package github

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned for 404 responses. For a repository endpoint it
// means the repository does not exist, is not granted to this token (a
// fine-grained PAT or App installation scoped to other repositories), or the
// organization has not approved the token.
var ErrNotFound = errors.New("github: not found (repo not found or not granted to this token, or the token is not approved by the org)")

// ErrUnauthorized is returned for 401 responses: the token is malformed,
// revoked or expired.
var ErrUnauthorized = errors.New("github: unauthorized (bad, revoked or expired token)")

// ErrUnverifiable is returned by CheckPermission for permissions that cannot
// be probed without side effects. Callers should report them as Unknown.
var ErrUnverifiable = errors.New("github: permission cannot be verified without side effects")

// ErrForbidden is returned for 403 responses that are not rate limits.
type ErrForbidden struct {
	// MissingPermission is the permission GitHub says the endpoint accepts,
	// from X-Accepted-GitHub-Permissions, normalised to "name:level"
	// (alternatives joined with " or "). Empty when GitHub did not say.
	MissingPermission string
	// Message is GitHub's error message from the response body.
	Message string
}

func (e *ErrForbidden) Error() string {
	var b strings.Builder
	b.WriteString("github: forbidden")
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.MissingPermission != "" {
		b.WriteString(" (requires ")
		b.WriteString(e.MissingPermission)
		b.WriteString(")")
	}
	return b.String()
}

// IsPolicy reports whether the 403 was caused by an organization or
// enterprise policy rather than by a missing token permission.
func (e *ErrForbidden) IsPolicy() bool {
	m := strings.ToLower(e.Message)
	for _, w := range []string{"policy", "disabled", "not allowed", "not permitted"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}

// ErrRateLimited is returned when the primary rate limit is exhausted or a
// secondary rate limit persisted through all retries.
type ErrRateLimited struct {
	// Reset is when requests may succeed again (zero if unknown).
	Reset time.Time
	// Secondary is true for abuse/secondary limits.
	Secondary bool
}

func (e *ErrRateLimited) Error() string {
	kind := "rate limit"
	if e.Secondary {
		kind = "secondary rate limit"
	}
	if e.Reset.IsZero() {
		return "github: " + kind + " exceeded"
	}
	return fmt.Sprintf("github: %s exceeded, resets at %s", kind, e.Reset.UTC().Format(time.RFC3339))
}

// APIError is any other non-2xx response.
type APIError struct {
	StatusCode int
	Method     string
	Path       string
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("github: %s %s: HTTP %d: %s", e.Method, e.Path, e.StatusCode, e.Message)
}
