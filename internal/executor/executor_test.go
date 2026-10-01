package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

type harness struct {
	e      *Executor
	docker *fakeDocker
	quota  *fakeQuota
	clock  *fakeClock
	jobs   string
}

func newHarness(t *testing.T, mutate func(*Options)) *harness {
	t.Helper()
	h := &harness{docker: newFakeDocker(), quota: newFakeQuota(), clock: newFakeClock(), jobs: filepath.Join(t.TempDir(), "jobs")}
	opts := Options{
		JobsDir:        h.jobs,
		Slice:          "lantern.slice",
		CPUSet:         "2-5",
		Network:        "lantern-test",
		RegistryMirror: "http://mirror.invalid:5000",
		OOMScoreAdj:    800,
		StopGrace:      20 * time.Second,
		IdleTimeout:    15 * time.Minute,
		ExtraEnv:       map[string]string{"FROM_OPERATOR": "1", "SHARED": "operator"},
	}
	if mutate != nil {
		mutate(&opts)
	}
	e, err := newExecutor(opts, h.docker, h.quota, h.clock, testLogger())
	require.NoError(t, err)
	h.e = e
	return h
}

func testSpec(id string) core.RunnerSpec {
	return core.RunnerSpec{
		ID:        id,
		RepoName:  "demo",
		GitHub:    "acme/demo",
		JITConfig: "secret-jit",
		Image:     "runner:test",
		Profile: core.Profile{
			Name: "default", MemoryReserve: 2 << 30, MemoryLimit: 4 << 30, CPULimit: 2.5,
			DiskQuota: 25 << 30, PidsLimit: 8192, TmpfsSize: 1 << 30, Timeout: time.Hour,
		},
		Env:    map[string]string{"SHARED": "repo", "ACTIONS_RUNNER_INPUT_JITCONFIG": "evil"},
		Labels: map[string]string{"extra": "x", LabelManaged: "false"},
	}
}

func mountMap(ms []mount.Mount) map[string]string {
	out := map[string]string{}
	for _, m := range ms {
		out[m.Target] = m.Source
	}
	return out
}

func TestNewValidatesOptions(t *testing.T) {
	_, err := newExecutor(Options{}, newFakeDocker(), newFakeQuota(), nil, nil)
	require.ErrorContains(t, err, "JobsDir")
	_, err = newExecutor(Options{JobsDir: t.TempDir(), Runtime: "kata"}, newFakeDocker(), newFakeQuota(), nil, nil)
	require.ErrorContains(t, err, "unknown runtime")
	_, err = newExecutor(Options{JobsDir: t.TempDir()}, newFakeDocker(), nil, nil, nil)
	require.ErrorContains(t, err, "quota")

	e, err := newExecutor(Options{JobsDir: t.TempDir()}, newFakeDocker(), newFakeQuota(), nil, nil)
	require.NoError(t, err)
	require.Equal(t, RuntimeAuto, e.opts.Runtime)
	require.Equal(t, DefaultNetwork, e.opts.Network)
	require.Equal(t, defaultStopGrace, e.opts.StopGrace)
}

func TestResolveRuntime(t *testing.T) {
	with := map[string]system.RuntimeWithStatus{"runc": {}, sysboxRuntime: {}}
	without := map[string]system.RuntimeWithStatus{"runc": {}}
	tests := []struct {
		mode     string
		runtimes map[string]system.RuntimeWithStatus
		want     string
		warn     bool
		err      bool
	}{
		{RuntimeAuto, with, RuntimeSysbox, false, false},
		{RuntimeAuto, without, RuntimePrivileged, true, false},
		{RuntimeSysbox, with, RuntimeSysbox, false, false},
		{RuntimeSysbox, without, "", false, true},
		{RuntimePrivileged, with, RuntimePrivileged, true, false},
		{RuntimeNone, without, RuntimeNone, false, false},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/sysbox=%v", tt.mode, len(tt.runtimes) == 2), func(t *testing.T) {
			got, warnings, err := resolveRuntime(tt.mode, tt.runtimes)
			if tt.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
			require.Equal(t, tt.warn, len(warnings) > 0)
		})
	}
}

func TestPreflight(t *testing.T) {
	t.Run("creates isolated network and uses slice", func(t *testing.T) {
		h := newHarness(t, nil)
		require.NoError(t, h.e.Preflight(context.Background()))
		require.Equal(t, RuntimeSysbox, h.e.ResolvedRuntime())
		require.Empty(t, h.e.Warnings())
		require.Equal(t, "lantern.slice", h.e.cgroupParent)
		require.Len(t, h.docker.netCreates, 1)
		nc := h.docker.netCreates[0]
		require.Equal(t, "bridge", nc.Driver)
		require.Equal(t, "false", nc.Options[iccOption])
		require.Equal(t, "true", nc.Labels[LabelManaged])
		require.DirExists(t, h.jobs)

		// Second preflight reuses the network. The mirror network (ADR-018)
		// is per-job, created at Start, not here.
		require.NoError(t, h.e.Preflight(context.Background()))
		require.Len(t, h.docker.netCreates, 1)
	})

	t.Run("cgroupfs driver omits slice with warning", func(t *testing.T) {
		h := newHarness(t, nil)
		h.docker.info.CgroupDriver = "cgroupfs"
		require.NoError(t, h.e.Preflight(context.Background()))
		require.Empty(t, h.e.cgroupParent)
		require.Len(t, h.e.Warnings(), 1)
		require.Contains(t, h.e.Warnings()[0], "cgroupfs")
	})

	t.Run("privileged fallback warns", func(t *testing.T) {
		h := newHarness(t, nil)
		delete(h.docker.info.Runtimes, sysboxRuntime)
		require.NoError(t, h.e.Preflight(context.Background()))
		require.Equal(t, RuntimePrivileged, h.e.ResolvedRuntime())
		require.Len(t, h.e.Warnings(), 1)
		require.Contains(t, h.e.Warnings()[0], "privileged")
	})

	t.Run("existing network with icc warns", func(t *testing.T) {
		h := newHarness(t, nil)
		h.docker.networks["lantern-test"] = network.Inspect{Name: "lantern-test", Driver: "bridge"}
		require.NoError(t, h.e.Preflight(context.Background()))
		require.Empty(t, h.docker.netCreates)
		require.Len(t, h.e.Warnings(), 1)
		require.Contains(t, h.e.Warnings()[0], "inter-container")
	})

	errCases := []struct {
		name   string
		setup  func(*harness)
		mutate func(*Options)
		errSub string
	}{
		{"docker down", func(h *harness) { h.docker.infoErr = errors.New("connection refused") }, nil, "not reachable"},
		{"sysbox missing", func(h *harness) { delete(h.docker.info.Runtimes, sysboxRuntime) }, func(o *Options) { o.Runtime = RuntimeSysbox }, "sysbox"},
		{"bad slice", nil, func(o *Options) { o.Slice = "lantern" }, ".slice"},
		{"network create fails", func(h *harness) { h.docker.failNetCreate = errors.New("pool overlaps") }, nil, "pool overlaps"},
	}
	for _, tt := range errCases {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, tt.mutate)
			if tt.setup != nil {
				tt.setup(h)
			}
			require.ErrorContains(t, h.e.Preflight(context.Background()), tt.errSub)
			require.Empty(t, h.e.ResolvedRuntime())
		})
	}
}

