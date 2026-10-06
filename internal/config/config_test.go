package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
)

// hostFacts is a typical 16-CPU, 32Gi host with sysbox and xfs quotas.
func hostFacts() core.HostFacts {
	return core.HostFacts{
		NumCPU:          16,
		MemTotal:        32 << 30,
		CgroupV2:        true,
		SystemdCgroup:   true,
		DockerRuntimes:  []string{"io.containerd.runc.v2", "runc", SysboxRuntime},
		DataDirFS:       "xfs",
		XFSProjectQuota: true,
		DataDirBytes:    200 << 30,
	}
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lantern.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func TestLoad(t *testing.T) {
	p := writeFile(t, `
dataDir: /srv/lantern
resources:
  cpus: "2-7"
  memoryBudget: 8Gi
runner:
  maxJobDuration: 2h
  extraEnv: {FOO: bar}
profiles:
  xl: {memoryReserve: 6Gi, memoryLimit: 12Gi, cpuLimit: 8}
breaker:
  backoff: [30s, 2m]
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	require.Equal(t, "/srv/lantern", cfg.DataDir)
	require.Equal(t, "2-7", cfg.Resources.CPUs)
	require.Equal(t, 2*time.Hour, cfg.Runner.MaxJobDuration.Duration)
	require.Equal(t, "bar", cfg.Runner.ExtraEnv["FOO"])
	require.Equal(t, 8.0, cfg.Profiles["xl"].CPULimit)
	require.Equal(t, []Duration{{30 * time.Second}, {2 * time.Minute}}, cfg.Breaker.Backoff)
}

func TestLoadErrors(t *testing.T) {
	tests := []struct {
		name, yaml, wantErr string
	}{
		{"unknown top-level field", "dataDirr: /x\n", `unknown field "dataDirr"`},
		{"unknown nested field", "resources:\n  memoryBudgt: 1Gi\n", `unknown field "memoryBudgt"`},
		{"bad duration", "runner:\n  idleTimeout: soon\n", "invalid duration"},
		{"numeric duration", "runner:\n  idleTimeout: 15\n", "must be a string"},
		{"bad size", "resources:\n  memoryBudget: lots\n", "resources.memoryBudget: invalid size"},
		{"relative path", "dataDir: data\n", `dataDir: "data" must be an absolute path`},
		{"bad cpuset", "resources:\n  cpus: 9-3\n", "resources.cpus"},
		{"bad runtime", "runner:\n  runtime: kata\n", `runner.runtime: "kata" is not one of`},
		{"bad quota", "disk:\n  quota: ext4\n", "disk.quota"},
		{"evict above stop", "disk:\n  evictAtPercent: 90\n", "evictAtPercent (90) must be below stopAtPercent (85)"},
		{"percent range", "disk:\n  stopAtPercent: 150\n", "disk.stopAtPercent: 150 out of range"},
		{"cpu weight range", "resources:\n  cpuWeight: 20000\n", "resources.cpuWeight"},
		{"psi over 100", "resources:\n  maxIOPressure: 120\n", "maxIOPressure: 120 exceeds 100"},
		{"bad profile name", "profiles:\n  Big: {memoryReserve: 1Gi, memoryLimit: 2Gi, cpuLimit: 1}\n", "profiles.Big"},
		{"negative backoff", "breaker:\n  backoff: [-1m]\n", "breaker.backoff[0]"},
		{"bad log level", "logLevel: loud\n", "logLevel"},
		{"bad env name", "runner:\n  extraEnv: {\"A=B\": x}\n", "runner.extraEnv"},
		{"not yaml", "resources: [\n", "yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeFile(t, tt.yaml))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}

	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.ErrorContains(t, err, "read config")
}

func TestValidateSocketPathLength(t *testing.T) {
	sock := func(n int) string { return "/" + strings.Repeat("s", n-1) }
	require.NoError(t, Config{Socket: sock(107)}.Validate())
	err := Config{Socket: sock(108)}.Validate()
	require.EqualError(t, err, "socket path is 108 bytes; unix sockets allow at most 107 — use a shorter path such as /run/lantern/lantern.sock")
	_, _, err = Resolve(Config{Socket: sock(200)}, hostFacts())
	require.ErrorContains(t, err, "socket path is 200 bytes")
}

func TestValidateReportsAllProblems(t *testing.T) {
	err := Config{DataDir: "rel", LogLevel: "loud", Runner: Runner{Runtime: "x"}}.Validate()
	require.ErrorContains(t, err, "dataDir")
	require.ErrorContains(t, err, "logLevel")
	require.ErrorContains(t, err, "runner.runtime")
}

func TestValidateRejectsNegativeWarmPoolMax(t *testing.T) {
	err := Config{Defaults: RepoDefaults{WarmPoolMax: -1}}.Validate()
	require.ErrorContains(t, err, "defaults.warmPoolMax")
}

func TestValidateRejectsBadPackageCache(t *testing.T) {
	err := Config{PackageCache: PackageCache{MaxBytes: "not-a-size", PruneInterval: Duration{-time.Minute}}}.Validate()
	require.ErrorContains(t, err, "packageCache.maxBytes")
	require.ErrorContains(t, err, "packageCache.pruneInterval")
}

func TestValidateRejectsBadSharedImages(t *testing.T) {
	err := Config{Cache: Cache{SharedImages: SharedImages{
		Images: []string{"ubuntu:24.04", "", "node 22"}, MaxBytes: "not-a-size", RefreshInterval: Duration{-time.Hour},
	}}}.Validate()
	require.ErrorContains(t, err, "cache.sharedImages.images[1]: empty image reference")
	require.ErrorContains(t, err, `cache.sharedImages.images[2]: "node 22" must not contain whitespace`)
	require.ErrorContains(t, err, "cache.sharedImages.maxBytes")
	require.ErrorContains(t, err, "cache.sharedImages.refreshInterval")
}

func TestResolveSharedImagesDisabledByDefault(t *testing.T) {
	r, warnings, err := Resolve(Config{Cache: Cache{SharedImages: SharedImages{Images: []string{"ubuntu:24.04"}}}}, hostFacts())
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.False(t, r.Cache.SharedImages.Enabled)
	// Listing images without enabling is not an error: Dir/defaults still
	// resolve so an operator can stage the list ahead of flipping enabled.
	require.Equal(t, []string{"ubuntu:24.04"}, r.Cache.SharedImages.Images)
}

func TestResolveSharedImagesEnabledWithNoImagesWarns(t *testing.T) {
	enabled := true
	r, warnings, err := Resolve(Config{Cache: Cache{SharedImages: SharedImages{Enabled: &enabled}}}, hostFacts())
	require.NoError(t, err)
	require.True(t, r.Cache.SharedImages.Enabled)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "cache.sharedImages.images is empty")
}

func TestResolveDefaults(t *testing.T) {
	r, warnings, err := Resolve(Config{}, hostFacts())
	require.NoError(t, err)
	require.Empty(t, warnings)

	require.Equal(t, "/var/lib/lantern", r.DataDir)
	require.Equal(t, "/var/lib/lantern/state.db", r.StateDB)
	require.Equal(t, "/var/lib/lantern/jobs", r.JobsDir)
	require.Equal(t, "/var/lib/lantern/cache", r.CacheDir)
	require.Equal(t, "/run/lantern/lantern.sock", r.Socket)
	require.Equal(t, "/etc/lantern/credentials", r.CredentialsDir)
	require.Equal(t, "/etc/lantern/repos.d", r.ReposDir)
	require.Equal(t, "127.0.0.1:9477", r.MetricsAddr)

	res := r.Resources
	require.Equal(t, "lantern.slice", res.Slice)
	require.Equal(t, "4-15", res.CPUs) // 16/4 = 4 reserved
	require.Equal(t, 12, res.CPUCount)
	require.Equal(t, 25, res.CPUWeight)
	require.Equal(t, 25, res.IOWeight)
	require.Equal(t, 20.0, res.MaxMemoryPressure)
	require.Equal(t, 40.0, res.MaxIOPressure)
	require.Equal(t, 0.0, res.MaxCPUPressure)
	require.Equal(t, 800, res.OOMScoreAdj)
	require.Equal(t, 64, res.MaxRunners)
	wantBudget := int64(32<<30) * 35 / 100 >> 20 << 20
	require.Equal(t, wantBudget, res.MemoryBudget)
	require.Equal(t, wantBudget+wantBudget/5, res.MemoryMax)

	require.Equal(t, ResolvedDisk{EvictAtPercent: 70, StopAtPercent: 85, MinFree: 20 << 30, MinFreeInodesPercent: 5, Quota: QuotaXFS}, r.Disk)
	require.Equal(t, RuntimeSysbox, r.Runner.Runtime)
	require.Equal(t, DefaultImage, r.Runner.Image)
	require.Equal(t, 6*time.Hour, r.Runner.MaxJobDuration)
	require.Equal(t, 15*time.Minute, r.Runner.IdleTimeout)
	require.Equal(t, 30*time.Second, r.Runner.StopGrace)
	require.Equal(t, ResolvedCache{
		Enabled: true, MaxLeasesPerRepo: 4, MaxBytesPerRepo: 40 << 30, MaxTotalBytes: 100 << 30, TTL: 168 * time.Hour, GCInterval: 10 * time.Minute,
		SharedImages: ResolvedSharedImages{MaxBytes: 10 << 30, RefreshInterval: 24 * time.Hour, Dir: "/var/lib/lantern/shared-image-store"},
	}, r.Cache)
	require.Empty(t, r.Runner.NpmMirror)
	require.Empty(t, r.Runner.PipMirror)
	require.Equal(t, ResolvedPackageCache{MaxBytes: 20 << 30, PruneInterval: 15 * time.Minute}, r.PackageCache)
	require.Equal(t, ResolvedBreaker{Threshold: 3, Backoff: []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}}, r.Breaker)
	require.Equal(t, 30*time.Minute, r.Alerts.MinInterval)
	require.Equal(t, ResolvedRepoDefaults{Labels: []string{"self-hosted", "lantern"}, MaxConcurrentJobs: 8, Profile: "default", PreflightInterval: 6 * time.Hour, WarmPoolMax: 3}, r.Defaults)

	require.Equal(t, core.Profile{Name: "light", MemoryReserve: 1 << 30, MemoryLimit: res.MemoryMax, CPULimit: 2, DiskQuota: 15 << 30, PidsLimit: 8192, Timeout: 6 * time.Hour}, r.Profiles["light"])
	require.Equal(t, core.Profile{Name: "default", MemoryReserve: 2 << 30, MemoryLimit: res.MemoryMax, CPULimit: 4, DiskQuota: 25 << 30, PidsLimit: 8192, Timeout: 6 * time.Hour}, r.Profiles["default"])
	require.Equal(t, core.Profile{Name: "heavy", MemoryReserve: 4 << 30, MemoryLimit: res.MemoryMax, CPULimit: 6, DiskQuota: 40 << 30, PidsLimit: 8192, Timeout: 6 * time.Hour}, r.Profiles["heavy"])
}

func TestResolveExplicit(t *testing.T) {
	disabled, enabled := false, true
	cfg := Config{
		DataDir:     "/data/ci/",
		StateDB:     "/var/db/lantern.db",
		MetricsAddr: "off",
		LogLevel:    "debug",
		Resources:   Resources{CPUs: "9,4-8", MemoryBudget: "10Gi", MemoryMax: "12Gi", MaxCPUPressure: 50, MaxIOPressure: -1},
		Disk:        Disk{Quota: "none", MinFree: "5G"},
		Runner:      Runner{Runtime: "none", MaxJobDuration: Duration{time.Hour}, NpmMirror: "http://lantern-npm-mirror:4873", PipMirror: "http://lantern-pip-mirror:3141/root/pypi/+simple/"},
		Cache: Cache{Enabled: &disabled, MaxTotalBytes: "30Gi", SharedImages: SharedImages{
			Enabled: &enabled, Images: []string{"ubuntu:24.04", "postgres:17"}, MaxBytes: "8Gi", RefreshInterval: Duration{6 * time.Hour},
		}},
		PackageCache: PackageCache{MaxBytes: "5Gi", PruneInterval: Duration{30 * time.Minute}},
		Breaker:      Breaker{Threshold: 5, Backoff: []Duration{{time.Second}}},
		Defaults:     RepoDefaults{Labels: []string{"self-hosted", "ci"}, Profile: "light"},
	}
	r, warnings, err := Resolve(cfg, hostFacts())
	require.NoError(t, err)
	require.Empty(t, warnings)
	require.Equal(t, "/data/ci", r.DataDir)
	require.Equal(t, "/var/db/lantern.db", r.StateDB)
	require.Equal(t, "/data/ci/jobs", r.JobsDir)
	require.Empty(t, r.MetricsAddr)
	require.Equal(t, "debug", strings.ToLower(r.LogLevel.String()))
	require.Equal(t, "4-9", r.Resources.CPUs)
	require.Equal(t, 6, r.Resources.CPUCount)
	require.Equal(t, int64(10<<30), r.Resources.MemoryBudget)
	require.Equal(t, int64(12<<30), r.Resources.MemoryMax)
	require.Equal(t, 50.0, r.Resources.MaxCPUPressure)
	require.Equal(t, -1.0, r.Resources.MaxIOPressure)
	require.Equal(t, QuotaNone, r.Disk.Quota)
	require.Equal(t, int64(5e9), r.Disk.MinFree)
	require.Equal(t, RuntimeNone, r.Runner.Runtime)
	require.Equal(t, "http://lantern-npm-mirror:4873", r.Runner.NpmMirror)
	require.Equal(t, "http://lantern-pip-mirror:3141/root/pypi/+simple/", r.Runner.PipMirror)
	require.Equal(t, ResolvedPackageCache{MaxBytes: 5 << 30, PruneInterval: 30 * time.Minute}, r.PackageCache)
	require.False(t, r.Cache.Enabled)
	require.Equal(t, int64(30<<30), r.Cache.MaxTotalBytes)
	require.Equal(t, ResolvedSharedImages{
		Enabled: true, Images: []string{"ubuntu:24.04", "postgres:17"}, MaxBytes: 8 << 30, RefreshInterval: 6 * time.Hour,
		Dir: "/data/ci/shared-image-store",
	}, r.Cache.SharedImages)
	require.Equal(t, 5, r.Breaker.Threshold)
	require.Equal(t, []time.Duration{time.Second}, r.Breaker.Backoff)
	require.Equal(t, []string{"self-hosted", "ci"}, r.Defaults.Labels)
	require.Equal(t, "light", r.Defaults.Profile)
	// Profile timeouts default to the configured max job duration.
	require.Equal(t, time.Hour, r.Profiles["default"].Timeout)
}

func TestResolveProfiles(t *testing.T) {
	cfg := Config{
		Resources: Resources{MemoryBudget: "10Gi", MemoryMax: "12Gi"},
		Profiles: map[string]Profile{
			// Partial override: only the reservation changes.
			"default": {MemoryReserve: "3Gi"},
			// New profile: unset fields inherit from the resolved default.
			"gpu": {MemoryLimit: "6Gi", TmpfsSize: "1Gi", Timeout: Duration{time.Hour}, PidsLimit: 100},
			// Exceeds the cpuset and MemoryMax: clamped with warnings.
			"huge": {MemoryReserve: "11Gi", MemoryLimit: "16Gi", CPULimit: 32},
		},
	}
	r, warnings, err := Resolve(cfg, hostFacts())
	require.NoError(t, err)

	require.Equal(t, core.Profile{Name: "default", MemoryReserve: 3 << 30, MemoryLimit: 12 << 30, CPULimit: 4, DiskQuota: 25 << 30, PidsLimit: 8192, Timeout: 6 * time.Hour}, r.Profiles["default"])
	require.Equal(t, core.Profile{Name: "gpu", MemoryReserve: 3 << 30, MemoryLimit: 6 << 30, CPULimit: 4, DiskQuota: 25 << 30, PidsLimit: 100, TmpfsSize: 1 << 30, Timeout: time.Hour}, r.Profiles["gpu"])
	require.Contains(t, r.Profiles, "light")
	require.Contains(t, r.Profiles, "heavy")

	huge := r.Profiles["huge"]
	require.Equal(t, 12.0, huge.CPULimit)
	require.Equal(t, int64(12<<30), huge.MemoryLimit)
	require.Equal(t, int64(10<<30), huge.MemoryReserve) // lowered to the budget
	require.Len(t, warnings, 3)
	require.Contains(t, warnings[0], "cpuLimit 32 clamped to the 12 CPUs")
	require.Contains(t, warnings[1], "memoryLimit 16Gi clamped to resources.memoryMax 12Gi")
	require.Contains(t, warnings[2], "memoryReserve 11Gi lowered to 10Gi")
}

func TestResolveAutoMemoryBudget(t *testing.T) {
	tests := []struct {
		name        string
		total, othr int64
		want        int64
		wantWarn    string
		wantErr     string
	}{
		{name: "35 percent", total: 64 << 30, want: int64(64<<30) * 35 / 100 >> 20 << 20},
		{name: "minus other slices", total: 32 << 30, othr: 12 << 30, want: 7168 << 20},
		{name: "floor 2Gi", total: 5 << 30, want: 2 << 30},
		{name: "headroom caps floor", total: 3 << 30, want: 1 << 30, wantWarn: "only 1Gi"},
		{name: "nothing left", total: 4 << 30, othr: 3 << 30, wantErr: "no memory left for CI"},
		{name: "unknown memory", total: 0, wantErr: "host memory unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := hostFacts()
			f.MemTotal, f.OtherMemoryMin = tt.total, tt.othr
			r, warnings, err := Resolve(Config{}, f)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, r.Resources.MemoryBudget)
			if tt.wantWarn != "" {
				require.Contains(t, strings.Join(warnings, "\n"), tt.wantWarn)
			}
			for _, p := range r.Profiles {
				require.LessOrEqual(t, p.MemoryReserve, r.Resources.MemoryBudget)
				require.LessOrEqual(t, p.MemoryLimit, r.Resources.MemoryMax)
			}
		})
	}
}

func TestResolveAutoCPUs(t *testing.T) {
	tests := []struct {
		ncpu, reserved int
		want           string
		wantWarn       string
		wantErr        string
	}{
		{ncpu: 16, want: "4-15"},
		{ncpu: 8, want: "2-7"},
		{ncpu: 4, want: "1-3"},
		{ncpu: 2, want: "1"},
		{ncpu: 1, want: "0", wantWarn: "single-CPU host"},
		{ncpu: 16, reserved: 2, want: "2-15"},
		{ncpu: 4, reserved: 4, wantErr: "leaves no CPUs"},
		{ncpu: 0, wantErr: "CPU count unknown"},
	}
	for _, tt := range tests {
		f := hostFacts()
		f.NumCPU = tt.ncpu
		r, warnings, err := Resolve(Config{Resources: Resources{ReservedCPUs: tt.reserved, MemoryBudget: "4Gi"}}, f)
		if tt.wantErr != "" {
			require.ErrorContains(t, err, tt.wantErr)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tt.want, r.Resources.CPUs, "ncpu=%d", tt.ncpu)
		if tt.wantWarn != "" {
			require.Contains(t, strings.Join(warnings, "\n"), tt.wantWarn)
		}
	}
}

func TestResolveHostDegradation(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		facts    func(*core.HostFacts)
		wantWarn string
		wantErr  string
		check    func(t *testing.T, r Resolved)
	}{
		{
			name:     "no sysbox falls back to privileged",
			facts:    func(f *core.HostFacts) { f.DockerRuntimes = []string{"runc"} },
			wantWarn: "sysbox-runc is not registered",
			check:    func(t *testing.T, r Resolved) { require.Equal(t, RuntimePrivileged, r.Runner.Runtime) },
		},
		{
			name:     "docker unknown",
			facts:    func(f *core.HostFacts) { f.DockerRuntimes = nil },
			wantWarn: "docker runtimes unknown",
		},
		{
			name:     "explicit sysbox missing",
			cfg:      Config{Runner: Runner{Runtime: "sysbox"}},
			facts:    func(f *core.HostFacts) { f.DockerRuntimes = []string{"runc"} },
			wantWarn: "runners will fail to start",
			check:    func(t *testing.T, r Resolved) { require.Equal(t, RuntimeSysbox, r.Runner.Runtime) },
		},
		{
			name:     "explicit privileged",
			cfg:      Config{Runner: Runner{Runtime: "privileged"}},
			wantWarn: "--privileged",
		},
		{
			name:     "no xfs quota",
			facts:    func(f *core.HostFacts) { f.DataDirFS, f.XFSProjectQuota = "ext4", false },
			wantWarn: "(ext4) has no XFS project quota",
			check:    func(t *testing.T, r Resolved) { require.Equal(t, QuotaNone, r.Disk.Quota) },
		},
		{
			name:    "xfs required but missing",
			cfg:     Config{Disk: Disk{Quota: "xfs"}},
			facts:   func(f *core.HostFacts) { f.DataDirFS, f.XFSProjectQuota = "ext4", false },
			wantErr: "xfs requested but the data dir is on ext4",
		},
		{
			name:     "cgroup v1",
			facts:    func(f *core.HostFacts) { f.CgroupV2 = false },
			wantWarn: "cgroup v2 not detected",
		},
		{
			name:     "cgroupfs driver",
			facts:    func(f *core.HostFacts) { f.SystemdCgroup = false },
			wantWarn: "systemd cgroup driver",
		},
		{
			name:     "volume size unknown",
			facts:    func(f *core.HostFacts) { f.DataDirBytes = 0 },
			wantWarn: "cache.maxTotalBytes is unlimited",
			check:    func(t *testing.T, r Resolved) { require.Zero(t, r.Cache.MaxTotalBytes) },
		},
		{
			name:     "cpuset beyond host",
			cfg:      Config{Resources: Resources{CPUs: "0-31"}},
			wantWarn: "beyond the 16 this host reports",
		},
		{
			name:     "budget above available",
			cfg:      Config{Resources: Resources{MemoryBudget: "40Gi"}},
			wantWarn: "exceeds memory not reserved",
		},
		{
			name:    "memoryMax below budget",
			cfg:     Config{Resources: Resources{MemoryBudget: "10Gi", MemoryMax: "8Gi"}},
			wantErr: "memoryMax (8Gi) is below resources.memoryBudget (10Gi)",
		},
		{
			name:    "zero budget",
			cfg:     Config{Resources: Resources{MemoryBudget: "0"}},
			wantErr: "memoryBudget must be positive",
		},
		{
			name:    "slice name",
			cfg:     Config{Resources: Resources{Slice: "ci"}},
			wantErr: `"ci" must end in .slice`,
		},
		{
			name:    "unknown default profile",
			cfg:     Config{Defaults: RepoDefaults{Profile: "tiny"}},
			wantErr: `profile "tiny" is not defined (have default, heavy, light)`,
		},
		{
			name:    "reserve above limit",
			cfg:     Config{Profiles: map[string]Profile{"default": {MemoryLimit: "1Gi"}}},
			wantErr: "profile default: memoryReserve 2Gi exceeds memoryLimit 1Gi",
		},
		{
			name:     "timeout clamp",
			cfg:      Config{Profiles: map[string]Profile{"light": {Timeout: Duration{12 * time.Hour}}}},
			wantWarn: "timeout 12h clamped to runner.maxJobDuration 6h",
			check:    func(t *testing.T, r Resolved) { require.Equal(t, 6*time.Hour, r.Profiles["light"].Timeout) },
		},
		{
			name:     "tmpfs larger than limit",
			cfg:      Config{Profiles: map[string]Profile{"light": {MemoryLimit: "2Gi", TmpfsSize: "3Gi"}}},
			wantWarn: "a full /tmp will OOM the job",
		},
		{
			name:     "per-repo default above global cap",
			cfg:      Config{Resources: Resources{MaxRunners: 4}},
			wantWarn: "exceeds resources.maxRunners (4)",
		},
		{
			name:    "validation runs first",
			cfg:     Config{DataDir: "relative"},
			wantErr: "must be an absolute path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := hostFacts()
			if tt.facts != nil {
				tt.facts(&f)
			}
			r, warnings, err := Resolve(tt.cfg, f)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			if tt.wantWarn != "" {
				require.Contains(t, strings.Join(warnings, "\n"), tt.wantWarn)
			}
			if tt.check != nil {
				tt.check(t, r)
			}
		})
	}
}

// The shipped example must stay loadable and resolve to the documented defaults.
func TestExampleConfig(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "examples", "lantern.yaml"))
	require.NoError(t, err)
	got, _, err := Resolve(cfg, hostFacts())
	require.NoError(t, err)
	want, _, err := Resolve(Config{}, hostFacts())
	require.NoError(t, err)
	require.Equal(t, want, got, "examples/lantern.yaml must show the defaults")
}

func TestResolveConsole(t *testing.T) {
	tests := []struct {
		name     string
		cfg      Config
		want     ResolvedConsole
		wantWarn string
		wantErr  string
	}{
		{name: "defaults", want: ResolvedConsole{Addr: "127.0.0.1:9480", KeyFile: "/etc/lantern/credentials/console.key"}},
		{name: "key follows credentialsDir", cfg: Config{CredentialsDir: "/srv/lantern/creds/"},
			want: ResolvedConsole{Addr: "127.0.0.1:9480", KeyFile: "/srv/lantern/creds/console.key"}},
		{name: "off", cfg: Config{Console: Console{Addr: "off"}}, want: ResolvedConsole{KeyFile: "/etc/lantern/credentials/console.key"}},
		{name: "explicit", cfg: Config{Console: Console{Addr: "[::1]:8080", KeyFile: "/run/k"}}, want: ResolvedConsole{Addr: "[::1]:8080", KeyFile: "/run/k"}},
		{name: "non-loopback warns", cfg: Config{Console: Console{Addr: "0.0.0.0:9480"}},
			want: ResolvedConsole{Addr: "0.0.0.0:9480", KeyFile: "/etc/lantern/credentials/console.key"}, wantWarn: "not a loopback address"},
		{name: "bad addr", cfg: Config{Console: Console{Addr: "9480"}}, wantErr: "console.addr"},
		{name: "bad port", cfg: Config{Console: Console{Addr: "127.0.0.1:http"}}, wantErr: "invalid port"},
		{name: "relative key file", cfg: Config{Console: Console{KeyFile: "console.key"}}, wantErr: "console.keyFile"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, warnings, err := Resolve(tt.cfg, hostFacts())
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, r.Console)
			if tt.wantWarn != "" {
				require.Contains(t, strings.Join(warnings, "\n"), tt.wantWarn)
			} else {
				require.NotContains(t, strings.Join(warnings, "\n"), "console")
			}
		})
	}
}

func TestResolveBurstableMemory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		profiles  map[string]Profile
		wantLimit map[string]int64
		wantWarn  string
		noWarn    bool
		wantErr   string
	}{
		{
			name:      "built-ins burst to memoryMax",
			wantLimit: map[string]int64{"light": 7 << 30, "default": 7 << 30, "heavy": 7 << 30},
			noWarn:    true,
		},
		{
			name:      "explicit limit honoured",
			profiles:  map[string]Profile{"light": {MemoryLimit: "1536Mi"}, "fenced": {MemoryReserve: "1Gi", MemoryLimit: "3Gi"}},
			wantLimit: map[string]int64{"light": 1536 << 20, "fenced": 3 << 30, "default": 7 << 30},
			noWarn:    true,
		},
		{
			name:      "custom profile inherits burst from default",
			profiles:  map[string]Profile{"big": {MemoryReserve: "3Gi"}},
			wantLimit: map[string]int64{"big": 7 << 30},
		},
		{
			name:      "old example value kept in an installed config",
			profiles:  map[string]Profile{"default": {MemoryReserve: "2Gi", MemoryLimit: "4Gi"}},
			wantLimit: map[string]int64{"default": 4 << 30},
			wantWarn:  "profile default: memoryLimit 4Gi (the old example value)",
		},
		{
			name:     "explicit limit below reserve still fails",
			profiles: map[string]Profile{"x": {MemoryReserve: "3Gi", MemoryLimit: "2Gi"}},
			wantErr:  "memoryReserve 3Gi exceeds memoryLimit 2Gi",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{Resources: Resources{MemoryBudget: "6Gi", MemoryMax: "7Gi"}, Profiles: tc.profiles}
			r, warnings, err := Resolve(cfg, hostFacts())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			for name, want := range tc.wantLimit {
				require.Equal(t, want, r.Profiles[name].MemoryLimit, name)
			}
			if tc.wantWarn != "" {
				require.Contains(t, strings.Join(warnings, "\n"), tc.wantWarn)
			}
			if tc.noWarn {
				require.NotContains(t, strings.Join(warnings, "\n"), "memoryLimit")
			}
		})
	}
}

func TestResolveInstance(t *testing.T) {
	r, _, err := Resolve(Config{}, hostFacts())
	require.NoError(t, err)
	require.Equal(t, "default", r.Instance)

	r, _, err = Resolve(Config{Instance: "ci-2"}, hostFacts())
	require.NoError(t, err)
	require.Equal(t, "ci-2", r.Instance)

	_, err = Parse([]byte("instance: Prod_1\n"))
	require.ErrorContains(t, err, `instance: "Prod_1" must be a lowercase DNS label`)
}

func TestSliceIOPressureDefaultAndValidation(t *testing.T) {
	r, _, err := Resolve(Config{}, hostFacts())
	require.NoError(t, err)
	require.Equal(t, 20.0, r.Resources.MaxSliceIOPressure)

	require.ErrorContains(t, Config{Resources: Resources{MaxSliceIOPressure: 101}}.Validate(), "resources.maxSliceIOPressure")
	require.NoError(t, Config{Resources: Resources{MaxSliceIOPressure: -1}}.Validate(), "negative disables the gate")
}
