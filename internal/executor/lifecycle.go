package executor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"

	"github.com/fastcode/lantern/internal/core"
)

// Container paths from the runner container protocol.
const (
	workTarget      = "/home/runner/_work"
	dockerTarget    = "/var/lib/docker"
	toolcacheTarget = "/opt/hostedtoolcache"
	homeCacheTarget = "/home/runner/.cache"
	metaTarget      = "/lantern"
)

// Subdirectories of a job dir and of a cache lease (SPEC.md data layout).
const (
	jobWorkDir     = "work"
	jobDockerDir   = "docker"
	leaseDockerDir = "docker"
	leaseToolcache = "toolcache"
	leaseHomeDir   = "home"
)

const nofileLimit = 1 << 20

// Environment variables owned by the executor; spec and extra env cannot
// override them.
const (
	envJITConfig      = "ACTIONS_RUNNER_INPUT_JITCONFIG"
	envRunnerID       = "LANTERN_RUNNER_ID"
	envDockerd        = "LANTERN_DOCKERD"
	envRegistryMirror = "LANTERN_REGISTRY_MIRROR"
	envNpmMirror      = "LANTERN_NPM_MIRROR"
	envPipMirror      = "LANTERN_PIP_MIRROR"
)

// Start creates the job directory, applies the disk quota and starts the
// runner container. On any failure everything it created is removed again.
func (e *Executor) Start(ctx context.Context, spec core.RunnerSpec) (core.RunnerHandle, error) {
	if err := validateSpec(spec); err != nil {
		return core.RunnerHandle{}, err
	}
	if err := e.ensureReady(ctx); err != nil {
		return core.RunnerHandle{}, fmt.Errorf("start runner %s: %w", spec.ID, err)
	}
	if err := e.checkImage(ctx, spec.Image); err != nil {
		return core.RunnerHandle{}, fmt.Errorf("start runner %s: %w", spec.ID, err)
	}

	e.mu.Lock()
	runtime, cgroupParent := e.runtime, e.cgroupParent
	e.mu.Unlock()

	jobDir := e.jobDir(spec.ID)
	if err := os.Mkdir(jobDir, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return core.RunnerHandle{}, fmt.Errorf("start runner %s: job dir %s already exists (runner id reused?)", spec.ID, jobDir)
		}
		return core.RunnerHandle{}, fmt.Errorf("start runner %s: create job dir: %w", spec.ID, err)
	}

	containerID := ""
	fail := func(err error) (core.RunnerHandle, error) {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		// If create was cut off (e.g. ctx cancelled at shutdown) docker may
		// still have created the container without us learning its ID; remove
		// it by name, which is the unique runner ID.
		ref := containerID
		if ref == "" {
			ref = spec.ID
		}
		if cerr := e.cleanup(cctx, ref, jobDir); cerr != nil {
			e.logger.Error("cleanup after failed start", "runner", spec.ID, "err", cerr)
		}
		return core.RunnerHandle{}, fmt.Errorf("start runner %s: %w", spec.ID, err)
	}

	// Quota first, so the subdirectories below inherit the project.
	if e.quota.Supported() && spec.Profile.DiskQuota > 0 {
		if err := e.quota.Set(jobDir, spec.Profile.DiskQuota); err != nil {
			return fail(fmt.Errorf("apply disk quota: %w", err))
		}
	}
	mounts, err := e.prepareMounts(jobDir, spec.Lease, runtime)
	if err != nil {
		return fail(err)
	}

	now := e.clock.Now()
	cfg, hostCfg, err := e.containerConfig(spec, runtime, cgroupParent, mounts, now)
	if err != nil {
		return fail(err)
	}
	resp, err := e.docker.ContainerCreate(ctx, cfg, hostCfg, nil, nil, spec.ID)
	if err != nil {
		return fail(fmt.Errorf("create container: %w", err))
	}
	containerID = resp.ID
	for _, w := range resp.Warnings {
		e.logger.Warn("docker create warning", "runner", spec.ID, "warning", w)
	}
	if err := e.setupMirrorNetwork(ctx, spec.ID, containerID); err != nil {
		return fail(err)
	}
	if err := e.docker.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		return fail(fmt.Errorf("start container: %w", err))
	}

	h := core.RunnerHandle{
		ID:          spec.ID,
		RepoName:    spec.RepoName,
		ContainerID: containerID,
		StartedAt:   now,
	}
	if spec.Lease != nil {
		h.LeaseID = spec.Lease.ID
	}
	e.logger.Info("runner started", "runner", spec.ID, "repo", spec.RepoName, "container", shortID(containerID),
		"image", spec.Image, "profile", spec.Profile.Name, "lease", h.LeaseID, "runtime", runtime)
	return h, nil
}

