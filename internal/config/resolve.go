package config

import (
	"cmp"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fastcode/lantern/internal/core"
)

// Static defaults. Host-derived defaults are computed in Resolve.
const (
	DefaultDataDir           = "/var/lib/lantern"
	DefaultSocket            = "/run/lantern/lantern.sock"
	DefaultMetricsAddr       = "127.0.0.1:9477"
	DefaultConsoleAddr       = "127.0.0.1:9480"
	DefaultCredentialsDir    = "/etc/lantern/credentials"
	DefaultReposDir          = "/etc/lantern/repos.d"
	DefaultSlice             = "lantern.slice"
	DefaultImage             = "lantern-runner:local"
	DefaultDockerHost        = "unix:///var/run/docker.sock"
	DefaultNetwork           = "lantern"
	DefaultMirrorNetwork     = "lantern-mirrors"
	DefaultProfile           = "default"
	DefaultInstance          = "default"
	defaultCPUWeight         = 25
	defaultIOWeight          = 25
	defaultMaxMemoryPressure = 20
	defaultMaxIOPressure     = 40
	// defaultMaxDeviceIOBusyPercent (ADR-015): NVMe queues run deep, so a
	// device that is merely busy, not saturated, still reports a high
	// utilization number under normal concurrent CI load; 80% leaves
	// headroom before jobs actually start stalling on queue depth, while
	// still catching genuine local contention well before the device is
	// pinned at 100%.
	defaultMaxSliceIOPressure     = 20
	defaultMaxDeviceIOBusyPercent = 80
	defaultOOMScoreAdj            = 800
	defaultMaxRunners             = 64
	defaultEvictAtPercent         = 70
	defaultStopAtPercent          = 85
	defaultMinFree                = 20 * gi
	defaultMinFreeInodesPct       = 5
	defaultMaxLeasesPerRepo       = 4
	defaultMaxBytesPerRepo        = 40 * gi
	// defaultSharedImagesMaxBytes/RefreshInterval (ADR-019): a sanity cap the
	// populate script logs against, and how often it re-pulls the
	// configured image list.
	defaultSharedImagesMaxBytes        = 10 * gi
	defaultSharedImagesRefreshInterval = 24 * time.Hour
	// defaultPackageCacheMaxBytes: per-mirror cap (npm and pip mirrors each
	// get their own budget of this size), enforced by the prune timer since
	// this is bounding a shared blob cache, not per-repo job data.
	defaultPackageCacheMaxBytes      = 20 * gi
	defaultPackageCachePruneInterval = 15 * time.Minute
	defaultPidsLimit                 = 8192
	defaultBreakerThreshold          = 3
	defaultMaxConcurrentJobs         = 8
	defaultWarmPoolMax               = 3

	// Auto memory budget: this share of the memory not promised to other
	// slices, never below minAutoBudget, always leaving hostHeadroom free.
	autoBudgetShare = 0.35
	minAutoBudget   = 2 * gi
	hostHeadroom    = 2 * gi

	// Elastic ceiling defaults (ADR-013). defaultMemoryMaxCeilingMultiple:
	// an idle host still never lets CI balloon past 2x its guaranteed
	// floor, which keeps the absolute cap proportional to how big a host
	// already told us it is (via the floor formula above) instead of a
	// fixed number that would be wrong on a very small or very large box.
	defaultMemorySafetyMargin       = 2 * gi
	defaultMemoryMaxCeilingMultiple = 2
	defaultMemoryCeilingInterval    = 4 * time.Second

	// SysboxRuntime is the docker runtime name registered by sysbox.
	SysboxRuntime = "sysbox-runc"

	gi = int64(1) << 30
	mi = int64(1) << 20
)

// Resolved runner runtimes.
const (
	RuntimeSysbox     = "sysbox"
	RuntimePrivileged = "privileged"
	RuntimeNone       = "none"
)

// Resolved disk quota modes.
const (
	QuotaXFS  = "xfs"
	QuotaNone = "none"
)

