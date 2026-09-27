package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api/client"
	"github.com/fastcode/lantern/internal/api/wire"
	"github.com/fastcode/lantern/internal/core"
)

// fakeControl is an in-memory core.Control.
type fakeControl struct {
	mu        sync.Mutex
	repos     map[string]v1alpha1.Repository
	creds     map[string]core.Credential
	runners   []core.RunnerRecord
	events    []core.Event
	calls     []string
	lastLimit int
	err       error // returned by Cutover/Rollback/PurgeCache when set
}

var _ core.Control = (*fakeControl)(nil)

func newFake() *fakeControl {
	return &fakeControl{repos: map[string]v1alpha1.Repository{}, creds: map[string]core.Credential{}}
}

func (f *fakeControl) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeControl) Apply(_ context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	v1alpha1.Default(&r, v1alpha1.Defaults{})
	if err := v1alpha1.Validate(r); err != nil {
		return v1alpha1.Repository{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	prev, ok := f.repos[r.Metadata.Name]
	r.Metadata.Generation = 1
	if ok {
		r.Metadata.Generation = prev.Metadata.Generation
		if !reflect.DeepEqual(prev.Spec, r.Spec) {
			r.Metadata.Generation++
		}
		r.Status = prev.Status
	}
	f.repos[r.Metadata.Name] = r
	return r, nil
}

func (f *fakeControl) Delete(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.repos[name]; !ok {
		return fmt.Errorf("repository %q: %w", name, core.ErrNotFound)
	}
	delete(f.repos, name)
	return nil
}

func (f *fakeControl) Get(_ context.Context, name string) (v1alpha1.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.repos[name]
	if !ok {
		return r, fmt.Errorf("repository %q: %w", name, core.ErrNotFound)
	}
	return r, nil
}

func (f *fakeControl) List(context.Context) ([]v1alpha1.Repository, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []v1alpha1.Repository
	for _, r := range f.repos {
		out = append(out, r)
	}
	return out, nil
}

func (f *fakeControl) Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) {
	f.record("preflight " + name)
	r, err := f.Get(ctx, name)
	if err != nil {
		return r, err
	}
	r.Status.Phase = v1alpha1.PhaseReady
	return r, nil
}

func (f *fakeControl) action(call, name string) error {
	f.record(call + " " + name)
	if _, err := f.Get(context.Background(), name); err != nil {
		return err
	}
	return f.err
}

func (f *fakeControl) Cutover(_ context.Context, name string) error { return f.action("cutover", name) }
func (f *fakeControl) Rollback(_ context.Context, name string) error {
	return f.action("rollback", name)
}
func (f *fakeControl) PurgeCache(_ context.Context, name string) error {
	return f.action("purge", name)
}

func (f *fakeControl) SetCredential(_ context.Context, c core.Credential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creds[c.Ref] = c
	return nil
}

func (f *fakeControl) DeleteCredential(_ context.Context, ref string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.creds[ref]; !ok {
		return fmt.Errorf("credential %q: %w", ref, core.ErrNotFound)
	}
	delete(f.creds, ref)
	return nil
}

func (f *fakeControl) ListCredentials(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for ref := range f.creds {
		out = append(out, ref)
	}
	slices.Sort(out)
	return out, nil
}

func (f *fakeControl) Runners(_ context.Context, repo string) ([]core.RunnerRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []core.RunnerRecord
	for _, r := range f.runners {
		if repo == "" || r.RepoName == repo {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeControl) Events(_ context.Context, repo string, limit int) ([]core.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastLimit = limit
	var out []core.Event
	for _, e := range f.events {
		if repo == "" || e.RepoName == repo {
			out = append(out, e)
		}
	}
	return out, nil
}

func (f *fakeControl) Status(context.Context) (core.SystemStatus, error) {
	return core.SystemStatus{Version: "test", Runtime: "sysbox", Budget: core.BudgetSnapshot{MemoryBudget: 10 << 30}}, nil
}

type harness struct {
	srv    *Server
	fake   *fakeControl
	client *client.Client
	raw    *http.Client
	socket string
}

// shortTempDir keeps socket paths under the 108-byte sun_path limit, which
// t.TempDir() can exceed for long test names.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "lnt")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func startServer(t *testing.T, fake *fakeControl) *harness {
	t.Helper()
	socket := filepath.Join(shortTempDir(t), "run", "lantern.sock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	srv := NewServer(fake, nil)
	go func() { done <- srv.ServeUnix(ctx, socket, 0o660, -1) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
		_, err := os.Stat(socket)
		require.ErrorIs(t, err, fs.ErrNotExist, "socket must be removed on shutdown")
	})
	require.Eventually(t, func() bool {
		c, err := net.Dial("unix", socket)
		if err == nil {
			c.Close()
		}
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	raw := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	return &harness{srv: srv, fake: fake, client: client.New(socket), raw: raw, socket: socket}
}

func (h *harness) do(t *testing.T, method, path, body string) (int, wire.Error, string) {
	t.Helper()
	req, err := http.NewRequest(method, "http://lanternd"+path, strings.NewReader(body))
	require.NoError(t, err)
	resp, err := h.raw.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	var we wire.Error
	if resp.StatusCode >= 300 {
		require.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		require.NoError(t, json.Unmarshal(b, &we), string(b))
	}
	return resp.StatusCode, we, string(b)
}

func testRepo(name string) v1alpha1.Repository {
	return v1alpha1.Repository{
		APIVersion: v1alpha1.APIVersion, Kind: v1alpha1.KindRepo,
		Metadata: v1alpha1.ObjectMeta{Name: name},
		Spec:     v1alpha1.RepositorySpec{GitHub: "example/" + name, CredentialRef: "cred"},
	}
}

func TestApplyLifecycle(t *testing.T) {
	h := startServer(t, newFake())
	ctx := context.Background()

	res, err := h.client.Apply(ctx, testRepo("app"))
	require.NoError(t, err)
	require.Equal(t, wire.ApplyCreated, res.Result)
	require.Equal(t, v1alpha1.ForkPolicyDeny, res.Repository.Spec.ForkPolicy)

	res, err = h.client.Apply(ctx, testRepo("app"))
	require.NoError(t, err)
	require.Equal(t, wire.ApplyUnchanged, res.Result)

	changed := testRepo("app")
	changed.Spec.MaxConcurrentJobs = 4
	res, err = h.client.Apply(ctx, changed)
	require.NoError(t, err)
	require.Equal(t, wire.ApplyConfigured, res.Result)
	require.EqualValues(t, 2, res.Repository.Metadata.Generation)

	labelled := changed
	labelled.Metadata.Labels = map[string]string{"team": "a"}
	res, err = h.client.Apply(ctx, labelled)
	require.NoError(t, err)
	require.Equal(t, wire.ApplyConfigured, res.Result)

	list, err := h.client.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)

	got, err := h.client.Get(ctx, "app")
	require.NoError(t, err)
	require.Equal(t, 4, got.Spec.MaxConcurrentJobs)

	pf, err := h.client.Preflight(ctx, "app")
	require.NoError(t, err)
	require.Equal(t, v1alpha1.PhaseReady, pf.Status.Phase)

	require.NoError(t, h.client.Cutover(ctx, "app"))
	require.NoError(t, h.client.Rollback(ctx, "app"))
	require.NoError(t, h.client.PurgeCache(ctx, "app"))
	require.Equal(t, []string{"preflight app", "cutover app", "rollback app", "purge app"}, h.fake.calls)

	require.NoError(t, h.client.Delete(ctx, "app"))
	_, err = h.client.Get(ctx, "app")
	require.ErrorIs(t, err, core.ErrNotFound)
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusNotFound, apiErr.StatusCode)
}

func TestApplyValidation(t *testing.T) {
	h := startServer(t, newFake())
	ctx := context.Background()

	bad := testRepo("app")
	bad.Spec.GitHub = "nope"
	bad.Spec.Labels = []string{"ubuntu-latest"}
	_, err := h.client.Apply(ctx, bad)
	require.ErrorIs(t, err, core.ErrInvalid)
	var apiErr *client.APIError
	require.ErrorAs(t, err, &apiErr)
	require.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	require.Len(t, apiErr.Details, 2)
	require.Equal(t, "spec.github", apiErr.Details[0].Field)

	wrongKind := testRepo("app")
	wrongKind.Kind = "Deployment"
	_, err = h.client.Apply(ctx, wrongKind)
	require.ErrorIs(t, err, core.ErrInvalid)

	badName := testRepo("Bad_Name")
	_, err = h.client.Apply(ctx, badName)
	require.ErrorIs(t, err, core.ErrInvalid)

	status, we, _ := h.do(t, http.MethodPost, "/v1/repositories", `{"metadata":{"name":"x"},"spec":{"githb":"a/b"}}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, wire.CodeInvalid, we.Code)
	require.Contains(t, we.Error, "githb")

	status, we, _ = h.do(t, http.MethodPost, "/v1/repositories", `{"metadata":{"name":"x"}} {}`)
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, wire.CodeInvalid, we.Code)

	huge := `{"metadata":{"name":"x"},"spec":{"github":"` + strings.Repeat("a", maxBodyBytes) + `"}}`
	status, we, _ = h.do(t, http.MethodPost, "/v1/repositories", huge)
	require.Equal(t, http.StatusRequestEntityTooLarge, status)
	require.Equal(t, wire.CodeTooLarge, we.Code)
}

func TestErrorMapping(t *testing.T) {
	fake := newFake()
	h := startServer(t, fake)
	ctx := context.Background()
	_, err := h.client.Apply(ctx, testRepo("app"))
	require.NoError(t, err)

	fake.err = fmt.Errorf("repository is blocked: %w", core.ErrConflict)
	err = h.client.Cutover(ctx, "app")
	require.ErrorIs(t, err, core.ErrConflict)
	require.ErrorContains(t, err, "blocked")

	fake.err = errors.New("github exploded")
	var apiErr *client.APIError
	require.ErrorAs(t, h.client.Rollback(ctx, "app"), &apiErr)
	require.Equal(t, http.StatusInternalServerError, apiErr.StatusCode)
	require.Equal(t, wire.CodeInternal, apiErr.Code)

	require.ErrorIs(t, h.client.Cutover(ctx, "missing"), core.ErrNotFound)
	_, err = h.client.Runners(ctx, "missing")
	require.ErrorIs(t, err, core.ErrNotFound)

	status, we, _ := h.do(t, http.MethodGet, "/v2/whatever", "")
	require.Equal(t, http.StatusNotFound, status)
	require.Equal(t, wire.CodeNotFound, we.Code)
}

func TestRunnersAndEvents(t *testing.T) {
	fake := newFake()
	h := startServer(t, fake)
	ctx := context.Background()
	_, err := h.client.Apply(ctx, testRepo("a"))
	require.NoError(t, err)
	fake.runners = []core.RunnerRecord{{ID: "lnt-a-1", RepoName: "a", State: "busy"}, {ID: "lnt-b-1", RepoName: "b", State: "idle"}}
	fake.events = []core.Event{{RepoName: "a", Type: core.EventNormal, Reason: "Applied"}, {RepoName: "gone", Type: core.EventWarning, Reason: "Deleted"}}

	rs, err := h.client.Runners(ctx, "a")
	require.NoError(t, err)
	require.Len(t, rs, 1)
	rs, err = h.client.Runners(ctx, "")
	require.NoError(t, err)
	require.Len(t, rs, 2)

	ev, err := h.client.Events(ctx, "a", 7)
	require.NoError(t, err)
	require.Len(t, ev, 1)
	require.Equal(t, 7, fake.lastLimit)

	// Events of deleted repositories stay readable.
	ev, err = h.client.Events(ctx, "gone", 0)
	require.NoError(t, err)
	require.Len(t, ev, 1)
	require.Equal(t, defaultEventLimit, fake.lastLimit)

	_, err = h.client.Events(ctx, "", 1_000_000)
	require.NoError(t, err)
	require.Equal(t, maxEventLimit, fake.lastLimit)

	status, we, _ := h.do(t, http.MethodGet, "/v1/events?limit=abc", "")
	require.Equal(t, http.StatusBadRequest, status)
	require.Equal(t, wire.CodeInvalid, we.Code)

	// Empty collections are [] not null.
	_, _, body := h.do(t, http.MethodGet, "/v1/credentials", "")
	require.JSONEq(t, `{"items":[]}`, body)

	st, err := h.client.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, "sysbox", st.Runtime)
}

func TestCredentialsAreWriteOnly(t *testing.T) {
	fake := newFake()
	h := startServer(t, fake)
	ctx := context.Background()
	const secret = "github_pat_SECRET"

	require.NoError(t, h.client.SetCredential(ctx, core.Credential{Ref: "ci-pat", Token: secret}))
	require.Equal(t, "pat", fake.creds["ci-pat"].Type, "type is inferred")
	require.NoError(t, h.client.SetCredential(ctx, core.Credential{
		Ref: "ci-app", AppClientID: "Iv1.x", InstallationID: 42, PrivateKeyPEM: "-----BEGIN RSA PRIVATE KEY-----",
	}))

	refs, err := h.client.ListCredentials(ctx)
	require.NoError(t, err)
	require.Equal(t, []string{"ci-app", "ci-pat"}, refs)
	for _, p := range []string{"/v1/credentials", "/v1/credentials/ci-pat"} {
		_, _, body := h.do(t, http.MethodGet, p, "")
		require.NotContains(t, body, secret)
		require.NotContains(t, body, "PRIVATE KEY")
	}

	tests := []struct {
		name string
		ref  string
		body string
	}{
		{"ref mismatch", "a", `{"ref":"b","token":"x"}`},
		{"bad ref", "-bad", `{"token":"x"}`},
		{"app missing key", "a", `{"type":"app","appClientID":"x","installationID":1}`},
		{"pat with app fields", "a", `{"type":"pat","token":"x","appClientID":"y"}`},
		{"unknown type", "a", `{"type":"ssh","token":"x"}`},
		{"empty", "a", `{}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, we, _ := h.do(t, http.MethodPut, "/v1/credentials/"+tt.ref, tt.body)
			require.Equal(t, http.StatusBadRequest, status, we.Error)
			require.NotContains(t, we.Error, "x\"")
		})
	}

	require.NoError(t, h.client.DeleteCredential(ctx, "ci-pat"))
	require.ErrorIs(t, h.client.DeleteCredential(ctx, "ci-pat"), core.ErrNotFound)
}

