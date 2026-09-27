// Package api serves Lantern's control plane (core.Control) as versioned
// JSON over HTTP on a unix socket, plus an optional TCP handler for metrics
// and health probes.
//
// Access control is the socket's file mode and group: anyone who can connect
// can manage repositories and write credentials. Credentials are write-only;
// no endpoint ever returns secret material.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api/wire"
	"github.com/fastcode/lantern/internal/core"
)

const (
	// maxBodyBytes bounds request bodies. A Repository or a credential with
	// a PEM key is a few KiB; this leaves ample headroom.
	maxBodyBytes = 1 << 20
	// requestTimeout bounds one request. Preflight is synchronous and talks
	// to GitHub, so this is generous.
	requestTimeout = 5 * time.Minute

	defaultEventLimit = 100
	maxEventLimit     = 1000
)

// Server routes HTTP requests to a core.Control.
type Server struct {
	ctrl    core.Control
	log     *slog.Logger
	handler http.Handler
	keys    atomic.Pointer[consoleKeysBox]
}

// ConsoleKeys is the web console's API key store (internal/console). The
// socket serves it so `lanternctl ui key` can print and rotate the key.
type ConsoleKeys interface {
	// Key returns the current key.
	Key() string
	// Rotate replaces the key, which signs out every console session.
	Rotate() (string, error)
}

type consoleKeysBox struct{ ConsoleKeys }

// SetConsoleKeys enables /v1/console/key. Without it (console disabled)
// those routes answer 404.
func (s *Server) SetConsoleKeys(k ConsoleKeys) {
	if k == nil {
		s.keys.Store(nil)
		return
	}
	s.keys.Store(&consoleKeysBox{k})
}

// NewServer builds the API handler for ctrl.
func NewServer(ctrl core.Control, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	s := &Server{ctrl: ctrl, log: logger}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/repositories", s.apply)
	mux.HandleFunc("GET /v1/repositories", s.list)
	mux.HandleFunc("GET /v1/repositories/{name}", s.get)
	mux.HandleFunc("DELETE /v1/repositories/{name}", s.delete)
	mux.HandleFunc("POST /v1/repositories/{name}/preflight", s.preflight)
	mux.HandleFunc("POST /v1/repositories/{name}/cutover", s.action(ctrlCutover))
	mux.HandleFunc("POST /v1/repositories/{name}/rollback", s.action(ctrlRollback))
	mux.HandleFunc("POST /v1/repositories/{name}/cache/purge", s.action(ctrlPurge))
	mux.HandleFunc("GET /v1/repositories/{name}/runners", s.runners)
	mux.HandleFunc("GET /v1/repositories/{name}/events", s.events)
	mux.HandleFunc("GET /v1/runners", s.runners)
	mux.HandleFunc("GET /v1/events", s.events)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("GET /v1/credentials", s.listCredentials)
	mux.HandleFunc("PUT /v1/credentials/{ref}", s.setCredential)
	mux.HandleFunc("DELETE /v1/credentials/{ref}", s.deleteCredential)
	mux.HandleFunc("GET /v1/console/key", s.consoleKey)
	mux.HandleFunc("POST /v1/console/key/rotate", s.rotateConsoleKey)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, fmt.Errorf("no route for %s %s: %w", r.Method, r.URL.Path, core.ErrNotFound))
	})
	s.handler = s.middleware(mux)
	return s
}

// Handler returns the API as an http.Handler (e.g. for httptest).
func (s *Server) Handler() http.Handler { return s.handler }