var (
	defaultLabels  = []string{"self-hosted", "lantern"}
	defaultBackoff = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour}

	// builtinProfiles apply when the config does not define a profile of the
	// same name; a configured profile overrides only the fields it sets.
	builtinProfiles = map[string]core.Profile{
		"light":   {Name: "light", MemoryReserve: 1 * gi, CPULimit: 2, DiskQuota: 15 * gi},
		"default": {Name: "default", MemoryReserve: 2 * gi, CPULimit: 4, DiskQuota: 25 * gi},
		"heavy":   {Name: "heavy", MemoryReserve: 4 * gi, CPULimit: 6, DiskQuota: 40 * gi},
	}

	// oldExampleLimits: memoryLimits the example (copied by install) used to pin.
	oldExampleLimits = map[string]int64{"light": 2 * gi, "default": 4 * gi}
)

// Resolved is the fully concrete configuration the daemon runs with: every
// default applied, sizes in bytes, durations parsed.
type Resolved struct {
	DataDir        string
	StateDB        string
	Socket         string
	MetricsAddr    string // "" = disabled
	CredentialsDir string
	ReposDir       string
	Instance       string
	JobsDir        string // <DataDir>/jobs
	CacheDir       string // <DataDir>/cache
	LogLevel       slog.Level

	Resources    ResolvedResources
	Disk         ResolvedDisk
	Runner       ResolvedRunner
	Cache        ResolvedCache
	PackageCache ResolvedPackageCache
	Profiles     map[string]core.Profile
	Breaker      ResolvedBreaker
	Alerts       ResolvedAlerts
	Defaults     ResolvedRepoDefaults
	Console      ResolvedConsole
}

// ResolvedConsole is the web console's resolved configuration.
type ResolvedConsole struct {
	Addr    string // "" = disabled
	KeyFile string
}

// DefaultConsoleKeyFile is where the console key lives unless configured:
// inside the credentials directory, the one place under /etc the hardened
// unit lets the daemon write. lanternctl reads it through the socket.
func DefaultConsoleKeyFile(credentialsDir string) string {
	return filepath.Join(filepath.Clean(credentialsDir), "console.key")
}

type ResolvedResources struct {
	Slice        string
	CPUs         string // canonical cpuset list, e.g. "4-15"
	CPUCount     int    // number of CPUs in CPUs
	CPUWeight    int
	MemoryBudget int64
	MemoryMax    int64
	IOWeight     int
	// PSI thresholds (avg10 "some" percent). <= 0 disables the check.
	// MaxIOPressure is the fallback disk I/O gate; see MaxDeviceIOBusyPercent.
	MaxMemoryPressure float64
	MaxIOPressure     float64
	MaxCPUPressure    float64
	// MaxDeviceIOBusyPercent is the primary disk I/O gate (ADR-015). <= 0
	// disables the check (host-wide PSI still applies as the fallback when
	// the device is unresolved, unless MaxIOPressure is also <= 0).
	MaxDeviceIOBusyPercent float64
	// MaxSliceIOPressure is the thrash gate (avg60 "some" of the slice's own
	// io.pressure). <= 0 disables the check.
	MaxSliceIOPressure float64
	OOMScoreAdj        int
	MaxRunners         int
	// MemorySafetyMargin, MemoryMaxCeiling and MemoryCeilingInterval
	// configure the elastic ceiling above MemoryBudget (the floor); see
	// ADR-013 and internal/admission.
	MemorySafetyMargin    int64
	MemoryMaxCeiling      int64
	MemoryCeilingInterval time.Duration
}

type ResolvedDisk struct {
	EvictAtPercent       int
	StopAtPercent        int
	MinFree              int64
	MinFreeInodesPercent int
	Quota                string // QuotaXFS or QuotaNone
}