func validateSpec(spec core.RunnerSpec) error {
	if err := validateRunnerID(spec.ID); err != nil {
		return err
	}
	switch {
	case spec.RepoName == "":
		return fmt.Errorf("runner %s: RepoName is required", spec.ID)
	case spec.Image == "":
		return fmt.Errorf("runner %s: Image is required", spec.ID)
	case spec.JITConfig == "":
		return fmt.Errorf("runner %s: JITConfig is required", spec.ID)
	case spec.Lease != nil && !filepath.IsAbs(spec.Lease.Path):
		return fmt.Errorf("runner %s: lease path %q must be absolute", spec.ID, spec.Lease.Path)
	}
	p := spec.Profile
	if p.MemoryLimit > 0 && p.MemoryReserve > p.MemoryLimit {
		return fmt.Errorf("runner %s: profile %q reserves %d bytes, more than its %d byte limit", spec.ID, p.Name, p.MemoryReserve, p.MemoryLimit)
	}
	for k := range spec.Env {
		if err := validateEnvKey(k); err != nil {
			return fmt.Errorf("runner %s: %w", spec.ID, err)
		}
	}
	return nil
}

func validateEnvKey(k string) error {
	if k == "" || strings.ContainsAny(k, "=\x00") {
		return fmt.Errorf("invalid environment variable name %q", k)
	}
	return nil
}

func (e *Executor) checkImage(ctx context.Context, ref string) error {
	_, err := e.docker.ImageInspect(ctx, ref)
	if cerrdefs.IsNotFound(err) {
		return fmt.Errorf("image %s not found; run `lantern.sh build`", ref)
	}
	if err != nil {
		return fmt.Errorf("inspect image %s: %w", ref, err)
	}
	return nil
}

// prepareMounts creates the job subdirectories and returns the bind mounts.
// The inner docker data-root comes from the lease when there is one, so
// image layers survive between jobs of the same repo.
func (e *Executor) prepareMounts(jobDir string, lease *core.Lease, runtime string) ([]mount.Mount, error) {
	type bind struct{ src, dst string }
	binds := []bind{
		{filepath.Join(jobDir, jobWorkDir), workTarget},
		{filepath.Join(jobDir, metaDir), metaTarget},
	}
	innerDocker := runtime != RuntimeNone
	switch {
	case lease != nil:
		if innerDocker {
			binds = append(binds, bind{filepath.Join(lease.Path, leaseDockerDir), dockerTarget})
		}
		binds = append(binds,
			bind{filepath.Join(lease.Path, leaseToolcache), toolcacheTarget},
			bind{filepath.Join(lease.Path, leaseHomeDir), homeCacheTarget})
	case innerDocker:
		binds = append(binds, bind{filepath.Join(jobDir, jobDockerDir), dockerTarget})
	}

	mounts := make([]mount.Mount, 0, len(binds))
	for _, b := range binds {
		if err := os.MkdirAll(b.src, 0o755); err != nil {
			return nil, fmt.Errorf("create %s: %w", b.src, err)
		}
		mounts = append(mounts, mount.Mount{Type: mount.TypeBind, Source: b.src, Target: b.dst})
	}
	return mounts, nil
}

