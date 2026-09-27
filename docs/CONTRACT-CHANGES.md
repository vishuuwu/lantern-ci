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
