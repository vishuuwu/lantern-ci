# Lantern build spec (for implementers)

Going live? See `GO-LIVE.md`. Read first: `PLAN.md` (what and why), `DECISIONS.md` (ADRs), then the frozen contracts:
- `api/v1alpha1/types.go`: the Repository resource
- `internal/config/config.go`: daemon config (lantern.yaml)
- `internal/core/core.go`: every interface between packages and which package owns it

The contracts are **frozen**. If you really need a change, make the smallest *additive* change, such as a new field or method, and record it in `docs/CONTRACT-CHANGES.md` with the reason. Never rename or remove anything.

## Toolchain and module
- Go 1.27 is installed at `/home/bishal/.local/go/bin`. Run `export PATH=/home/bishal/.local/go/bin:$PATH`.
- The module is `github.com/fastcode/lantern`, rooted at `/home/bishal/lantern-ci`.
- Dependencies are already downloaded and pinned in `internal/tools/deps.go`:
  - `actions/scaleset`
  - docker client
  - `modernc.org/sqlite` (pure Go, no cgo)
  - `sigs.k8s.io/yaml`
  - `rhysd/actionlint` (use it as a library)
  - prometheus `client_golang`
  - cobra
  - `x/sys/unix`
  - `golang-jwt`
  - testify
- **Never run `go mod tidy`.** Other sessions are editing in parallel and tidy would break them. If you need a new dependency, run `go get pkg@version` only.
- Build check for your own packages: `go build ./... && go vet ./internal/<yours>/... && go test ./internal/<yours>/...`. Other packages may not compile yet while their authors work on them. Only your own packages must build and pass.

## Generic by construction
- Hardcode nothing that belongs to one host or one repo: no hostnames, users, paths under /home, repo names or core numbers.
- Every value comes from `config.Config` (defaulted or derived from host facts) or from the Repository spec.
- Paths default under `DataDir`, `/etc/lantern` and `/run/lantern`, and all of them can be overridden.

## Data directory layout (shared by executor, cache and fsquota)
```
<DataDir>/
  state.db                       SQLite (internal/store)
  jobs/<runnerID>/               one per runner, quota = profile.DiskQuota
     work/    -> /home/runner/_work
     docker/  -> /var/lib/docker (only when no cache lease)
     meta/    -> /lantern        (phase file, written by the entrypoint)
  cache/<repoName>/<leaseID>/    one per lease, quota = the repo's cache max bytes
                                 (the repo total is kept by evicting LRU free leases)
     docker/     -> /var/lib/docker (seeded from shared-image-store/ when
                    cache.sharedImages.enabled, see below; ADR-019)
     toolcache/  -> /opt/hostedtoolcache
     home/       -> /home/runner/.cache
     .lease      JSON: {id, repo, created, lastUsed, inUse, bytes}
  shared-image-store/            shared, read-only pool of pre-pulled base
                                  image layers (cache.sharedImages, ADR-019).
                                  Built by deploy/scripts/populate-shared-
                                  image-store.sh (lantern-image-seed-populate
                                  .timer) by running a real, throwaway dockerd
                                  against a staging dir and pulling the
                                  configured images, then atomically renamed
                                  into place. internal/cache copies this
                                  directory's overlay2/, image/ and
                                  containerd/ subtrees (whichever exist; a
                                  data-root's storage layout depends on
                                  whether dockerd uses the classic overlay2
                                  graphdriver or containerd-snapshotter
                                  integration) into every freshly created
                                  lease's docker/ before any job runs, with
                                  FICLONE (copy-on-write) where the
                                  filesystem supports it. Never referenced by
                                  a job container directly, and never touched
                                  after population: only internal/cache reads
                                  it, at lease-creation time, nothing writes
                                  to it afterward. Absent, empty or disabled
                                  (the default) is a no-op: leases are
                                  created exactly as before this existed.
```
- Runner IDs look like `lnt-<repoName, max 20 chars>-<8 hex>`. They are DNS-safe and are also the GitHub runner name.