type ResolvedRunner struct {
	Image          string
	Runtime        string // RuntimeSysbox, RuntimePrivileged or RuntimeNone
	DockerHost     string
	Network        string
	MirrorNetwork  string
	RegistryMirror string
	NpmMirror      string
	PipMirror      string
	MaxJobDuration time.Duration
	IdleTimeout    time.Duration
	StopGrace      time.Duration
	ExtraEnv       map[string]string
	// RuntimeWarnings are the entries of Resolve's warnings about the
	// runtime choice. lanternd drops them once the executor has resolved the
	// runtime against live docker and reports it itself.
	RuntimeWarnings []string
}

type ResolvedCache struct {
	Enabled          bool
	MaxLeasesPerRepo int
	MaxBytesPerRepo  int64
	MaxTotalBytes    int64 // 0 = no global cap (data volume size unknown)
	TTL              time.Duration
	GCInterval       time.Duration
	SharedImages     ResolvedSharedImages
}

// ResolvedSharedImages is the shared base-image layer pool (ADR-019).
type ResolvedSharedImages struct {
	Enabled bool
	Images  []string
	// MaxBytes is a sanity cap the populate script logs against; lanternd
	// itself does not enforce it.
	MaxBytes        int64
	RefreshInterval time.Duration
	// Dir is <DataDir>/shared-image-store, the populate script's target and
	// the directory internal/cache seeds fresh leases from. Set even when
	// Enabled is false, so deploy/scripts/render.sh always has one value to
	// template into the (unconditionally installed, config-gated) populate
	// timer.
	Dir string
}

// ResolvedPackageCache bounds each package mirror's (npm/bun, pip) on-disk
// storage; see config.PackageCache.
type ResolvedPackageCache struct {
	MaxBytes      int64
	PruneInterval time.Duration
}

type ResolvedBreaker struct {
	Threshold int
	Backoff   []time.Duration
}

type ResolvedAlerts struct {
	SlackWebhookFile string
	Command          string
	MinInterval      time.Duration
}

type ResolvedRepoDefaults struct {
	Labels            []string
	MaxConcurrentJobs int
	Profile           string
	PreflightInterval time.Duration
	// WarmPoolMax caps spec.warmPool.min for every repository. Default 3.
	WarmPoolMax int
}

// Resolve applies every default, derives host-dependent values from facts and
// checks cross-field consistency. Warnings describe values that were adjusted
// or degraded (the daemon should surface them in status); errors describe
// configurations that cannot work.
func Resolve(cfg Config, facts core.HostFacts) (Resolved, []string, error) {
	if err := cfg.Validate(); err != nil {
		return Resolved{}, nil, err
	}
	r := &resolver{cfg: cfg, facts: facts}
	out := r.resolve()
	if len(r.errs) > 0 {
		return Resolved{}, r.warnings, errors.Join(r.errs...)
	}
	return out, r.warnings, nil
}

type resolver struct {
	cfg      Config
	facts    core.HostFacts
	warnings []string
	errs     []error
}

// loopbackAddr reports whether host:port listens on loopback only.
func loopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (r *resolver) warn(format string, args ...any) {
	r.warnings = append(r.warnings, fmt.Sprintf(format, args...))
}

func (r *resolver) fail(format string, args ...any) {
	r.errs = append(r.errs, fmt.Errorf(format, args...))
}

// bytes parses a size already checked by Validate.
func (r *resolver) bytes(s string, def int64) int64 {
	if s == "" {
		return def
	}
	v, _ := ParseBytes(s)
	return v
}