func (e *Executor) containerConfig(spec core.RunnerSpec, runtime, cgroupParent string, mounts []mount.Mount, now time.Time) (*container.Config, *container.HostConfig, error) {
	env, err := e.runnerEnv(spec, runtime)
	if err != nil {
		return nil, nil, err
	}

	labels := make(map[string]string, len(spec.Labels)+6)
	maps.Copy(labels, spec.Labels)
	labels[LabelManaged] = "true"
	labels[LabelRunner] = spec.ID
	labels[LabelRepo] = spec.RepoName
	labels[LabelCreated] = strconv.FormatInt(now.Unix(), 10)
	labels[LabelInstance] = e.opts.Instance
	if spec.Lease != nil {
		labels[LabelLease] = spec.Lease.ID
	}
	timeout := spec.Profile.Timeout
	if timeout <= 0 {
		timeout = e.opts.MaxJobDuration
	}
	if timeout > 0 {
		labels[LabelTimeout] = strconv.FormatInt(int64(timeout/time.Second), 10)
	}
	if spec.IdleTimeout > 0 {
		labels[LabelIdleTimeout] = strconv.FormatInt(int64(spec.IdleTimeout/time.Second), 10)
	}

	stopTimeout := int(e.opts.StopGrace.Round(time.Second) / time.Second)
	cfg := &container.Config{
		Image:       spec.Image,
		Hostname:    spec.ID,
		Env:         env,
		Labels:      labels,
		StopTimeout: &stopTimeout,
		Cmd:         e.cmd,
	}

	p := spec.Profile
	init := true
	hc := &container.HostConfig{
		Mounts:        mounts,
		NetworkMode:   container.NetworkMode(e.opts.Network),
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
		AutoRemove:    false, // we inspect the exit state before removing
		Init:          &init,
		OomScoreAdj:   e.opts.OOMScoreAdj,
		Privileged:    runtime == RuntimePrivileged,
		Resources: container.Resources{
			CgroupParent:      cgroupParent,
			Memory:            p.MemoryLimit,
			MemorySwap:        p.MemoryLimit, // equal to Memory: no swap
			MemoryReservation: p.MemoryReserve,
			NanoCPUs:          int64(p.CPULimit * 1e9),
			CpusetCpus:        e.opts.CPUSet,
			Ulimits:           []*container.Ulimit{{Name: "nofile", Soft: nofileLimit, Hard: nofileLimit}},
		},
	}
	if runtime == RuntimeSysbox {
		hc.Runtime = sysboxRuntime
	}
	if p.PidsLimit > 0 {
		pids := p.PidsLimit
		hc.PidsLimit = &pids
	}
	if p.TmpfsSize > 0 {
		// Docker's tmpfs default is noexec, which breaks tools that unpack
		// and run helpers from /tmp; hosted runners allow exec there.
		hc.Tmpfs = map[string]string{"/tmp": fmt.Sprintf("rw,exec,nosuid,nodev,size=%d,mode=1777", p.TmpfsSize)}
	}
	return cfg, hc, nil
}

// runnerEnv merges operator env, repo env and the protocol variables, in
// increasing precedence, and returns a sorted KEY=VALUE list.
func (e *Executor) runnerEnv(spec core.RunnerSpec, runtime string) ([]string, error) {
	env := map[string]string{}
	for k, v := range e.opts.ExtraEnv {
		if err := validateEnvKey(k); err != nil {
			return nil, fmt.Errorf("runner.extraEnv: %w", err)
		}
		env[k] = v
	}
	maps.Copy(env, spec.Env)

	reserved := map[string]string{
		envJITConfig: spec.JITConfig,
		envRunnerID:  spec.ID,
		envDockerd:   "1",
	}
	if runtime == RuntimeNone {
		reserved[envDockerd] = "0"
	}
	if e.opts.RegistryMirror != "" {
		reserved[envRegistryMirror] = e.opts.RegistryMirror
	}
	if e.opts.NpmMirror != "" {
		reserved[envNpmMirror] = e.opts.NpmMirror
	}
	if e.opts.PipMirror != "" {
		reserved[envPipMirror] = e.opts.PipMirror
	}
	for k, v := range reserved {
		if _, clash := env[k]; clash {
			e.logger.Warn("ignoring user-provided environment variable reserved by lantern", "runner", spec.ID, "name", k)
		}
		env[k] = v
	}

	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out, nil
}

// Stop asks a runner to stop, killing it after grace (StopGrace if <= 0).
// It records ReasonStopped so the exit is not mistaken for a failure.
func (e *Executor) Stop(ctx context.Context, id string, grace time.Duration) error {
	return e.stopWithReason(ctx, id, ReasonStopped, grace)
}

func (e *Executor) stopWithReason(ctx context.Context, id, reason string, grace time.Duration) error {
	if err := validateRunnerID(id); err != nil {
		return err
	}
	c, found, err := e.inspectManaged(ctx, id)
	if err != nil || !found {
		return err
	}
	if c.State == nil || !c.State.Running {
		return nil
	}
	if err := writeStopReason(e.jobDir(id), reason); err != nil {
		// Still stop: a misclassified exit is better than a runaway job.
		e.logger.Warn("could not record stop reason", "runner", id, "err", err)
	}
	if grace <= 0 {
		grace = e.opts.StopGrace
	}
	secs := int((grace + time.Second - 1) / time.Second)
	e.logger.Info("stopping runner", "runner", id, "reason", reason, "grace", grace)
	if err := e.docker.ContainerStop(ctx, c.ID, container.StopOptions{Timeout: &secs}); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("stop runner %s: %w", id, err)
	}
	return nil
}

