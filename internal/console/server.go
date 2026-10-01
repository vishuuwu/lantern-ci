// Package console serves Lantern's web console: a JSON API under /api over
// core.ConsoleControl, and the embedded single-page frontend at /.
//
// There are no user accounts. One API key (see KeyStore) signs the browser
// in (POST /api/session sets an HMAC session cookie) or authenticates
// scripts (Authorization: Bearer). Every mutating request must also carry
// "X-Lantern-Console: 1", which a cross-site form or fetch cannot send.
// Tokens posted to the console are passed to the controller and never
// returned or logged.
package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api"
	"github.com/fastcode/lantern/internal/api/wire"
	"github.com/fastcode/lantern/internal/core"
)

const (
	maxBodyBytes   = 1 << 20
	requestTimeout = 5 * time.Minute // preview and preflight talk to GitHub
	defaultLimit   = 50
	maxLimit       = 1000

	// DefaultSessionTTL is how long a session cookie is valid.
	DefaultSessionTTL = 7 * 24 * time.Hour
	// DefaultLoginRate bounds POST /api/session attempts per minute.
	DefaultLoginRate = 10
)

// Error codes specific to the console API (the rest are wire.Code*).
const (
	CodeBadKey       = "bad_key"
	CodeUnauthorized = "unauthorized"
	CodeCSRF         = "csrf"
	CodeRateLimited  = "rate_limited"
)

// KeySource provides the current API key.
type KeySource interface {
	Key() string
}

// Options configures a Server.
type Options struct {
	Control core.ConsoleControl // required
	Keys    KeySource           // required
	// Assets is the frontend, rooted at the directory holding index.html.
	// Production passes Assets(); nil serves no frontend.
	Assets fs.FS
	Logger *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time
	// SessionTTL defaults to DefaultSessionTTL.
	SessionTTL time.Duration
	// LoginRate is the POST /api/session limit per minute. Default
	// DefaultLoginRate.
	LoginRate int
}

// Server is the console's HTTP handler.
type Server struct {
	ctrl    core.ConsoleControl
	keys    KeySource
	assets  fs.FS
	log     *slog.Logger
	now     func() time.Time
	ttl     time.Duration
	logins  *rateLimiter
	handler http.Handler
}

// New builds the console handler.
func New(opts Options) (*Server, error) {
	if opts.Control == nil || opts.Keys == nil {
		return nil, errors.New("console: Control and Keys are required")
	}
	s := &Server{
		ctrl: opts.Control, keys: opts.Keys, assets: opts.Assets, log: opts.Logger,
		now: opts.Now, ttl: opts.SessionTTL,
	}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.ttl <= 0 {
		s.ttl = DefaultSessionTTL
	}
	rate := opts.LoginRate
	if rate <= 0 {
		rate = DefaultLoginRate
	}
	s.logins = newRateLimiter(rate, time.Minute)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/session", s.signIn)
	mux.HandleFunc("DELETE /api/session", s.auth(s.signOut))
	mux.HandleFunc("GET /api/session", s.auth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	mux.HandleFunc("GET /api/status", s.auth(s.status))
	mux.HandleFunc("GET /api/repositories", s.auth(s.listRepos))
	mux.HandleFunc("POST /api/repositories", s.auth(s.createRepo))
	mux.HandleFunc("GET /api/repositories/{name}", s.auth(s.getRepo))
	mux.HandleFunc("DELETE /api/repositories/{name}", s.auth(s.deleteRepo))
	mux.HandleFunc("PATCH /api/repositories/{name}/jobs", s.auth(s.patchJobs))
	mux.HandleFunc("PUT /api/repositories/{name}/token", s.auth(s.setToken))
	mux.HandleFunc("POST /api/repositories/{name}/preflight", s.auth(s.repoAction(core.ConsoleControl.Preflight)))
	mux.HandleFunc("POST /api/repositories/{name}/suspend", s.auth(s.repoAction(core.ConsoleControl.Suspend)))
	mux.HandleFunc("POST /api/repositories/{name}/resume", s.auth(s.repoAction(core.ConsoleControl.Resume)))
	mux.HandleFunc("POST /api/repositories/{name}/cache/purge", s.auth(s.purgeCache))
	mux.HandleFunc("GET /api/repositories/{name}/runners", s.auth(s.repoRunners))
	mux.HandleFunc("GET /api/repositories/{name}/runs", s.auth(s.repoRuns))
	mux.HandleFunc("GET /api/repositories/{name}/events", s.auth(s.events))
	mux.HandleFunc("POST /api/preview", s.auth(s.preview))
	mux.HandleFunc("GET /api/runners", s.auth(s.activeRunners))
	mux.HandleFunc("GET /api/events", s.auth(s.events))
	mux.HandleFunc("GET /api/credentials", s.auth(s.credentials))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, fmt.Errorf("no route for %s %s: %w", r.Method, r.URL.Path, core.ErrNotFound))
	})
	mux.HandleFunc("/api", func(w http.ResponseWriter, r *http.Request) {
		api.WriteError(w, fmt.Errorf("no route for %s %s: %w", r.Method, r.URL.Path, core.ErrNotFound))
	})
	mux.HandleFunc("/", s.static)
	s.handler = s.middleware(mux)
	return s, nil
}