func TestStartSuccess(t *testing.T) {
	h := newHarness(t, nil)
	spec := testSpec("lnt-demo-0000abcd")
	handle, err := h.e.Start(context.Background(), spec)
	require.NoError(t, err)

	c := h.docker.container(spec.ID)
	require.NotNil(t, c)
	require.True(t, c.state.Running)
	require.Equal(t, core.RunnerHandle{ID: spec.ID, RepoName: "demo", ContainerID: c.id, StartedAt: h.clock.Now()}, handle)

	jobDir := filepath.Join(h.jobs, spec.ID)
	for _, d := range []string{"work", "docker", "meta"} {
		require.DirExists(t, filepath.Join(jobDir, d))
	}
	limits, _ := h.quota.snapshot()
	require.Equal(t, map[string]int64{jobDir: 25 << 30}, limits)

	cfg, hc := c.cfg, c.host
	require.Equal(t, "runner:test", cfg.Image)
	require.Equal(t, spec.ID, cfg.Hostname)
	require.Equal(t, 20, *cfg.StopTimeout)
	require.Equal(t, []string{
		"ACTIONS_RUNNER_INPUT_JITCONFIG=secret-jit",
		"FROM_OPERATOR=1",
		"LANTERN_DOCKERD=1",
		"LANTERN_REGISTRY_MIRROR=http://mirror.invalid:5000",
		"LANTERN_RUNNER_ID=" + spec.ID,
		"SHARED=repo",
	}, cfg.Env)
	require.Equal(t, map[string]string{
		LabelManaged: "true", LabelRunner: spec.ID, LabelRepo: "demo",
		LabelCreated: fmt.Sprint(h.clock.Now().Unix()), LabelTimeout: "3600", LabelInstance: DefaultInstance, "extra": "x",
	}, cfg.Labels)

	require.Equal(t, map[string]string{
		workTarget:   filepath.Join(jobDir, "work"),
		metaTarget:   filepath.Join(jobDir, "meta"),
		dockerTarget: filepath.Join(jobDir, "docker"),
	}, mountMap(hc.Mounts))
	for _, m := range hc.Mounts {
		require.Equal(t, mount.TypeBind, m.Type)
		require.NotContains(t, m.Source, "docker.sock")
	}
	require.Empty(t, hc.Binds)

	require.Equal(t, container.NetworkMode("lantern-test"), hc.NetworkMode)
	require.Equal(t, container.RestartPolicyDisabled, hc.RestartPolicy.Name)
	require.False(t, hc.AutoRemove)
	require.True(t, *hc.Init)
	require.Equal(t, 800, hc.OomScoreAdj)
	require.False(t, hc.Privileged)
	require.Equal(t, sysboxRuntime, hc.Runtime)
	require.Equal(t, "lantern.slice", hc.CgroupParent)
	require.Equal(t, int64(4<<30), hc.Memory)
	require.Equal(t, int64(4<<30), hc.MemorySwap)
	require.Equal(t, int64(2<<30), hc.MemoryReservation)
	require.Equal(t, int64(2_500_000_000), hc.NanoCPUs)
	require.Equal(t, "2-5", hc.CpusetCpus)
	require.Equal(t, int64(8192), *hc.PidsLimit)
	require.Equal(t, []*container.Ulimit{{Name: "nofile", Soft: 1 << 20, Hard: 1 << 20}}, hc.Ulimits)
	require.Equal(t, map[string]string{"/tmp": fmt.Sprintf("rw,exec,nosuid,nodev,size=%d,mode=1777", 1<<30)}, hc.Tmpfs)
}

func TestStartVariants(t *testing.T) {
	t.Run("lease replaces job docker dir", func(t *testing.T) {
		h := newHarness(t, nil)
		leasePath := filepath.Join(t.TempDir(), "cache", "demo", "l1")
		spec := testSpec("lnt-demo-00000001")
		spec.Lease = &core.Lease{ID: "l1", RepoName: "demo", Path: leasePath}
		handle, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		require.Equal(t, "l1", handle.LeaseID)

		jobDir := filepath.Join(h.jobs, spec.ID)
		c := h.docker.container(spec.ID)
		require.Equal(t, map[string]string{
			workTarget:      filepath.Join(jobDir, "work"),
			metaTarget:      filepath.Join(jobDir, "meta"),
			dockerTarget:    filepath.Join(leasePath, "docker"),
			toolcacheTarget: filepath.Join(leasePath, "toolcache"),
			homeCacheTarget: filepath.Join(leasePath, "home"),
		}, mountMap(c.host.Mounts))
		require.NoDirExists(t, filepath.Join(jobDir, "docker"))
		require.Equal(t, "l1", c.cfg.Labels[LabelLease])
	})

	t.Run("runtime none has no inner docker", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.Runtime = RuntimeNone; o.RegistryMirror = "" })
		spec := testSpec("lnt-demo-00000002")
		spec.Profile.TmpfsSize, spec.Profile.PidsLimit, spec.Profile.Timeout = 0, 0, 0
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		c := h.docker.container(spec.ID)
		require.NotContains(t, mountMap(c.host.Mounts), dockerTarget)
		require.NoDirExists(t, filepath.Join(h.jobs, spec.ID, "docker"))
		require.Contains(t, c.cfg.Env, "LANTERN_DOCKERD=0")
		require.False(t, slices.ContainsFunc(c.cfg.Env, func(s string) bool { return strings.HasPrefix(s, envRegistryMirror) }))
		require.Empty(t, c.host.Runtime)
		require.False(t, c.host.Privileged)
		require.Nil(t, c.host.Tmpfs)
		require.Nil(t, c.host.PidsLimit)
		require.NotContains(t, c.cfg.Labels, LabelTimeout)
	})

	t.Run("privileged", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.Runtime = RuntimePrivileged; o.MaxJobDuration = 6 * time.Hour })
		spec := testSpec("lnt-demo-00000003")
		spec.Profile.Timeout = 0
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		c := h.docker.container(spec.ID)
		require.True(t, c.host.Privileged)
		require.Empty(t, c.host.Runtime)
		require.Equal(t, "21600", c.cfg.Labels[LabelTimeout], "falls back to MaxJobDuration")
	})

	t.Run("idle timeout override labelled when set", func(t *testing.T) {
		h := newHarness(t, nil)
		spec := testSpec("lnt-demo-00000005")
		spec.IdleTimeout = 90 * time.Second
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		c := h.docker.container(spec.ID)
		require.Equal(t, "90", c.cfg.Labels[LabelIdleTimeout])
	})

	t.Run("idle timeout override absent when unset", func(t *testing.T) {
		h := newHarness(t, nil)
		spec := testSpec("lnt-demo-00000006")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		c := h.docker.container(spec.ID)
		require.NotContains(t, c.cfg.Labels, LabelIdleTimeout)
	})

	t.Run("quota unsupported is skipped", func(t *testing.T) {
		h := newHarness(t, nil)
		h.quota.supported = false
		_, err := h.e.Start(context.Background(), testSpec("lnt-demo-00000004"))
		require.NoError(t, err)
		limits, _ := h.quota.snapshot()
		require.Empty(t, limits)
	})
}

