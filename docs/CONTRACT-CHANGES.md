# Contract changes

Additive changes to the frozen contracts (`api/v1alpha1`, `internal/config/config.go`, `internal/core/core.go`). Append one entry per change: what changed, who needs it, and why.

## core.HostFacts.DataDirBytes (int64)
- **Added by:** config/hostinfo workstream.
- **Why:** `cache.maxTotalBytes` defaults to 50% of the data volume. `config.Resolve` only sees `HostFacts`, so it needs the volume size. `hostinfo` fills it from statfs of the data dir; 0 means unknown, and then no global cache cap is derived (with a warning).


## core.ErrConflict, core.ErrInvalid (error sentinels)
- **Added by:** control-plane (api/store/lanternctl) workstream.
- **Why:** the API server must map `core.Control` errors to HTTP statuses. `ErrNotFound` → 404 already existed; wrap `ErrInvalid` (or return a `*v1alpha1.ValidationError`) for 400, and `ErrConflict` for 409. Anything else is 500.

## api/v1alpha1 helpers (new files, no type changes)
- **Added by:** control-plane workstream.
- `Default(*Repository, Defaults)`, `Validate(Repository) error` (returns `*ValidationError` with k8s-style field paths), `ValidateName`, `ValidateGitHubRepo`, `ValidateCredentialRef`, `IsGitHubHostedLabel`, `ParseBytes("40Gi")`, `SetCondition/FindCondition/IsTrue`, `CRD() []byte`, and the `Default*` constants.
- **Why:** the controller defaults and validates on apply; preflight can reuse `IsGitHubHostedLabel`; lanternctl prints the CRD.

