//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/api/v1alpha1"
	"github.com/fastcode/lantern/internal/admission"
	"github.com/fastcode/lantern/internal/breaker"
	"github.com/fastcode/lantern/internal/cache"
	"github.com/fastcode/lantern/internal/config"
	"github.com/fastcode/lantern/internal/controller"
	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/credentials"
	"github.com/fastcode/lantern/internal/executor"
	"github.com/fastcode/lantern/internal/fsquota"
	"github.com/fastcode/lantern/internal/hostinfo"
	"github.com/fastcode/lantern/internal/metrics"
	"github.com/fastcode/lantern/internal/store"
)

const (
	testLabel = "dev.lantern.test"
	mib       = int64(1) << 20
	credRef   = "e2e"
)

// envConfig is what a scenario varies.
type envConfig struct {
	Profiles         map[string]core.Profile
	MemoryBudget     int64
	MaxRunners       int
	BreakerThreshold int
	BreakerBackoff   []time.Duration
	MaxLeasesPerRepo int
	StopGrace        time.Duration
}

// env is one Lantern "host": a data dir, a runner network, a docker proxy
// scoped to this test's repository, a fake GitHub and, while running, one
// controller instance built from real components.
type env struct {
	t       *testing.T
	cfg     envConfig
	suffix  string
	repo    string
	dataDir string
	network string
	cpuset  string
	proxy   *dockerProxy
	docker  *client.Client // direct client for assertions, never handed to Lantern
	gh      *fakeActions
	sim     *simulator
	log     *slog.Logger

	inst *instance // current controller instance
}

// instance is everything one lanternd process would own.
type instance struct {
	reg    *prometheus.Registry
	store  *store.Store
	adm    *admission.Admitter
	brk    *breaker.Breaker
	cache  *cache.Store
	exec   *executor.Executor
	ctrl   *controller.Controller
	cancel context.CancelFunc
	done   chan struct{}
	runErr error
}

func newEnv(t *testing.T, cfg envConfig) *env {
	t.Helper()
	if cfg.MaxRunners == 0 {
		cfg.MaxRunners = 4
	}
	if cfg.MaxLeasesPerRepo == 0 {
		cfg.MaxLeasesPerRepo = 4
	}
	if cfg.StopGrace == 0 {
		cfg.StopGrace = 5 * time.Second
	}
	suffix := randHex(t, 4)
	// A short path keeps the proxy's unix socket under the 108-byte limit.
	dataDir, err := os.MkdirTemp("", "lantern-e2e-")
	require.NoError(t, err)
	e := &env{
		t: t, cfg: cfg, suffix: suffix,
		repo:    "e2e" + suffix,
		dataDir: dataDir,
		network: "lantern-e2e-" + suffix,
		cpuset:  testCPUSet(),
		docker:  dockerClient(t),
		gh:      newFakeActions(),
		log:     testLogger(t),
	}
	// Registered first so it runs last: after the controller stopped and
	// the containers are gone, hand root-owned files (the inner dockerd's
	// data-root) back to us and delete the data dir.
	t.Cleanup(func() { removeDataDir(t, e.docker, dataDir) })

	ctx := context.Background()
	_, err = e.docker.NetworkCreate(ctx, e.network, network.CreateOptions{
		Driver:  "bridge",
		Options: map[string]string{"com.docker.network.bridge.enable_icc": "false"},
		Labels:  map[string]string{testLabel: "1", executor.LabelManaged: "true"},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := e.docker.NetworkRemove(ctx, e.network); err != nil && !client.IsErrNotFound(err) {
			t.Errorf("cleanup: remove network %s: %v", e.network, err)
		}
	})
	// Runs before the network removal: containers must go first.
	t.Cleanup(e.removeContainers)

	e.proxy = startDockerProxy(t, filepath.Join(dataDir, "d.sock"), executor.LabelRepo+"="+e.repo)
	for _, d := range []string{e.jobsDir(), e.cacheDir(), e.credDir()} {
		require.NoError(t, os.MkdirAll(d, 0o750))
	}
	creds := e.creds()
	require.NoError(t, creds.Set(core.Credential{Ref: credRef, Type: "pat", Token: "e2e-token"}))

	e.sim = newSimulator(e)
	t.Cleanup(e.sim.stop)
	t.Cleanup(e.stop) // runs first
	return e
}

