// Package config holds the host-level daemon configuration (lantern.yaml).
// Nothing in here is specific to one server: every field has a default that
// is either static or derived from the host at startup (see Resolve).
package config

import "time"

// Config is the on-disk daemon configuration. Zero values mean "auto".
type Config struct {
	// DataDir holds jobs, caches and state. Default /var/lib/lantern.
	DataDir string `json:"dataDir,omitempty"`
	// StateDB is the SQLite path. Default <DataDir>/state.db.
	StateDB string `json:"stateDB,omitempty"`
	// Socket is the control-plane unix socket. Default /run/lantern/lantern.sock.
	Socket string `json:"socket,omitempty"`
	// MetricsAddr serves /metrics and /healthz. Default 127.0.0.1:9477. "" or "off" disables.
	MetricsAddr string `json:"metricsAddr,omitempty"`
	// CredentialsDir stores encrypted credentials. Default /etc/lantern/credentials.
	CredentialsDir string `json:"credentialsDir,omitempty"`
	// ReposDir: optional directory of Repository YAML applied at boot (GitOps). Default /etc/lantern/repos.d.
	ReposDir string `json:"reposDir,omitempty"`
	// Instance names this daemon; it only manages runner containers labelled
	// dev.lantern.instance=<instance>. Default "default".
	Instance string `json:"instance,omitempty"`

	Resources    Resources          `json:"resources,omitempty"`
	Disk         Disk               `json:"disk,omitempty"`
	Runner       Runner             `json:"runner,omitempty"`
	Cache        Cache              `json:"cache,omitempty"`
	PackageCache PackageCache       `json:"packageCache,omitempty"`
	Profiles     map[string]Profile `json:"profiles,omitempty"`
	Breaker      Breaker            `json:"breaker,omitempty"`
	Alerts       Alerts             `json:"alerts,omitempty"`
	Defaults     RepoDefaults       `json:"defaults,omitempty"`
	LogLevel     string             `json:"logLevel,omitempty"` // debug|info|warn|error
	Console      Console            `json:"console,omitempty"`
}

// Console configures the web console.
type Console struct {
	// Addr is the console's listen address. Default 127.0.0.1:9480. "off"
	// disables it. Session cookies are not marked Secure (plain HTTP), so
	// keep it on loopback or put a TLS proxy in front.
	Addr string `json:"addr,omitempty"`
	// KeyFile holds the console API key (created on first start).
	// Default <dir of credentialsDir>/console.key.
	KeyFile string `json:"keyFile,omitempty"`
}

type Resources struct {
	// Slice is the systemd slice job containers are placed in. Default lantern.slice.
	Slice string `json:"slice,omitempty"`
	// CPUs is a cpuset ("4-15") CI may use. "" = auto: all but ReservedCPUs.
	CPUs string `json:"cpus,omitempty"`
	// ReservedCPUs kept for the rest of the host when CPUs is auto. Default max(1, ncpu/4).
	ReservedCPUs int `json:"reservedCPUs,omitempty"`
	// CPUWeight for the slice (1-10000; others default 100). Default 25.
	CPUWeight int `json:"cpuWeight,omitempty"`
	// MemoryBudget: admission ceiling for summed reservations, e.g. "10Gi".
	// "" = auto: 35% of MemTotal minus MemoryMin of other slices, floor 2Gi.
	MemoryBudget string `json:"memoryBudget,omitempty"`
	// MemoryMax is the hard slice cap. "" = MemoryBudget * 1.2.
	MemoryMax string `json:"memoryMax,omitempty"`
	// MemorySafetyMargin is kept free on the host before CI's elastic
	// memory ceiling (above MemoryBudget, the floor) is allowed to grow
	// further. "" = 2Gi.
	MemorySafetyMargin string `json:"memorySafetyMargin,omitempty"`
	// MemoryMaxCeiling absolute-caps the elastic ceiling regardless of how
	// much host memory is free, so an idle host never lets CI balloon
	// unbounded. "" = MemoryBudget * 2.
	MemoryMaxCeiling string `json:"memoryMaxCeiling,omitempty"`
	// MemoryCeilingInterval is how often the elastic ceiling is recomputed
	// from live free memory and, if it moved enough, written to the
	// slice's cgroup. "" = 4s.
	MemoryCeilingInterval Duration `json:"memoryCeilingInterval,omitempty"`
	// IOWeight for the slice. Default 25.
	IOWeight int `json:"ioWeight,omitempty"`
	// PSI thresholds (avg10, percent "some") above which admission pauses.
	// MaxIOPressure is host-wide (/proc/pressure/io) and only used as a
	// FALLBACK when the physical device backing DataDir cannot be resolved;
	// see MaxDeviceIOBusyPercent, the primary disk I/O gate (ADR-015). Host
	// I/O PSI also counts processes blocked on unrelated network-mount I/O,
	// which can false-trigger even while the local disk is idle.
	MaxMemoryPressure float64 `json:"maxMemoryPressure,omitempty"` // default 20
	MaxIOPressure     float64 `json:"maxIOPressure,omitempty"`     // default 40 (fallback only)
	MaxCPUPressure    float64 `json:"maxCPUPressure,omitempty"`    // default 0 = ignore
	// MaxDeviceIOBusyPercent is the PRIMARY disk I/O admission gate: the
	// percentage of wall-clock time the whole block device backing DataDir
	// spent doing I/O (from /proc/diskstats), sampled once per admission
	// tick. "" or 0 = default 80; a negative value disables the check.
	// Falls back to MaxIOPressure (host-wide PSI) when the device cannot be
	// resolved (network filesystem, exotic device-mapper topology, ...).
	MaxDeviceIOBusyPercent float64 `json:"maxDeviceIOBusyPercent,omitempty"`
	// MaxSliceIOPressure holds new jobs while lantern.slice's OWN avg60 "some"
	// IO pressure is above it: the thrash signal that catches memory-induced
	// page-cache refaults the device busy% gate can miss. Scoped to the slice,
	// so unrelated host I/O cannot trip it. "" or 0 = default 20; a negative
	// value disables it.
	MaxSliceIOPressure float64 `json:"maxSliceIOPressure,omitempty"`
	// OOMScoreAdj for job containers. Default 800.
	OOMScoreAdj int `json:"oomScoreAdj,omitempty"`
	// MaxRunners is the global hard cap on concurrent runners. Default 64.
	MaxRunners int `json:"maxRunners,omitempty"`
}