## Optional capabilities the controller discovers by type assertion (no core change)
- **Added by:** controller workstream.
- `Admitter` may implement `Readopt(core.Ticket) core.Ticket` (internal/admission does). At boot the controller readopts one ticket per adopted runner, with `ID` = runner ID and `Memory` = the stored `RunnerRecord.TicketMem` (or the profile's reserve), and later releases the returned ticket exactly once. Without it, adopted runners are not counted against the budget (a warning is logged).
- `CacheStore` may implement `Reclaim(activeLeaseIDs []string) error` (internal/cache does). The controller calls it **once per boot, always** (possibly with an empty list), after `Executor.List`, naming the leases of adopted runners. Adopted leases are released via `Release(&core.Lease{ID, RepoName}, healthy)` without `Path`.
- **Why:** re-adoption after a daemon restart must restore admission and lease accounting without widening the frozen interfaces.

## Controller owns Executor.Run
- **Added by:** controller workstream.
- `controller.(*Controller).Run` calls `Executor.Run` itself (adoption via `Executor.List` must happen before exits are consumed). lanternd must **not** call `Executor.Run`; it only constructs the executor and passes it in `controller.Deps`.
- `controller.Apply` returns errors wrapping `core.ErrInvalid` around a `*v1alpha1.ValidationError`; "being deleted" clashes wrap `core.ErrConflict`; missing repositories wrap `core.ErrNotFound`.

## JSON tags on core.RunnerRecord, HostFacts, BudgetSnapshot, PSI, BreakerState
- **Added by:** integration review.
- **Why:** these are served on `/v1/runners` and `/v1/status` and printed by `lanternctl -o json|yaml`; without tags the output used Go field names (`MemoryBudget`, `RepoName`). Tags are lowerCamel like the Repository resource. Both ends share the Go types, so the API round-trips unchanged.

## Optional capability: CacheStore.SetRepoCacheLimits(repoName string, maxLeases int, maxBytes int64)
- **Added by:** integration review.
- **Why:** `spec.cache.maxLeases` / `spec.cache.maxBytes` were validated but never reached the cache. The controller applies them by type assertion on every reconcile (and resets them to 0 = defaults on delete); `internal/cache` implements it as a thin wrapper over `SetRepoLimits`.

## config.ResolvedRunner.RuntimeWarnings ([]string)
- **Added by:** integration review.
- **Why:** the runtime is resolved twice at boot (config against probed docker facts, then the executor's preflight). lanternd drops the config's runtime warnings from status once the executor has resolved the runtime, so the privileged fallback is reported once. They stay in Resolve's warning list for `lanternd config check`.

## Web console: spec.jobs, job lists, ConsoleControl
- **Added by:** console backend workstream (see `docs/console/CONTRACT.md`).
- **api/v1alpha1:** `RepositorySpec.Jobs JobsSpec` (`newJobs` auto|manual, defaulted to auto; `run`, `known` of `"file.yml:job-id"` keys, validated and in the CRD schema), `JobsSpec.Accepts(key)` (the accept rule), `ValidJobKey`, `JobInfo` (same JSON as `core.JobInfo`) and the `JobClass*` constants. `RepositoryStatus` gains `jobs` (from the last preflight that could read the workflows) and `newJobs` (Lantern-compatible keys absent from `spec.jobs.known`; empty while no selection exists).
- **internal/core:** `PreflightResult.Jobs []JobInfo` (nil = workflows unreadable, keep the last list) and `PreflightResult.Labels` (the labels checked; inferred from the workflows when `spec.labels` is empty, which only an onboarding preview sends). `JobInfo`. `SystemStatus.ConsoleURL`. New interface `ConsoleControl` (embeds `Control`; adds `Preview`, `SetRepoToken`, `Suspend`, `Resume`, `RepoRunners`, `PatchJobs`) with `PreviewRequest`/`PreviewResult`, implemented by `internal/controller`. `Control` itself is unchanged, so existing fakes still compile.
- **JSON tags on core.RepoInfo and core.TokenInfo** (lowerCamel: `fullName`, `defaultBranch`, `ownerIsOrg`, `kind`, `expiresAt`, `rateRemain`, ...). They are now served by `POST /api/preview`; nothing serialised them before.
- **internal/api:** `(*Server).SetConsoleKeys(ConsoleKeys)` enables `GET /v1/console/key` and `POST /v1/console/key/rotate` (404 while the console is disabled). `WriteJSON`/`WriteError` are exported so the console shares the error format. Client: `ConsoleKey`, `RotateConsoleKey`; wire: `ConsoleKey`.
- **internal/config:** `Config.Console{addr, keyFile}` → `Resolved.Console{Addr ("" = off), KeyFile}`; `DefaultConsoleKeyFile`. `lanternd config resolve --json` gains `consoleAddr` and `consoleKeyFile` (additive).
- **Controller behaviour:** the listener's session is wrapped (`jobFilter`) so `AcquireJobs` only receives accepted jobs, per `spec.jobs`. Rejections are logged at debug and emit a `JobSkipped` event at most every 10 minutes per job.
- **Why:** the console's onboarding wizard needs a dry-run preflight with an in-memory token, a per-job selection that the controller enforces, and a key the CLI can print.

## core.RunnerRecord.JobResult (string, `jobResult`)
- **Added by:** job-result workstream.
- **What:** GitHub's conclusion from `JobCompleted.Result`, lower-cased (`succeeded`, `failed`, `canceled`, `skipped`, ...; `unknown` when GitHub sent none). Empty until the completion arrives. Served on `/v1/runners` and the console's runner lists; `lanternctl runners` and `describe repo` show it as RESULT.
- **internal/store:** migration `0002_job_result.sql` adds `runners.job_result`. `FinishRunner` leaves it alone and `PutRunner` with an empty `JobResult` keeps the stored one. New optional capability `SetRunnerJobResult(ctx, id, result string) error`, discovered by the controller by type assertion (the `core.Store` interface is unchanged), sets the result of a runner that already exited when its `JobCompleted` arrives late.
- **Why:** a runner's exit code says whether the runner worked, not whether the job passed; the console and CLI showed "Finished" for failed jobs.

## api/v1alpha1.ErrNoManifests (error sentinel)
- **Added by:** job-result workstream.
- **What:** `ReadManifests` wraps it when a directory holds no `.yaml`/`.yml`/`.json` files; the message is unchanged.
- **Why:** lanternd's boot-time `reposDir` apply logs an empty `repos.d` (the packaged default) at debug instead of warning "repos dir unreadable" on every start; real read errors still warn.

## Burstable memory, learned reservations, cache self-heal
- **Added by:** memory/cache workstream.
- **internal/core:** `ExitInfo.MemoryPeak` (bytes, cgroup `memory.peak` sampled while the container ran; 0 = unknown) and `ExitInfo.LastPhase` (furthest protocol phase reached). `RunnerRecord.MemoryPeak` (`memoryPeak`) and `RunnerRecord.OOMKilled` (`oomKilled`). `BudgetSnapshot.MemoryInUse` (`memoryInUse`).
- **api/v1alpha1:** `RepositoryStatus.MemoryReserve` (`memoryReserve`, bytes): the reservation admission uses for the repository's jobs (profile reserve, raised to clamp(p90 of the last 10 job peaks × 1.2, reserve, min(limit, budget))).
- **internal/store:** migration `0003_memory_peak.sql` adds `runners.memory_peak` and `runners.oom_killed`; `FinishRunner` sets them, `PutRunner` never lowers them.
- **Optional capabilities (type assertion, interfaces unchanged):** `admission.SliceMemoryProber` (`SliceMemoryUsage() (int64, error)`, implemented by `hostinfo.Probe`); admission also refuses with reason "memory in use" when the slice's working set plus the new reservation exceeds the budget. `CacheStore.ReleasePruned(ctx, *Lease) error` (internal/cache): the controller uses it instead of an unhealthy release for an out-of-disk exit before `dockerd-ready`.
- **executor.Options.MemoryPeak** (`func(containerID) (int64, error)`, wired to `hostinfo.Probe.ContainerMemoryPeak`).
- **internal/config:** a profile's `memoryLimit` "" now means `resources.memoryMax`; the built-in profiles set none.
- **Runner protocol:** `LANTERN_CACHE_MIN_FREE`, the informational `cache-pruned <bytes>` phase, and exit 67 for a dockerd that fails on a full data-root (SPEC.md).
- **Why:** jobs were OOM-killed at a 4Gi container limit while the slice had room, and cache leases (quota = repo cap / leases) filled, made every runner exit 67 and were deleted.

## Daemon instances
- **Added by:** memory/cache workstream (requested after a production lanternd saw e2e runner containers).
- **internal/config:** `Config.Instance` (`instance`, default `default`, a DNS label) → `Resolved.Instance`; `lanternd config resolve --json` gains `instance` (additive).
- **internal/executor:** `Options.Instance`, `LabelInstance` (`dev.lantern.instance`), `DefaultInstance`. Every runner carries the label; `List`, the event stream, the watchdog sweep, reconcile and `Stop`/`Remove` ignore containers of other instances. Unlabelled (pre-upgrade) containers belong to `default`, so an upgraded daemon still adopts them.
- **Why:** a second daemon (the e2e suite) on the same docker host must not be seen, reaped or stopped by production, and vice versa.

## Resident memory peaks (ADR-012)
- **Added by:** memory reservation fix (lighthouseos reserved 7.3 of a 7.9 GiB budget from page-cache-inflated peaks).
- **internal/core:** `ExitInfo.MemoryPeakResident` and `RunnerRecord.MemoryPeakResident` (`memoryPeakResident`, bytes): the highest anon + shmem + kernel memory sampled while the runner ran; 0 = unknown.
- **internal/store:** migration `0004_memory_peak_resident.sql` adds `runners.memory_peak_resident`; `FinishRunner` sets it and `PutRunner` never lowers it.
- **internal/hostinfo:** `Probe.ContainerMemoryUsage(containerID) (peak, resident int64, err error)` and `ResidentMemory(memoryStat []byte)`.
- **executor.Options.MemoryUsage** (`func(containerID) (peak, resident int64, err error)`), wired to `hostinfo.Probe.ContainerMemoryUsage`; when set it replaces `MemoryPeak`, which is kept.
- **Controller behaviour:** the learned reservation is clamp(p90 of the last 10 resident peaks × 1.15, profile reserve, min(limit, 60% of the budget)). Records with only `memoryPeak` no longer count. The `JobOOMKilled` event reports the resident peak, then the peak with page cache.

## Elastic memory ceiling above the floor (ADR-013)
- **Added by:** elastic-memory workstream.
- **internal/config:** `Resources.MemorySafetyMargin` (`memorySafetyMargin`, default `2Gi`), `Resources.MemoryMaxCeiling` (`memoryMaxCeiling`, default `memoryBudget * 2`), `Resources.MemoryCeilingInterval` (`memoryCeilingInterval`, default `4s`) → `ResolvedResources.MemorySafetyMargin/MemoryMaxCeiling/MemoryCeilingInterval`. `resources.memoryBudget` is unchanged in meaning but is now referred to as the admission *floor*. `lanternd config resolve --json` gains `memorySafetyMargin`, `memoryMaxCeiling`, `memoryCeilingIntervalSeconds` and `sliceCgroupPath` (additive).
- **internal/core:** `BudgetSnapshot.MemoryFloor`, `BudgetSnapshot.MemoryCeiling`, `BudgetSnapshot.MemoryCeilingMax` (all `int64`, bytes). `MemoryBudget` now reports the live ceiling (the floor, or higher while elastic growth is active) rather than a value that only ever came from config.
- **internal/admission:** `New` takes a new `limiter SliceLimiter` parameter (nil = no live cgroup writes; ceiling stays pinned to the floor). `Limits` gains `MemorySafetyMargin`, `MemoryMaxCeiling`, `MemoryCeilingInterval`. New optional `HostProbe` capability `MemAvailableProber` (`MemAvailable() (int64, error)`), implemented by `hostinfo.Probe`, discovered by type assertion like `SliceMemoryProber`. `TryAcquire` now checks against the live ceiling, not the static floor.
- **internal/hostinfo:** `Probe.MemAvailable()` (parses `/proc/meminfo` `MemAvailable`). New type `SliceLimiter` (`NewSliceLimiter(root, slice string, log) *SliceLimiter`, method `SetLimits(high, max int64) error`) writing `memory.high`/`memory.max` directly to the slice's cgroup v2 directory.
- **Deploy:** `lanternd.service.tmpl` gains `CAP_SYS_RESOURCE` in `LANTERN_DAEMON_CAPS` and the slice's own cgroup directory in `ReadWritePaths` (carved out of `ProtectControlGroups=yes`, scoped to exactly that one directory). Additive: an already-installed host keeps working with the static floor until `lantern.sh install`/`upgrade` re-renders the unit.
- **Why:** CI must borrow idle host memory beyond its guaranteed floor but yield it back within seconds when another service needs it; see ADR-013.

## Warm runner pool (ADR-014)
- **Added by:** warm-pool workstream.
- **api/v1alpha1:** `RepositorySpec.WarmPool WarmPoolSpec` (`warmPool`, `{min int, ttl string}`; `min` 0 = disabled, default; `Default` fills `ttl` to `"15m"` when `min > 0` and `ttl` is unset; validated: `min >= 0`, `ttl` a positive duration if set; in the CRD schema). `RepositoryStatus.WarmPoolSize` (`warmPoolSize`, idle warm runners currently held) and `RepositoryStatus.WarmPoolHits` (`warmPoolHits`, cumulative jobs that started instantly on one).
- **internal/config:** `RepoDefaults.WarmPoolMax` (`warmPoolMax`, default 3) → `ResolvedRepoDefaults.WarmPoolMax`; clamps `spec.warmPool.min` daemon-wide.
- **internal/core:** `RunnerSpec.IdleTimeout time.Duration` (0 = executor default). Not persisted anywhere; it only ever flows into one `Executor.Start` call.
- **internal/executor:** new label `LabelIdleTimeout` (`dev.lantern.idle-timeout`, seconds), set from `RunnerSpec.IdleTimeout` when > 0. The watchdog sweep uses it in place of `Options.IdleTimeout` for that one container; absent or 0 keeps today's global default. This is the existing idle-timeout reap (SPEC.md), extended to be overridable per runner, not a new mechanism.
- **internal/metrics:** `Metrics.WarmPoolHits` (`lantern_warm_pool_hits_total{repo}`, counter) and `Metrics.WarmPoolSize` (`lantern_warm_pool_size{repo}`, gauge); both cleared by `ForgetRepo`.
- **Controller behaviour:** see ADR-014. `internal/controller.RepoDefaults.WarmPoolMax` carries the resolved config default into `Settings`.
- **Why:** a warm pool of pre-registered idle runners removes the ~20-30s cold-start tax from the critical path of a job, while staying strictly bounded and reverting to zero idle cost when `spec.warmPool.min` is left at its default of 0.

## Disk device I/O gate and admission ordering (ADR-015, ADR-016)
- **Added by:** disk-device-pressure and admission-ordering workstream.
- **internal/core:** `BudgetSnapshot.Device` (`device`, "" = unresolved) and `BudgetSnapshot.DeviceIOBusyPercent` (`deviceIOBusyPercent`, bytes... percent, 0-100). Both additive, surfaced on `/v1/status`, `lanternctl status`'s new `Budget.Disk I/O` line and the console overview.
- **internal/config:** `Resources.MaxDeviceIOBusyPercent` (`maxDeviceIOBusyPercent`, default 80) → `ResolvedResources.MaxDeviceIOBusyPercent`. `Resources.MaxIOPressure`'s meaning changes from "the" disk I/O gate to the fallback used only when the device cannot be resolved; the field, its JSON name and its default (40) are unchanged. `lanternd config resolve --json` gains `maxDeviceIOBusyPercent` (additive).
- **internal/hostinfo:** `Probe.ResolveDataDevice(dataDir) (string, error)` and `Probe.DeviceIOBusyPercent(ctx, device) (float64, error)`; `Options.Now` (default `time.Now`) added for the latter's sample timing. `ErrDeviceUnresolvable` sentinel.
- **internal/admission:** `Limits.MaxDeviceIOBusyPercent`; new optional `HostProbe` capabilities `DeviceResolver` and `DeviceIOProber`, discovered by type assertion like the existing `SliceMemoryProber`/`MemAvailableProber`, implemented by `hostinfo.Probe`. New denial reason `device_io_busy`. `Options.StarvationBound` (default 3m, ADR-016). New denial reason `best_fit_yield`. `checkLocked`'s fair-share check is now precise (ADR-016) rather than removed; its exported behavior (the `fair_share` reason, its message format) is unchanged, only when it fires.
- **Metrics:** `lantern_device_io_busy_percent` (gauge) and `lantern_admission_starvation_wait_seconds{repo}` (gauge).
- **Why:** host-wide `/proc/pressure/io` counts processes blocked on unrelated network-mount I/O and false-triggered admission on the production host; the fair-share formula could deny a request that would have fit, and admission had no notion of preferring a request that unblocks more concurrent progress when capacity is genuinely scarce. See ADR-015 and ADR-016.

## Mirror reachability by per-job private networks, not MAC-allowlist firewalling (ADR-018)
- **Added by:** mirror-network-segmentation workstream (fixing the confirmed-live finding that the bridge-family `lantern_isolation` nftables table can never override Docker's own separate icc=false table at the same netfilter hook; a shared-network-plus-`--link` follow-up design was also built and then disproved against a real docker daemon before this one was adopted — see ADR-018).
- **internal/config:** `Runner.MirrorNetwork` (`mirrorNetwork`, default `""` → `DefaultMirrorNetwork` = `"lantern-mirrors"`, used as a name *prefix*, not a single network) → `ResolvedRunner.MirrorNetwork`. `lanternd config resolve --json` gains `mirrorNetwork`, and (previously undocumented in the stable summary despite ADR-017 assuming it) `registryMirror`/`npmMirror`/`pipMirror` (all additive, `omitempty`).
- **internal/executor:** `Options.MirrorNetwork` (`""` = `DefaultMirrorNetwork`), `Options.NpmMirror`, `Options.PipMirror` (previously missing entirely — `LANTERN_NPM_MIRROR`/`LANTERN_PIP_MIRROR` were documented in SPEC.md and consumed by `entrypoint.sh`, ADR-017, but no Go code ever set them; fixed as part of this change since `Options.NpmMirror`/`PipMirror` were needed anyway to compute mirror hostnames). `DefaultMirrorNetwork` constant. `dockerAPI` gains `NetworkConnect`, `NetworkDisconnect`, `NetworkRemove`. A runner whose `RegistryMirror`/`NpmMirror`/`PipMirror` is set gets its own private network (`<MirrorNetwork>-<runnerID>`, `--internal`), created at `Start` and torn down in `cleanup`, joined only by that runner and the mirror containers it configured; no two runners are ever joined to the same mirror network.
- **Deploy:** `deploy/scripts/egress-firewall.sh` drops the `bridge lantern_isolation` table and `LANTERN_MIRROR_MAC`/`LANTERN_NPM_MIRROR_MAC`/`LANTERN_PIP_MIRROR_MAC`/`LANTERN_FW_ISOLATE_JOBS` entirely; the `inet lantern_egress` table (DNS/internet/blocked-ranges egress policy) is unchanged. The three mirror systemd units only drop `--mac-address` (now unused); they keep their single `--network lantern` attachment unchanged. `lantern.sh install_network` is otherwise unchanged (still one job network) — per-job mirror networks are entirely dynamic, created and removed by `lanternd` itself, nothing for install to provision. `lantern.sh uninstall --purge` mops up any per-job mirror network left behind by a killed daemon, filtered by the `dev.lantern.runner` network label.
- **Why:** see ADR-018. Root cause confirmed live: Docker's own icc=false enforcement and a hand-written nftables table matching mirror MACs are two independent tables evaluated at the same hook; an accept in one cannot override a drop in the other. A follow-up design (one shared mirror network, reopened per job via Docker's `--link` icc=false exception) was also verified against a real docker daemon and found **not to work** on current Docker — the exception does not actually reopen the connection on a user-defined network. The adopted design instead gives every job that needs a mirror its own private network, so job-to-job isolation holds structurally (no shared segment to police) rather than by any firewall or Docker exception rule.

## Console Runs tab: PR/commit/run hierarchy
- **Added by:** console-runs-hierarchy workstream.
- **internal/core:** `RunnerRecord.WorkflowRunID` (`workflowRunID`, from `scaleset.JobMessageBase.WorkflowRunID` via `JobStarted`; 0 = no job yet). New type `WorkflowRun` (`RunID, HeadSHA, HeadBranch, PRNumber, PRTitle, PRURL, CommitMessage, Event, DisplayTitle, HTMLURL, Status, Conclusion, FetchedAt`, method `Terminal()`). `GitHub` gains `GetWorkflowRun(ctx, runID) (WorkflowRun, error)` (`GET /repos/{o}/{r}/actions/runs/{id}`). `ConsoleControl` gains `WorkflowRuns(ctx, name, runIDs) (map[int64]WorkflowRun, error)`: returns whatever is already cached and enqueues a background fetch for the rest; never calls GitHub synchronously.
- **internal/github:** `Client.GetWorkflowRun` implements the above; keeps only the first line of the commit message, derives the PR URL from the API's pull-request number (its `pull_requests[]` entries carry no `html_url`).
- **internal/store:** migration `0005_workflow_runs.sql` adds `runners.workflow_run_id` (additive column, a later `PutRunner` with 0 never un-links an existing value) and a new `workflow_runs` table keyed by `(repo, run_id)` caching the fields above, `ON DELETE CASCADE` with its repository. New `Store` methods (optional capability, type-asserted like `jobResultSetter`, not added to the `core.Store` interface itself): `GetWorkflowRun`, `PutWorkflowRun`, `ListWorkflowRuns`.
- **internal/controller:** `runner.workflowRunID` captured in `HandleJobStarted`, carried into `RunnerRecord` by `record()`. New `runmeta.go`: a bounded background resolver (4 workers, 256-deep dedup queue) implementing `ConsoleControl.WorkflowRuns` — a cache miss or a cached-but-non-terminal run is enqueued, a full queue just drops the request for the next poll to retry. Fetches build a `core.GitHub` client the same way `reconcile.go` already does (`Creds.Get` + `GitHubFactory`).
- **internal/console:** new pure function `buildRunsTree` (`runs.go`) groups `[]core.RunnerRecord` + `map[int64]core.WorkflowRun` into `RunsTree` (`Groups []RunGroup` of `Commits []RunCommit` of `Runs []RunWorkflow` of `Jobs []core.RunnerRecord`); a job with no run id, or an unresolved run id, falls back into `RunsTree.Ungrouped`. New route `GET /api/repositories/{name}/runs` (`repoRuns` in `server.go`). See `docs/console/CONTRACT.md`.
- **Why:** the Runs tab was a flat list of job rows with no commit, PR, branch or run context; see `docs/console/CONTRACT.md`'s new "Runs tab grouping" section.

## npm/bun and pip pull-through mirrors (ADR-017)
- **Added by:** package-mirror workstream.
- **internal/config:** `Runner.NpmMirror` (`npmMirror`, default `""` = disabled) and `Runner.PipMirror` (`pipMirror`, default `""` = disabled) → `ResolvedRunner.NpmMirror`/`NpmMirror`, identical optionality to `Runner.RegistryMirror`. New top-level `Config.PackageCache PackageCache` (`packageCache`, `{maxBytes string, pruneInterval Duration}`, defaults `20Gi`/`15m`) → `Resolved.PackageCache ResolvedPackageCache`; a per-mirror storage budget, not per-repo, so it does not belong under the existing `Cache`. Neither field is currently exposed by `lanternd config resolve --json`'s stable summary (like `registryMirror` before it); `deploy/scripts/render.sh` resolves `packageCache.*` directly from the YAML instead, since a byte cap is needed regardless of which resolve path ran.
- **images/runner/entrypoint.sh:** new environment inputs `LANTERN_NPM_MIRROR`/`LANTERN_PIP_MIRROR` (optional; see SPEC.md's runner protocol section). Only consumed when set; zero behavior change otherwise.
- **Deploy:** `deploy/systemd/lantern-npm-mirror.service.tmpl`, `lantern-pip-mirror.service.tmpl`, `lantern-package-cache-prune.service.tmpl`/`.timer.tmpl` (all additive units, gated the same way `lantern-mirror.service.tmpl` is on an install flag). `deploy/config/verdaccio.yaml` (static, no per-repo content). `images/pip-mirror/` (Dockerfile + build.sh + entrypoint.sh, built locally like `images/runner`; no official devpi-server image is published). `lantern.sh install --with-npm-mirror`/`--with-pip-mirror`, following `--with-mirror`'s exact structure.
- **Why:** every onboarded repo already pays the npm/bun and pip download cost on every job; see ADR-017 for the collision-safety argument (name+version+hash) and the precedence verification behind how the mirrors are wired into a job without breaking a project's own explicit registry/index configuration.

## Shared base-image layer pool (ADR-019)
- **Added by:** shared-image-store workstream.
- **internal/config:** new `Cache.SharedImages SharedImages` (`cache.sharedImages`, `{enabled bool (default false), images []string, maxBytes string (default "10Gi"), refreshInterval Duration (default 24h)}`) → `ResolvedCache.SharedImages ResolvedSharedImages` (adds a resolved `Dir string`, `<DataDir>/shared-image-store`, always set regardless of `enabled` so the installer can template the populate timer unconditionally).
- **internal/cache:** `Options.SharedImageStore string` (`""` = disabled, unchanged behaviour). `Store.create` seeds a freshly created lease's `docker/` from it (new unexported `seedSharedImages`/`reflinkCopyTree`/`reflinkCopyFile`, `fs.go`): copies whichever of `overlay2/`, `image/`, `containerd/` exist, cloning regular files with `FICLONE` (`golang.org/x/sys/unix.IoctlFileClone`) where the filesystem supports it, falling back to a plain copy otherwise. Never fails lease creation: a missing store, a missing subtree, or a copy error is logged and skipped, leaving the lease exactly as unseeded as if the feature were disabled.
- **cmd/lanternd:** `serve.go` passes `cfg.Cache.SharedImages.Dir` as `cache.Options.SharedImageStore` only when `cfg.Cache.SharedImages.Enabled`. `resolve.go`'s `resolvedSummary` gains `sharedImagesEnabled`/`sharedImagesImages`/`sharedImagesMaxBytes`/`sharedImagesRefreshIntervalSeconds`/`sharedImagesDir` (unlike `packageCache`'s fields, the image list can't be hand-parsed out of YAML by `render.sh`'s bash fallback the way scalars can, so it needed to be in `lanternd config resolve --json`'s stable summary, not read from YAML directly).
- **Deploy:** `deploy/scripts/populate-shared-image-store.sh` (new maintenance script: runs a real, throwaway dockerd in a privileged container from `runner.image`, pulls the configured images into a staging directory, then atomically renames it into place). `deploy/systemd/lantern-image-seed-populate.service.tmpl`/`.timer.tmpl` (new units, unconditionally installed like `lantern-package-cache-prune`, since the script itself no-ops instantly on an empty image list). `deploy/scripts/render.sh` resolves the three `sharedImages*` RV values from `lanternd config resolve --json` only (no bash-fallback computation, same reasoning as above); before `lanternd` is built, they default to "disabled, nothing configured", matching the Go defaults.
- **Why:** see ADR-019. The original design (a live `additionalimagestores` dockerd storage-opt) was checked against the real `dockerd` binary and found not to exist in Docker Engine at all — it is a `containers/storage` (Podman) feature, never implemented in Docker's own overlay2 graphdriver despite the shared name. Seeding a fresh lease once, by copy, at creation time needed no runtime cooperation from the executor or entrypoint, so neither changed.

## Slice IO pressure thrash gate (admission)
- **Added by:** slice-io-thrash-gate workstream (after a host-wide IO pressure incident where three Postgres-heavy jobs refaulted each other's page cache while the device busy% gate read just under its threshold).
- **internal/config:** `Resources.MaxSliceIOPressure` (`maxSliceIOPressure`, default 20; negative disables; > 100 rejected) → `ResolvedResources.MaxSliceIOPressure`. Additive.
- **internal/hostinfo:** `Probe.SliceIOPressure()` reads the slice's own `io.pressure` avg60 "some" (scoped to the slice, unlike host-wide `/proc/pressure/io`). Optional capability, not a `core.HostProbe` change; the PSI parser is shared with `readPSI` via `parseSomePressure`.
- **internal/admission:** optional `SliceIOProber`; cached `readSliceIO` (ProbeTTL); new denial reason `slice_io_pressure`, checked after the device/host IO gate; fails open when the probe is absent or the read fails. New gauge `lantern_slice_io_pressure_some_avg60`.
- **Why:** the device busy% gate sees the disk, not the cause; the slice's own IO pressure rises when its jobs thrash each other's page cache, whatever the device reads. See `docs/operations.md` for operator guidance.