func (e *env) jobsDir() string  { return filepath.Join(e.dataDir, "jobs") }
func (e *env) cacheDir() string { return filepath.Join(e.dataDir, "cache") }
func (e *env) credDir() string  { return filepath.Join(e.dataDir, "credentials") }

func (e *env) creds() *credentials.Store {
	c, err := credentials.New(credentials.Options{Dir: e.credDir(), KeyFile: filepath.Join(e.dataDir, "credentials.key")}, e.log)
	require.NoError(e.t, err)
	return c
}

// start builds and runs a fresh controller instance over the env's data
// dir, exactly as lanternd's serve does (minus the API and metrics servers).
func (e *env) start() *instance {
	t := e.t
	t.Helper()
	require.Nil(t, e.inst, "an instance is already running")
	ctx := context.Background()
	reg := prometheus.NewRegistry()
	log := e.log

	st, err := store.New(ctx, filepath.Join(e.dataDir, "state.db"), store.Options{}, log.With("component", "store"))
	require.NoError(t, err)
	probe := hostinfo.New(hostinfo.Options{DataDir: e.dataDir}, log.With("component", "hostinfo"))
	adm, err := admission.New(admission.Limits{
		MemoryBudget:    e.cfg.MemoryBudget,
		MaxRunners:      e.cfg.MaxRunners,
		DataDir:         e.dataDir,
		DiskStopPercent: 97,
		// PSI checks are off: the production workload on this host must
		// not make the suite flaky.
	}, probe, nil, admission.Options{Registerer: reg, WakeInterval: time.Second}, log.With("component", "admission"))
	require.NoError(t, err)
	brk, err := breaker.New(config.ResolvedBreaker{Threshold: e.cfg.BreakerThreshold, Backoff: e.cfg.BreakerBackoff},
		breaker.Options{Registerer: reg}, log.With("component", "breaker"))
	require.NoError(t, err)
	quota := fsquota.NewNoop()
	ex, err := executor.New(executor.Options{
		DockerHost:  e.proxy.host(),
		JobsDir:     e.jobsDir(),
		CPUSet:      e.cpuset,
		Runtime:     executor.RuntimePrivileged,
		Network:     e.network,
		OOMScoreAdj: 500,
		StopGrace:   e.cfg.StopGrace,
		IdleTimeout: 5 * time.Minute,
		Instance:    "e2e-" + e.suffix,
	}, quota, nil, log.With("component", "executor"))
	require.NoError(t, err)
	require.NoError(t, ex.Preflight(ctx))
	require.Equal(t, executor.RuntimePrivileged, ex.ResolvedRuntime())
	cs, err := cache.New(cache.Options{
		Dir: e.cacheDir(), Enabled: true, MaxLeasesPerRepo: e.cfg.MaxLeasesPerRepo,
	}, quota, nil, log.With("component", "cache"), reg)
	require.NoError(t, err)

	gh := e.gh
	ctrl, err := controller.New(controller.Deps{
		Store:     st,
		Creds:     e.creds(),
		Admitter:  adm,
		Breaker:   brk,
		Executor:  ex,
		Cache:     cs,
		Preflight: fakePreflight{},
		GitHubFactory: func(v1alpha1.Repository, core.Credential) (core.GitHub, error) {
			return fakeGitHub{}, nil
		},
		ScaleSetFactory: func(v1alpha1.Repository, core.Credential) (controller.ScaleSetAPI, error) {
			return gh, nil
		},
		Metrics: metrics.New(reg),
		Logger:  log.With("component", "controller"),
	}, controller.Settings{
		Profiles:     e.cfg.Profiles,
		DefaultImage: runnerImage,
		CacheEnabled: true,
		DataDir:      e.dataDir,
		Version:      "e2e",
		StopGrace:    e.cfg.StopGrace,
		SessionOwner: "e2e-" + e.suffix,
		Runtime:      ex.ResolvedRuntime(),
		Warnings:     ex.Warnings(),
	})
	require.NoError(t, err)

	runCtx, cancel := context.WithCancel(ctx)
	inst := &instance{reg: reg, store: st, adm: adm, brk: brk, cache: cs, exec: ex, ctrl: ctrl, cancel: cancel, done: make(chan struct{})}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _ = adm.Run(runCtx) }()
	go func() { defer wg.Done(); inst.runErr = ctrl.Run(runCtx) }()
	go func() { wg.Wait(); close(inst.done) }()
	e.inst = inst
	return inst
}

