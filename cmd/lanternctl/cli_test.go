package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/api"
	"github.com/fastcode/lantern/internal/core"
)

// fakeControl is a minimal in-memory core.Control for end-to-end CLI tests.
type fakeControl struct {
	mu         sync.Mutex
	repos      map[string]v1alpha1.Repository
	creds      map[string]core.Credential
	preflight  v1alpha1.RepositoryStatus
	consoleURL string
}

var _ core.Control = (*fakeControl)(nil)

func (f *fakeControl) Apply(_ context.Context, r v1alpha1.Repository) (v1alpha1.Repository, error) {
	v1alpha1.Default(&r, v1alpha1.Defaults{})
	if err := v1alpha1.Validate(r); err != nil {
		return r, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r.Metadata.Generation = 1
	if prev, ok := f.repos[r.Metadata.Name]; ok {
		r.Metadata.Generation = prev.Metadata.Generation
		if !reflect.DeepEqual(prev.Spec, r.Spec) {
			r.Metadata.Generation++
		}
	}
	f.repos[r.Metadata.Name] = r
	return r, nil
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

func (f *fakeControl) Delete(ctx context.Context, name string) error {
	if _, err := f.Get(ctx, name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.repos, name)
	return nil
}

func (f *fakeControl) Preflight(ctx context.Context, name string) (v1alpha1.Repository, error) {
	r, err := f.Get(ctx, name)
	r.Status = f.preflight
	return r, err
}

func (f *fakeControl) Cutover(ctx context.Context, name string) error {
	_, err := f.Get(ctx, name)
	return err
}
func (f *fakeControl) Rollback(ctx context.Context, name string) error   { return f.Cutover(ctx, name) }
func (f *fakeControl) PurgeCache(ctx context.Context, name string) error { return f.Cutover(ctx, name) }

func (f *fakeControl) SetCredential(_ context.Context, c core.Credential) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creds[c.Ref] = c
	return nil
}

func (f *fakeControl) DeleteCredential(context.Context, string) error { return nil }
func (f *fakeControl) ListCredentials(context.Context) ([]string, error) {
	return []string{"a-pat"}, nil
}
func (f *fakeControl) Runners(context.Context, string) ([]core.RunnerRecord, error) { return nil, nil }
func (f *fakeControl) Events(context.Context, string, int) ([]core.Event, error)    { return nil, nil }
func (f *fakeControl) Status(context.Context) (core.SystemStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return core.SystemStatus{Version: "v9", ConsoleURL: f.consoleURL}, nil
}

func startDaemon(t *testing.T) (*fakeControl, string) {
	t.Helper()
	return startDaemonWith(t, nil)
}

func startDaemonWith(t *testing.T, keys api.ConsoleKeys) (*fakeControl, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "lntctl")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	socket := filepath.Join(dir, "l.sock")
	fake := &fakeControl{repos: map[string]v1alpha1.Repository{}, creds: map[string]core.Credential{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	srv := api.NewServer(fake, nil)
	if keys != nil {
		srv.SetConsoleKeys(keys)
	}
	go func() { done <- srv.ServeUnix(ctx, socket, 0o600, -1) }()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool {
		c, err := net.Dial("unix", socket)
		if err == nil {
			c.Close()
		}
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	return fake, socket
}

type result struct {
	code           int
	stdout, stderr string
}

func runCLI(t *testing.T, socket, stdin string, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"--socket", socket}, args...), strings.NewReader(stdin), &out, &errOut)
	return result{code, out.String(), errOut.String()}
}

const twoRepos = `# leading comment
apiVersion: lantern.dev/v1alpha1
kind: Repository
metadata:
  name: app
spec:
  github: acme/app
  credentialRef: app-pat
---
apiVersion: lantern.dev/v1alpha1
kind: Repository
metadata: {name: web}
spec: {github: acme/web, credentialRef: web-pat, labels: [self-hosted, web-ci]}
---
# only a comment
`

