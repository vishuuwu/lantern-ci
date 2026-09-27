# Lantern end-to-end tests

These tests run the real Lantern components against the local Docker Engine:
admission, breaker, cache, store (a temporary SQLite file), credentials (a
temporary directory), executor (runtime `privileged`), metrics and the
controller, built with `controller.New`. Only GitHub is faked. An in-process
`controller.ScaleSetAPI` and `SessionClient` let a test assign jobs
(`statistics.TotalAssignedJobs`). The fake also reports `JobStarted` and
`JobCompleted` as runner containers reach `job-start` and `job-done`, and it
records JIT configs and runner removals. `core.GitHub` and `core.Preflighter`
fakes report every condition True.

## Requirements

- A reachable Docker Engine, and the runner image `lantern-runner:local`
  (`make image`). The suite never pulls images. Set `LANTERN_E2E_BASE_IMAGE`
  to use another tag.
- Go from `/home/bishal/.local/go/bin` (or any Go 1.27).
- No root and no sysbox. Runners use `--privileged`, the executor's fallback.

If Docker or the image is missing, the suite prints `SKIP` and exits 0.

## Run

```bash
export PATH=/home/bishal/.local/go/bin:$PATH
go test -tags e2e -count=1 -v ./test/e2e/              # whole suite, about 2 minutes
go test -tags e2e -count=1 -v -run TestHappyPath ./test/e2e/
go vet -tags e2e ./test/e2e/
```

As a Makefile target:

```make
e2e:
	go test -tags e2e -count=1 -v ./test/e2e/
```

Set `LANTERN_E2E_DEBUG=1` to get the components' debug logs in the test output.

## Scenarios

| Test | What it checks |
|---|---|
| `TestHappyPath` | One job runs under the configured limits: memory, swap, reservation, NanoCPUs, cpuset, pids, tmpfs, labels, `--privileged`, no docker.sock mount, and the inner data-root taken from the lease. The phase file reaches `job-start`. The container exits 0 and the record is `done` and not infra. Afterwards the ticket is released, the job dir and container are gone and the lease is returned. A second job reuses the same lease, which counts as a cache hit. |
| `TestBurstUnderBudget` | The memory budget fits 2 runners and 4 jobs are assigned. Docker events show at most 2 containers running at once. All 4 jobs finish, the `memory_budget` denials counter goes up and at most 2 leases are used. |
| `TestInfraFailureOpensBreaker` | The real image gets a fake JIT config, so the entrypoint exits 66 (`register-failed`, infra). After 2 failures the breaker opens. Until `retryAt` no JIT config is minted and no container starts. The registrations are removed on the fake GitHub. After `retryAt` one probe runner starts. |
| `TestDaemonRestartAdoption` | The controller stops while a job runs, and the container keeps running. A new controller on the same store and data dir adopts the runner: the ticket and the lease are reserved again. When the job finishes, everything is released. |
| `TestJobTimeout` | The profile timeout is 5s and the job sleeps 60s. The watchdog stops the container, and the record shows reason `timeout`, `Infra=false` and exit code 143. The breaker is untouched. |

## How it stays safe on a shared host

- Every Docker object the suite creates has the label `dev.lantern.test=1`:
  the stub image `lantern-runner:e2e-<rand>`, one network
  `lantern-e2e-<rand>` per test, and every runner container. `t.Cleanup` and
  `TestMain` remove all of them, even when a test fails. The suite never
  prunes.
- The executor talks to Docker through a small proxy (`dockerproxy_test.go`).
  The proxy adds the test label to every container the executor creates. It
  also limits every container list and event stream to the test label plus
  the test's repository label. Without the proxy, the executor under test
  would list, sweep (watchdog) and reap every `dev.lantern.managed=true`
  container on the host, including production runners.
- Runners are limited to 512Mi and 1 CPU, pinned to CPUs 0-1, with at most 2
  running at once.
- Each test has its own data dir under `$TMPDIR/lantern-e2e-*`. The inner
  dockerd leaves root-owned files there, so cleanup first runs a short-lived
  test-labelled container that chowns them back, then deletes the dir.

## The stub runner

`TestMain` builds `FROM lantern-runner:local` and replaces
`/home/runner/run.sh` with a stub. The stub writes `Running job: e2e` to
`~/_diag/Runner_*.log`, which is the line the entrypoint's job watcher greps
for. It then runs `docker info` against the inner dockerd, sleeps `$E2E_SLEEP`
seconds (from `spec.env`) and exits 0. On SIGTERM it exits 143 at once.

## Findings (fixed)

This suite found two product bugs. Both are fixed and covered by unit tests:

- **Straggler runner as the breaker opened.** `handleExit` released the
  failed runner's ticket, waking the pump, before recording the failure in the
  breaker. It now records the outcome first (`internal/controller/exits.go`).
- **A never-started container kept its reservation forever.** A create call
  cut off at shutdown could leave a `created` container that was adopted on the
  next boot and never retired. Now `Start` removes it by name on failure, and
  the watchdog's periodic reconcile reports `created` containers older than
  `neverStartedGrace` as infra exits (`reason never-started`), which releases
  their reservation (`internal/executor/lifecycle.go`, `run.go`).