// Handler returns the console as an http.Handler.
func (s *Server) Handler() http.Handler { return s.handler }

// Serve listens on addr until ctx is done.
func (s *Server) Serve(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("console: listen on %s: %w", addr, err)
	}
	return s.ServeListener(ctx, ln)
}

// ServeListener serves on ln until ctx is done.
func (s *Server) ServeListener(ctx context.Context, ln net.Listener) error {
	srv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      requestTimeout + 10*time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
	done := make(chan error, 1)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		done <- srv.Shutdown(sctx)
	}()
	s.log.Info("web console listening", "addr", ln.Addr().String())
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("console: serve: %w", err)
	}
	return <-done
}

// cspPolicy allows no inline script. Styles and fonts may come from Google
// Fonts; the page must still work offline with the system fallback.
const cspPolicy = "default-src 'self'; script-src 'self'; " +
	"style-src 'self' https://fonts.googleapis.com https://fonts.gstatic.com; " +
	"font-src 'self' https://fonts.gstatic.com https://fonts.googleapis.com; " +
	"img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; " +
	"form-action 'self'; frame-ancestors 'none'"

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// middleware sets security headers, bounds each request and logs it.
// Bodies are never logged: they may carry tokens or the key.
func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h := w.Header()
		h.Set("Content-Security-Policy", cspPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		if isAPI(r.URL.Path) {
			h.Set("Cache-Control", "no-store")
		}
		ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
		defer cancel()
		rec := &statusRecorder{ResponseWriter: w}
		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic serving console request", "method", r.Method, "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
				if rec.status == 0 {
					api.WriteError(rec, errors.New("internal error"))
				}
			}
			level := slog.LevelDebug
			if isMutation(r.Method) && isAPI(r.URL.Path) {
				level = slog.LevelInfo
			}
			if rec.status >= 500 {
				level = slog.LevelWarn
			}
			s.log.Log(r.Context(), level, "console request", "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "duration", time.Since(start).Round(time.Microsecond))
		}()
		next.ServeHTTP(rec, r.WithContext(ctx))
	})
}

func isAPI(p string) bool { return p == "/api" || strings.HasPrefix(p, "/api/") }

func isMutation(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

func writeCode(w http.ResponseWriter, status int, code, msg string) {
	api.WriteJSON(w, status, wire.Error{Error: msg, Code: code})
}

// csrfOK enforces CSRFHeader on mutations.
func csrfOK(w http.ResponseWriter, r *http.Request) bool {
	if isMutation(r.Method) && r.Header.Get(CSRFHeader) != "1" {
		writeCode(w, http.StatusForbidden, CodeCSRF, "mutating requests must send the header "+CSRFHeader+": 1")
		return false
	}
	return true
}

// authenticated accepts "Authorization: Bearer <key>" or a valid session
// cookie. A present but wrong Authorization header is not overridden by a
// cookie.
func (s *Server) authenticated(r *http.Request) bool {
	key := s.keys.Key()
	if h := r.Header.Get("Authorization"); h != "" {
		tok, ok := strings.CutPrefix(h, "Bearer ")
		return ok && keyMatches(strings.TrimSpace(tok), key)
	}
	c, err := r.Cookie(SessionCookie)
	if err != nil {
		return false
	}
	return verifySession(key, c.Value, s.now())
}

// auth wraps handlers that need a signed-in caller.
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authenticated(r) {
			writeCode(w, http.StatusUnauthorized, CodeUnauthorized, "sign in with the console key (`lanternctl ui key` prints it)")
			return
		}
		if !csrfOK(w, r) {
			return
		}
		next(w, r)
	}
}