// TestMirrorNetwork covers ADR-018: a job joins MirrorNetwork, with an
// explicit Docker link per configured mirror, only when a mirror is
// configured; it never links to another job.
// TestMirrorNetwork covers ADR-018: a runner that uses a mirror gets its
// own private network, joined only by that runner and the mirrors it uses;
// no two runners ever share a mirror network, torn down on cleanup.
func TestMirrorNetwork(t *testing.T) {
	t.Run("no mirrors configured: no network created or joined", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.RegistryMirror = "" })
		spec := testSpec("lnt-demo-10000001")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		require.Len(t, h.docker.netCreates, 1, "only the job network, from Preflight")
		require.Empty(t, h.docker.netConnects)

		require.NoError(t, h.e.Remove(context.Background(), spec.ID))
		require.Empty(t, h.docker.netRemoves, "nothing to tear down")
	})

	t.Run("registry mirror only: a private network joining the runner and the mirror", func(t *testing.T) {
		h := newHarness(t, nil) // harness default sets RegistryMirror=http://mirror.invalid:5000
		spec := testSpec("lnt-demo-10000002")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)

		wantNet := DefaultMirrorNetwork + "-" + spec.ID
		require.Len(t, h.docker.netCreates, 2, "the job network (Preflight) plus this runner's private mirror network")
		nc := h.docker.netCreates[1]
		require.True(t, nc.Internal, "no route out: mirrors reach their own uplink elsewhere")
		require.Contains(t, h.docker.networks, wantNet)

		c := h.docker.container(spec.ID)
		require.Len(t, h.docker.netConnects, 2)
		require.ElementsMatch(t, []netConnect{
			{network: wantNet, container: c.id},
			{network: wantNet, container: "mirror.invalid"},
		}, h.docker.netConnects)

		// Cleanup disconnects the mirror and removes the private network.
		require.NoError(t, h.e.Remove(context.Background(), spec.ID))
		require.Equal(t, []netConnect{{network: wantNet, container: "mirror.invalid"}}, h.docker.netDisconnects)
		require.Equal(t, []string{wantNet}, h.docker.netRemoves)
	})

	t.Run("all three mirrors: the runner plus each distinct mirror host join", func(t *testing.T) {
		h := newHarness(t, func(o *Options) {
			o.RegistryMirror = "http://lantern-mirror:5000"
			o.NpmMirror = "http://lantern-npm-mirror:4873"
			o.PipMirror = "http://lantern-npm-mirror:4873/pypi" // same host as npm: deduped
		})
		spec := testSpec("lnt-demo-10000003")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)

		wantNet := DefaultMirrorNetwork + "-" + spec.ID
		var joined []string
		for _, nc := range h.docker.netConnects {
			require.Equal(t, wantNet, nc.network)
			joined = append(joined, nc.container)
		}
		c := h.docker.container(spec.ID)
		require.ElementsMatch(t, []string{c.id, "lantern-mirror", "lantern-npm-mirror"}, joined)

		// The runner entrypoint protocol env vars are also set.
		require.Contains(t, c.cfg.Env, "LANTERN_REGISTRY_MIRROR=http://lantern-mirror:5000")
		require.Contains(t, c.cfg.Env, "LANTERN_NPM_MIRROR=http://lantern-npm-mirror:4873")
		require.Contains(t, c.cfg.Env, "LANTERN_PIP_MIRROR=http://lantern-npm-mirror:4873/pypi")
	})

	t.Run("two runners using the same mirror never share a network", func(t *testing.T) {
		h := newHarness(t, nil)
		specA := testSpec("lnt-demo-10000004")
		specB := testSpec("lnt-demo-10000005")
		_, err := h.e.Start(context.Background(), specA)
		require.NoError(t, err)
		_, err = h.e.Start(context.Background(), specB)
		require.NoError(t, err)

		require.Len(t, h.docker.netCreates, 3, "the job network (Preflight) plus one private mirror network per runner")
		netA := DefaultMirrorNetwork + "-" + specA.ID
		netB := DefaultMirrorNetwork + "-" + specB.ID
		require.NotEqual(t, netA, netB)
		require.Contains(t, h.docker.networks, netA)
		require.Contains(t, h.docker.networks, netB)
	})

	t.Run("custom mirror network prefix is used", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.MirrorNetwork = "custom-mirrors" })
		spec := testSpec("lnt-demo-10000006")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		require.Contains(t, h.docker.networks, "custom-mirrors-"+spec.ID)
	})

	t.Run("mirror network creation failure cleans up the container", func(t *testing.T) {
		h := newHarness(t, nil)
		h.docker.failNetCreate = errors.New("pool exhausted")
		_, err := h.e.Start(context.Background(), testSpec("lnt-demo-10000007"))
		require.ErrorContains(t, err, "pool exhausted")
		require.Zero(t, h.docker.count())
	})

	t.Run("teardown tolerates a network that was never created", func(t *testing.T) {
		h := newHarness(t, func(o *Options) { o.RegistryMirror = "" })
		spec := testSpec("lnt-demo-10000008")
		_, err := h.e.Start(context.Background(), spec)
		require.NoError(t, err)
		// A mirror now gets configured only in opts after Start already ran
		// without one; Remove must not fail even though no network for this
		// runner was ever created.
		h.e.opts.RegistryMirror = "http://mirror.invalid:5000"
		require.NoError(t, h.e.Remove(context.Background(), spec.ID))
	})
}