// Remove deletes the container (with anonymous volumes), the job directory
// and its quota. It is idempotent.
func (e *Executor) Remove(ctx context.Context, id string) error {
	if err := validateRunnerID(id); err != nil {
		return err
	}
	c, found, err := e.inspectManaged(ctx, id)
	if err != nil {
		return err
	}
	containerID := ""
	if found {
		containerID = c.ID
	}
	if err := e.cleanup(ctx, containerID, e.jobDir(id)); err != nil {
		return fmt.Errorf("remove runner %s: %w", id, err)
	}
	return nil
}

// cleanup removes a container (if containerID != "") and a job directory.
// The directory is deleted before its quota is cleared so the project ID is
// not released while files still carry it.
func (e *Executor) cleanup(ctx context.Context, containerID, jobDir string) error {
	var errs []error
	if containerID != "" {
		err := e.docker.ContainerRemove(ctx, containerID, container.RemoveOptions{Force: true, RemoveVolumes: true})
		if err != nil && !cerrdefs.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove container %s: %w", shortID(containerID), err))
		}
		e.mu.Lock()
		delete(e.reported, containerID)
		delete(e.peaks, containerID)
		e.mu.Unlock()
	}
	if err := e.teardownMirrorNetwork(ctx, filepath.Base(jobDir)); err != nil {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(jobDir); err != nil {
		if errors.Is(err, fs.ErrPermission) {
			err = fmt.Errorf("%w (the inner dockerd leaves root-owned files; lanternd must run as root)", err)
		}
		errs = append(errs, fmt.Errorf("remove job dir: %w", err))
	} else if e.quota.Supported() {
		if err := e.quota.Clear(jobDir); err != nil {
			errs = append(errs, fmt.Errorf("clear disk quota: %w", err))
		}
	}
	return errors.Join(errs...)
}

// inspectManaged looks a runner up by container name. A same-named container
// without our labels is reported as an error and never touched.
func (e *Executor) inspectManaged(ctx context.Context, id string) (container.InspectResponse, bool, error) {
	c, err := e.docker.ContainerInspect(ctx, id)
	if cerrdefs.IsNotFound(err) {
		return container.InspectResponse{}, false, nil
	}
	if err != nil {
		return container.InspectResponse{}, false, fmt.Errorf("inspect runner %s: %w", id, err)
	}
	var labels map[string]string
	if c.Config != nil {
		labels = c.Config.Labels
	}
	if labels[LabelManaged] != "true" || labels[LabelRunner] != id {
		return container.InspectResponse{}, false, fmt.Errorf("container %q exists but is not a lantern runner; refusing to touch it", id)
	}
	if !e.owns(labels) {
		return container.InspectResponse{}, false, fmt.Errorf("container %q belongs to lantern instance %q; refusing to touch it", id, labels[LabelInstance])
	}
	return c, true, nil
}

// List returns every lantern-managed container, running or not, so the
// controller can re-adopt runners after a restart.
func (e *Executor) List(ctx context.Context) ([]core.RunnerHandle, error) {
	cs, err := e.listManaged(ctx, true)
	if err != nil {
		return nil, err
	}
	out := make([]core.RunnerHandle, 0, len(cs))
	for _, c := range cs {
		if h, ok := handleFromLabels(c.ID, c.Labels, time.Unix(c.Created, 0)); ok {
			out = append(out, h)
		}
	}
	return out, nil
}

func (e *Executor) listManaged(ctx context.Context, all bool) ([]container.Summary, error) {
	cs, err := e.docker.ContainerList(ctx, container.ListOptions{
		All:     all,
		Filters: filters.NewArgs(filters.Arg("label", LabelManaged+"=true")),
	})
	if err != nil {
		return nil, fmt.Errorf("list runner containers: %w", err)
	}
	return slices.DeleteFunc(cs, func(c container.Summary) bool { return !e.owns(c.Labels) }), nil
}