func (s *Server) apply(w http.ResponseWriter, r *http.Request) {
	var repo v1alpha1.Repository
	if !decode(w, r, &repo) {
		return
	}
	if repo.Kind != "" && repo.Kind != v1alpha1.KindRepo {
		writeError(w, fmt.Errorf("kind %q is not supported, only %s: %w", repo.Kind, v1alpha1.KindRepo, core.ErrInvalid))
		return
	}
	if repo.APIVersion != "" && repo.APIVersion != v1alpha1.APIVersion {
		writeError(w, fmt.Errorf("apiVersion %q is not supported, want %s: %w", repo.APIVersion, v1alpha1.APIVersion, core.ErrInvalid))
		return
	}
	if err := v1alpha1.ValidateName(repo.Metadata.Name); err != nil {
		writeError(w, fmt.Errorf("metadata.name: %v: %w", err, core.ErrInvalid))
		return
	}
	// The result is derived by comparing with the previous object; a
	// concurrent apply of the same name can only mislabel, never lose data.
	prev, err := s.ctrl.Get(r.Context(), repo.Metadata.Name)
	existed := err == nil
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		writeError(w, err)
		return
	}
	got, err := s.ctrl.Apply(r.Context(), repo)
	if err != nil {
		writeError(w, err)
		return
	}
	resp := wire.ApplyResponse{Result: wire.ApplyCreated, Repository: got}
	status := http.StatusCreated
	if existed {
		status = http.StatusOK
		resp.Result = wire.ApplyUnchanged
		if prev.Metadata.Generation != got.Metadata.Generation ||
			!maps.Equal(prev.Metadata.Labels, got.Metadata.Labels) ||
			!maps.Equal(prev.Metadata.Annotations, got.Metadata.Annotations) {
			resp.Result = wire.ApplyConfigured
		}
	}
	writeJSON(w, status, resp)
}

func (s *Server) list(w http.ResponseWriter, r *http.Request) {
	repos, err := s.ctrl.List(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.List[v1alpha1.Repository]{Items: nonNil(repos)})
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	repo, err := s.ctrl.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Delete(r.Context(), r.PathValue("name")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) preflight(w http.ResponseWriter, r *http.Request) {
	repo, err := s.ctrl.Preflight(r.Context(), r.PathValue("name"))
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, repo)
}

type ctrlAction func(core.Control, context.Context, string) error

var (
	ctrlCutover  ctrlAction = core.Control.Cutover
	ctrlRollback ctrlAction = core.Control.Rollback
	ctrlPurge    ctrlAction = core.Control.PurgeCache
)

// action serves the body-less POST verbs on one repository.
func (s *Server) action(fn ctrlAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(s.ctrl, r.Context(), r.PathValue("name")); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// runners serves both /v1/runners (all) and /v1/repositories/{name}/runners.
func (s *Server) runners(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name != "" {
		// Distinguish "no runners" from "no such repository".
		if _, err := s.ctrl.Get(r.Context(), name); err != nil {
			writeError(w, err)
			return
		}
	}
	runners, err := s.ctrl.Runners(r.Context(), name)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.List[core.RunnerRecord]{Items: nonNil(runners)})
}

// events serves both /v1/events (all) and /v1/repositories/{name}/events.
// Events of deleted repositories remain queryable by name.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	limit := defaultEventLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, fmt.Errorf("limit must be a positive integer, got %q: %w", v, core.ErrInvalid))
			return
		}
		limit = min(n, maxEventLimit)
	}
	events, err := s.ctrl.Events(r.Context(), r.PathValue("name"), limit)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.List[core.Event]{Items: nonNil(events)})
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st, err := s.ctrl.Status(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) listCredentials(w http.ResponseWriter, r *http.Request) {
	refs, err := s.ctrl.ListCredentials(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.List[string]{Items: nonNil(refs)})
}