func TestServeUnixSocketHandling(t *testing.T) {
	dir := shortTempDir(t)

	t.Run("mode and stale socket", func(t *testing.T) {
		path := filepath.Join(dir, "stale.sock")
		// A socket file nobody listens on, as left by a crash.
		ln, err := net.Listen("unix", path)
		require.NoError(t, err)
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		ln.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- NewServer(newFake(), nil).ServeUnix(ctx, path, 0o600, os.Getgid()) }()
		require.Eventually(t, func() bool {
			fi, err := os.Stat(path)
			return err == nil && fi.Mode().Perm() == 0o600
		}, 5*time.Second, 10*time.Millisecond)

		// A second server must refuse to steal a live socket.
		err = NewServer(newFake(), nil).ServeUnix(context.Background(), path, 0o600, -1)
		require.ErrorContains(t, err, "in use")

		cancel()
		require.NoError(t, <-done)
	})

	t.Run("refuses non-socket", func(t *testing.T) {
		path := filepath.Join(dir, "file")
		require.NoError(t, os.WriteFile(path, []byte("x"), 0o600))
		err := NewServer(newFake(), nil).ServeUnix(context.Background(), path, 0o600, -1)
		require.ErrorContains(t, err, "not a socket")
	})
}

func TestClientUnavailable(t *testing.T) {
	c := client.New(filepath.Join(shortTempDir(t), "missing.sock"))
	_, err := c.List(context.Background())
	require.ErrorIs(t, err, client.ErrUnavailable)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

func TestPanicRecovery(t *testing.T) {
	srv := NewServer(panicControl{newFake()}, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	require.Equal(t, http.StatusInternalServerError, rec.Code)
	require.Contains(t, rec.Body.String(), wire.CodeInternal)
}

type panicControl struct{ *fakeControl }

func (panicControl) Status(context.Context) (core.SystemStatus, error) { panic("boom") }

func TestMetricsHandler(t *testing.T) {
	reg := prometheus.NewRegistry()
	g := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "lantern", Name: "memory_budget_bytes"})
	reg.MustRegister(g)
	g.Set(42)
	var readyErr error
	h := MetricsHandler(reg, func() error { return readyErr })

	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code, rec.Body.String()
	}
	code, body := get("/metrics")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, "lantern_memory_budget_bytes 42")
	code, _ = get("/healthz")
	require.Equal(t, http.StatusOK, code)
	code, _ = get("/readyz")
	require.Equal(t, http.StatusOK, code)
	readyErr = errors.New("docker unreachable")
	code, body = get("/readyz")
	require.Equal(t, http.StatusServiceUnavailable, code)
	require.Contains(t, body, "docker unreachable")
	code, _ = get("/v1/repositories")
	require.Equal(t, http.StatusNotFound, code, "control routes must not be exposed on the metrics listener")
}