type signInRequest struct {
	Key      string `json:"key"`
	Remember bool   `json:"remember"`
}

func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	if !csrfOK(w, r) {
		return
	}
	now := s.now()
	if ok, retry := s.logins.allow(now); !ok {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		writeCode(w, http.StatusTooManyRequests, CodeRateLimited, "too many sign-in attempts; wait a minute")
		return
	}
	var req signInRequest
	if !decode(w, r, &req) {
		return
	}
	key := s.keys.Key()
	if !keyMatches(strings.TrimSpace(req.Key), key) {
		s.log.Warn("console sign-in with a wrong key", "remote", r.RemoteAddr)
		writeCode(w, http.StatusUnauthorized, CodeBadKey, "that key is not valid")
		return
	}
	exp := now.Add(s.ttl)
	c := &http.Cookie{
		Name:     SessionCookie,
		Value:    signSession(key, exp),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		// Plain HTTP on loopback; a TLS proxy in front should add Secure.
		Secure: false,
	}
	if req.Remember {
		c.Expires = exp
		c.MaxAge = int(s.ttl.Seconds())
	}
	http.SetCookie(w, c)
	s.log.Info("console sign-in", "remote", r.RemoteAddr, "remember", req.Remember)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) signOut(w http.ResponseWriter, _ *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	st, err := s.ctrl.Status(r.Context())
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, st)
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.ctrl.List(r.Context())
	if err != nil {
		api.WriteError(w, err)
		return
	}
	slices.SortFunc(repos, func(a, b v1alpha1.Repository) int { return strings.Compare(a.Metadata.Name, b.Metadata.Name) })
	api.WriteJSON(w, http.StatusOK, nonNil(repos))
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request) {
	repo, err := s.ctrl.Get(r.Context(), r.PathValue("name"))
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, repo)
}

func (s *Server) deleteRepo(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.Delete(r.Context(), r.PathValue("name")); err != nil {
		api.WriteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	var req core.PreviewRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := s.ctrl.Preview(r.Context(), req)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, res)
}

// CreateRequest is the body of POST /api/repositories.
type CreateRequest struct {
	Repository v1alpha1.Repository `json:"repository"`
	// Token, when set, is stored as credential "<name>-token" and
	// spec.credentialRef points at it.
	Token string `json:"token,omitempty"`
}

// tokenCredentialRef matches controller.TokenCredentialRef.
func tokenCredentialRef(name string) string { return name + "-token" }

func (s *Server) createRepo(w http.ResponseWriter, r *http.Request) {
	var req CreateRequest
	if !decode(w, r, &req) {
		return
	}
	ctx := r.Context()
	repo := req.Repository
	if repo.Kind != "" && repo.Kind != v1alpha1.KindRepo {
		api.WriteError(w, fmt.Errorf("kind %q is not supported, only %s: %w", repo.Kind, v1alpha1.KindRepo, core.ErrInvalid))
		return
	}
	if repo.APIVersion != "" && repo.APIVersion != v1alpha1.APIVersion {
		api.WriteError(w, fmt.Errorf("apiVersion %q is not supported, want %s: %w", repo.APIVersion, v1alpha1.APIVersion, core.ErrInvalid))
		return
	}
	name := repo.Metadata.Name
	if err := v1alpha1.ValidateName(name); err != nil {
		api.WriteError(w, fmt.Errorf("repository.metadata.name: %v: %w", err, core.ErrInvalid))
		return
	}

	prev, err := s.ctrl.Get(ctx, name)
	existed := err == nil
	if err != nil && !errors.Is(err, core.ErrNotFound) {
		api.WriteError(w, err)
		return
	}

	token := strings.TrimSpace(req.Token)
	createdCred := ""
	if token != "" {
		ref := tokenCredentialRef(name)
		refs, err := s.ctrl.ListCredentials(ctx)
		if err != nil {
			api.WriteError(w, err)
			return
		}
		if err := s.ctrl.SetCredential(ctx, core.Credential{Ref: ref, Type: "pat", Token: token}); err != nil {
			api.WriteError(w, err)
			return
		}
		if !slices.Contains(refs, ref) {
			createdCred = ref
		}
		repo.Spec.CredentialRef = ref
	}

	got, err := s.ctrl.Apply(ctx, repo)
	if err != nil {
		if createdCred != "" {
			// Do not leave a credential behind for a repository that was
			// never created.
			if derr := s.ctrl.DeleteCredential(context.WithoutCancel(ctx), createdCred); derr != nil {
				s.log.Warn("removing credential after failed create", "ref", createdCred, "err", derr)
			}
		}
		api.WriteError(w, err)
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
	api.WriteJSON(w, status, resp)
}

func (s *Server) patchJobs(w http.ResponseWriter, r *http.Request) {
	var js v1alpha1.JobsSpec
	if !decode(w, r, &js) {
		return
	}
	repo, err := s.ctrl.PatchJobs(r.Context(), r.PathValue("name"), js)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, repo)
}