type Disk struct {
	// Volume options for the data dir; provisioning is done by the installer.
	// EvictAtPercent: cache LRU eviction starts. Default 70.
	EvictAtPercent int `json:"evictAtPercent,omitempty"`
	// StopAtPercent: admission refuses new runners. Default 85.
	StopAtPercent int `json:"stopAtPercent,omitempty"`
	// MinFreeBytes: admission refuses below this absolute free space. Default "20Gi".
	MinFree string `json:"minFree,omitempty"`
	// MinFreeInodesPercent. Default 5.
	MinFreeInodesPercent int `json:"minFreeInodesPercent,omitempty"`
	// Quota: "auto" (xfs project quota if available, else none), "xfs", "none".
	Quota string `json:"quota,omitempty"`
}

type Runner struct {
	// Image is the default runner image. Default lantern-runner:local
	// (built and tagged by `lantern.sh build` / `install`).
	Image string `json:"image,omitempty"`
	// Runtime: "auto" (sysbox-runc if registered with docker, else privileged dind),
	// "sysbox", "privileged", "none" (no docker inside the job).
	Runtime string `json:"runtime,omitempty"`
	// DockerHost for the daemon to manage containers. Default unix:///var/run/docker.sock.
	DockerHost string `json:"dockerHost,omitempty"`
	// Network for job containers. Default "lantern" (created, isolated bridge).
	Network string `json:"network,omitempty"`
	// MirrorNetwork is a name prefix, not one network (ADR-018): a job that
	// sets RegistryMirror, NpmMirror or PipMirror gets its own private,
	// internal network named "<MirrorNetwork>-<runner id>", created at job
	// start and removed at cleanup, joined only by that job and the mirrors
	// it configured. Default "lantern-mirrors".
	MirrorNetwork string `json:"mirrorNetwork,omitempty"`
	// RegistryMirror passed to the inner dockerd, e.g. http://lantern-mirror:5000. "" = none.
	RegistryMirror string `json:"registryMirror,omitempty"`
	// NpmMirror is a pull-through npm/bun registry cache (Verdaccio),
	// e.g. http://lantern-npm-mirror:4873. Set as each job's DEFAULT
	// registry only; a project's own scoped (@scope:registry) or explicit
	// unscoped registry in .npmrc/bunfig.toml still wins (see
	// images/runner/entrypoint.sh). "" = none.
	NpmMirror string `json:"npmMirror,omitempty"`
	// PipMirror is a pull-through PyPI index cache (devpi), e.g.
	// http://lantern-pip-mirror:3141/root/pypi/+simple/. Set as PIP_INDEX_URL;
	// a project's own --index-url/--extra-index-url (requirements.txt, a
	// workflow's own PIP_INDEX_URL, or pip.conf) still wins. "" = none.
	PipMirror string `json:"pipMirror,omitempty"`
	// MaxJobDuration hard-kills a runner. Default 6h.
	MaxJobDuration Duration `json:"maxJobDuration,omitempty"`
	// IdleTimeout: a runner that never got a job is removed after this. Default 15m.
	IdleTimeout Duration `json:"idleTimeout,omitempty"`
	// StopGrace before SIGKILL. Default 30s.
	StopGrace Duration `json:"stopGrace,omitempty"`
	// ExtraEnv applied to every runner.
	ExtraEnv map[string]string `json:"extraEnv,omitempty"`
}