func (r *resolver) resolve() Resolved {
	c := r.cfg
	out := Resolved{
		DataDir:        orStr(c.DataDir, DefaultDataDir),
		Socket:         orStr(c.Socket, DefaultSocket),
		CredentialsDir: orStr(c.CredentialsDir, DefaultCredentialsDir),
		ReposDir:       orStr(c.ReposDir, DefaultReposDir),
		Instance:       orStr(c.Instance, DefaultInstance),
		MetricsAddr:    orStr(c.MetricsAddr, DefaultMetricsAddr),
		LogLevel:       logLevel(c.LogLevel),
	}
	out.DataDir = filepath.Clean(out.DataDir)
	out.StateDB = orStr(c.StateDB, filepath.Join(out.DataDir, "state.db"))
	out.JobsDir = filepath.Join(out.DataDir, "jobs")
	out.CacheDir = filepath.Join(out.DataDir, "cache")
	if c.MetricsAddr == "off" {
		out.MetricsAddr = ""
	}
	out.Console = ResolvedConsole{
		Addr:    orStr(c.Console.Addr, DefaultConsoleAddr),
		KeyFile: orStr(c.Console.KeyFile, DefaultConsoleKeyFile(out.CredentialsDir)),
	}
	if c.Console.Addr == "off" {
		out.Console.Addr = ""
	}
	if out.Console.Addr != "" && !loopbackAddr(out.Console.Addr) {
		r.warn("console.addr %s is not a loopback address; the console speaks plain HTTP, so put a TLS proxy in front of it", out.Console.Addr)
	}

	out.Resources = r.resources()
	out.Disk = r.disk()
	out.Runner = r.runner()
	out.Cache = r.cache(out.DataDir)
	out.PackageCache = r.packageCache()
	out.Profiles = r.profiles(out.Resources, out.Runner.MaxJobDuration)
	out.Breaker = ResolvedBreaker{Threshold: orInt(c.Breaker.Threshold, defaultBreakerThreshold), Backoff: slices.Clone(defaultBackoff)}
	if len(c.Breaker.Backoff) > 0 {
		out.Breaker.Backoff = make([]time.Duration, len(c.Breaker.Backoff))
		for i, b := range c.Breaker.Backoff {
			out.Breaker.Backoff[i] = b.Duration
		}
	}
	out.Alerts = ResolvedAlerts{
		SlackWebhookFile: c.Alerts.SlackWebhookFile,
		Command:          c.Alerts.Command,
		MinInterval:      orDur(c.Alerts.MinInterval, 30*time.Minute),
	}
	out.Defaults = ResolvedRepoDefaults{
		Labels:            slices.Clone(defaultLabels),
		MaxConcurrentJobs: orInt(c.Defaults.MaxConcurrentJobs, defaultMaxConcurrentJobs),
		Profile:           orStr(c.Defaults.Profile, DefaultProfile),
		PreflightInterval: orDur(c.Defaults.PreflightInterval, 6*time.Hour),
		WarmPoolMax:       orInt(c.Defaults.WarmPoolMax, defaultWarmPoolMax),
	}
	if len(c.Defaults.Labels) > 0 {
		out.Defaults.Labels = slices.Clone(c.Defaults.Labels)
	}
	if _, ok := out.Profiles[out.Defaults.Profile]; !ok {
		r.fail("defaults.profile: profile %q is not defined (have %s)", out.Defaults.Profile, strings.Join(slices.Sorted(maps.Keys(out.Profiles)), ", "))
	}
	if out.Defaults.MaxConcurrentJobs > out.Resources.MaxRunners {
		r.warn("defaults.maxConcurrentJobs (%d) exceeds resources.maxRunners (%d); the global cap applies", out.Defaults.MaxConcurrentJobs, out.Resources.MaxRunners)
	}
	return out
}