func TestStartFailuresCleanUp(t *testing.T) {
	tests := []struct {
		name      string
		setup     func(*harness)
		spec      func(*core.RunnerSpec)
		errSub    string
		quotaUsed bool
	}{
		{name: "invalid id", spec: func(s *core.RunnerSpec) { s.ID = "../../etc" }, errSub: "invalid runner id"},
		{name: "missing jit", spec: func(s *core.RunnerSpec) { s.JITConfig = "" }, errSub: "JITConfig"},
		{name: "bad env key", spec: func(s *core.RunnerSpec) { s.Env["A=B"] = "x" }, errSub: "invalid environment"},
		{name: "reserve over limit", spec: func(s *core.RunnerSpec) { s.Profile.MemoryReserve = 8 << 30 }, errSub: "more than its"},
		{name: "docker down", setup: func(h *harness) { h.docker.infoErr = errors.New("refused") }, errSub: "not reachable"},
		{name: "image missing", setup: func(h *harness) { h.docker.images = nil }, errSub: "image runner:test not found; run `lantern.sh build`"},
		{name: "quota fails", setup: func(h *harness) { h.quota.setErr = errors.New("EDQUOT") }, errSub: "EDQUOT"},
		{name: "create fails", setup: func(h *harness) { h.docker.failCreate = errors.New("bad mount") }, errSub: "create container: bad mount", quotaUsed: true},
		{name: "mirror network connect fails", setup: func(h *harness) { h.docker.failNetConnect = errors.New("link target missing") }, errSub: "join mirror network", quotaUsed: true},
		{name: "start fails", setup: func(h *harness) { h.docker.failStart = errors.New("sysbox error") }, errSub: "start container: sysbox error", quotaUsed: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, nil)
			if tt.setup != nil {
				tt.setup(h)
			}
			spec := testSpec("lnt-demo-deadbeef")
			if tt.spec != nil {
				tt.spec(&spec)
			}
			_, err := h.e.Start(context.Background(), spec)
			require.ErrorContains(t, err, tt.errSub)
			require.NotContains(t, err.Error(), "secret-jit")

			require.Zero(t, h.docker.count(), "no container left behind")
			require.NoDirExists(t, filepath.Join(h.jobs, "lnt-demo-deadbeef"))
			limits, cleared := h.quota.snapshot()
			require.Empty(t, limits, "quota released")
			if tt.quotaUsed {
				require.Equal(t, []string{filepath.Join(h.jobs, "lnt-demo-deadbeef")}, cleared)
			}
		})
	}
}

func TestStartRefusesExistingJobDir(t *testing.T) {
	h := newHarness(t, nil)
	spec := testSpec("lnt-demo-00000005")
	require.NoError(t, os.MkdirAll(filepath.Join(h.jobs, spec.ID, "work"), 0o755))
	_, err := h.e.Start(context.Background(), spec)
	require.ErrorContains(t, err, "already exists")
	require.DirExists(t, filepath.Join(h.jobs, spec.ID, "work"), "someone else's dir is left alone")
}

func TestStopAndRemove(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	spec := testSpec("lnt-demo-00000006")
	_, err := h.e.Start(ctx, spec)
	require.NoError(t, err)
	jobDir := filepath.Join(h.jobs, spec.ID)

	require.NoError(t, h.e.Stop(ctx, spec.ID, 0))
	require.Len(t, h.docker.stops, 1)
	require.Equal(t, ReasonStopped, readStopReason(jobDir))
	require.NoError(t, h.e.Stop(ctx, spec.ID, time.Second), "stopping a stopped runner is a no-op")
	require.Len(t, h.docker.stops, 1)

	require.NoError(t, h.e.Remove(ctx, spec.ID))
	require.Zero(t, h.docker.count())
	require.NoDirExists(t, jobDir)
	_, cleared := h.quota.snapshot()
	require.Equal(t, []string{jobDir}, cleared)

	require.NoError(t, h.e.Remove(ctx, spec.ID), "idempotent")
	require.NoError(t, h.e.Stop(ctx, spec.ID, 0), "idempotent")
	require.ErrorContains(t, h.e.Remove(ctx, "../x"), "invalid runner id")
}

func TestForeignContainerIsNotTouched(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	_, err := h.docker.ContainerCreate(ctx, &container.Config{Labels: map[string]string{}}, &container.HostConfig{}, nil, nil, "lnt-demo-00000007")
	require.NoError(t, err)
	require.ErrorContains(t, h.e.Remove(ctx, "lnt-demo-00000007"), "not a lantern runner")
	require.ErrorContains(t, h.e.Stop(ctx, "lnt-demo-00000007", 0), "not a lantern runner")
	require.Equal(t, 1, h.docker.count())
}

func TestRemoveReportsPermissionProblems(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove anything")
	}
	h := newHarness(t, nil)
	jobDir := filepath.Join(h.jobs, "lnt-demo-00000008")
	locked := filepath.Join(jobDir, "docker", "locked")
	require.NoError(t, os.MkdirAll(locked, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "f"), nil, 0o644))
	require.NoError(t, os.Chmod(locked, 0o500))
	t.Cleanup(func() { os.Chmod(locked, 0o755) })

	err := h.e.Remove(context.Background(), "lnt-demo-00000008")
	require.ErrorContains(t, err, "must run as root")
	_, cleared := h.quota.snapshot()
	require.Empty(t, cleared, "quota kept while files remain")
}

func TestList(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	a, err := h.e.Start(ctx, testSpec("lnt-demo-0000000a"))
	require.NoError(t, err)
	spec := testSpec("lnt-demo-0000000b")
	spec.Lease = &core.Lease{ID: "lease-b", Path: filepath.Join(t.TempDir(), "l")}
	b, err := h.e.Start(ctx, spec)
	require.NoError(t, err)
	h.docker.exit(b.ContainerID, 0, false)
	// A managed container with a broken label is ignored.
	_, err = h.docker.ContainerCreate(ctx, &container.Config{Labels: map[string]string{LabelManaged: "true", LabelRunner: "Bad_ID"}}, &container.HostConfig{}, nil, nil, "junk")
	require.NoError(t, err)
	// Unmanaged containers are not listed.
	_, err = h.docker.ContainerCreate(ctx, &container.Config{Labels: map[string]string{}}, &container.HostConfig{}, nil, nil, "other")
	require.NoError(t, err)

	got, err := h.e.List(ctx)
	require.NoError(t, err)
	slices.SortFunc(got, func(x, y core.RunnerHandle) int { return strings.Compare(x.ID, y.ID) })
	require.Equal(t, []core.RunnerHandle{a, b}, got)

	h.docker.failList = errors.New("boom")
	_, err = h.e.List(ctx)
	require.ErrorContains(t, err, "boom")
}

