//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/executor"
	"github.com/fastcode/lantern/internal/fsquota"
)

// TestMirrorNetworkReachabilityAndIsolation is a real-docker proof of
// ADR-018: a runner that configures a pull-through mirror gets its own
// private network to reach it, and two runners never get to share one, so
// job-to-job reachability over a mirror network is closed by construction
// (no shared segment), not by any firewall or Docker exception rule.
//
// Everything here is labelled dev.lantern.test=1 and removed, on scratch
// networks/names distinct from the real "lantern"/"lantern-mirrors" names a
// real install would use.
func TestMirrorNetworkReachabilityAndIsolation(t *testing.T) {
	ctx := context.Background()
	cli := dockerClient(t)
	suffix := randHex(t, 4)

	jobNet := "lantern-e2e-mirnet-job-" + suffix
	mirrorNetPrefix := "lantern-e2e-mirnet-mir-" + suffix
	mirrorName := "lantern-e2e-mirnet-mirror-" + suffix
	const mirrorPort = 8080

	// A throwaway "mirror" container: alpine + a persistent nc listener
	// (alpine's busybox has no httpd applet). It starts on the default
	// bridge; the executor is what joins it to each job's private network.
	_, err := cli.ContainerCreate(ctx, &container.Config{
		Image:  "alpine:3.20",
		Cmd:    []string{"sh", "-c", "nc -lk -p " + fmt.Sprint(mirrorPort) + " -e /bin/echo hello-from-mirror"},
		Labels: map[string]string{testLabel: "1"},
	}, &container.HostConfig{}, nil, nil, mirrorName)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = cli.ContainerRemove(context.Background(), mirrorName, container.RemoveOptions{Force: true})
	})
	require.NoError(t, cli.ContainerStart(ctx, mirrorName, container.StartOptions{}))

	// Not t.TempDir(): the inner privileged dockerd leaves root-owned files
	// under <jobDir>/docker that only a privileged container can remove
	// (the same reason newEnv/removeDataDir exists in harness_test.go).
	dataDir, err := os.MkdirTemp("", "lantern-e2e-mirnet-")
	require.NoError(t, err)
	t.Cleanup(func() { removeDataDir(t, cli, dataDir) })
	quota := fsquota.NewNoop()
	ex, err := executor.New(executor.Options{
		JobsDir:        filepath.Join(dataDir, "jobs"),
		Runtime:        executor.RuntimePrivileged,
		Network:        jobNet,
		MirrorNetwork:  mirrorNetPrefix,
		RegistryMirror: fmt.Sprintf("http://%s:%d", mirrorName, mirrorPort),
		StopGrace:      5 * time.Second,
		Instance:       "e2e-mirnet-" + suffix,
	}, quota, nil, testLogger(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ex.Close() })
	require.NoError(t, ex.Preflight(ctx))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = cli.NetworkRemove(ctx, jobNet)
	})

	newSpec := func(id string) core.RunnerSpec {
		return core.RunnerSpec{
			ID: id, RepoName: "e2e" + suffix, GitHub: "acme/e2e", JITConfig: "jit",
			Image:  stubImage,
			Labels: map[string]string{testLabel: "1"},
			Env:    map[string]string{"E2E_SLEEP": "25"},
			Profile: core.Profile{
				MemoryReserve: 256 * mib, MemoryLimit: 512 * mib, CPULimit: 1,
				PidsLimit: 4096, TmpfsSize: 64 * mib, Timeout: time.Minute,
			},
		}
	}
	specA := newSpec("lnt-e2e-mirnet-a-" + suffix)
	specB := newSpec("lnt-e2e-mirnet-b-" + suffix)

	hA, err := ex.Start(ctx, specA)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ex.Remove(context.Background(), specA.ID) })
	hB, err := ex.Start(ctx, specB)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ex.Remove(context.Background(), specB.ID) })

	waitRunning := func(id string) {
		eventually(t, 2*time.Minute, "container "+id+" running", func() (bool, string) {
			c, err := cli.ContainerInspect(context.Background(), id)
			if err != nil {
				return false, err.Error()
			}
			return c.State.Running, c.State.Status
		})
	}
	waitRunning(hA.ContainerID)
	waitRunning(hB.ContainerID)

	// reach HOST:PORT from inside CONTAINER with bash's /dev/tcp, so this
	// doesn't depend on curl/wget/nc being present in the runner image.
	reach := func(containerID, host string, port int) bool {
		cmd := fmt.Sprintf("timeout 3 bash -c 'echo > /dev/tcp/%s/%d'", host, port)
		execID, err := cli.ContainerExecCreate(context.Background(), containerID, container.ExecOptions{Cmd: []string{"bash", "-c", cmd}})
		require.NoError(t, err)
		require.NoError(t, cli.ContainerExecStart(context.Background(), execID.ID, container.ExecStartOptions{}))
		var inspect container.ExecInspect
		require.Eventually(t, func() bool {
			inspect, err = cli.ContainerExecInspect(context.Background(), execID.ID)
			return err == nil && !inspect.Running
		}, 10*time.Second, 100*time.Millisecond)
		return inspect.ExitCode == 0
	}

	t.Run("job A reaches the configured mirror", func(t *testing.T) {
		require.Eventually(t, func() bool { return reach(hA.ContainerID, mirrorName, mirrorPort) },
			15*time.Second, time.Second, "job A could not reach its mirror")
	})
	t.Run("job B (same mirror config) also reaches the mirror, on its OWN private network", func(t *testing.T) {
		require.Eventually(t, func() bool { return reach(hB.ContainerID, mirrorName, mirrorPort) },
			15*time.Second, time.Second, "job B could not reach its mirror")
	})

	netA := mirrorNetPrefix + "-" + specA.ID
	netB := mirrorNetPrefix + "-" + specB.ID
	require.NotEqual(t, netA, netB, "two jobs never share a mirror network name")
	nwA, err := cli.NetworkInspect(ctx, netA, network.InspectOptions{})
	require.NoError(t, err)
	nwB, err := cli.NetworkInspect(ctx, netB, network.InspectOptions{})
	require.NoError(t, err)
	require.True(t, nwA.Internal, "job A's mirror network has no route out")
	require.True(t, nwB.Internal, "job B's mirror network has no route out")

	ipOn := func(nw network.Inspect, containerID string) string {
		if ep, ok := nw.Containers[containerID]; ok {
			return firstIP(ep.IPv4Address)
		}
		// fall back to inspecting the container itself
		c, err := cli.ContainerInspect(ctx, containerID)
		require.NoError(t, err)
		if ep, ok := c.NetworkSettings.Networks[nw.Name]; ok {
			return ep.IPAddress
		}
		return ""
	}

	t.Run("job A cannot reach job B, on the job network or either mirror network", func(t *testing.T) {
		bOnJobNet := ipOn(mustInspect(t, cli, jobNet), hB.ContainerID)
		bOnMirNetB := ipOn(nwB, hB.ContainerID)
		require.NotEmpty(t, bOnJobNet)
		require.NotEmpty(t, bOnMirNetB)
		require.False(t, reach(hA.ContainerID, bOnJobNet, 1234), "job A reached job B on the job network")
		require.False(t, reach(hA.ContainerID, bOnMirNetB, 1234), "job A reached job B on B's private mirror network")
	})
	t.Run("job B cannot reach job A either", func(t *testing.T) {
		aOnJobNet := ipOn(mustInspect(t, cli, jobNet), hA.ContainerID)
		aOnMirNetA := ipOn(nwA, hA.ContainerID)
		require.NotEmpty(t, aOnJobNet)
		require.NotEmpty(t, aOnMirNetA)
		require.False(t, reach(hB.ContainerID, aOnJobNet, 1234), "job B reached job A on the job network")
		require.False(t, reach(hB.ContainerID, aOnMirNetA, 1234), "job B reached job A on A's private mirror network")
	})

	t.Run("removing a runner tears down its private mirror network", func(t *testing.T) {
		// Network teardown happens before job-dir removal in cleanup(), so
		// a (same-as-elsewhere-in-this-suite) root-owned-file permission
		// error removing the job dir doesn't mean the network survived.
		if err := ex.Remove(context.Background(), specA.ID); err != nil {
			t.Logf("Remove: %v (ignored: job-dir permission errors are orthogonal to network teardown)", err)
		}
		_, err := cli.NetworkInspect(context.Background(), netA, network.InspectOptions{})
		require.Error(t, err, "job A's private mirror network is gone")
		// job B's is unaffected.
		_, err = cli.NetworkInspect(context.Background(), netB, network.InspectOptions{})
		require.NoError(t, err)
	})
}

func mustInspect(t *testing.T, cli dockerInspector, name string) network.Inspect {
	nw, err := cli.NetworkInspect(context.Background(), name, network.InspectOptions{})
	require.NoError(t, err)
	return nw
}

type dockerInspector interface {
	NetworkInspect(ctx context.Context, networkID string, options network.InspectOptions) (network.Inspect, error)
}

func firstIP(cidr string) string {
	for i, c := range cidr {
		if c == '/' {
			return cidr[:i]
		}
	}
	return cidr
}
