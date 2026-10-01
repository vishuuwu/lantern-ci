// Package executor runs ephemeral GitHub Actions runner containers on the
// Docker Engine API and reports how each one ended.
//
// Each runner gets a job directory under JobsDir (see the data directory
// layout in SPEC.md) that is bind-mounted into the container, a disk quota,
// resource limits inside the configured cgroup slice, and labels from which
// the executor can re-adopt it after a daemon restart. Exits are observed via
// the docker event stream and classified into job outcomes and
// infrastructure failures using the exit-code and phase-file protocol spoken
// by the runner image's entrypoint.
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/events"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/fastcode/lantern/internal/core"
)

// Container labels. The first five are part of the runner container protocol
// in SPEC.md; LabelTimeout carries the job timeout so the watchdog survives a
// daemon restart without other state.
const (
	LabelManaged = "dev.lantern.managed"
	LabelRunner  = "dev.lantern.runner"
	LabelRepo    = "dev.lantern.repo"
	LabelLease   = "dev.lantern.lease"
	LabelCreated = "dev.lantern.created"
	LabelTimeout = "dev.lantern.timeout" // seconds; absent or 0 = none
	// LabelIdleTimeout carries a per-runner override of Options.IdleTimeout
	// (RunnerSpec.IdleTimeout), e.g. a warm-pool runner's spec.warmPool.ttl.
	// Absent or 0 = use Options.IdleTimeout.
	LabelIdleTimeout = "dev.lantern.idle-timeout"
	// LabelInstance names the daemon that owns the container; absent means
	// DefaultInstance (containers created before the label existed).
	LabelInstance = "dev.lantern.instance"
)

// DefaultInstance is used when Options.Instance is empty.
const DefaultInstance = "default"

// Runtime modes accepted in Options.Runtime; ResolvedRuntime returns one of
// the last three.
const (
	RuntimeAuto       = "auto"
	RuntimeSysbox     = "sysbox"
	RuntimePrivileged = "privileged"
	RuntimeNone       = "none"
)

// sysboxRuntime is the OCI runtime name sysbox registers with dockerd.
const sysboxRuntime = "sysbox-runc"

// DefaultNetwork is used when Options.Network is empty.
const DefaultNetwork = "lantern"

// DefaultMirrorNetwork is used when Options.MirrorNetwork is empty. It is a
// name prefix, not a network itself: each runner that uses a mirror gets its
// own private network named "<MirrorNetwork>-<runnerID>"; see ADR-018 and
// docs/security.md.
const DefaultMirrorNetwork = "lantern-mirrors"

const (
	defaultStopGrace        = 30 * time.Second
	defaultWatchdogInterval = 15 * time.Second
	exitBuffer              = 64
	minReconnectBackoff     = time.Second
	maxReconnectBackoff     = 30 * time.Second
	// cleanupTimeout bounds best-effort cleanup that runs on a context
	// detached from the (possibly cancelled) caller's.
	cleanupTimeout = time.Minute
)

