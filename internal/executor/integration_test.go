//go:build integration

package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/stretchr/testify/require"

	"github.com/fastcode/lantern/internal/core"
	"github.com/fastcode/lantern/internal/fsquota"
)

const testLabel = "dev.lantern.test"

// entrypointScript stands in for the runner image's entrypoint: it speaks
// the phase-file protocol and checks the environment it was given.
const entrypointScript = `
set -u
echo "$(date +%s) boot" >> /lantern/phase
test "$LANTERN_RUNNER_ID" = "$(hostname)" || exit 64
test -n "$ACTIONS_RUNNER_INPUT_JITCONFIG" || exit 64
test "$LANTERN_DOCKERD" = 0 || exit 64
touch /home/runner/_work/ok /tmp/ok || exit 67
echo "$(date +%s) job-start" >> /lantern/phase
case "$MODE" in
  fail) exit 3 ;;
  sleep) exec sleep 300 ;;
esac
echo "$(date +%s) job-done" >> /lantern/phase
`

// TestDockerLifecycle runs real containers on the local daemon. Everything it
// creates carries dev.lantern.test=1 and is removed afterwards. It never
// pulls: set LANTERN_TEST_IMAGE to any local image with a POSIX sh.
//
//	go test -tags integration -run TestDockerLifecycle ./internal/executor/
func TestDockerLifecycle(t *testing.T) {
	img := os.Getenv("LANTERN_TEST_IMAGE")
	if img == "" {
		img = "busybox"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	require.NoError(t, err)
	defer cli.Close()
	if _, err := cli.Ping(ctx); err != nil {
		t.Skipf("docker not reachable: %v", err)
	}
	if _, err := cli.ImageInspect(ctx, img); err != nil {
		t.Skipf("image %s not present locally (this test never pulls): %v", img, err)
	}

	suffix := randHex(t)
	netName := "lantern-it-" + suffix
	_, err = cli.NetworkCreate(ctx, netName, network.CreateOptions{
		Driver:  "bridge",
		Options: map[string]string{iccOption: "false"},
		Labels:  map[string]string{LabelManaged: "true", testLabel: "1"},
	})
	require.NoError(t, err)
	t.Cleanup(func() { cleanupDocker(t, cli, suffix, netName) })

	jobs := filepath.Join(t.TempDir(), "jobs")
	e, err := New(Options{
		JobsDir:     jobs,
		Runtime:     RuntimeNone,
		Network:     netName,
		OOMScoreAdj: 500,
		StopGrace:   5 * time.Second,
		IdleTimeout: time.Hour,
	}, fsquota.NewNoop(), nil, testLogger())
	require.NoError(t, err)
	defer e.Close()
	e.cmd = []string{"sh", "-c", entrypointScript}

	require.NoError(t, e.Preflight(ctx))
	require.Equal(t, RuntimeNone, e.ResolvedRuntime())
	require.Empty(t, e.Warnings())

	runCtx, stopRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- e.Run(runCtx) }()
	defer func() { stopRun(); <-runDone }()

	spec := func(name, mode string) core.RunnerSpec {
		return core.RunnerSpec{
			ID: "lnt-it-" + name + "-" + suffix, RepoName: "it", JITConfig: "not-a-real-jit", Image: img,
			Profile: core.Profile{Name: "it", MemoryReserve: 32 << 20, MemoryLimit: 64 << 20, CPULimit: 0.5,
				PidsLimit: 64, TmpfsSize: 16 << 20, Timeout: 10 * time.Minute},
			Env:    map[string]string{"MODE": mode},
			Labels: map[string]string{testLabel: "1"},
		}
	}
	done, err := e.Start(ctx, spec("ok", "ok"))
	require.NoError(t, err)
	failed, err := e.Start(ctx, spec("fail", "fail"))
	require.NoError(t, err)
	sleeper, err := e.Start(ctx, spec("sleep", "sleep"))
	require.NoError(t, err)

	handles, err := e.List(ctx)
	require.NoError(t, err)
	ids := map[string]bool{}
	for _, h := range handles {
		ids[h.ID] = true
	}
	require.True(t, ids[done.ID] && ids[failed.ID] && ids[sleeper.ID], "List finds all runners: %v", ids)

	// Wait until the sleeper reaches its job before stopping it.
	require.Eventually(t, func() bool {
		ph, _ := readPhases(filepath.Join(jobs, sleeper.ID, metaDir, phaseFile))
		return ph.reached(PhaseJobStart)
	}, 30*time.Second, 100*time.Millisecond)
	require.NoError(t, e.Stop(ctx, sleeper.ID, 0))

	got := map[string]core.ExitInfo{}
	for len(got) < 3 {
		select {
		case info := <-e.Exits():
			got[info.ID] = info
		case <-ctx.Done():
			t.Fatalf("timed out waiting for exits; got %v", got)
		}
	}
	require.Equal(t, 0, got[done.ID].ExitCode)
	require.Equal(t, ReasonCompleted, got[done.ID].Reason)
	require.False(t, got[done.ID].Infra)
	require.FileExists(t, filepath.Join(jobs, done.ID, jobWorkDir, "ok"), "work dir is bind-mounted")

	require.Equal(t, 3, got[failed.ID].ExitCode)
	require.Equal(t, "exit-3", got[failed.ID].Reason)
	require.False(t, got[failed.ID].Infra, "failed after job-start: job failure, not infra")

	require.Equal(t, ReasonStopped, got[sleeper.ID].Reason)
	require.False(t, got[sleeper.ID].Infra)

	for _, id := range []string{done.ID, failed.ID, sleeper.ID} {
		require.NoError(t, e.Remove(ctx, id))
		require.NoError(t, e.Remove(ctx, id), "idempotent")
		require.NoDirExists(t, filepath.Join(jobs, id))
		_, err := cli.ContainerInspect(ctx, id)
		require.True(t, client.IsErrNotFound(err), "container %s removed", id)
	}
}

func randHex(t *testing.T) string {
	b := make([]byte, 4)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return hex.EncodeToString(b)
}

// cleanupDocker removes only objects this test run created: test-labelled
// containers whose runner id carries this run's suffix, and its network.
func cleanupDocker(t *testing.T, cli *client.Client, suffix, netName string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cs, err := cli.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(filters.Arg("label", testLabel+"=1"))})
	if err != nil {
		t.Errorf("cleanup: list containers: %v", err)
	}
	for _, c := range cs {
		if id := c.Labels[LabelRunner]; len(id) > len(suffix) && id[len(id)-len(suffix):] == suffix {
			if err := cli.ContainerRemove(ctx, c.ID, container.RemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !client.IsErrNotFound(err) {
				t.Errorf("cleanup: remove container %s: %v", id, err)
			}
		}
	}
	if err := cli.NetworkRemove(ctx, netName); err != nil && !client.IsErrNotFound(err) {
		t.Errorf("cleanup: remove network %s: %v", netName, err)
	}
}