// Status and runner bodies are a public JSON contract (`lanternctl -o json`,
// scripts): keys are lowerCamel like the Repository resource, never Go field
// names, and they round-trip through the client unchanged.
func TestStatusAndRunnersUseLowerCamelJSON(t *testing.T) {
	fake := newFake()
	h := startServer(t, fake)
	ctx := context.Background()
	_, err := h.client.Apply(ctx, testRepo("a"))
	require.NoError(t, err)
	code := 0
	fake.runners = []core.RunnerRecord{{ID: "lnt-a-1", RepoName: "a", State: "done", TicketMem: 1 << 30, ExitCode: &code}}

	_, _, body := h.do(t, http.MethodGet, "/v1/status", "")
	var st map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &st))
	budget, ok := st["budget"].(map[string]any)
	require.True(t, ok, body)
	require.Contains(t, budget, "memoryBudget")
	require.NotContains(t, budget, "MemoryBudget")
	require.Contains(t, budget["psi"], "memory")
	require.Contains(t, st["host"], "numCPU")

	_, _, body = h.do(t, http.MethodGet, "/v1/runners", "")
	require.Contains(t, body, `"repoName":"a"`)
	require.Contains(t, body, `"exitCode":0`)
	require.NotContains(t, body, `"RepoName"`)

	got, err := h.client.Status(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(10<<30), got.Budget.MemoryBudget)
	rs, err := h.client.Runners(ctx, "a")
	require.NoError(t, err)
	require.Equal(t, fake.runners, rs)
}