// stop shuts the running instance down like SIGTERM to lanternd: runner
// containers are left running.
func (e *env) stop() {
	inst := e.inst
	if inst == nil {
		return
	}
	e.inst = nil
	inst.cancel()
	select {
	case <-inst.done:
	case <-time.After(2 * time.Minute):
		e.t.Errorf("controller did not stop within 2m")
	}
	if inst.runErr != nil && !errors.Is(inst.runErr, context.Canceled) {
		e.t.Errorf("controller.Run: %v", inst.runErr)
	}
	_ = inst.cache.Close()
	_ = inst.exec.Close()
	_ = inst.store.Close()
}

// apply stores the test repository. image "" uses the suite's stub image.
func (e *env) apply(profile, image string, env map[string]string) {
	e.t.Helper()
	require.NotNil(e.t, e.inst)
	if image == "" {
		image = stubImage
	}
	_, err := e.inst.ctrl.Apply(context.Background(), v1alpha1.Repository{
		Metadata: v1alpha1.ObjectMeta{Name: e.repo},
		Spec: v1alpha1.RepositorySpec{
			GitHub:            "acme/" + e.repo,
			CredentialRef:     credRef,
			Labels:            []string{"self-hosted", "lantern-e2e-" + e.suffix},
			Profile:           profile,
			MaxConcurrentJobs: 4,
			Image:             image,
			Env:               env,
			Canary:            v1alpha1.CanarySpec{Mode: v1alpha1.CanaryOff},
		},
	})
	require.NoError(e.t, err)
}

// waitRegistered waits for the listener session to be live.
func (e *env) waitRegistered() {
	e.t.Helper()
	eventually(e.t, time.Minute, "listener session registered", func() (bool, string) {
		r, err := e.inst.ctrl.Get(context.Background(), e.repo)
		if err != nil {
			return false, err.Error()
		}
		c := v1alpha1.FindCondition(r.Status.Conditions, v1alpha1.CondRunnerRegistered)
		if c == nil {
			return false, "no RunnerRegistered condition"
		}
		return c.Status == v1alpha1.ConditionTrue && e.gh.OpenSessions() == 1, fmt.Sprintf("%s: %s", c.Reason, c.Message)
	})
}

// runners returns every runner record of the repo (active and finished).
func (e *env) runners() []core.RunnerRecord {
	e.t.Helper()
	recs, err := e.inst.ctrl.Runners(context.Background(), e.repo)
	require.NoError(e.t, err)
	return recs
}

func (e *env) record(id string) (core.RunnerRecord, bool) {
	for _, r := range e.runners() {
		if r.ID == id {
			return r, true
		}
	}
	return core.RunnerRecord{}, false
}

// waitFinished waits until the runner's record is finished.
func (e *env) waitFinished(id string, within time.Duration) core.RunnerRecord {
	e.t.Helper()
	var rec core.RunnerRecord
	eventually(e.t, within, "runner "+id+" finished", func() (bool, string) {
		r, ok := e.record(id)
		rec = r
		if !ok {
			return false, "no record"
		}
		return r.FinishedAt != nil, "state " + r.State
	})
	return rec
}

// containers lists this test's runner containers (running or not).
func (e *env) containers() []container.Summary {
	e.t.Helper()
	cs, err := e.docker.ContainerList(context.Background(), container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", testLabel+"=1"), filters.Arg("label", executor.LabelRepo+"="+e.repo))})
	require.NoError(e.t, err)
	return cs
}

func (e *env) removeContainers() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	// A create request cut off by the controller's shutdown can still
	// complete in dockerd moments later, so sweep until two consecutive
	// lists a second apart come back empty.
	empty := 0
	for empty < 2 && ctx.Err() == nil {
		cs, err := e.docker.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
			filters.Arg("label", testLabel+"=1"), filters.Arg("label", executor.LabelRepo+"="+e.repo))})
		if err != nil {
			e.t.Errorf("cleanup: list containers: %v", err)
			return
		}
		if len(cs) == 0 {
			empty++
		} else {
			empty = 0
		}
		for _, c := range cs {
			if err := e.docker.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !client.IsErrNotFound(err) {
				e.t.Errorf("cleanup: remove container %s: %v", c.Names, err)
			}
		}
		if empty < 2 {
			time.Sleep(time.Second)
		}
	}
}