## Runner container protocol (executor ⇄ images/runner entrypoint)
- **No new env var for `cache.sharedImages` (ADR-019):** the shared base-image
  pool is seeded into a lease's `docker/` directory by `internal/cache` at
  lease-creation time, before the container that will mount it even exists.
  There is nothing for the entrypoint or the inner dockerd to be told: a
  seeded lease's `docker/` is byte-for-byte the same kind of directory an
  unseeded one is, just pre-populated. (The original design sketch for this
  feature assumed dockerd's overlay2 graphdriver supports a live,
  cross-process `additionalimagestores` reference the way containers/storage
  — Podman's library — does; checked against the actual dockerd binary and
  confirmed absent: no such storage-opt exists in Docker Engine. Seeding a
  fresh lease once, instead, needed no runtime cooperation from the
  entrypoint at all.)
- **Environment passed in:**
  - `ACTIONS_RUNNER_INPUT_JITCONFIG` (the JIT config; never log it)
  - `LANTERN_RUNNER_ID`
  - `LANTERN_DOCKERD=1|0` (start an inner dockerd)
  - `LANTERN_REGISTRY_MIRROR` (optional)
  - `LANTERN_NPM_MIRROR` (optional): a pull-through npm/bun mirror URL (Verdaccio). The entrypoint sets it as each job's DEFAULT registry only (`NPM_CONFIG_GLOBALCONFIG` for npm, `$HOME/.bunfig.toml` for bun) — never `NPM_CONFIG_REGISTRY`/`BUN_CONFIG_REGISTRY`, both of which outrank and would silently override a project's own `.npmrc`/`bunfig.toml`. A project's scoped (`@scope:registry=`) or explicit unscoped registry always wins.
  - `LANTERN_PIP_MIRROR` (optional): a pull-through pip index URL (devpi). Set as `PIP_INDEX_URL` plus `PIP_TRUSTED_HOST` (required for a plain-HTTP mirror). A project's own `--index-url`/`--extra-index-url` (requirements.txt or its own `PIP_INDEX_URL`) still wins; `PIP_EXTRA_INDEX_URL` is left untouched.
  - `LANTERN_DOCKERD_ARGS` (optional)
  - `LANTERN_CACHE_MIN_FREE` (optional, bytes): free space the Docker data-root needs; default min(25% of its filesystem, 4 GiB)
  - plus repo `spec.env` and `runner.extraEnv`
- **Phase file:** the entrypoint appends `/lantern/phase` lines, each formatted as `<unix-ts> <phase> [detail]`. Phases are `boot`, `dockerd-ready`, `runner-start`, `job-start`, `job-done`, `exit <code>`, plus the informational `cache-pruned <bytes freed>`.
- **Disk self-heal:** after `dockerd-ready`, if the data-root has less than `LANTERN_CACHE_MIN_FREE` free, the entrypoint prunes the *inner* daemon only (build cache down to half the data-root, then images unused for 72h, then `docker system prune -af`) and exits 67 only if that was not enough. A dockerd that fails to start on a data-root short of space exits 67, not 65. The controller keeps a lease whose runner exited 67 before `dockerd-ready` but empties its `docker/` (nothing could prune it); a 67 after `dockerd-ready` deletes the lease.
- **Exit codes:**

  | Code | Meaning | Infra? |
  |---|---|---|
  | 0 | runner finished its job, whatever the job's result | no |
  | 64 | bad config or environment | yes |
  | 65 | dockerd failed to start within 60s | yes |
  | 66 | runner failed to register or connect | yes |
  | 67 | out of disk | yes |
  | any other non-zero code, or OOMKilled | failure; the executor decides | yes, if `job-start` was never reached |