func (r *resolver) resources() ResolvedResources {
	c, f := r.cfg.Resources, r.facts
	res := ResolvedResources{
		Slice:                  orStr(c.Slice, DefaultSlice),
		CPUWeight:              orInt(c.CPUWeight, defaultCPUWeight),
		IOWeight:               orInt(c.IOWeight, defaultIOWeight),
		MaxMemoryPressure:      orFloat(c.MaxMemoryPressure, defaultMaxMemoryPressure),
		MaxIOPressure:          orFloat(c.MaxIOPressure, defaultMaxIOPressure),
		MaxCPUPressure:         c.MaxCPUPressure,
		MaxDeviceIOBusyPercent: orFloat(c.MaxDeviceIOBusyPercent, defaultMaxDeviceIOBusyPercent),
		MaxSliceIOPressure:     orFloat(c.MaxSliceIOPressure, defaultMaxSliceIOPressure),
		OOMScoreAdj:            orInt(c.OOMScoreAdj, defaultOOMScoreAdj),
		MaxRunners:             orInt(c.MaxRunners, defaultMaxRunners),
	}
	if !strings.HasSuffix(res.Slice, ".slice") {
		r.fail("resources.slice: %q must end in .slice", res.Slice)
	}
	if !f.CgroupV2 {
		r.warn("cgroup v2 not detected; slice CPU/IO weights and memory limits may not be enforced")
	}
	if len(f.DockerRuntimes) > 0 && !f.SystemdCgroup {
		r.warn("docker does not use the systemd cgroup driver; job containers cannot be placed in %s", res.Slice)
	}

	res.CPUs, res.CPUCount = r.cpuset(c)
	res.MemoryBudget, res.MemoryMax = r.memory(c)
	res.MemorySafetyMargin, res.MemoryMaxCeiling, res.MemoryCeilingInterval = r.elasticCeiling(c, res.MemoryBudget)
	return res
}

func (r *resolver) cpuset(c Resources) (string, int) {
	n := r.facts.NumCPU
	if c.CPUs != "" {
		cpus, _ := ParseCPUSet(c.CPUs)
		if n > 0 && cpus[len(cpus)-1] >= n {
			r.warn("resources.cpus %q names CPUs beyond the %d this host reports", c.CPUs, n)
		}
		return FormatCPUSet(cpus), len(cpus)
	}
	if n <= 0 {
		r.fail("resources.cpus: host CPU count unknown; set it explicitly")
		return "", 0
	}
	reserved := c.ReservedCPUs
	switch {
	case reserved >= n:
		r.fail("resources.reservedCPUs: %d leaves no CPUs for CI on a %d-CPU host", reserved, n)
		return "", 0
	case reserved == 0:
		reserved = max(1, n/4)
		if reserved >= n {
			reserved = n - 1
			r.warn("single-CPU host: CI shares CPU 0 with everything else")
		}
	}
	cpus := make([]int, 0, n-reserved)
	for i := reserved; i < n; i++ {
		cpus = append(cpus, i)
	}
	return FormatCPUSet(cpus), len(cpus)
}

func (r *resolver) memory(c Resources) (budget, memMax int64) {
	f := r.facts
	avail := f.MemTotal - f.OtherMemoryMin
	if c.MemoryBudget != "" {
		budget = r.bytes(c.MemoryBudget, 0)
		if budget <= 0 {
			r.fail("resources.memoryBudget must be positive")
		}
		if f.MemTotal > 0 && budget > avail {
			r.warn("resources.memoryBudget %s exceeds memory not reserved by other slices (%s)", FormatBytes(budget), FormatBytes(avail))
		}
	} else {
		if f.MemTotal <= 0 {
			r.fail("resources.memoryBudget: host memory unknown; set it explicitly")
			return 0, 0
		}
		budget = max(minAutoBudget, int64(float64(avail)*autoBudgetShare))
		budget = min(budget, avail-hostHeadroom)
		budget = budget / mi * mi
		if budget <= 0 {
			r.fail("resources.memoryBudget: no memory left for CI (total %s, reserved by other slices %s); set it explicitly",
				FormatBytes(f.MemTotal), FormatBytes(f.OtherMemoryMin))
			return 0, 0
		}
		if budget < minAutoBudget {
			r.warn("auto memory budget is only %s; CI will run very few jobs at once", FormatBytes(budget))
		}
	}
	memMax = r.bytes(c.MemoryMax, budget+budget/5)
	if memMax < budget {
		r.fail("resources.memoryMax (%s) is below resources.memoryBudget (%s)", FormatBytes(memMax), FormatBytes(budget))
	}
	return budget, memMax
}