// snapshot is the admission budget snapshot of the running instance.
func (e *env) snapshot() core.BudgetSnapshot { return e.inst.adm.Snapshot() }

// leaseMeta reads a cache lease's on-disk metadata.
func (e *env) leaseMeta(id string) (inUse bool, ok bool) {
	data, err := os.ReadFile(filepath.Join(e.cacheDir(), e.repo, id, ".lease"))
	if err != nil {
		return false, false
	}
	var m struct {
		InUse bool `json:"inUse"`
	}
	if json.Unmarshal(data, &m) != nil {
		return false, false
	}
	return m.InUse, true
}

// metric returns the value of a counter or gauge series in the instance's
// registry (0 when absent).
func (e *env) metric(name string, labels map[string]string) float64 {
	e.t.Helper()
	mfs, err := e.inst.reg.Gather()
	require.NoError(e.t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			if matchLabels(m, labels) {
				switch {
				case m.Counter != nil:
					return m.Counter.GetValue()
				case m.Gauge != nil:
					return m.Gauge.GetValue()
				case m.Histogram != nil:
					return float64(m.Histogram.GetSampleCount())
				}
			}
		}
	}
	return 0
}

func matchLabels(m *dto.Metric, want map[string]string) bool {
	have := map[string]string{}
	for _, lp := range m.GetLabel() {
		have[lp.GetName()] = lp.GetValue()
	}
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

// ---- container event recorder ----

// eventLog records start/die events of this test's runner containers, so
// concurrency is measured exactly rather than sampled.
type eventLog struct {
	mu      sync.Mutex
	running map[string]bool
	maxConc int
	starts  []string // runner ids in start order
	cancel  context.CancelFunc
	done    chan struct{}
}

func (e *env) watchContainers() *eventLog {
	ctx, cancel := context.WithCancel(context.Background())
	l := &eventLog{running: map[string]bool{}, cancel: cancel, done: make(chan struct{})}
	msgs, errs := e.docker.Events(ctx, events.ListOptions{Filters: filters.NewArgs(
		filters.Arg("type", string(events.ContainerEventType)),
		filters.Arg("label", testLabel+"=1"),
		filters.Arg("label", executor.LabelRepo+"="+e.repo),
		filters.Arg("event", string(events.ActionStart)),
		filters.Arg("event", string(events.ActionDie)),
	)})
	go func() {
		defer close(l.done)
		for {
			select {
			case <-ctx.Done():
				return
			case err := <-errs:
				if ctx.Err() == nil {
					e.t.Errorf("docker events: %v", err)
				}
				return
			case m := <-msgs:
				id := m.Actor.Attributes[executor.LabelRunner]
				l.mu.Lock()
				switch m.Action {
				case events.ActionStart:
					l.running[id] = true
					l.starts = append(l.starts, id)
				case events.ActionDie:
					delete(l.running, id)
				}
				l.maxConc = max(l.maxConc, len(l.running))
				l.mu.Unlock()
			}
		}
	}()
	e.t.Cleanup(l.stop)
	return l
}

func (l *eventLog) stop() {
	l.cancel()
	<-l.done
}

func (l *eventLog) Max() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.maxConc
}

func (l *eventLog) Starts() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.starts...)
}

// ---- GitHub-side job simulator ----

// simulator plays the part of GitHub noticing a runner take and finish a
// job: it watches each JIT runner's phase file and reports JobStarted at
// job-start and JobCompleted at job-done (or when the runner disappears
// mid-job, e.g. after a timeout stop).
type simulator struct {
	e       *env
	mu      sync.Mutex
	started map[string]bool
	done    map[string]bool
	seen    map[string][]string // phases observed per runner, in order
	cancel  context.CancelFunc
	stopped chan struct{}
}

func newSimulator(e *env) *simulator {
	ctx, cancel := context.WithCancel(context.Background())
	s := &simulator{e: e, started: map[string]bool{}, done: map[string]bool{}, seen: map[string][]string{},
		cancel: cancel, stopped: make(chan struct{})}
	go s.loop(ctx)
	return s
}