func TestClassify(t *testing.T) {
	started := phases{PhaseBoot: time.Unix(1, 0), PhaseJobStart: time.Unix(2, 0)}
	booted := phases{PhaseBoot: time.Unix(1, 0), PhaseRunnerStart: time.Unix(2, 0)}
	tests := []struct {
		name   string
		f      exitFacts
		reason string
		infra  bool
	}{
		{"job finished", exitFacts{ExitCode: 0, Phases: started}, ReasonCompleted, false},
		{"exit 0 without phases", exitFacts{ExitCode: 0, Phases: phases{}}, ReasonCompleted, false},
		{"bad config", exitFacts{ExitCode: 64, Phases: booted}, ReasonBadConfig, true},
		{"dockerd failed", exitFacts{ExitCode: 65}, ReasonDockerdFailed, true},
		{"register failed", exitFacts{ExitCode: 66}, ReasonRegisterFailed, true},
		{"out of disk after job start", exitFacts{ExitCode: 67, Phases: started}, ReasonOutOfDisk, true},
		{"crash before job", exitFacts{ExitCode: 1, Phases: booted}, "exit-1", true},
		{"crash during job", exitFacts{ExitCode: 1, Phases: started}, "exit-1", false},
		{"sigkill before job", exitFacts{ExitCode: 137, Phases: phases{}}, "exit-137", true},
		{"oom before job", exitFacts{ExitCode: 137, OOMKilled: true, Phases: booted}, ReasonOOMKilled, true},
		{"oom during job", exitFacts{ExitCode: 137, OOMKilled: true, Phases: started}, ReasonOOMKilled, false},
		{"oom with exit 0", exitFacts{ExitCode: 0, OOMKilled: true, Phases: started}, ReasonOOMKilled, false},
		{"timeout kill", exitFacts{ExitCode: 143, Phases: started, StopReason: ReasonTimeout}, ReasonTimeout, false},
		{"idle kill", exitFacts{ExitCode: 143, Phases: booted, StopReason: ReasonIdleTimeout}, ReasonIdleTimeout, false},
		{"operator stop", exitFacts{ExitCode: 66, StopReason: ReasonStopped}, ReasonStopped, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, infra := classify(tt.f)
			require.Equal(t, tt.reason, reason)
			require.Equal(t, tt.infra, infra)
		})
	}
}

func TestReadPhases(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "phase")

	p, err := readPhases(path)
	require.NoError(t, err)
	require.Empty(t, p, "missing file")

	require.NoError(t, os.WriteFile(path, []byte("100 boot\n\ngarbage\nx job-start\n105 dockerd-ready\n110 job-start build #3\n120 job-start again\n130 exit 0\n"), 0o644))
	p, err = readPhases(path)
	require.NoError(t, err)
	require.Equal(t, phases{
		PhaseBoot: time.Unix(100, 0), PhaseDockerdReady: time.Unix(105, 0),
		PhaseJobStart: time.Unix(110, 0), PhaseExit: time.Unix(130, 0),
	}, p)

	// A symlink planted by the container is not followed.
	secret := filepath.Join(dir, "secret")
	require.NoError(t, os.WriteFile(secret, []byte("1 job-start\n"), 0o600))
	link := filepath.Join(dir, "link")
	require.NoError(t, os.Symlink(secret, link))
	p, err = readPhases(link)
	require.NoError(t, err)
	require.Empty(t, p)

	// A FIFO must not block us.
	fifo := filepath.Join(dir, "fifo")
	require.NoError(t, syscall.Mkfifo(fifo, 0o644))
	p, err = readPhases(fifo)
	require.NoError(t, err)
	require.Empty(t, p)

	// Only the tail of a huge file is read.
	big := filepath.Join(dir, "big")
	junk := strings.Repeat("0 junk padding padding padding\n", 2*maxPhaseRead/31)
	require.NoError(t, os.WriteFile(big, []byte("1 job-start\n"+junk+"200 job-done\n"), 0o644))
	p, err = readPhases(big)
	require.NoError(t, err)
	require.False(t, p.reached(PhaseJobStart))
	require.True(t, p.reached(PhaseJobDone))
}

func TestStopReasonFirstWins(t *testing.T) {
	dir := t.TempDir()
	require.Empty(t, readStopReason(dir))
	require.NoError(t, writeStopReason(dir, ReasonTimeout))
	require.NoError(t, writeStopReason(dir, ReasonStopped))
	require.Equal(t, ReasonTimeout, readStopReason(dir))
}

func TestOverdue(t *testing.T) {
	created := time.Unix(1000, 0)
	jobAt := created.Add(10 * time.Minute)
	started := phases{PhaseJobStart: jobAt}
	tests := []struct {
		name    string
		now     time.Time
		timeout time.Duration
		idle    time.Duration
		ph      phases
		want    string
	}{
		{"fresh", created.Add(time.Minute), time.Hour, 15 * time.Minute, phases{}, ""},
		{"idle", created.Add(16 * time.Minute), time.Hour, 15 * time.Minute, phases{PhaseBoot: created}, ReasonIdleTimeout},
		{"idle disabled", created.Add(16 * time.Minute), time.Hour, 0, phases{}, ""},
		{"idle disabled but lifetime cap", created.Add(61 * time.Minute), time.Hour, 0, phases{}, ReasonTimeout},
		{"job running, long after create", jobAt.Add(59 * time.Minute), time.Hour, 15 * time.Minute, started, ""},
		{"job over timeout", jobAt.Add(61 * time.Minute), time.Hour, 15 * time.Minute, started, ReasonTimeout},
		{"no timeout", jobAt.Add(100 * time.Hour), 0, 15 * time.Minute, started, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, overdue(tt.now, created, tt.timeout, tt.idle, tt.ph))
		})
	}
}

func writePhase(t *testing.T, h *harness, id, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(h.jobs, id, "meta", "phase"), []byte(content), 0o644))
}

func TestWatchdogStopsOverdueRunners(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	now := h.clock.Now()

	busy := testSpec("lnt-demo-000000b1")
	_, err := h.e.Start(ctx, busy)
	require.NoError(t, err)
	writePhase(t, h, busy.ID, fmt.Sprintf("%d boot\n%d job-start\n", now.Unix(), now.Add(time.Minute).Unix()))

	idle := testSpec("lnt-demo-000000b2")
	_, err = h.e.Start(ctx, idle)
	require.NoError(t, err)
	writePhase(t, h, idle.ID, fmt.Sprintf("%d boot\n%d runner-start\n", now.Unix(), now.Unix()))

	// 16 minutes in: only the idle runner is overdue.
	h.clock.Advance(16 * time.Minute)
	require.NoError(t, h.e.sweep(ctx))
	require.Equal(t, []string{h.docker.container(idle.ID).id}, h.docker.stops)
	require.Equal(t, ReasonIdleTimeout, readStopReason(filepath.Join(h.jobs, idle.ID)))

	// Past the busy runner's one hour job timeout.
	h.clock.Advance(50 * time.Minute)
	require.NoError(t, h.e.sweep(ctx))
	require.Len(t, h.docker.stops, 2)
	require.Equal(t, ReasonTimeout, readStopReason(filepath.Join(h.jobs, busy.ID)))

	// Stopped runners are not running any more, so nothing else happens.
	require.NoError(t, h.e.sweep(ctx))
	require.Len(t, h.docker.stops, 2)
}

