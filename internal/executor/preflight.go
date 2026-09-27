package executor

import (
	"context"
	"fmt"
	"os"
	"strings"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/system"
	"github.com/docker/docker/client"
)

const iccOption = "com.docker.network.bridge.enable_icc"

// Preflight checks that docker is reachable, resolves the runtime, decides
// whether the cgroup slice can be used, and ensures the runner network exists.
// Images are checked per Start because each repo may use its own.
func (e *Executor) Preflight(ctx context.Context) error {
	e.prepMu.Lock()
	defer e.prepMu.Unlock()

	info, err := e.docker.Info(ctx)
	if err != nil {
		return fmt.Errorf("docker is not reachable at %s: %w", e.dockerHostForErrors(), err)
	}

	rt, warnings, err := resolveRuntime(e.opts.Runtime, info.Runtimes)
	if err != nil {
		return err
	}

	cgroupParent := ""
	if e.opts.Slice != "" {
		switch {
		case info.CgroupDriver != "systemd":
			warnings = append(warnings, fmt.Sprintf(
				"docker uses the %q cgroup driver, so runners are not placed in %s; set \"exec-opts\": [\"native.cgroupdriver=systemd\"] in /etc/docker/daemon.json",
				info.CgroupDriver, e.opts.Slice))
		case !strings.HasSuffix(e.opts.Slice, ".slice"):
			return fmt.Errorf("cgroup slice %q must be a systemd slice unit name ending in .slice", e.opts.Slice)
		default:
			cgroupParent = e.opts.Slice
		}
	}

	netWarnings, err := e.ensureNetwork(ctx)
	if err != nil {
		return err
	}
	warnings = append(warnings, netWarnings...)

	if err := os.MkdirAll(e.opts.JobsDir, 0o755); err != nil {
		return fmt.Errorf("create jobs dir: %w", err)
	}

	for _, w := range warnings {
		e.logger.Warn("executor preflight", "warning", w)
	}
	e.mu.Lock()
	e.ready = true
	e.runtime = rt
	e.cgroupParent = cgroupParent
	e.warnings = warnings
	e.mu.Unlock()
	e.logger.Info("executor ready", "runtime", rt, "cgroupParent", cgroupParent, "network", e.opts.Network)
	return nil
}

// ensureReady runs Preflight once if Start is called before it.
func (e *Executor) ensureReady(ctx context.Context) error {
	e.mu.Lock()
	ready := e.ready
	e.mu.Unlock()
	if ready {
		return nil
	}
	return e.Preflight(ctx)
}

// resolveRuntime maps the configured mode onto what docker offers.
func resolveRuntime(mode string, runtimes map[string]system.RuntimeWithStatus) (string, []string, error) {
	_, hasSysbox := runtimes[sysboxRuntime]
	switch mode {
	case RuntimeSysbox:
		if !hasSysbox {
			return "", nil, fmt.Errorf("runtime %q requested but %s is not registered with docker; install sysbox or set runner.runtime to auto", RuntimeSysbox, sysboxRuntime)
		}
		return RuntimeSysbox, nil, nil
	case RuntimeAuto:
		if hasSysbox {
			return RuntimeSysbox, nil, nil
		}
		return RuntimePrivileged, []string{privilegedWarning(" (" + sysboxRuntime + " is not registered with docker)")}, nil
	case RuntimePrivileged:
		return RuntimePrivileged, []string{privilegedWarning("")}, nil
	case RuntimeNone:
		return RuntimeNone, nil, nil
	}
	return "", nil, fmt.Errorf("unknown runtime %q", mode)
}

func privilegedWarning(why string) string {
	return "runners use privileged Docker-in-Docker" + why + "; install sysbox for unprivileged isolation"
}

// ensureNetwork creates the runner bridge if missing. Inter-container
// communication is disabled so concurrent jobs cannot reach each other.
func (e *Executor) ensureNetwork(ctx context.Context) ([]string, error) {
	name := e.opts.Network
	if isBuiltinNetwork(name) {
		return []string{fmt.Sprintf("runners use the built-in %q network; jobs are not isolated from each other", name)}, nil
	}
	nw, err := e.docker.NetworkInspect(ctx, name, network.InspectOptions{})
	if cerrdefs.IsNotFound(err) {
		_, err = e.docker.NetworkCreate(ctx, name, network.CreateOptions{
			Driver:  "bridge",
			Options: map[string]string{iccOption: "false"},
			Labels:  map[string]string{LabelManaged: "true"},
		})
		if err == nil {
			e.logger.Info("created runner network", "network", name)
			return nil, nil
		}
		// Lost a creation race with another process: fall through and use it.
		if !cerrdefs.IsConflict(err) {
			return nil, fmt.Errorf("create network %q: %w", name, err)
		}
		nw, err = e.docker.NetworkInspect(ctx, name, network.InspectOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("inspect network %q: %w", name, err)
	}
	if nw.Driver == "bridge" && nw.Options[iccOption] != "false" {
		return []string{fmt.Sprintf("network %q allows inter-container traffic; recreate it with -o %s=false", name, iccOption)}, nil
	}
	return nil, nil
}

func isBuiltinNetwork(name string) bool {
	switch name {
	case "bridge", "host", "none", "default":
		return true
	}
	return false
}

func (e *Executor) dockerHostForErrors() string {
	if e.opts.DockerHost != "" {
		return e.opts.DockerHost
	}
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		return h
	}
	return client.DefaultDockerHost
}