type fakeKeys struct {
	mu  sync.Mutex
	key string
	err error
}

func (k *fakeKeys) Key() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.key
}

func (k *fakeKeys) Rotate() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.err != nil {
		return "", k.err
	}
	k.key += "-rotated"
	return k.key, nil
}

func TestConsoleKeyRoutes(t *testing.T) {
	h := startServer(t, newFake())
	ctx := context.Background()

	_, err := h.client.ConsoleKey(ctx)
	require.ErrorIs(t, err, core.ErrNotFound)
	require.Contains(t, err.Error(), "web console is disabled")
	_, err = h.client.RotateConsoleKey(ctx)
	require.ErrorIs(t, err, core.ErrNotFound)

	keys := &fakeKeys{key: "lk_one"}
	h.srv.SetConsoleKeys(keys)
	got, err := h.client.ConsoleKey(ctx)
	require.NoError(t, err)
	require.Equal(t, "lk_one", got)
	got, err = h.client.RotateConsoleKey(ctx)
	require.NoError(t, err)
	require.Equal(t, "lk_one-rotated", got)
	got, err = h.client.ConsoleKey(ctx)
	require.NoError(t, err)
	require.Equal(t, "lk_one-rotated", got)

	code, _, _ := h.do(t, http.MethodPost, "/v1/console/key", "")
	require.Equal(t, http.StatusNotFound, code, "rotation needs the explicit /rotate route")

	keys.err = errors.New("read-only file system")
	_, err = h.client.RotateConsoleKey(ctx)
	require.ErrorContains(t, err, "read-only file system")
}