func TestApplyGetDescribe(t *testing.T) {
	_, socket := startDaemon(t)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "repos.yaml"), []byte(twoRepos), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "README.md"), []byte("ignored"), 0o600))

	r := runCLI(t, socket, "", "apply", "-f", dir)
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "repository/app created\nrepository/web created\n", r.stdout)

	r = runCLI(t, socket, twoRepos, "apply", "-f", "-")
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "repository/app unchanged\nrepository/web unchanged\n", r.stdout)

	changed := strings.Replace(twoRepos, "credentialRef: app-pat", "credentialRef: app-pat\n  maxConcurrentJobs: 2", 1)
	r = runCLI(t, socket, changed, "apply", "-f", "-")
	require.Equal(t, "repository/app configured\nrepository/web unchanged\n", r.stdout)

	r = runCLI(t, socket, "", "get", "repos")
	require.Equal(t, 0, r.code, r.stderr)
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	require.Len(t, lines, 3)
	require.Regexp(t, `^NAME\s+GITHUB\s+PHASE\s+RUNNING\s+PENDING\s+READY\s+AGE$`, lines[0])
	require.True(t, strings.HasPrefix(lines[1], "app "))

	r = runCLI(t, socket, "", "get", "repo", "web", "-o", "yaml")
	require.Equal(t, 0, r.code, r.stderr)
	// get -o yaml output can be applied back.
	r2 := runCLI(t, socket, r.stdout, "apply", "-f", "-")
	require.Equal(t, "repository/web unchanged\n", r2.stdout, r2.stderr)

	r = runCLI(t, socket, "", "describe", "repo", "app")
	require.Equal(t, 0, r.code, r.stderr)
	require.Contains(t, r.stdout, "Max Concurrent Jobs:   2")

	r = runCLI(t, socket, "", "get", "repo", "missing")
	require.Equal(t, 1, r.code)
	require.Contains(t, r.stderr, `repository "missing": not found`)

	r = runCLI(t, socket, "", "delete", "repo", "web")
	require.Equal(t, "repository/web deleted\n", r.stdout)
}

func TestApplyPartialFailure(t *testing.T) {
	_, socket := startDaemon(t)
	in := twoRepos + `---
apiVersion: v1
kind: ConfigMap
metadata: {name: x}
---
apiVersion: lantern.dev/v1alpha1
kind: Repository
metadata: {name: typo}
spec: {github: acme/typo, credentialRef: p, forkPolcy: allow}
---
apiVersion: lantern.dev/v1alpha1
kind: Repository
metadata: {name: bad}
spec: {github: nope, credentialRef: p, labels: [ubuntu-latest]}
`
	r := runCLI(t, socket, in, "apply", "-f", "-")
	require.Equal(t, 1, r.code)
	require.Equal(t, "repository/app created\nrepository/web created\n", r.stdout)
	require.Contains(t, r.stderr, `<stdin>#3: kind "ConfigMap" is not supported`)
	require.Contains(t, r.stderr, `<stdin>#4: decode Repository`)
	require.Contains(t, r.stderr, `forkPolcy`)
	require.Contains(t, r.stderr, "<stdin>#5: the server rejected the resource:\n  - spec.github")
	require.Contains(t, r.stderr, "spec.labels[0]")
	require.Contains(t, r.stderr, "error: 3 of 5 resources failed")
}

func TestPreflightExitCode(t *testing.T) {
	fake, socket := startDaemon(t)
	r := runCLI(t, socket, twoRepos, "apply", "-f", "-")
	require.Equal(t, 0, r.code, r.stderr)

	fake.preflight = v1alpha1.RepositoryStatus{Phase: v1alpha1.PhaseReady}
	r = runCLI(t, socket, "", "preflight", "app")
	require.Equal(t, 0, r.code, r.stderr)

	fake.preflight = v1alpha1.RepositoryStatus{Phase: v1alpha1.PhaseBlocked, Findings: []v1alpha1.Finding{
		{Severity: v1alpha1.SeverityError, Check: v1alpha1.CondRepoAccessible, Code: "NotFound", Message: "404", Fix: "Grant the token access."},
	}}
	r = runCLI(t, socket, "", "preflight", "app")
	require.Equal(t, exitPreflight, r.code)
	require.Contains(t, r.stdout, "Fix: Grant the token access.")
	require.Contains(t, r.stderr, "preflight found 1 error(s)")
}

func TestCredsSet(t *testing.T) {
	fake, socket := startDaemon(t)
	r := runCLI(t, socket, "github_pat_abc\n", "creds", "set", "ci-pat", "--pat-stdin")
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "credential/ci-pat set (pat)\n", r.stdout)
	require.Equal(t, "github_pat_abc", fake.creds["ci-pat"].Token)
	require.NotContains(t, r.stdout+r.stderr, "github_pat_abc")

	key := filepath.Join(t.TempDir(), "app.pem")
	require.NoError(t, os.WriteFile(key, []byte("-----BEGIN RSA PRIVATE KEY-----\nx\n-----END RSA PRIVATE KEY-----\n"), 0o600))
	r = runCLI(t, socket, "", "creds", "set", "org-app", "--app-client-id", "Iv1.abc", "--installation-id", "7", "--private-key-file", key)
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, int64(7), fake.creds["org-app"].InstallationID)

	r = runCLI(t, socket, "x", "creds", "set", "both", "--pat-stdin", "--app-client-id", "y")
	require.Equal(t, exitUsage, r.code)
	r = runCLI(t, socket, "", "creds", "set", "none")
	require.Equal(t, exitUsage, r.code)
	r = runCLI(t, socket, "", "creds", "set", "app", "--app-client-id", "y")
	require.Equal(t, exitUsage, r.code)

	r = runCLI(t, socket, "", "creds", "list")
	require.Equal(t, "REF\na-pat\n", r.stdout)
}

func TestUsageAndConnectionErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope.sock")
	tests := []struct {
		args   []string
		code   int
		stderr string
	}{
		{[]string{"get", "repos"}, exitError, "is lanternd running? try `lantern.sh status`"},
		{[]string{"get", "pods"}, exitUsage, "unknown resource type"},
		{[]string{"get"}, exitUsage, "usage"},
		{[]string{"describe", "repo"}, exitUsage, "expected a resource type and a name"},
		{[]string{"frobnicate"}, exitUsage, "unknown command"},
		{[]string{"get", "repos", "--bogus"}, exitUsage, "unknown flag"},
		{[]string{"get", "repos", "-o", "xml"}, exitUsage, "unknown output format"},
		{[]string{"apply"}, exitUsage, "-f is required"},
		{[]string{"cutover"}, exitUsage, "expected 1 argument"},
		{[]string{"events", "--limit", "0"}, exitUsage, "--limit must be positive"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			r := runCLI(t, missing, "", tt.args...)
			require.Equal(t, tt.code, r.code, r.stderr)
			require.Contains(t, r.stderr, tt.stderr)
		})
	}
}

func TestInitRoundTrips(t *testing.T) {
	r := runCLI(t, "/unused", "", "init", "repo", "123", "--github", "acme/app", "--credential", "p", "--labels", "self-hosted,true,app-ci")
	require.Equal(t, 0, r.code, r.stderr)
	ms := v1alpha1.ParseManifests("init", []byte(r.stdout))
	require.Len(t, ms, 1)
	require.NoError(t, ms[0].Err)
	repo := ms[0].Repo
	require.Equal(t, "123", repo.Metadata.Name)
	require.Equal(t, []string{"self-hosted", "true", "app-ci"}, repo.Spec.Labels)
	v1alpha1.Default(&repo, v1alpha1.Defaults{})
	require.NoError(t, v1alpha1.Validate(repo))

	r = runCLI(t, "/unused", "", "init", "repo", "x", "--github", "acme/app", "--credential", "p", "--labels", "ubuntu-latest")
	require.Equal(t, exitUsage, r.code)
	require.Contains(t, r.stderr, "spec.labels[0]")
}

func TestCRDCommand(t *testing.T) {
	r := runCLI(t, "/unused", "", "crd")
	require.Equal(t, 0, r.code)
	require.Equal(t, string(v1alpha1.CRD()), r.stdout)
}

type fakeKeys struct {
	mu  sync.Mutex
	key string
}

func (k *fakeKeys) Key() string {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.key
}

func (k *fakeKeys) Rotate() (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.key = "lk_rotated"
	return k.key, nil
}

func TestUICommands(t *testing.T) {
	fake, socket := startDaemonWith(t, &fakeKeys{key: "lk_first"})

	r := runCLI(t, socket, "", "ui", "key")
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "lk_first\n", r.stdout)

	r = runCLI(t, socket, "", "ui", "key", "--rotate")
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "lk_rotated\n", r.stdout)
	require.Contains(t, r.stderr, "signed out")

	r = runCLI(t, socket, "", "ui", "key", "-o", "json")
	require.Equal(t, 0, r.code, r.stderr)
	require.JSONEq(t, `{"key":"lk_rotated"}`, r.stdout)

	r = runCLI(t, socket, "", "ui", "url")
	require.Equal(t, 1, r.code)
	require.Contains(t, r.stderr, "web console is disabled")

	fake.mu.Lock()
	fake.consoleURL = "http://127.0.0.1:9480"
	fake.mu.Unlock()
	r = runCLI(t, socket, "", "ui", "url")
	require.Equal(t, 0, r.code, r.stderr)
	require.Equal(t, "http://127.0.0.1:9480\n", r.stdout)

	_, plain := startDaemon(t)
	r = runCLI(t, plain, "", "ui", "key")
	require.Equal(t, 1, r.code)
	require.Contains(t, r.stderr, "web console is disabled")
}
