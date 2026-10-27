# Lantern

Lantern is a self-hosted runner service for GitHub Actions that runs on a single Linux host. You onboard a repository and its existing workflows run on your hardware, with no YAML changes. Checks, logs and required statuses look exactly as they do on GitHub-hosted runners, because every job runs in the official `actions/runner`.

It is built for a host that also does other work:

- **Elastic, not slotted.** Lantern keeps one long-poll listener per repository (GitHub's `actions/scaleset` protocol, so no inbound webhooks). When GitHub assigns a job, Lantern starts a single-use JIT runner container. No idle runners sit around, and there is no fixed runner count.
- **Admission by resource budget.** A job starts only when its memory reservation fits the CI budget and disk and IO pressure are healthy. Otherwise it waits in a visible, fair queue and never crash-loops.
- **Fenced resources.** All jobs share one `lantern.slice` with a low CPU and IO weight, a hard memory cap and no swap. CI data lives on its own XFS volume with a quota per job, so CI can never fill `/` or starve production.
- **Warm caches.** Each repository gets a pool of exclusive cache leases (the inner Docker data-root plus package caches), and an optional registry mirror serves base images.
- **Isolation.** Each job runs its own `dockerd` under sysbox (Docker-in-Docker without `--privileged`), never touches the host Docker socket, and sits behind an egress firewall.
- **Circuit breakers, not retry loops.** Infrastructure failures pause one repository with backoff and send a single alert. Test failures are passed through untouched.
- **Kubernetes-style control.** You declare `kind: Repository` YAML and manage it with `lanternctl apply / get / describe / cutover / rollback`.

The design and its trade-offs are in [PLAN.md](PLAN.md) and [DECISIONS.md](DECISIONS.md).

> **Deploying on fastcode-nuc?** Start with [GO-LIVE.md](GO-LIVE.md).

## Quickstart (5 minutes)

Requirements: Linux with systemd (v247 or later) and cgroup v2, kernel 5.15 or later, Docker Engine using the systemd cgroup driver, and root access through sudo. Run `./lantern.sh doctor` to check a host; it is read-only.

```bash
tar xzf lantern-*-linux-amd64.tar.gz && cd lantern
./lantern.sh doctor                      # read-only; fix any FAIL first
./lantern.sh install                     # idempotent; add --with-volume 200Gi --with-sysbox ... (see below)
./lantern.sh up                          # starts lanternd and waits for /healthz

# Store a GitHub credential (fine-grained PAT or GitHub App, see docs/onboarding.md)
lanternctl creds set my-pat --pat-stdin < token.txt

# Onboard a repository
lanternctl init repo myrepo --github acme/myrepo --credential my-pat \
    --labels self-hosted,lantern > myrepo.yaml
lanternctl apply -f myrepo.yaml
lanternctl describe repo myrepo          # every check, with the fix when it fails
```

These flags make the install production-ready (each is optional and idempotent):

| Flag | What it does |
|---|---|
| `--with-volume 200Gi` | Creates a dedicated XFS volume with project quotas for `/var/lib/lantern`. It uses a loop image by default; `--volume-device /dev/sdX` uses a spare disk instead. |
| `--with-sysbox` | Installs sysbox so jobs get Docker without `--privileged`. It refuses to restart Docker unless doing so is safe; see [docs/install.md](docs/install.md#sysbox). |
| `--with-mirror` | Adds a Docker Hub pull-through cache that only the job network can reach. |
| `--with-firewall` | Adds nftables egress rules: jobs reach the internet and DNS, but not your LAN, cloud metadata or host ports. |

## Console

A read-only-by-default web console ships with `lanternd` (no build step, no extra install). It binds to `127.0.0.1` only; reach it locally or over an SSH tunnel (`ssh -L 9480:127.0.0.1:9480 user@host`), then `lanternctl ui key` for the sign-in key.

**Overview** — budget, pressure and what needs attention, at a glance:

![Lantern console overview](docs/console/screenshots/overview.png)

**Runs**, grouped by PR / branch / scheduled → commit → workflow run → job, not a flat job list. A run with a single job collapses into one row (its workflow name stands in for the job name); a run with several jobs gets one divider row above them:

![Runs tab, grouped by PR and commit](docs/console/screenshots/runs.png)

A plain push to a branch groups the same way, and jobs not yet linked to a resolved run (still loading commit/PR context) fall into a flat fallback table underneath, next to recent events:

![Runs tab for a branch push, with events](docs/console/screenshots/runs-branch.png)

**Runners**, live containers across every repository:

![Live runners](docs/console/screenshots/runners.png)

The **Repositories** list is the entry point into any one repo's Runs / CI jobs / Checks / Settings tabs:

![Repositories list](docs/console/screenshots/repositories.png)

## Architecture

```mermaid
flowchart LR
  subgraph GitHub
    GH[Actions service<br/>scale-set API]
  end
  subgraph Host["Linux host (systemd + cgroup v2 + Docker)"]
    CTL[lanternctl] -- unix socket --> D
    subgraph sys["system.slice"]
      D[lanternd<br/>listener · admission · breaker<br/>executor · cache · preflight]
      M[(state.db<br/>SQLite)]
      MIR[lantern-mirror<br/>registry pull-through]
    end
    subgraph slice["lantern.slice (CPUWeight=25, MemoryMax, no swap)"]
      R1[JIT runner container<br/>sysbox · inner dockerd]
      R2[JIT runner container]
    end
    V[(XFS data volume<br/>per-job project quotas<br/>cache leases)]
    FW{{nftables egress<br/>lantern0 bridge}}
  end
  GH <-- long poll / JIT config --> D
  D -- docker API --> R1 & R2
  D --- M
  R1 & R2 --- V
  R1 & R2 -- pulls --> MIR
  R1 & R2 --> FW --> Internet((internet))
  R1 & R2 -- job logs / results --> GH
```

1. `lanternd` long-polls GitHub for each repository.
2. When a job arrives, admission checks the memory budget, disk and PSI.
3. The executor leases a warm cache and starts a single-use JIT runner container in `lantern.slice`.
4. The runner reports straight to GitHub.
5. On exit, the executor classifies the result (job failure or infrastructure failure), feeds the breaker, returns the lease and cleans up.

## Command cheat sheet

| Task | Command |
|---|---|
| Check a host (read-only) | `lantern doctor` |
| Install or re-render units after editing `lantern.yaml` | `lantern install` then `lantern restart` |
| Start / stop (jobs keep running) | `lantern up` / `lantern down` |
| Stop after running jobs finish | `lantern down --drain [--timeout 3600]` |
| Stop and kill Lantern jobs | `lantern down --force` |
| Health, budget, breakers | `lantern status`, `lanternctl status` |
| Daemon logs | `lantern logs -f` |
| Upgrade (auto-rollback on failed health check) | `lantern upgrade lantern-X.tar.gz` |
| Revert to the previous binaries | `lantern rollback-binary` |
| Repositories | `lanternctl get repos`, `lanternctl describe repo NAME` |
| Re-run preflight now | `lanternctl preflight NAME` |
| Switch a repo to Lantern / back | `lanternctl cutover NAME` / `lanternctl rollback NAME` |
| Running runners, events | `lanternctl runners [NAME]`, `lanternctl events [NAME]` |
| Purge a repo's warm caches | `lanternctl cache purge NAME` |
| Credentials | `lanternctl creds set/list/delete` |
| Build from source | `make build`, `make image`, `make dist` |

After install, `lantern` (in `/usr/local/sbin`) is the installed copy of `lantern.sh`. Every command accepts `--dry-run` to print the changes instead of making them, and `--yes` for non-interactive use. `NO_COLOR` is honoured.

## Documentation

- [docs/install.md](docs/install.md): requirements, install options, volume, sysbox, mirror, firewall, and where each file goes.
- [docs/operations.md](docs/operations.md): runbook for start/stop/drain, upgrades, backup and restore, capacity tuning, alerts and common failures.
- [docs/onboarding.md](docs/onboarding.md): GitHub App or PAT permissions, the Repository YAML, reading `describe` output, cutover and rollback.
- [docs/migration.md](docs/migration.md): moving from an existing self-hosted fleet or from GitHub-hosted runners.
- [docs/security.md](docs/security.md): threat model covering runtimes, fork PRs, secrets and egress.
- [docs/troubleshooting.md](docs/troubleshooting.md): symptom, then cause, then fix.

## Developing

Lantern needs a real Linux host with Docker (systemd cgroup driver) to actually run jobs — there's no mocked-out local mode for the daemon itself, but most of the codebase can be built, tested and iterated on anywhere.

**Toolchain:** Go 1.27+, and `shellcheck` for `make lint`. Never run `go mod tidy`; `internal/tools/deps.go` pins dependencies deliberately.

```bash
make build       # bin/lanternd, bin/lanternctl (CGO disabled, version from git describe)
make image       # runner image lantern-runner:local
make test        # go test -race ./...
make lint        # go vet + shellcheck
make e2e         # real docker + a fake GitHub, ~2-3 min; everything it creates
                 #   is labelled dev.lantern.test=1 and removed afterward
make dist        # dist/lantern-<version>-linux-<arch>.tar.gz (+ .sha256)
make dist-image  # same, with the runner image embedded (docker save)
```

**Layout**, start here:

| Path | What's there |
|---|---|
| `internal/core/core.go` | Every cross-package interface, and which package owns it. Contract changes are additive only, logged in `docs/CONTRACT-CHANGES.md`. |
| `cmd/lanternd` | Wiring; each component registers its own Prometheus collectors. |
| `cmd/lanternctl` | The kubectl-style CLI. |
| `internal/console` | The web console (`internal/console/web/` is plain ES modules, no build step, no bundler). |
| `internal/controller` | Reconcilers, the scaler pump, exit/breaker handling. |
| `images/runner` | The job image and its entrypoint phase/exit-code protocol (see `SPEC.md`). |
| `api/v1alpha1` | The `Repository` CRD-compatible resource. |
| `deploy/` + `lantern.sh` | Everything the installer renders and manages. |

`PLAN.md` is why Lantern exists; `SPEC.md` is the implementer contract; `DECISIONS.md` is the ADR log — append new decisions, never edit an accepted one.

**Style:** `log/slog`, errors wrapped with `%w`, table-driven tests with `testify`, hermetic fakes over mocking frameworks. A bug fix gets a test that would have caught it.

**Working on the console UI?** Run it against realistic fixture data without a real daemon or GitHub:

```bash
go run -tags devserver ./internal/console/devserver -addr 127.0.0.1:9480
```

It prints the sign-in key (`lk_dev`) and serves three fixture repositories with PRs, branch pushes, scheduled runs and live-updating fake jobs — exactly what the screenshots above were taken from. Edit a file under `internal/console/web/`, reload the browser tab; there's no build step in between.