// elasticCeiling resolves the elastic-memory settings above the floor
// (budget): how much free host memory to always leave for everything else,
// the absolute cap on how far CI may grow into it, and how often to
// recompute. See ADR-013.
func (r *resolver) elasticCeiling(c Resources, budget int64) (safetyMargin, maxCeiling int64, interval time.Duration) {
	safetyMargin = r.bytes(c.MemorySafetyMargin, defaultMemorySafetyMargin)
	if safetyMargin < 0 {
		r.fail("resources.memorySafetyMargin must not be negative")
	}
	maxCeiling = r.bytes(c.MemoryMaxCeiling, budget*defaultMemoryMaxCeilingMultiple)
	if budget > 0 && maxCeiling < budget {
		r.fail("resources.memoryMaxCeiling (%s) is below resources.memoryBudget (%s)", FormatBytes(maxCeiling), FormatBytes(budget))
	}
	interval = orDur(c.MemoryCeilingInterval, defaultMemoryCeilingInterval)
	if interval < time.Second {
		r.warn("resources.memoryCeilingInterval %s is under a second; cgroup writes will thrash on load noise", FormatDuration(interval))
	}
	return safetyMargin, maxCeiling, interval
}

func (r *resolver) disk() ResolvedDisk {
	c := r.cfg.Disk
	d := ResolvedDisk{
		EvictAtPercent:       orInt(c.EvictAtPercent, defaultEvictAtPercent),
		StopAtPercent:        orInt(c.StopAtPercent, defaultStopAtPercent),
		MinFree:              r.bytes(c.MinFree, defaultMinFree),
		MinFreeInodesPercent: orInt(c.MinFreeInodesPercent, defaultMinFreeInodesPct),
	}
	switch c.Quota {
	case "", "auto":
		d.Quota = QuotaNone
		if r.facts.XFSProjectQuota {
			d.Quota = QuotaXFS
		} else {
			r.warn("data dir filesystem (%s) has no XFS project quota; per-job disk quotas are disabled", orStr(r.facts.DataDirFS, "unknown"))
		}
	case QuotaXFS:
		d.Quota = QuotaXFS
		if !r.facts.XFSProjectQuota {
			r.fail("disk.quota: xfs requested but the data dir is on %s without prjquota; mount it with -o prjquota or set quota: auto",
				orStr(r.facts.DataDirFS, "an unknown filesystem"))
		}
	default:
		d.Quota = QuotaNone
	}
	return d
}

func (r *resolver) runner() ResolvedRunner {
	c := r.cfg.Runner
	out := ResolvedRunner{
		Image:          orStr(c.Image, DefaultImage),
		DockerHost:     orStr(c.DockerHost, DefaultDockerHost),
		Network:        orStr(c.Network, DefaultNetwork),
		MirrorNetwork:  orStr(c.MirrorNetwork, DefaultMirrorNetwork),
		RegistryMirror: c.RegistryMirror,
		NpmMirror:      c.NpmMirror,
		PipMirror:      c.PipMirror,
		MaxJobDuration: orDur(c.MaxJobDuration, 6*time.Hour),
		IdleTimeout:    orDur(c.IdleTimeout, 15*time.Minute),
		StopGrace:      orDur(c.StopGrace, 30*time.Second),
		ExtraEnv:       nilIfEmpty(maps.Clone(c.ExtraEnv)),
	}
	before := len(r.warnings)
	hasSysbox := slices.Contains(r.facts.DockerRuntimes, SysboxRuntime)
	switch c.Runtime {
	case "", "auto":
		out.Runtime = RuntimeSysbox
		if !hasSysbox {
			out.Runtime = RuntimePrivileged
			if len(r.facts.DockerRuntimes) == 0 {
				r.warn("docker runtimes unknown; falling back to privileged docker-in-docker")
			} else {
				r.warn("%s is not registered with docker; falling back to privileged docker-in-docker (weaker isolation)", SysboxRuntime)
			}
		}
	case RuntimeSysbox:
		out.Runtime = RuntimeSysbox
		if !hasSysbox {
			r.warn("runner.runtime is sysbox but docker does not report %s; runners will fail to start until it is installed", SysboxRuntime)
		}
	case RuntimePrivileged:
		out.Runtime = RuntimePrivileged
		r.warn("runner.runtime is privileged: job containers run with --privileged")
	default:
		out.Runtime = RuntimeNone
	}
	if len(r.warnings) > before {
		out.RuntimeWarnings = slices.Clone(r.warnings[before:])
	}
	return out
}