- **Container labels:** `dev.lantern.managed=true`, `dev.lantern.runner=<id>`, `dev.lantern.repo=<repoName>`, `dev.lantern.lease=<leaseID>`, `dev.lantern.created=<unix>`, `dev.lantern.instance=<config instance>`, `dev.lantern.timeout=<seconds>` (job timeout), `dev.lantern.idle-timeout=<seconds>` (per-runner override of `runner.idleTimeout`, absent = the daemon default; a `spec.warmPool` runner carries its repository's `warmPool.ttl` here). A daemon lists, watches, stops and adopts only containers of its own instance; a container without the instance label belongs to `default`.
- **Limits:**
  - `--cgroup-parent=<slice>`, `--memory=MemoryLimit`, `--memory-swap=MemoryLimit`, `--memory-reservation=MemoryReserve`
  - MemoryLimit defaults to `resources.memoryMax` (burstable); MemoryReserve is the profile's, raised to the repository's learned reservation: clamp(p90 of the last 10 jobs' resident peaks (anon + shmem + kernel from `memory.stat`, no page cache) × 1.15, profile reserve, min(MemoryLimit, 60% of the budget)) (ADR-012)
  - `--cpus=CPULimit`, `--cpuset-cpus=<resources.cpus>`, `--pids-limit`
  - `--oom-score-adj`, ulimit nofile 1048576
  - `/tmp` as tmpfs when TmpfsSize > 0
- **Never** mount the host docker socket.
- **Runtime:**
  - `sysbox-runc` → no privileged flag.
  - `privileged` → `--privileged` (a fallback; a warning appears in status).
  - `none` → no inner dockerd.

## Warm pool (`spec.warmPool`)
- `min` idle runners are started proactively, before any job is queued, so the ~20-30s cold-start tax (dockerd boot + GitHub registration) happens ahead of time. A warm runner is **not a different kind of runner**: same JIT config, same registration, same single-use lifecycle; it is just started earlier. `min` is clamped to `defaults.warmPoolMax` and to the repository's own `maxConcurrentJobs`.
- The scaler's target is `max(scaleset-reported assigned jobs, warmMin)` (clamped to the repo's cap); a warm runner that GitHub assigns a job to is indistinguishable from any other from that point on, and its eventual exit (job done) is what tops the pool back up, via the normal exit → pump-wakes → starts-a-replacement path. Nothing scale-down-specific is needed.
- **Priority:** a warm runner is always lower priority than one covering an actual assigned job. If admission is full when a real job needs to start, the controller stops (evicts) an idle warm runner first rather than leaving the job queued or denying it; see `evictWarmRunner` in `internal/controller/scaler.go`. Eviction is not an infra failure and never opens the breaker.
- **TTL:** `ttl` (default 15m, matching `runner.idleTimeout`) reaches the executor as `RunnerSpec.IdleTimeout` / the `dev.lantern.idle-timeout` label, which overrides `runner.idleTimeout` for that one container. This reuses the executor's existing idle-timeout reap (a runner that never reaches `job-start` is stopped) instead of adding a second mechanism; a warm runner that outlives its ttl with nothing queued is cycled the same way.
- **Degradation:** if the budget cannot fit `min`, Lantern starts as many as fit, logs/events once (`WarmPoolDegraded`, throttled like `Waiting`) and keeps retrying as capacity frees. It never blocks or denies a real job's admission in favour of warm capacity.
- `min: 0` (the default) is exactly today's behaviour: nothing starts before GitHub reports an assigned job.

## Conventions
- **Logging:** `log/slog`. Loggers come from the constructor; don't use a global. Never log tokens, the JIT config or private keys.
- **Errors:** wrap with `%w`, with enough context to act on. No panics outside `main`.
- **Context:** every blocking call takes a `ctx`.
- **Constructors:** `New(cfg ..., deps ..., logger *slog.Logger)`, returning a concrete type that satisfies the core interface. Add `var _ core.X = (*T)(nil)`.
- **Tests:** table-driven, `testify/require`, with hermetic fakes. No network calls. No docker calls unless behind the `//go:build integration` tag. Tests that touch docker must label everything `dev.lantern.test=1` and clean up after themselves. This host runs production.
- **Comments:** package doc plus comments on non-obvious *why*. No banner comments.
- **Host safety:** you must not run sudo, stop or restart services, prune docker globally, or touch anything outside `/home/bishal/lantern-ci` and your scratch dirs. Anything that needs root goes into `deploy/` scripts for the operator to run later.

## Metrics names (prometheus, namespace `lantern_`)
- `runners{repo,state}`
- `admission_denials_total{reason}`
- `memory_reserved_bytes`, `memory_budget_bytes` (the static floor), `memory_ceiling_bytes` (the live elastic ceiling; ADR-013)
- `disk_used_ratio`
- `psi_some_avg10{resource}` (host-wide; `io` is the disk I/O fallback when the device is unresolved, ADR-015)
- `device_io_busy_percent` (the resolved data-dir device's live busy%, the primary disk I/O admission gate; ADR-015)
- `admission_starvation_wait_seconds{repo}` (how long a repo has been continuously denied; ADR-016)
- `breaker_open{repo}`
- `jobs_total{repo,result}`
- `job_duration_seconds{repo}`
- `queue_wait_seconds{repo}`
- `cache_bytes{repo}`, `cache_hits_total{repo}`
- `warm_pool_size{repo}` (idle `spec.warmPool` runners held ready), `warm_pool_hits_total{repo}` (jobs that started instantly on one)