func (s *Server) setCredential(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("ref")
	var c core.Credential
	if !decode(w, r, &c) {
		return
	}
	if c.Ref != "" && c.Ref != ref {
		writeError(w, fmt.Errorf("body ref %q does not match path ref %q: %w", c.Ref, ref, core.ErrInvalid))
		return
	}
	c.Ref = ref
	if err := validateCredential(&c); err != nil {
		writeError(w, err)
		return
	}
	if err := s.ctrl.SetCredential(r.Context(), c); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteCredential(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.DeleteCredential(r.Context(), r.PathValue("ref")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) consoleKeys() (ConsoleKeys, error) {
	b := s.keys.Load()
	if b == nil {
		return nil, fmt.Errorf("the web console is disabled (console.addr is off, or it failed to start; see the lanternd log): %w", core.ErrNotFound)
	}
	return b.ConsoleKeys, nil
}

func (s *Server) consoleKey(w http.ResponseWriter, _ *http.Request) {
	k, err := s.consoleKeys()
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, wire.ConsoleKey{Key: k.Key()})
}

func (s *Server) rotateConsoleKey(w http.ResponseWriter, _ *http.Request) {
	k, err := s.consoleKeys()
	if err != nil {
		writeError(w, err)
		return
	}
	key, err := k.Rotate()
	if err != nil {
		writeError(w, fmt.Errorf("rotating the console key: %w", err))
		return
	}
	s.log.Info("console key rotated; all console sessions are signed out")
	writeJSON(w, http.StatusOK, wire.ConsoleKey{Key: key})
}

// Credential types accepted by the API.
const (
	CredentialPAT = "pat"
	CredentialApp = "app"
)

// validateCredential checks shape only; whether the token works is the
// preflight's job. The type is inferred when omitted.
func validateCredential(c *core.Credential) error {
	if err := v1alpha1.ValidateCredentialRef(c.Ref); err != nil {
		return fmt.Errorf("credential ref %q: %v: %w", c.Ref, err, core.ErrInvalid)
	}
	if c.Type == "" {
		c.Type = CredentialApp
		if c.Token != "" {
			c.Type = CredentialPAT
		}
	}
	switch c.Type {
	case CredentialPAT:
		if c.Token == "" || c.AppClientID != "" || c.PrivateKeyPEM != "" {
			return fmt.Errorf("a pat credential needs token and no app fields: %w", core.ErrInvalid)
		}
	case CredentialApp:
		if c.AppClientID == "" || c.InstallationID <= 0 || c.PrivateKeyPEM == "" || c.Token != "" {
			return fmt.Errorf("an app credential needs appClientID, installationID and privateKeyPEM, and no token: %w", core.ErrInvalid)
		}
	default:
		return fmt.Errorf("credential type must be %q or %q, got %q: %w", CredentialPAT, CredentialApp, c.Type, core.ErrInvalid)
	}
	return nil
}

// decode reads a size-limited JSON body, rejecting unknown fields so typos
// fail loudly instead of being silently dropped.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, err)
		} else {
			writeError(w, fmt.Errorf("decode request body: %v: %w", err, core.ErrInvalid))
		}
		return false
	}
	if dec.More() {
		writeError(w, fmt.Errorf("request body must hold a single JSON object: %w", core.ErrInvalid))
		return false
	}
	return true
}

// WriteJSON writes v as a JSON response with status.
func WriteJSON(w http.ResponseWriter, status int, v any) { writeJSON(w, status, v) }

// WriteError writes err as the API's JSON error body, mapping core errors
// to HTTP statuses. The web console shares it.
func WriteError(w http.ResponseWriter, err error) { writeError(w, err) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError maps an error to its HTTP status and JSON body.
func writeError(w http.ResponseWriter, err error) {
	body := wire.Error{Error: err.Error(), Code: wire.CodeInternal}
	status := http.StatusInternalServerError
	var verr *v1alpha1.ValidationError
	var tooLarge *http.MaxBytesError
	switch {
	case errors.As(err, &verr):
		status, body.Code, body.Details = http.StatusBadRequest, wire.CodeInvalid, verr.Errors
	case errors.Is(err, core.ErrInvalid):
		status, body.Code = http.StatusBadRequest, wire.CodeInvalid
	case errors.Is(err, core.ErrNotFound):
		status, body.Code = http.StatusNotFound, wire.CodeNotFound
	case errors.Is(err, core.ErrConflict):
		status, body.Code = http.StatusConflict, wire.CodeConflict
	case errors.As(err, &tooLarge):
		status, body.Code = http.StatusRequestEntityTooLarge, wire.CodeTooLarge
		body.Error = fmt.Sprintf("request body exceeds %d bytes", tooLarge.Limit)
	case errors.Is(err, context.DeadlineExceeded):
		status, body.Code = http.StatusGatewayTimeout, wire.CodeTimeout
	case errors.Is(err, context.Canceled):
		status, body.Code = http.StatusServiceUnavailable, wire.CodeUnavailable
	}
	writeJSON(w, status, body)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