// Options configures an Executor. Zero values select documented defaults.
type Options struct {
	// DockerHost is the daemon address, e.g. unix:///var/run/docker.sock.
	// "" uses DOCKER_HOST or the platform default.
	DockerHost string
	// JobsDir holds one directory per runner (<DataDir>/jobs). Required.
	JobsDir string
	// Slice is the systemd slice used as cgroup parent. It is ignored, with a
	// warning, unless docker uses the systemd cgroup driver.
	Slice string
	// CPUSet restricts runners to these CPUs ("4-15"). "" = no restriction.
	CPUSet string
	// Runtime is auto|sysbox|privileged|none. "" = auto.
	Runtime string
	// Network is the bridge network for runners. "" = DefaultNetwork.
	Network string
	// MirrorNetwork names a per-runner private network (ADR-018), one of
	// which is created on demand for any runner that uses at least one of
	// RegistryMirror/NpmMirror/PipMirror, named "<MirrorNetwork>-<runnerID>".
	// It carries only that one runner and the mirrors it uses: no two
	// runners are ever on the same mirror network, so isolation between jobs
	// is by construction (there is no shared network to police), and the
	// network itself needs no icc=false/link exception, which a real docker
	// daemon confirmed does not bypass icc=false for a user-defined network.
	// "" = DefaultMirrorNetwork.
	MirrorNetwork string
	// RegistryMirror is passed to the inner dockerd.
	RegistryMirror string
	// NpmMirror and PipMirror are pull-through package mirror URLs passed to
	// the runner entrypoint (LANTERN_NPM_MIRROR / LANTERN_PIP_MIRROR); their
	// hostname is also used to link the job to that mirror over
	// MirrorNetwork.
	NpmMirror string
	PipMirror string
	// OOMScoreAdj for runner containers.
	OOMScoreAdj int
	// StopGrace is how long a runner gets between SIGTERM and SIGKILL.
	StopGrace time.Duration
	// IdleTimeout stops runners that never reached job-start. 0 disables.
	IdleTimeout time.Duration
	// MaxJobDuration applies when a profile has no Timeout. 0 = none.
	MaxJobDuration time.Duration
	// ExtraEnv is added to every runner; repo env overrides it.
	ExtraEnv   map[string]string
	MemoryPeak func(containerID string) (int64, error)
	// MemoryUsage, when set, replaces MemoryPeak: one read per sample of
	// memory.peak and of resident (non-reclaimable) memory.
	MemoryUsage func(containerID string) (peak, resident int64, err error)
	// Instance scopes every list, event and stop to containers labelled with
	// it. "" = DefaultInstance.
	Instance string
}