// TestWatchdogPerRunnerIdleTimeoutOverride verifies a warm-pool-style
// RunnerSpec.IdleTimeout is honoured per container instead of the daemon's
// global Options.IdleTimeout, and that a runner without an override still
// uses the global default (min=0 / no-warm-pool regression guard).
func TestWatchdogPerRunnerIdleTimeoutOverride(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil) // global IdleTimeout 15m
	now := h.clock.Now()

	short := testSpec("lnt-demo-000000d1")
	short.IdleTimeout = 2 * time.Minute
	_, err := h.e.Start(ctx, short)
	require.NoError(t, err)
	writePhase(t, h, short.ID, fmt.Sprintf("%d boot\n", now.Unix()))

	normal := testSpec("lnt-demo-000000d2")
	_, err = h.e.Start(ctx, normal)
	require.NoError(t, err)
	writePhase(t, h, normal.ID, fmt.Sprintf("%d boot\n", now.Unix()))

	// Past the 2m override but well under the 15m global default: only the
	// overridden runner is reaped.
	h.clock.Advance(3 * time.Minute)
	require.NoError(t, h.e.sweep(ctx))
	require.Equal(t, []string{h.docker.container(short.ID).id}, h.docker.stops)
	require.Equal(t, ReasonIdleTimeout, readStopReason(filepath.Join(h.jobs, short.ID)))

	// Past the global default too.
	h.clock.Advance(13 * time.Minute)
	require.NoError(t, h.e.sweep(ctx))
	require.Len(t, h.docker.stops, 2)
	require.Equal(t, ReasonIdleTimeout, readStopReason(filepath.Join(h.jobs, normal.ID)))
}

func TestWatchdogLoopUsesClock(t *testing.T) {
	h := newHarness(t, nil)
	_, err := h.e.Start(context.Background(), testSpec("lnt-demo-000000c1"))
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.e.watchdog(ctx); close(done) }()

	waitFor(t, "watchdog waiting", func() bool { return h.clock.pending() == 1 })
	h.clock.Advance(20 * time.Minute) // beyond IdleTimeout and one interval
	waitFor(t, "idle runner stopped", func() bool {
		h.docker.mu.Lock()
		defer h.docker.mu.Unlock()
		return len(h.docker.stops) == 1
	})
	cancel()
	<-done
}

func runExecutor(t *testing.T, h *harness) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- h.e.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errc:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	return cancel, errc
}

func recvExit(t *testing.T, h *harness) core.ExitInfo {
	t.Helper()
	select {
	case info, ok := <-h.e.Exits():
		require.True(t, ok, "exits closed")
		return info
	case <-time.After(5 * time.Second):
		t.Fatal("no exit received")
		return core.ExitInfo{}
	}
}