type Cache struct {
	Enabled *bool `json:"enabled,omitempty"` // default true
	// MaxLeasesPerRepo default 4.
	MaxLeasesPerRepo int `json:"maxLeasesPerRepo,omitempty"`
	// MaxBytesPerRepo default "40Gi".
	MaxBytesPerRepo string `json:"maxBytesPerRepo,omitempty"`
	// MaxTotalBytes default 50% of data volume.
	MaxTotalBytes string `json:"maxTotalBytes,omitempty"`
	// TTL unused leases are deleted after. Default 168h.
	TTL Duration `json:"ttl,omitempty"`
	// GCInterval default 10m.
	GCInterval Duration `json:"gcInterval,omitempty"`
	// SharedImages seeds every freshly created lease's Docker data-root from
	// a shared, read-only pool of pre-pulled common base-image layers, so
	// heavy multi-image repos with several concurrent leases don't store N
	// independent copies of the same base layers (ADR-019). Disabled, and
	// the pool never populated, by default: zero difference to existing
	// behaviour unless configured.
	SharedImages SharedImages `json:"sharedImages,omitempty"`
}

// SharedImages configures the shared base-image layer pool (ADR-019).
// Generic, repo-independent infrastructure: the operator lists exactly the
// image references relevant to their own fleet; nothing here is tailored to
// any one repository's stack.
type SharedImages struct {
	// Enabled turns the feature on. Default false (disabled; leases are
	// created empty, exactly as before this feature existed).
	Enabled *bool `json:"enabled,omitempty"`
	// Images are pulled into the shared store by the
	// lantern-image-seed-populate timer, e.g. ["ubuntu:24.04", "postgres:17",
	// "node:22"]. A freshly created cache lease is seeded from whatever is
	// in the store at that moment; an image added here only benefits leases
	// created after the next populate run.
	Images []string `json:"images,omitempty"`
	// MaxBytes is a sanity cap the populate script logs a warning against
	// once the store exceeds it (not enforced by lanternd itself), so a
	// growing image list doesn't silently consume the data volume unnoticed.
	// Default "10Gi".
	MaxBytes string `json:"maxBytes,omitempty"`
	// RefreshInterval: how often the populate timer re-pulls Images (picking
	// up moved floating tags and any list changes) and rebuilds the store.
	// Default 24h.
	RefreshInterval Duration `json:"refreshInterval,omitempty"`
}

// PackageCache bounds the on-disk storage of the shared npm/bun (Verdaccio)
// and pip (devpi) pull-through mirrors (internal/config.Runner.NpmMirror /
// PipMirror). Each mirror gets its own budget of MaxBytes; neither tool's
// own retention setting enforces a hard byte cap, so a prune timer
// (deploy/scripts/prune-package-cache.sh) evicts the least-recently-used
// files once a mirror's data dir exceeds it.
type PackageCache struct {
	// MaxBytes per mirror. Default "20Gi".
	MaxBytes string `json:"maxBytes,omitempty"`
	// PruneInterval: how often the LRU prune sweep runs. Default 15m.
	PruneInterval Duration `json:"pruneInterval,omitempty"`
}

// Profile is a named resource class for jobs. Memory is burstable:
// MemoryReserve is what admission counts (raised per repo to its learned
// peaks); the hard limit is resources.memoryMax unless MemoryLimit is set.
type Profile struct {
	MemoryReserve string   `json:"memoryReserve"`       // admission accounting, e.g. "2Gi"
	MemoryLimit   string   `json:"memoryLimit"`         // hard container limit; "" = resources.memoryMax
	CPULimit      float64  `json:"cpuLimit"`            // CPUs ceiling, e.g. 4
	DiskQuota     string   `json:"diskQuota,omitempty"` // per-job quota, e.g. "25Gi"
	PidsLimit     int64    `json:"pidsLimit,omitempty"` // default 8192
	TmpfsSize     string   `json:"tmpfsSize,omitempty"` // /tmp tmpfs, "" = no tmpfs
	Timeout       Duration `json:"timeout,omitempty"`   // default Runner.MaxJobDuration
}

type Breaker struct {
	// Threshold consecutive infra failures before opening. Default 3.
	Threshold int `json:"threshold,omitempty"`
	// Backoff steps. Default [1m,5m,15m,60m].
	Backoff []Duration `json:"backoff,omitempty"`
}

type Alerts struct {
	// SlackWebhookFile: path to a file containing a Slack incoming-webhook URL.
	SlackWebhookFile string `json:"slackWebhookFile,omitempty"`
	// Command: optional executable invoked with alert JSON on stdin.
	Command string `json:"command,omitempty"`
	// MinInterval between identical alerts. Default 30m.
	MinInterval Duration `json:"minInterval,omitempty"`
}

type RepoDefaults struct {
	Labels            []string `json:"labels,omitempty"`            // default [self-hosted, lantern]
	MaxConcurrentJobs int      `json:"maxConcurrentJobs,omitempty"` // default 8
	Profile           string   `json:"profile,omitempty"`           // default "default"
	PreflightInterval Duration `json:"preflightInterval,omitempty"` // default 6h
	// WarmPoolMax caps spec.warmPool.min for every repository, so a
	// misconfigured repo cannot request an unbounded idle pool. Default 3.
	WarmPoolMax int `json:"warmPoolMax,omitempty"`
}

// Duration marshals as a Go duration string ("15m").
type Duration struct{ time.Duration }