// Clock abstracts time for the watchdog and reconnect backoff.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) Now() time.Time                         { return time.Now() }
func (realClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// dockerAPI is the subset of *client.Client the executor uses.
type dockerAPI interface {
	Info(ctx context.Context) (system.Info, error)
	NetworkInspect(ctx context.Context, networkID string, options network.InspectOptions) (network.Inspect, error)
	NetworkCreate(ctx context.Context, name string, options network.CreateOptions) (network.CreateResponse, error)
	NetworkConnect(ctx context.Context, networkID, containerID string, config *network.EndpointSettings) error
	NetworkDisconnect(ctx context.Context, networkID, containerID string, force bool) error
	NetworkRemove(ctx context.Context, networkID string) error
	ImageInspect(ctx context.Context, imageID string, opts ...client.ImageInspectOption) (image.InspectResponse, error)
	ContainerCreate(ctx context.Context, config *container.Config, hostConfig *container.HostConfig, networkingConfig *network.NetworkingConfig, platform *ocispec.Platform, containerName string) (container.CreateResponse, error)
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerRemove(ctx context.Context, containerID string, options container.RemoveOptions) error
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	Events(ctx context.Context, options events.ListOptions) (<-chan events.Message, <-chan error)
}

// Executor implements core.Executor on the Docker Engine API.
type Executor struct {
	opts   Options
	docker dockerAPI
	closer func() error
	quota  core.Quota
	clock  Clock
	logger *slog.Logger

	exits            chan core.ExitInfo
	running          atomic.Bool
	watchdogInterval time.Duration
	// cmd overrides the image's CMD. Only integration tests set it, to run
	// a scripted stand-in for the runner entrypoint.
	cmd []string

	prepMu sync.Mutex // serialises Preflight

	mu           sync.Mutex
	ready        bool
	runtime      string
	cgroupParent string
	warnings     []string
	reported     map[string]struct{}  // container IDs whose exit was emitted
	stopping     map[string]struct{}  // runner IDs the watchdog is stopping
	peaks        map[string]memSample // container ID -> highest samples seen
}

var _ core.Executor = (*Executor)(nil)

// New connects to docker (lazily; nothing is contacted until Preflight or
// Start) and returns an Executor. quota may be a no-op implementation; clock
// nil selects the wall clock.
func New(opts Options, quota core.Quota, clock Clock, logger *slog.Logger) (*Executor, error) {
	copts := []client.Opt{client.FromEnv, client.WithAPIVersionNegotiation()}
	if opts.DockerHost != "" {
		copts = append(copts, client.WithHost(opts.DockerHost))
	}
	cli, err := client.NewClientWithOpts(copts...)
	if err != nil {
		return nil, fmt.Errorf("docker client for %q: %w", opts.DockerHost, err)
	}
	e, err := newExecutor(opts, cli, quota, clock, logger)
	if err != nil {
		cli.Close()
		return nil, err
	}
	e.closer = cli.Close
	return e, nil
}

func newExecutor(opts Options, api dockerAPI, quota core.Quota, clock Clock, logger *slog.Logger) (*Executor, error) {
	if opts.JobsDir == "" {
		return nil, errors.New("executor: JobsDir is required")
	}
	abs, err := filepath.Abs(opts.JobsDir)
	if err != nil {
		return nil, fmt.Errorf("executor: jobs dir: %w", err)
	}
	opts.JobsDir = abs
	if opts.Runtime == "" {
		opts.Runtime = RuntimeAuto
	}
	switch opts.Runtime {
	case RuntimeAuto, RuntimeSysbox, RuntimePrivileged, RuntimeNone:
	default:
		return nil, fmt.Errorf("executor: unknown runtime %q (want auto, sysbox, privileged or none)", opts.Runtime)
	}
	if opts.Network == "" {
		opts.Network = DefaultNetwork
	}
	if opts.MirrorNetwork == "" {
		opts.MirrorNetwork = DefaultMirrorNetwork
	}
	if opts.Instance == "" {
		opts.Instance = DefaultInstance
	}
	if err := validateRunnerID(opts.Instance); err != nil {
		return nil, fmt.Errorf("executor: instance: %w", err)
	}
	if opts.StopGrace <= 0 {
		opts.StopGrace = defaultStopGrace
	}
	if quota == nil {
		return nil, errors.New("executor: quota is required (use a no-op implementation to disable)")
	}
	if clock == nil {
		clock = realClock{}
	}
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Executor{
		opts:             opts,
		docker:           api,
		quota:            quota,
		clock:            clock,
		logger:           logger,
		exits:            make(chan core.ExitInfo, exitBuffer),
		watchdogInterval: defaultWatchdogInterval,
		reported:         map[string]struct{}{},
		stopping:         map[string]struct{}{},
		peaks:            map[string]memSample{},
	}, nil
}

// Close releases the docker client.
func (e *Executor) Close() error {
	if e.closer != nil {
		return e.closer()
	}
	return nil
}

// ResolvedRuntime is the runtime chosen by the last successful Preflight
// (sysbox, privileged or none), or "" before that.
func (e *Executor) ResolvedRuntime() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.runtime
}

// Warnings lists degraded-but-working conditions found by Preflight, such as
// the privileged fallback, for display in system status.
func (e *Executor) Warnings() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.warnings...)
}

// Exits streams one ExitInfo per runner that stops.
func (e *Executor) Exits() <-chan core.ExitInfo { return e.exits }

// runnerIDPattern accepts DNS labels, which is what runner IDs are. It also
// guarantees an ID is safe to join into a filesystem path.
var runnerIDPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func validateRunnerID(id string) error {
	if !runnerIDPattern.MatchString(id) {
		return fmt.Errorf("invalid runner id %q: must be a lowercase DNS label", id)
	}
	return nil
}

func (e *Executor) jobDir(id string) string { return filepath.Join(e.opts.JobsDir, id) }

func (e *Executor) owns(labels map[string]string) bool {
	inst, ok := labels[LabelInstance]
	if !ok || inst == "" {
		return e.opts.Instance == DefaultInstance
	}
	return inst == e.opts.Instance
}
