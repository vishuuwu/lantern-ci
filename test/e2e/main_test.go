//go:build e2e

package e2e

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

// baseImage is the real runner image (`make image`). The suite never pulls.
var baseImage = envOr("LANTERN_E2E_BASE_IMAGE", "lantern-runner:local")

// runnerImage is the daemon's default image; scenario 3 runs it unmodified.
var runnerImage = baseImage

// stubImage is baseImage with run.sh replaced by stubRunSh; built in TestMain.
var stubImage string

// stubRunSh stands in for actions/runner's run.sh. It leaves the diagnostic
// log line the entrypoint's job watcher greps for ("Running job: <name>" in
// _diag/Runner_*.log), proves the inner dockerd works, then "runs the job"
// for E2E_SLEEP seconds. SIGTERM (forwarded by the entrypoint on docker stop)
// ends it at once, like the real runner cancelling a job.
const stubRunSh = `#!/usr/bin/env bash
set -u
trap 'echo "stub run.sh: SIGTERM" >&2; exit 143' TERM
diag="$HOME/_diag"
mkdir -p "$diag"
echo "[$(date -u '+%Y-%m-%d %H:%M:%SZ') INFO JobDispatcher] Running job: e2e" >>"$diag/Runner_$(date -u +%Y%m%d-%H%M%S)-utc.log"
if ! docker info >/dev/null; then
	echo "stub run.sh: inner docker is not usable" >&2
	exit 3
fi
touch "$HOME/_work/e2e-ran"
sleep "${E2E_SLEEP:-2}" &
wait $!
exit "${E2E_EXIT:-0}"
`

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cli, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e: docker client: %v\n", err)
		return 1
	}
	defer cli.Close()
	if _, err := cli.Ping(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: SKIP: docker not reachable: %v\n", err)
		return 0
	}
	if _, err := cli.ImageInspect(ctx, baseImage); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: SKIP: image %s not found (run `make image`): %v\n", baseImage, err)
		return 0
	}

	b := make([]byte, 4)
	_, _ = rand.Read(b)
	stubImage = "lantern-runner:e2e-" + hex.EncodeToString(b)
	if err := buildStubImage(ctx, stubImage); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: building %s: %v\n", stubImage, err)
		removeImage(cli, stubImage)
		return 1
	}
	defer removeImage(cli, stubImage)
	return m.Run()
}

func buildStubImage(ctx context.Context, tag string) error {
	dir, err := os.MkdirTemp("", "lantern-e2e-image-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	dockerfile := fmt.Sprintf("FROM %s\nCOPY --chmod=0755 run.sh /home/runner/run.sh\nLABEL %s=1\n", baseImage, testLabel)
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "run.sh"), []byte(stubRunSh), 0o755); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "docker", "build", "--quiet", "--pull=false",
		"--label", testLabel+"=1", "-t", tag, dir)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

func removeImage(cli *client.Client, tag string) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if _, err := cli.ImageRemove(ctx, tag, image.RemoveOptions{PruneChildren: true}); err != nil && !client.IsErrNotFound(err) {
		fmt.Fprintf(os.Stderr, "e2e: cleanup: remove image %s: %v\n", tag, err)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
