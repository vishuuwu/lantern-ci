// Package wire defines the JSON bodies exchanged between the lanternd
// control API (internal/api) and its clients (internal/api/client).
package wire

import "github.com/fastcode/lantern/api/v1alpha1"

// Error codes carried in Error.Code. They are stable; clients branch on
// them rather than on messages.
const (
	CodeInvalid     = "Invalid"
	CodeNotFound    = "NotFound"
	CodeConflict    = "Conflict"
	CodeTooLarge    = "RequestTooLarge"
	CodeUnavailable = "Unavailable"
	CodeTimeout     = "Timeout"
	CodeInternal    = "Internal"
)

// Error is the body of every non-2xx response.
type Error struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	// Details lists field errors for CodeInvalid responses caused by
	// resource validation.
	Details []v1alpha1.FieldError `json:"details,omitempty"`
}

// ApplyResult tells the caller what an apply did, like kubectl's
// "created" / "configured" / "unchanged".
type ApplyResult string

const (
	ApplyCreated    ApplyResult = "created"
	ApplyConfigured ApplyResult = "configured"
	ApplyUnchanged  ApplyResult = "unchanged"
)

// ApplyResponse is returned by POST /v1/repositories.
type ApplyResponse struct {
	Result     ApplyResult         `json:"result"`
	Repository v1alpha1.Repository `json:"repository"`
}

// List wraps every collection response so fields can be added later
// without breaking clients.
type List[T any] struct {
	Items []T `json:"items"`
}

// ConsoleKey is returned by GET /v1/console/key and
// POST /v1/console/key/rotate.
type ConsoleKey struct {
	Key string `json:"key"`
}