func (s *simulator) stop() {
	s.cancel()
	<-s.stopped
}

func (s *simulator) loop(ctx context.Context) {
	defer close(s.stopped)
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, id := range s.e.gh.JITRunners() {
			s.mu.Lock()
			finished := s.done[id]
			s.mu.Unlock()
			if !finished {
				s.observe(id)
			}
		}
	}
}

func (s *simulator) observe(id string) {
	dir := filepath.Join(s.e.jobsDir(), id)
	phases, err := readPhaseNames(filepath.Join(dir, "meta", "phase"))
	_, statErr := os.Stat(dir)
	gone := errors.Is(statErr, os.ErrNotExist)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil && len(phases) > len(s.seen[id]) {
		s.seen[id] = phases
	}
	has := func(p string) bool {
		for _, x := range s.seen[id] {
			if x == p {
				return true
			}
		}
		return false
	}
	if has("job-start") && !s.started[id] {
		s.started[id] = true
		s.e.gh.jobStarted(id)
	}
	switch {
	case s.started[id] && has("job-done"):
		s.done[id] = true
		s.e.gh.jobCompleted(id, "succeeded")
	case s.started[id] && gone:
		s.done[id] = true
		s.e.gh.jobCompleted(id, "canceled")
	}
}

// Phases returns the phases the simulator saw for a runner.
func (s *simulator) Phases(id string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen[id]...)
}

func readPhaseNames(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 {
			out = append(out, fields[1])
		}
	}
	return out, sc.Err()
}

// ---- helpers ----

// eventually polls cond until it holds or the deadline passes; the last
// detail string is reported on failure.
func eventually(t *testing.T, within time.Duration, what string, cond func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(within)
	var detail string
	for {
		var ok bool
		ok, detail = cond()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s (last: %s)", within, what, detail)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func randHex(t testing.TB, n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func dockerClient(t testing.TB) *client.Client {
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

// testCPUSet pins runners to the first CPUs (at most two) so the cpuset
// limit is observable without assuming a core count.
func testCPUSet() string {
	if runtime.NumCPU() >= 2 {
		return "0-1"
	}
	return "0"
}

func testLogger(t *testing.T) *slog.Logger {
	level := slog.LevelWarn
	if os.Getenv("LANTERN_E2E_DEBUG") != "" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(tWriter{t}, &slog.HandlerOptions{Level: level}))
}

// tWriter sends log lines to t.Log so they are attached to the failing test.
type tWriter struct{ t *testing.T }

func (w tWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimRight(string(p), "\n"))
	return len(p), nil
}

// removeDataDir deletes a data dir that contains files owned by root (the
// inner dockerd runs as root in the privileged container). A short-lived,
// test-labelled container chowns them back to us first.
func removeDataDir(t *testing.T, cli *client.Client, dir string) {
	if err := os.RemoveAll(dir); err == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := fmt.Sprintf("chown -R %d:%d /d && chmod -R u+rwX /d", os.Getuid(), os.Getgid())
	resp, err := cli.ContainerCreate(ctx, &container.Config{
		Image:      baseImage,
		Entrypoint: []string{"sh", "-c", cmd},
		Labels:     map[string]string{testLabel: "1"},
		User:       "0:0",
	}, &container.HostConfig{
		Binds:       []string{dir + ":/d"},
		NetworkMode: "none",
	}, nil, nil, "")
	if err != nil {
		t.Errorf("cleanup: create chown container: %v", err)
		return
	}
	defer func() {
		_ = cli.ContainerRemove(context.Background(), resp.ID, container.RemoveOptions{Force: true, RemoveVolumes: true})
	}()
	if err := cli.ContainerStart(ctx, resp.ID, container.StartOptions{}); err != nil {
		t.Errorf("cleanup: start chown container: %v", err)
		return
	}
	waitC, errC := cli.ContainerWait(ctx, resp.ID, container.WaitConditionNotRunning)
	select {
	case <-waitC:
	case err := <-errC:
		t.Errorf("cleanup: wait chown container: %v", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Errorf("cleanup: remove data dir %s: %v", dir, err)
	}
}