func (r *resolver) cache(dataDir string) ResolvedCache {
	c := r.cfg.Cache
	out := ResolvedCache{
		Enabled:          c.Enabled == nil || *c.Enabled,
		MaxLeasesPerRepo: orInt(c.MaxLeasesPerRepo, defaultMaxLeasesPerRepo),
		MaxBytesPerRepo:  r.bytes(c.MaxBytesPerRepo, defaultMaxBytesPerRepo),
		TTL:              orDur(c.TTL, 168*time.Hour),
		GCInterval:       orDur(c.GCInterval, 10*time.Minute),
	}
	switch {
	case c.MaxTotalBytes != "":
		out.MaxTotalBytes = r.bytes(c.MaxTotalBytes, 0)
	case r.facts.DataDirBytes > 0:
		out.MaxTotalBytes = r.facts.DataDirBytes / 2
	case out.Enabled:
		r.warn("data volume size unknown; cache.maxTotalBytes is unlimited (only per-repo caps and disk thresholds apply)")
	}
	out.SharedImages = r.sharedImages(c.SharedImages, dataDir)
	return out
}

// sharedImages resolves cache.sharedImages (ADR-019). Dir is always set
// (even disabled) so the installer can template the populate timer
// unconditionally; the timer's script is what actually no-ops when disabled.
func (r *resolver) sharedImages(c SharedImages, dataDir string) ResolvedSharedImages {
	out := ResolvedSharedImages{
		Enabled:         c.Enabled != nil && *c.Enabled,
		Images:          slices.Clone(c.Images),
		MaxBytes:        r.bytes(c.MaxBytes, defaultSharedImagesMaxBytes),
		RefreshInterval: orDur(c.RefreshInterval, defaultSharedImagesRefreshInterval),
		Dir:             filepath.Join(dataDir, "shared-image-store"),
	}
	if out.Enabled && len(out.Images) == 0 {
		r.warn("cache.sharedImages.enabled is true but cache.sharedImages.images is empty; nothing will be pre-seeded")
	}
	return out
}

func (r *resolver) packageCache() ResolvedPackageCache {
	c := r.cfg.PackageCache
	return ResolvedPackageCache{
		MaxBytes:      r.bytes(c.MaxBytes, defaultPackageCacheMaxBytes),
		PruneInterval: orDur(c.PruneInterval, defaultPackageCachePruneInterval),
	}
}