func requireNoExit(t *testing.T, h *harness) {
	t.Helper()
	select {
	case info := <-h.e.Exits():
		t.Fatalf("unexpected exit %+v", info)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestRunEmitsClassifiedExits(t *testing.T) {
	h := newHarness(t, nil)
	stream := newFakeStream()
	h.docker.streams <- stream

	ctx := context.Background()
	ok, err := h.e.Start(ctx, testSpec("lnt-demo-000000d1"))
	require.NoError(t, err)
	oom, err := h.e.Start(ctx, testSpec("lnt-demo-000000d2"))
	require.NoError(t, err)
	writePhase(t, h, ok.ID, "1 boot\n2 job-start\n3 job-done\n")
	writePhase(t, h, oom.ID, "1 boot\n")

	runExecutor(t, h)

	stream.msgs <- h.docker.exit(ok.ContainerID, 0, false)
	info := recvExit(t, h)
	require.Equal(t, core.ExitInfo{ID: ok.ID, RepoName: "demo", ContainerID: ok.ContainerID, ExitCode: 0,
		Reason: ReasonCompleted, FinishedAt: time.Unix(1_700_000_000, 0).UTC(), LastPhase: PhaseJobDone}, info)

	stream.msgs <- h.docker.exit(oom.ContainerID, 137, true)
	info = recvExit(t, h)
	require.Equal(t, oom.ID, info.ID)
	require.True(t, info.OOMKilled)
	require.True(t, info.Infra)
	require.Equal(t, ReasonOOMKilled, info.Reason)

	// Duplicate die events are not re-emitted.
	msg := h.docker.exit(ok.ContainerID, 0, false)
	stream.msgs <- msg
	requireNoExit(t, h)

	// A container removed before we inspect it is classified from the event.
	gone, err := h.e.Start(ctx, testSpec("lnt-demo-000000d3"))
	require.NoError(t, err)
	msg = h.docker.exit(gone.ContainerID, 66, false)
	require.NoError(t, h.docker.ContainerRemove(ctx, gone.ContainerID, container.RemoveOptions{Force: true, RemoveVolumes: true}))
	stream.msgs <- msg
	info = recvExit(t, h)
	require.Equal(t, gone.ID, info.ID)
	require.Equal(t, 66, info.ExitCode)
	require.Equal(t, ReasonRegisterFailed, info.Reason)
	require.True(t, info.Infra)

	f := h.docker.eventFilters[0].Filters
	require.ElementsMatch(t, []string{"die", "oom"}, f.Get("event"))
	require.Equal(t, []string{"container"}, f.Get("type"))
	require.Equal(t, []string{LabelManaged + "=true"}, f.Get("label"))
}

func TestRunWatchdogTimeoutIsNotInfra(t *testing.T) {
	h := newHarness(t, nil)
	stream := newFakeStream()
	h.docker.streams <- stream
	ctx := context.Background()
	r, err := h.e.Start(ctx, testSpec("lnt-demo-000000e1"))
	require.NoError(t, err)
	writePhase(t, h, r.ID, fmt.Sprintf("%d job-start\n", h.clock.Now().Unix()))
	runExecutor(t, h)

	h.clock.Advance(2 * time.Hour)
	require.NoError(t, h.e.sweep(ctx))
	stream.msgs <- h.docker.exit(r.ContainerID, 143, false)
	info := recvExit(t, h)
	require.Equal(t, ReasonTimeout, info.Reason)
	require.False(t, info.Infra)
}

func TestRunReconnectsAndReconciles(t *testing.T) {
	h := newHarness(t, nil)
	first, third := newFakeStream(), newFakeStream()
	h.docker.streams <- first
	h.docker.streams <- newFakeStream()
	h.docker.streams <- third

	ctx := context.Background()
	a, err := h.e.Start(ctx, testSpec("lnt-demo-000000f1"))
	require.NoError(t, err)
	b, err := h.e.Start(ctx, testSpec("lnt-demo-000000f2"))
	require.NoError(t, err)
	writePhase(t, h, b.ID, "1 job-start\n")

	runExecutor(t, h)
	first.msgs <- h.docker.exit(a.ContainerID, 65, false)
	require.Equal(t, ReasonDockerdFailed, recvExit(t, h).Reason)

	// dockerd restarts: the stream breaks and b exits while we are away.
	h.docker.mu.Lock()
	h.docker.failList = errors.New("daemon restarting") // first reconnect attempt fails
	h.docker.mu.Unlock()
	first.errs <- errors.New("unexpected EOF")
	h.docker.exit(b.ContainerID, 1, false)

	// Backoff 1s, then the reconnect's reconcile fails (backoff 2s), then it
	// succeeds and finds b's exit. Both waits run on the fake clock.
	waitFor(t, "first backoff", func() bool { return h.clock.pending() >= 2 }) // watchdog + backoff
	h.clock.Advance(time.Second)
	waitFor(t, "second backoff", func() bool {
		h.docker.mu.Lock()
		defer h.docker.mu.Unlock()
		return len(h.docker.eventFilters) == 2 && h.clock.pending() >= 2
	})
	h.docker.mu.Lock()
	h.docker.failList = nil
	h.docker.mu.Unlock()
	h.clock.Advance(2 * time.Second)

	info := recvExit(t, h)
	require.Equal(t, b.ID, info.ID)
	require.Equal(t, "exit-1", info.Reason)
	require.False(t, info.Infra)

	// The live stream may also deliver b's die; it must not be re-emitted,
	// and a's earlier exit must not be replayed by reconcile.
	third.msgs <- h.docker.exit(b.ContainerID, 1, false)
	requireNoExit(t, h)
}

func TestRunClosesExitsAndRejectsSecondRun(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- h.e.Run(ctx) }()
	waitFor(t, "running", h.e.running.Load)
	require.ErrorContains(t, h.e.Run(ctx), "more than once")
	cancel()
	require.NoError(t, <-errc)
	_, open := <-h.e.Exits()
	require.False(t, open)
}

func TestRunAdoptsExitedRunnersOnBoot(t *testing.T) {
	h := newHarness(t, nil)
	r, err := h.e.Start(context.Background(), testSpec("lnt-demo-000000a1"))
	require.NoError(t, err)
	h.docker.exit(r.ContainerID, 0, false) // exited while lanternd was down
	runExecutor(t, h)
	info := recvExit(t, h)
	require.Equal(t, r.ID, info.ID)
	require.Equal(t, ReasonCompleted, info.Reason)

	// After Remove the container is forgotten, so nothing lingers.
	require.NoError(t, h.e.Remove(context.Background(), r.ID))
	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	require.Empty(t, h.e.reported)
}

func TestStartRemovesContainerWhenCreateIsCutOff(t *testing.T) {
	h := newHarness(t, nil)
	h.docker.failCreateAfterCreate = context.Canceled
	_, err := h.e.Start(context.Background(), testSpec("lnt-demo-000000c1"))
	require.ErrorIs(t, err, context.Canceled)

	h.docker.mu.Lock()
	defer h.docker.mu.Unlock()
	require.Empty(t, h.docker.containers, "container created by the cut-off call is removed by name")
}

func TestReconcileReportsNeverStartedContainers(t *testing.T) {
	h := newHarness(t, nil)
	h.docker.failStart = errors.New("interrupted")
	h.docker.failRemove = errors.New("docker busy") // leave the created container behind
	_, err := h.e.Start(context.Background(), testSpec("lnt-demo-000000c2"))
	require.Error(t, err)
	h.docker.failStart, h.docker.failRemove = nil, nil

	h.docker.mu.Lock()
	require.Len(t, h.docker.containers, 1)
	for _, c := range h.docker.containers {
		c.created = h.clock.Now().Add(-neverStartedGrace - time.Minute).Unix()
	}
	h.docker.mu.Unlock()

	runExecutor(t, h)
	info := recvExit(t, h)
	require.Equal(t, "lnt-demo-000000c2", info.ID)
	require.True(t, info.Infra, "never reached job-start")
}

func TestReconcileLeavesFreshlyCreatedContainers(t *testing.T) {
	h := newHarness(t, nil)
	h.docker.failStart = errors.New("interrupted")
	h.docker.failRemove = errors.New("docker busy")
	_, err := h.e.Start(context.Background(), testSpec("lnt-demo-000000c3"))
	require.Error(t, err)
	h.docker.failStart, h.docker.failRemove = nil, nil
	h.docker.mu.Lock()
	for _, c := range h.docker.containers {
		c.created = h.clock.Now().Unix() // a concurrent Start may be about to start it
	}
	h.docker.mu.Unlock()

	runExecutor(t, h)
	requireNoExit(t, h)
}

type fakePeaks struct {
	mu    sync.Mutex
	peaks map[string]int64 // container ID -> memory.peak; absent = cgroup gone
}

func (f *fakePeaks) read(id string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.peaks[id]
	if !ok {
		return 0, errors.New("cgroup not found")
	}
	return v, nil
}

func (f *fakePeaks) set(id string, v int64, alive bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !alive {
		delete(f.peaks, id)
		return
	}
	f.peaks[id] = v
}

func TestMemoryPeakSampledWhileRunning(t *testing.T) {
	fp := &fakePeaks{peaks: map[string]int64{}}
	h := newHarness(t, func(o *Options) { o.MemoryPeak = fp.read })
	stream := newFakeStream()
	h.docker.streams <- stream
	ctx := context.Background()

	done, err := h.e.Start(ctx, testSpec("lnt-demo-000000p1"))
	require.NoError(t, err)
	oom, err := h.e.Start(ctx, testSpec("lnt-demo-000000p2"))
	require.NoError(t, err)
	short, err := h.e.Start(ctx, testSpec("lnt-demo-000000p3"))
	require.NoError(t, err)
	ts := h.clock.Now().Unix()
	writePhase(t, h, done.ID, fmt.Sprintf("%[1]d boot\n%[1]d dockerd-ready\n%[1]d runner-start\n%[1]d job-start\n%[1]d job-done\n", ts))
	writePhase(t, h, oom.ID, fmt.Sprintf("%[1]d boot\n%[1]d dockerd-ready\n%[1]d runner-start\n%[1]d job-start\n", ts))

	fp.set(done.ContainerID, 3<<30, true)
	fp.set(oom.ContainerID, 2<<30, true)
	require.NoError(t, h.e.sweep(ctx))
	fp.set(done.ContainerID, 1<<30, true) // a lower reading never lowers the peak
	require.NoError(t, h.e.sweep(ctx))

	runExecutor(t, h)

	fp.set(done.ContainerID, 0, false)
	stream.msgs <- h.docker.exit(done.ContainerID, 0, false)
	info := recvExit(t, h)
	require.Equal(t, int64(3<<30), info.MemoryPeak)
	require.Equal(t, PhaseJobDone, info.LastPhase)

	fp.set(oom.ContainerID, 4080218931, true)
	stream.msgs <- events.Message{Type: events.ContainerEventType, Action: events.ActionOOM,
		Actor: events.Actor{ID: oom.ContainerID, Attributes: map[string]string{LabelRunner: oom.ID}}}
	waitFor(t, "oom event sampled", func() bool {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		return h.e.peaks[oom.ContainerID].peak == 4080218931
	})
	fp.set(oom.ContainerID, 0, false)
	stream.msgs <- h.docker.exit(oom.ContainerID, 137, true)
	info = recvExit(t, h)
	require.True(t, info.OOMKilled)
	require.Equal(t, int64(4080218931), info.MemoryPeak)
	require.Equal(t, PhaseJobStart, info.LastPhase)

	stream.msgs <- h.docker.exit(short.ContainerID, 66, false)
	info = recvExit(t, h)
	require.Zero(t, info.MemoryPeak)
	require.Empty(t, info.LastPhase)

	h.e.mu.Lock()
	defer h.e.mu.Unlock()
	require.Empty(t, h.e.peaks, "samples are dropped once the exit is reported")
}

type fakeUsage struct {
	mu      sync.Mutex
	samples map[string]memSample // absent = cgroup gone
}

func (f *fakeUsage) read(id string) (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.samples[id]
	if !ok {
		return 0, 0, errors.New("cgroup not found")
	}
	return v.peak, v.resident, nil
}

func (f *fakeUsage) set(id string, peak, resident int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.samples[id] = memSample{peak, resident}
}

func (f *fakeUsage) gone(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.samples, id)
}