type tokenRequest struct {
	Token string `json:"token"`
}

func (s *Server) setToken(w http.ResponseWriter, r *http.Request) {
	var req tokenRequest
	if !decode(w, r, &req) {
		return
	}
	repo, err := s.ctrl.SetRepoToken(r.Context(), r.PathValue("name"), req.Token)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, repo)
}

// repoAction serves body-less POSTs that return the updated repository.
func (s *Server) repoAction(fn func(core.ConsoleControl, context.Context, string) (v1alpha1.Repository, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		repo, err := fn(s.ctrl, r.Context(), r.PathValue("name"))
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, http.StatusOK, repo)
	}
}

func (s *Server) purgeCache(w http.ResponseWriter, r *http.Request) {
	if err := s.ctrl.PurgeCache(r.Context(), r.PathValue("name")); err != nil {
		api.WriteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func limitParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return defaultLimit, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		api.WriteError(w, fmt.Errorf("limit must be a positive integer, got %q: %w", v, core.ErrInvalid))
		return 0, false
	}
	return min(n, maxLimit), true
}

func (s *Server) repoRunners(w http.ResponseWriter, r *http.Request) {
	limit, ok := limitParam(w, r)
	if !ok {
		return
	}
	runners, err := s.ctrl.RepoRunners(r.Context(), r.PathValue("name"), limit)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, nonNil(runners))
}

// repoRuns serves the Runs tab's pre-grouped view: PR/branch/scheduled →
// commit → workflow run → job. It resolves workflow-run metadata for every
// distinct run id the runners reference; any id not yet cached (fetched
// lazily and in the background by the controller) falls back into the
// response's flat Ungrouped list rather than blocking.
func (s *Server) repoRuns(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	limit, ok := limitParam(w, r)
	if !ok {
		return
	}
	runners, err := s.ctrl.RepoRunners(r.Context(), name, limit)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	runIDs := make([]int64, 0, len(runners))
	for _, rec := range runners {
		if rec.WorkflowRunID != 0 {
			runIDs = append(runIDs, rec.WorkflowRunID)
		}
	}
	runs, err := s.ctrl.WorkflowRuns(r.Context(), name, runIDs)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, BuildRunsTree(runners, runs))
}

// activeRunners lists runners that have not finished, across repositories,
// newest first.
func (s *Server) activeRunners(w http.ResponseWriter, r *http.Request) {
	all, err := s.ctrl.Runners(r.Context(), "")
	if err != nil {
		api.WriteError(w, err)
		return
	}
	active := slices.DeleteFunc(all, func(rec core.RunnerRecord) bool {
		return rec.FinishedAt != nil || rec.State == "done" || rec.State == "failed"
	})
	slices.SortStableFunc(active, func(a, b core.RunnerRecord) int { return b.CreatedAt.Compare(a.CreatedAt) })
	api.WriteJSON(w, http.StatusOK, nonNil(active))
}

// events serves /api/events and /api/repositories/{name}/events: the
// newest limit events, oldest first.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	limit, ok := limitParam(w, r)
	if !ok {
		return
	}
	evs, err := s.ctrl.Events(r.Context(), r.PathValue("name"), limit)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, nonNil(evs))
}

func (s *Server) credentials(w http.ResponseWriter, r *http.Request) {
	refs, err := s.ctrl.ListCredentials(r.Context())
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, nonNil(refs))
}

// decode reads a size-limited JSON body. Unknown fields are ignored so the
// frontend can evolve without lockstep releases.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err := dec.Decode(v); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			api.WriteError(w, err)
		} else {
			api.WriteError(w, fmt.Errorf("decode request body: %v: %w", err, core.ErrInvalid))
		}
		return false
	}
	return true
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