// profiles merges configured profiles over the built-ins, then clamps them to
// what the slice can actually give a single job.
func (r *resolver) profiles(res ResolvedResources, maxJob time.Duration) map[string]core.Profile {
	out := make(map[string]core.Profile, len(builtinProfiles)+len(r.cfg.Profiles))
	for name, p := range builtinProfiles {
		if _, overridden := r.cfg.Profiles[name]; !overridden {
			out[name] = p
		}
	}
	// "default" first: custom profiles inherit unset fields from it.
	names := slices.Sorted(maps.Keys(r.cfg.Profiles))
	slices.SortStableFunc(names, func(a, b string) int {
		return boolCmp(a != DefaultProfile, b != DefaultProfile)
	})
	for _, name := range names {
		base, ok := builtinProfiles[name]
		if !ok {
			base = out[DefaultProfile]
		}
		out[name] = r.mergeProfile(name, base, r.cfg.Profiles[name])
	}

	for _, name := range slices.Sorted(maps.Keys(out)) {
		p := out[name]
		if p.MemoryReserve <= 0 || p.MemoryLimit < 0 || p.CPULimit <= 0 {
			r.fail("profile %s: memoryReserve and cpuLimit must be positive and memoryLimit must not be negative", name)
			continue
		}
		explicitLimit := p.MemoryLimit != 0
		if !explicitLimit {
			if res.MemoryMax <= 0 {
				r.fail("profile %s: memoryLimit is unset and resources.memoryMax is unknown; set one of them", name)
				continue
			}
			p.MemoryLimit = res.MemoryMax
		} else if old, ok := oldExampleLimits[name]; ok && p.MemoryLimit == old && p.MemoryLimit < res.MemoryMax {
			r.warn("profile %s: memoryLimit %s (the old example value) OOM-kills jobs below resources.memoryMax %s; delete the line so jobs can burst to the slice limit",
				name, FormatBytes(p.MemoryLimit), FormatBytes(res.MemoryMax))
		}
		if explicitLimit && p.MemoryReserve > p.MemoryLimit {
			r.fail("profile %s: memoryReserve %s exceeds memoryLimit %s", name, FormatBytes(p.MemoryReserve), FormatBytes(p.MemoryLimit))
			continue
		}
		if p.PidsLimit == 0 {
			p.PidsLimit = defaultPidsLimit
		}
		if p.Timeout > maxJob {
			r.warn("profile %s: timeout %s clamped to runner.maxJobDuration %s", name, FormatDuration(p.Timeout), FormatDuration(maxJob))
		}
		if p.Timeout == 0 || p.Timeout > maxJob {
			p.Timeout = maxJob
		}
		if res.CPUCount > 0 && p.CPULimit > float64(res.CPUCount) {
			r.warn("profile %s: cpuLimit %g clamped to the %d CPUs in the CI cpuset", name, p.CPULimit, res.CPUCount)
			p.CPULimit = float64(res.CPUCount)
		}
		if res.MemoryMax > 0 && p.MemoryLimit > res.MemoryMax {
			r.warn("profile %s: memoryLimit %s clamped to resources.memoryMax %s", name, FormatBytes(p.MemoryLimit), FormatBytes(res.MemoryMax))
			p.MemoryLimit = res.MemoryMax
		}
		// Clamping may push the reservation over the limit or the whole
		// budget; a job that can never be admitted would wait forever.
		if ceiling := min(p.MemoryLimit, cmp.Or(res.MemoryBudget, p.MemoryLimit)); p.MemoryReserve > ceiling {
			r.warn("profile %s: memoryReserve %s lowered to %s so its jobs fit the memory limits", name, FormatBytes(p.MemoryReserve), FormatBytes(ceiling))
			p.MemoryReserve = ceiling
		}
		if p.TmpfsSize > p.MemoryLimit {
			r.warn("profile %s: tmpfsSize %s exceeds memoryLimit %s; a full /tmp will OOM the job", name, FormatBytes(p.TmpfsSize), FormatBytes(p.MemoryLimit))
		}
		out[name] = p
	}
	return out
}

func (r *resolver) mergeProfile(name string, base core.Profile, p Profile) core.Profile {
	base.Name = name
	base.MemoryReserve = r.bytes(p.MemoryReserve, base.MemoryReserve)
	base.MemoryLimit = r.bytes(p.MemoryLimit, base.MemoryLimit)
	base.DiskQuota = r.bytes(p.DiskQuota, base.DiskQuota)
	base.TmpfsSize = r.bytes(p.TmpfsSize, base.TmpfsSize)
	if p.CPULimit > 0 {
		base.CPULimit = p.CPULimit
	}
	if p.PidsLimit > 0 {
		base.PidsLimit = p.PidsLimit
	}
	if p.Timeout.Duration > 0 {
		base.Timeout = p.Timeout.Duration
	}
	return base
}

func logLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func boolCmp(a, b bool) int {
	switch {
	case a == b:
		return 0
	case !a:
		return -1
	default:
		return 1
	}
}

func orStr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func orFloat(v, def float64) float64 {
	if v == 0 {
		return def
	}
	return v
}

func orDur(d Duration, def time.Duration) time.Duration {
	if d.Duration == 0 {
		return def
	}
	return d.Duration
}

func nilIfEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}