// TestResidentPeakSampledWhileRunning: the resident peak is the running max
// of every sweep and the OOM sample, independent of memory.peak, which
// includes page cache.
func TestResidentPeakSampledWhileRunning(t *testing.T) {
	fu := &fakeUsage{samples: map[string]memSample{}}
	h := newHarness(t, func(o *Options) {
		o.MemoryUsage = fu.read
		o.MemoryPeak = func(string) (int64, error) { return 1 << 40, nil }
	})
	stream := newFakeStream()
	h.docker.streams <- stream
	ctx := context.Background()

	build, err := h.e.Start(ctx, testSpec("lnt-demo-000000r1"))
	require.NoError(t, err)
	oom, err := h.e.Start(ctx, testSpec("lnt-demo-000000r2"))
	require.NoError(t, err)

	fu.set(build.ContainerID, 6<<30, 2<<30)
	fu.set(oom.ContainerID, 1<<30, 1<<30)
	require.NoError(t, h.e.sweep(ctx))
	fu.set(build.ContainerID, 6<<30, 3<<30)
	require.NoError(t, h.e.sweep(ctx))
	fu.set(build.ContainerID, 6<<30, 1<<30)
	require.NoError(t, h.e.sweep(ctx))

	runExecutor(t, h)

	fu.gone(build.ContainerID)
	stream.msgs <- h.docker.exit(build.ContainerID, 0, false)
	info := recvExit(t, h)
	require.Equal(t, int64(6<<30), info.MemoryPeak)
	require.Equal(t, int64(3<<30), info.MemoryPeakResident, "max over sweeps, never lowered")

	fu.set(oom.ContainerID, 4<<30, 4<<30-1<<20)
	stream.msgs <- events.Message{Type: events.ContainerEventType, Action: events.ActionOOM,
		Actor: events.Actor{ID: oom.ContainerID, Attributes: map[string]string{LabelRunner: oom.ID}}}
	waitFor(t, "oom event sampled", func() bool {
		h.e.mu.Lock()
		defer h.e.mu.Unlock()
		return h.e.peaks[oom.ContainerID].resident == 4<<30-1<<20
	})
	fu.gone(oom.ContainerID)
	stream.msgs <- h.docker.exit(oom.ContainerID, 137, true)
	info = recvExit(t, h)
	require.Equal(t, int64(4<<30-1<<20), info.MemoryPeakResident)
	require.Equal(t, int64(4<<30), info.MemoryPeak)
}

func TestPhasesLast(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"", ""},
		{"1 boot\n", PhaseBoot},
		{"1 boot\n2 dockerd-ready\n", PhaseDockerdReady},
		{"1 boot\n2 runner-start\n", PhaseRunnerStart}, // runtime none: no dockerd
		{"1 boot\n2 dockerd-ready\n3 runner-start\n4 job-start x\n5 job-done\n6 exit 0\n", PhaseJobDone},
	} {
		require.Equal(t, tc.want, parsePhases([]byte(tc.file)).last(), tc.file)
	}
}

func TestInstanceScoping(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(o *Options) { o.Instance = "prod" })
	other, err := newExecutor(Options{JobsDir: h.jobs, Instance: "e2e-1234", IdleTimeout: time.Minute}, h.docker, h.quota, h.clock, testLogger())
	require.NoError(t, err)
	legacy, err := newExecutor(Options{JobsDir: h.jobs}, h.docker, h.quota, h.clock, testLogger())
	require.NoError(t, err)

	mine, err := h.e.Start(ctx, testSpec("lnt-demo-000000i1"))
	require.NoError(t, err)
	theirs, err := other.Start(ctx, testSpec("lnt-demo-000000i2"))
	require.NoError(t, err)
	old, err := legacy.Start(ctx, testSpec("lnt-demo-000000i3"))
	require.NoError(t, err)
	require.Equal(t, "e2e-1234", h.docker.container(theirs.ID).cfg.Labels[LabelInstance])
	h.docker.mu.Lock()
	delete(h.docker.lookup(old.ID).cfg.Labels, LabelInstance) // created before the label existed
	h.docker.mu.Unlock()

	ids := func(e *Executor) []string {
		hs, err := e.List(ctx)
		require.NoError(t, err)
		var out []string
		for _, h := range hs {
			out = append(out, h.ID)
		}
		return out
	}
	require.Equal(t, []string{mine.ID}, ids(h.e))
	require.Equal(t, []string{theirs.ID}, ids(other))
	require.Equal(t, []string{old.ID}, ids(legacy), "unlabelled containers belong to the default instance")

	require.ErrorContains(t, h.e.Stop(ctx, theirs.ID, time.Second), `belongs to lantern instance "e2e-1234"`)
	require.Error(t, h.e.Remove(ctx, old.ID))
	require.Empty(t, h.docker.stops)

	// Idle for longer than every IdleTimeout: each sweep stops only its own.
	h.clock.Advance(time.Hour)
	require.NoError(t, other.sweep(ctx))
	require.Equal(t, []string{theirs.ContainerID}, h.docker.stops)

	// Exits of other instances' containers are never reported.
	stream := newFakeStream()
	h.docker.streams <- stream
	runExecutor(t, h)
	stream.msgs <- h.docker.exit(old.ContainerID, 0, false)
	stream.msgs <- h.docker.exit(mine.ContainerID, 0, false)
	info := recvExit(t, h)
	require.Equal(t, mine.ID, info.ID)
	requireNoExit(t, h)
}

func TestInstanceMustBeALabel(t *testing.T) {
	_, err := newExecutor(Options{JobsDir: t.TempDir(), Instance: "Bad Name"}, newFakeDocker(), newFakeQuota(), nil, testLogger())
	require.ErrorContains(t, err, "instance")
}