func handleFromLabels(containerID string, labels map[string]string, fallbackStart time.Time) (core.RunnerHandle, bool) {
	id := labels[LabelRunner]
	if validateRunnerID(id) != nil {
		return core.RunnerHandle{}, false
	}
	h := core.RunnerHandle{
		ID:          id,
		RepoName:    labels[LabelRepo],
		ContainerID: containerID,
		LeaseID:     labels[LabelLease],
		StartedAt:   fallbackStart,
	}
	if ts, err := strconv.ParseInt(labels[LabelCreated], 10, 64); err == nil {
		h.StartedAt = time.Unix(ts, 0)
	}
	return h, true
}

// hasMirrors reports whether any pull-through mirror is configured, which
// gates whether a per-job mirror network (ADR-018) is ever created.
func (e *Executor) hasMirrors() bool {
	return len(e.mirrorHostnames()) > 0
}

// mirrorHostnames returns the docker container name of each configured
// mirror (RegistryMirror/NpmMirror/PipMirror), deduplicated. A job's dockerd
// resolves LANTERN_REGISTRY_MIRROR/NPM_MIRROR/PIP_MIRROR by the mirror's
// docker-managed container name (SPEC.md), so that hostname is also the
// container name NetworkConnect joins to this job's private mirror network.
func (e *Executor) mirrorHostnames() []string {
	var hosts []string
	seen := map[string]struct{}{}
	for _, raw := range []string{e.opts.RegistryMirror, e.opts.NpmMirror, e.opts.PipMirror} {
		host := mirrorHostname(raw)
		if host == "" {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		hosts = append(hosts, host)
	}
	return hosts
}

// mirrorHostname extracts the container-name host from a mirror URL such as
// "http://lantern-mirror:5000" or
// "http://lantern-pip-mirror:3141/root/pypi/+simple/". "" if rawURL is empty
// or has no host.
func mirrorHostname(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// mirrorNetworkName is this one runner's own, private mirror network
// (ADR-018): named deterministically from the runner ID so cleanup can find
// it again without extra state.
func (e *Executor) mirrorNetworkName(runnerID string) string {
	return e.opts.MirrorNetwork + "-" + runnerID
}

// setupMirrorNetwork gives this one runner a private network shared with no
// other job, joins every configured mirror to it, and connects the runner
// container itself. ADR-018's isolation rests entirely on network
// membership: two runners are never on a network together, so an
// icc=false/--link exception (confirmed, against a real docker daemon, not
// to actually bypass icc=false on a user-defined network in current docker)
// is neither needed nor relied on; this network is left at docker's default
// icc=true, which only ever matters between the runner and the mirrors
// actually joined to it.
func (e *Executor) setupMirrorNetwork(ctx context.Context, runnerID, containerID string) error {
	hosts := e.mirrorHostnames()
	if len(hosts) == 0 {
		return nil
	}
	name := e.mirrorNetworkName(runnerID)
	_, err := e.docker.NetworkCreate(ctx, name, network.CreateOptions{
		Driver:   "bridge",
		Internal: true, // no route out: mirrors reach their uplinks over their other, separate network attachment.
		Labels:   map[string]string{LabelManaged: "true", LabelRunner: runnerID},
	})
	if err != nil {
		return fmt.Errorf("create mirror network %q: %w", name, err)
	}
	if err := e.docker.NetworkConnect(ctx, name, containerID, nil); err != nil {
		return fmt.Errorf("join mirror network %q: %w", name, err)
	}
	for _, host := range hosts {
		if err := e.docker.NetworkConnect(ctx, name, host, nil); err != nil {
			return fmt.Errorf("join mirror %q to network %q: %w", host, name, err)
		}
	}
	return nil
}

// teardownMirrorNetwork disconnects every configured mirror from runnerID's
// private network and removes it. Best effort and idempotent: a network
// that was never created (no mirror configured, or Start failed before
// creating it) is not an error.
func (e *Executor) teardownMirrorNetwork(ctx context.Context, runnerID string) error {
	name := e.mirrorNetworkName(runnerID)
	for _, host := range e.mirrorHostnames() {
		err := e.docker.NetworkDisconnect(ctx, name, host, true)
		if err != nil && !cerrdefs.IsNotFound(err) {
			e.logger.Warn("disconnect mirror from private network", "runner", runnerID, "mirror", host, "network", name, "err", err)
		}
	}
	if err := e.docker.NetworkRemove(ctx, name); err != nil && !cerrdefs.IsNotFound(err) {
		return fmt.Errorf("remove mirror network %q: %w", name, err)
	}
	return nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
