# Decision log (ADRs)

Each entry is an Architecture Decision Record (ADR): context → decision → consequences. Entries are append-only. To reverse one, add a new entry that supersedes it.

---

## ADR-001 · Run the real `actions/runner`, not a reimplementation
**Status:** Accepted · 2026-09-27
**Context:** The requirement is to work *identically* to GitHub. `nektos/act` and the Forgejo runner reimplement the runner: they don't report checks to GitHub and only partly support services, cache and expressions.
**Decision:** Every job runs in the official `actions/runner` binary, registered as a single-use JIT runner.
**Consequences:**
- Behaviour is exactly GitHub's.
- We must track runner version deprecations (the image is rebuilt weekly).

## ADR-002 · Autoscale with `actions/scaleset` on a single host, not ARC on k3s
**Status:** Accepted, pending the Phase 1 spike
**Context:** ARC is the reference autoscaler but needs Kubernetes. k3s idles at about 1.2–1.6 GB RAM, and ARC's dind mode is privileged. GitHub split out the scale-set client as `actions/scaleset` (Go, public preview, Feb 2026). It uses a long-poll protocol, so no inbound webhook or public ingress is needed.
**Decision:** Build a Go daemon `lanternd` on `actions/scaleset`, with one scale set per repository.
**Consequences:**
- We save RAM and gain direct control over cgroups and disk.
- The library is in preview, so the version is pinned and wrapped behind a `Listener` interface. Fallback if it breaks: `workflow_job` webhooks through a tunnel.

## ADR-003 · Admission by memory reservation, not fixed slots
**Context:** Fixed slots caused both queueing (slots idle or stopped) and overcommit (4 × 8 GB + 15.5 GB on a 30 GB host, which stalled the host on Sep 26).
**Decision:** A job starts if (the sum of reservations + its reservation) ≤ the CI memory budget, CI disk use is under 85%, and memory/IO PSI is under threshold. Otherwise it waits in Lantern's queue: FIFO per repo, round-robin across repos.
**Consequences:**
- Concurrency adapts to real job sizes.
- Waiting is explicit and observable, and never becomes a crash loop.

## ADR-004 · Time-share cores via cgroup weights; no per-job pinning
**Context:** The user wanted deep parallelism "on one core". Pinning (`cpuset` per slot) wasted cores while other slots were saturated. Pinning everything to one core would make CPU-bound jobs about 4 × slower.
**Decision:** One `lantern.slice` with `AllowedCPUs=4-15`, `CPUWeight=25` and a per-job ceiling of 4 CPUs. Any number of jobs run concurrently.
**Consequences:**
- Nothing queues because of CPU.
- Prod (weight 100 and above) always wins contention.
- Heavy jobs slow down under load instead of blocking others.

## ADR-005 · Dedicated XFS volume with per-job project quotas
**Context:** `/` is ext4 and shared. A CI disk leak filled it to 100% on Sep 24 and took down dockerd and rsyslog.
**Decision:** A 180 GB sparse-image XFS volume (`pquota`) at `/var/lib/lantern`. Each job's work dir and inner Docker data-root get a 25 GB quota. Cache eviction starts at 70%; admission stops at 85%.
**Consequences:**
- CI can never fill `/`.
- One job can't starve the others.
- A loop device adds a small IO overhead; an LV can replace it later.

## ADR-006 · sysbox-isolated Docker-in-Docker; no host socket; no `--privileged`
**Context:** Workflows need `docker build`, `docker run` and `services:`. The host socket is root on a box that runs prod. Privileged dind is close to that.
**Decision:** Each job's runner container runs under `sysbox-runc` with its own dockerd.
**Consequences:**
- Unprivileged nested Docker.
- sysbox has only best-effort community support. Fallback is privileged dind behind a flag.

## ADR-007 · Warm caches via exclusive per-repo leases
**Context:** Today the dind volume is deleted after every job, so every run repeats every docker build and download.
**Decision:** Per repo, keep a pool of up to N cache directories (inner Docker data-root plus bun/pip/uv/Playwright caches). A job leases one exclusively, or gets a fresh one if none is free. Pools are evicted LRU by bytes. We also run a registry pull-through mirror for base images.
**Consequences:**
- Layer caching works across jobs with no workflow changes.
- The trust boundary is the repo. Fork PRs never get a lease.
- We do **not** replace the `actions/cache` backend: that requires patching the runner binary, and the known falcondev bug #265 means patched images silently miss the patch.

## ADR-008 · Separate infra failures from job failures; breakers, not retries
**Context:** The old loop re-registered about 715 times per hour per slot on ENOSPC.
**Decision:** Lantern never retries a job. Infrastructure failures feed a per-repo circuit breaker (1 → 5 → 15 → 60 min backoff, then one alert). Job failures (non-zero test exit) are passed through untouched.
**Consequences:** Failure costs are bounded, and alerts are rare and meaningful.

## ADR-009 · Kubernetes-style declarative API without a cluster (proposed; awaiting user)
**Context:** The user asked for a Kubernetes interface. A real cluster costs about 1.4 GB RAM plus a second container runtime.
**Decision:** `kind: Repository` YAML with `spec` and `status.conditions` (the `metav1.Condition` shape), managed by `lanternctl apply/get/describe/cutover/rollback`. The OpenAPI schema is generated so it can be installed as a CRD later.
**Consequences:** kubectl ergonomics today, with an upgrade path to a real CRD later.

## ADR-010 · Deploy jobs are out of scope
**Context:** The deploy workflows mutate hosts (`git reset` in `/opt/lhos`, `docker compose up` on the host daemon).
**Decision:** Lantern only runs isolated CI. Deploy labels keep dedicated runners, and preflight reports them as "served elsewhere".
**Consequences:** No path from a PR job to prod. Deploy runners stay a separate concern.

## ADR-011 · Credentials never leave the control plane
**Decision:** Tokens are stored with `systemd-creds` (bound to the host key) and referenced by `credentialRef`. Runners only ever receive a single-use JIT config. A GitHub App is preferred, and fine-grained PATs are supported.
**Consequences:** Compromising a job can't mint runners or read other repos.

## ADR-012 · Learn memory reservations from resident memory, capped at 60% of the budget
**Context:** Reservations were learned from each runner's cgroup `memory.peak`, which counts page cache. Docker builds fill page cache up to the limit, so lighthouseOS (about 3 GiB of real memory per job) recorded peaks of 5.7–6.1 GiB and reserved 7.3 of a 7.9 GiB budget, starving every other repository.
**Decision:** The executor samples `anon + shmem + kernel` from the job cgroup's `memory.stat` on every watchdog sweep and on OOM, and keeps the running maximum per runner (`memoryPeakResident`). A repository's reservation is clamp(p90 of its last 10 resident peaks × 1.15, profile reserve, min(limit, 60% of the budget)). Legacy records with only `memoryPeak` are ignored. `memoryPeak` stays for display.
**Consequences:** Page cache is left to the kernel to reclaim, as the slice's working-set check already assumes. No repository's learned reservation can take more than 60% of the budget, so another job always fits beside it. An explicit profile `memoryReserve` above the cap still applies. A job whose resident memory spikes between sweeps can be under-reserved; the hard limit, not the reservation, still protects the host.

## ADR-013 · Elastic memory ceiling above the static floor, enforced live on the slice's own cgroup
**Status:** Accepted · 2026-09-29
**Context:** `resources.memoryBudget` (ADR-003) is a fixed admission ceiling sized for the worst case: memory not promised to other slices, times a fixed share. On an otherwise-idle host that leaves real RAM unused that CI could safely borrow, but only if it can be taken back within seconds the moment another service (billybot, a deploy, an interactive session) needs it — CI must never become memory that is protected the way ADR-012 already keeps it unprotected by construction (no `MemoryMin`/`MemoryLow` on `lantern.slice`).
**Decision:**
- `resources.memoryBudget` becomes the **floor**: CI is always entitled to at least this much, unchanged from today; behavior at or below it does not regress.
- Above the floor, admission may grant up to a **ceiling** = floor + max(0, `MemAvailable` − `resources.memorySafetyMargin`), recomputed every `resources.memoryCeilingInterval` (default 4s, inside the requested 3-5s band) from `/proc/meminfo`'s `MemAvailable` (not `MemFree`: it already accounts for reclaimable cache the kernel would give back under pressure, which is exactly the "truly idle" memory this feature is allowed to borrow).
- The ceiling is capped by `resources.memoryMaxCeiling`, default `memoryBudget × 2`. A multiple of the floor, not a fixed Gi value, because the floor already encodes how big this specific host is (ADR-003's formula) — a fixed absolute cap would be wrong on both a small box (too high, defeating the point of a safety cap) and a large one (too low, wasting most of the idle memory the feature exists to use).
- A small hysteresis band (5%, floor 256Mi) on the recomputed ceiling avoids rewriting cgroup files on every trivial `MemAvailable` fluctuation.
- Enforcement is **live**, not just at admission: lanternd itself writes `memory.high` (= the ceiling) and `memory.max` (`memory.high` × 1.125, splitting the requested 10-15% band) straight to `lantern.slice`'s cgroup v2 files every tick, so already-running jobs are squeezed by reclaim under `memory.high` — not killed — within one interval of the ceiling shrinking, without waiting for a new admission decision. `memory.max` still tracks above `memory.high` so a job is throttled long before it can be hard-killed.
- **Privilege:** lanternd runs unprivileged with `ProtectControlGroups=yes` (read-only cgroupfs). It is granted `CAP_SYS_RESOURCE` plus `ReadWritePaths=/sys/fs/cgroup/<lantern.slice's path>` scoped to exactly that one directory, chosen over shelling out to `systemctl set-property` per tick: it avoids a subprocess spawn every few seconds, and the write path is defensively checked (path must resolve under the slice's own directory, `O_WRONLY` with no `O_CREATE`, ENOENT and permission failures both handled without crashing). If the capability is ever missing (an older install, a locked-down distro, a test sandbox), the first write fails, is logged once, and the ceiling reverts to and stays at the floor for that process's lifetime — identical to pre-ADR-013 behaviour.
- `lantern.slice` gets no `MemoryMin`/`MemoryLow` now or ever (confirmed absent from `lantern.slice.tmpl`); CI stays first-reclaimed no matter how high the elastic ceiling grows.
**Consequences:**
- An idle host lets CI use up to 2× its guaranteed floor; a busy host squeezes CI back to the floor within one recompute interval (a few seconds), never at the expense of another service, because CI still has no memory protection at all.
- One more capability on lanternd's unit (`CAP_SYS_RESOURCE`) and one narrow `ReadWritePaths` entry; both are additive to the unit template and take effect on the next `lantern.sh install`/`upgrade`, not by hand.
- The static `resources.memoryMax` rendered once into the slice unit at install becomes a fallback ceiling only: whatever lanternd last wrote live is what's actually enforced while it's running.

## ADR-014 · Warm runner pool: proactive floor on the scaler, priority via eviction, TTL via the existing idle-timeout path
**Status:** Accepted · 2026-09-29
**Context:** A cold start (dockerd boot + GitHub JIT registration) costs about 20-30s, measured on lighthouse-notetaker and lighthouseOS, and today Lantern only starts a runner once GitHub reports an assigned job, so every job pays that tax. Admission (ADR-003) and the elastic ceiling (ADR-013) already make "how much capacity exists right now" a moving target that the scaler must not assume is fixed.
**Decision:**
- `spec.warmPool{min, ttl}` (additive to `api/v1alpha1`). `min` (default 0 = disabled, today's behaviour) is the number of idle, pre-registered runners the scaler keeps ready; `ttl` (default 15m) bounds how long one may sit idle. `defaults.warmPoolMax` (default 3, additive to `internal/config`) clamps `min` daemon-wide so one repo cannot request an unbounded pool.
- The scaler's per-repository target becomes `max(assigned, warmMin)` instead of `assigned` alone (`internal/controller/scaler.go`); a warm runner started to fill `min` is flagged in memory (`runner.warm`, decided once at creation from whether the runners already up cover every currently-assigned job) and is otherwise identical: same `Executor.Start`, same JIT config, same ephemeral one-job lifecycle. `status.pendingJobs` is computed from the assigned count alone, not the warm-adjusted target, so topping up the pool never reads as jobs waiting.
- **Priority, not a second queue:** a warm runner is always lower priority than a runner needed for real, assigned demand. When admission denies a start that is needed for real demand, the controller evicts (`Executor.Stop`) one idle warm runner — same repo preferred, oldest first — instead of leaving the job queued behind idle warm capacity, and retries once the freed ticket's release wakes the pump via `Admitter.Changed()`. A denial for warm-fill alone never evicts (that would just undo itself) and never blocks a real job; it degrades gracefully instead (starts as many as the budget allows, logs/events `WarmPoolDegraded` once, throttled, and keeps retrying).
- **TTL reuses the executor's existing idle-timeout reap** rather than adding a second timer: `core.RunnerSpec` gains `IdleTimeout` (additive), carried to the container as the new label `dev.lantern.idle-timeout`, which overrides the daemon's `runner.idleTimeout` for that one container. A warm runner that never gets a job is stopped by the same watchdog path (`internal/executor`) that already reaps any runner stuck before `job-start`; the pool then tops itself back up through the ordinary exit → pump-wakes → starts-a-replacement path, with no warm-pool-specific scale-down logic.
- Observability: `lantern_warm_pool_size{repo}` (gauge, idle warm runners held) and `lantern_warm_pool_hits_total{repo}` (counter, jobs that landed on an already-idle warm runner), plus `status.warmPoolSize`/`status.warmPoolHits` (additive to `api/v1alpha1.RepositoryStatus`) surfaced by `lanternctl describe repo` and a small stat on the console's repo Runs tab.
**Consequences:**
- A repository that opts in pays the cold-start tax once, ahead of the job being queued, instead of on every job; a repository that leaves `min` at 0 is byte-for-byte unaffected (guarded by a regression test).
- The pool is strictly bounded (`warmPoolMax`, the repo's own `maxConcurrentJobs`) and never advertises capacity to GitHub beyond what it actually holds ready.
- Warm capacity can never starve a real job of a runner, because eviction is unconditional priority, not a fairness heuristic.
- Reusing the idle-timeout path means no new watchdog, no new per-runner goroutine and no duplicated reap logic in the controller; the tradeoff is that `ttl` is enforced by the executor, one layer away from the scaler that decided a runner was warm.

## ADR-015 · Gate admission on the resolved physical device, not host-wide I/O pressure
**Status:** Accepted · 2026-09-29
**Context:** Admission's disk I/O check read `/proc/pressure/io`, which is host-wide: it counts every process blocked on any I/O, including waits on unrelated NFS/network mounts. On the production host, a neighbor's NFS reads inflated host-wide IO PSI to 40-53% while the actual local NVMe device backing Lantern's data volume was only 42% busy at 35MB/s — a false trigger that stalled CI for no real reason. The fix must not weaken the other direction: if the real local disk is genuinely contended, by anyone, admission must still back off.
**Decision:**
- `internal/hostinfo.Probe.ResolveDataDevice(dataDir)` resolves the whole block device backing `dataDir`: it reads the mount from `/proc/self/mountinfo`, follows a loop device if present (`/sys/block/loopN/loop/backing_file`, re-resolved through its own mount), follows device-mapper best-effort (only a literal `/dev/dm-N` source with exactly one slave; `/dev/mapper/<name>` symlinks and multi-slave striped/mirrored volumes are not resolved and fall back to the dm device's own diskstats, which is still local, not host-wide), then strips any partition suffix by finding the whole device's own `/sys/block` entry. Resolution that cannot complete (network filesystem, an unsupported topology) returns `ErrDeviceUnresolvable`; the caller falls back to host-wide PSI and logs once.
- `Probe.DeviceIOBusyPercent(ctx, device)` reads `/proc/diskstats` field 13 ("milliseconds spent doing I/Os") for the resolved device and computes busy% as the delta of that field divided by elapsed wall-clock time since the previous call for that device — the same arithmetic `iostat`'s `%util` uses. The previous sample is kept on the `Probe` itself (keyed by device), so a normal ticking caller (admission's own probe-result cache, refreshed once per `ProbeTTL`) gets a real delta from the second call onward without ever blocking on two spaced-out reads in a hot path. Kernels reporting fewer than 11 stat fields (the pre-2.6.25 partition-only format, with no I/O-time accounting at all) are detected by field count and rejected rather than misread.
- `resources.maxDeviceIOBusyPercent` (default 80) becomes the PRIMARY disk I/O admission gate. `resources.maxIOPressure` (host-wide PSI) becomes its fallback, used only when the device cannot be resolved. 80% is chosen because NVMe queues run deep: a device that is busy but not saturated still reports a high utilization number under ordinary concurrent CI load, so the threshold needs headroom above "merely busy" while still catching genuine saturation well before the device is pinned at 100%.
- The resolved device is re-resolved on every admission tick (cheap: a mountinfo read plus a few sysfs stats) so a volume grown or replaced is picked up live, without a restart.
- Disk *space* thresholds (`evictAtPercent`/`stopAtPercent`/`minFree`/`minFreeInodesPercent`) and memory PSI are unrelated and unchanged.
**Consequences:**
- CI is no longer stalled by a neighbor's network-mount I/O; genuine local disk contention still correctly denies admission (regression-tested).
- `core.BudgetSnapshot` gains `Device` and `DeviceIOBusyPercent` (additive), surfaced on `lanternctl status` and the console overview alongside host-wide PSI for comparison.
- Device-mapper/LVM support is best-effort: a `/dev/mapper/<name>` mount, or a striped/mirrored volume across several physical disks, cannot be attributed to one device from a mount table alone (it would need a real `stat()` on a device special file); these fall back to host-wide PSI, or in the single-dm-device case to that dm device's own (still local) diskstats.

## ADR-016 · Admission ordering: never waste fitting capacity, best-fit among waiters, bounded anti-starvation
**Status:** Accepted · 2026-09-29
**Context:** The fair-share rule from ADR-003 (`deny if held >= budget/contenders while others wait`) could deny a request that would have fit fine within the real remaining budget alongside every other waiter's actual need — manufacturing scarcity that did not exist. Separately, when capacity frees and several repos are simultaneously waiting, admission had no notion of preferring a request that actually unblocks more concurrent progress.
**Decision:**
- **Waste-fix:** the fair-share check now denies only when admitting the request would leave less than the sum of what the other currently-waiting repos were last denied for (`checkFairShareLocked`, tracked via the existing per-repo waiting bookkeeping, extended with the size each repo was last denied at). A request that fits alongside everyone else's real pending need is never denied by this check; the original anti-hogging intent (a repo already over its nominal share is throttled while a genuinely scarce budget is contended) is unchanged and re-verified against the original `TestFairShare`/`TestFairShareWaitExpires` tests, which pass unmodified except for one call reordered in `TestFairShare` to retry the now-unblocked smaller repo first — the natural effect of best-fit ordering below, not a behavior regression (see the diff's comment there).
- **Best-fit ordering:** `checkBestFitLocked` denies (reason `best_fit_yield`) a request when a strictly smaller pending request from another repo is also waiting; the yielded caller simply retries later (the controller's per-repo pump already does this, on `Changed()` or its own timer), so this can never deadlock — it is a priority hint applied inside `TryAcquire`'s existing lock, not a new queue or a rearchitecture of the controller's independent per-repo goroutines (investigated: each repo's `pump`/`pumpOnce` calls `TryAcquire` on its own, woken by a fanned-out `Changed()`; `TryAcquire`'s mutex is already the one serialization point available without inventing a new one).
- **Anti-starvation (mandatory bound):** a repo's continuous waiting streak is tracked from its first denial (`waitState.since`, reset only on admission); once that streak reaches `StarvationBound` (default 3 minutes), `checkBestFitLocked` stops yielding and the request is admitted on its next fit regardless of what else is pending. This is a hard, provable bound: a request denied only by best-fit is admitted within `StarvationBound` of when it started waiting, never indefinitely — proved by `TestAntiStarvationBoundedWait`, which runs a continuous concurrent stream of small admissions/releases alongside one large, continuously-retried request and asserts it is admitted within the bound. The bound only overrides the best-fit *preference*; it never bypasses a request that genuinely does not fit the live budget (`TestBestFitAgingNeverBypassesRealScarcity`).
- Aging formula, concretely: `waited(repo) = now - since(repo)`; yield while `waited < StarvationBound` AND a smaller pending request exists; never yield once `waited >= StarvationBound`. Chosen over a continuous decaying priority score because it is trivially provable (a single inequality) and needs no extra tuning knob beyond the one bound.
- Metric: `lantern_admission_starvation_wait_seconds{repo}`, updated on every denial and reset to 0 on admission.
**Consequences:**
- No capacity is wasted by fairness alone; more jobs proceed per unit of freed capacity under real contention; no repo can be starved past the bound, however adversarial the mix of competing request sizes.
- `admission.Options` gains `StarvationBound` (default 3m); purely an in-process tunable, not exposed in `lantern.yaml` (consistent with `WaitWindow`/`WakeInterval`, which aren't either).
- No `core.go`, `api/v1alpha1` or on-disk schema changes; nothing here needs a fresh install.

## ADR-017 · Shared pull-through mirrors for npm/bun and pip: Verdaccio and devpi, capped and evicted like everything else
**Status:** Accepted · 2026-09-29
**Context:** Every onboarded repo uses `bun install` (setup-bun); lighthouseOS and Billy also run `pytest`/diariser workflows through pip. Both hit the real npm and PyPI registries on every job, the same repeated-download cost ADR-007's Docker registry mirror already solves for base images. The safety argument for sharing one cache across repos has to survive scrutiny the way ADR-007's did for the Docker mirror: every npm/PyPI package version is an immutable, hash-verified artifact (published tarball/wheel content cannot change under a fixed name+version without republishing a new version), so caching by exact name+version+hash is collision-free between repos by construction — the same property that already makes the Docker registry mirror safe to share.
**Decision:**
- **npm/bun:** Verdaccio (`verdaccio/verdaccio:5.33.0`, pulled ready-made like the Docker mirror), configured pass-through + cache only against `https://registry.npmjs.org/` (`deploy/config/verdaccio.yaml`; no publish group is authorized, so it can never become a private registry a project accidentally publishes to). bun speaks the same registry protocol, verified with a real `bun install` against the running mirror.
- **pip:** devpi-server in pull-through mode (`root/pypi`, created automatically by `devpi-init`). No official devpi-server Docker image is published (checked: none on Docker Hub under `devpi/*`), so `images/pip-mirror` builds one the same way `images/runner` does, pinning `devpi-server==6.20.3` on `python:3.12-slim`.
- **Precedence, verified rather than assumed (the crux of "generic and safe"):** for both npm and bun, the env var that sets the default registry (`NPM_CONFIG_REGISTRY`/`BUN_CONFIG_REGISTRY`) ranks *above* a project's own `.npmrc`/`bunfig.toml` and would silently override an explicit project registry — confirmed with real `npm config get`/`bun install` runs against a throwaway HTTP server. The fix is a lower-precedence file instead: `NPM_CONFIG_GLOBALCONFIG` pointing at a written-fresh-per-job npmrc, and bun's own global `$HOME/.bunfig.toml` (`$HOME` here is `RUNNER_HOME`, never the repo checkout dir). Both were verified in both directions: a project's own explicit registry wins when set, and the mirror is used as the fallback when it isn't. A scoped registry (`@scope:registry=`) is an unrelated config key either way and is never touched. pip has no discovered per-project config file at all (`pip config debug` lists only global/site/user paths plus `PIP_CONFIG_FILE`); a project's real override is a `--index-url`/`--extra-index-url` line in requirements.txt, which pip treats as a command-line option and which verified to outrank `PIP_INDEX_URL`. `PIP_INDEX_URL` is therefore set directly (plus `PIP_TRUSTED_HOST`, required for a plain-HTTP internal mirror — verified pip refuses the index outright without it), and `PIP_EXTRA_INDEX_URL` is left alone so a project's additional index stays additive.
- **Bounded storage:** neither tool has a built-in hard byte cap (Verdaccio has no retention policy; devpi's is about index history, not bytes), so `packageCache.maxBytes` (default 20Gi, additive to `internal/config`, one budget per mirror) is enforced by `deploy/scripts/prune-package-cache.sh` on a `packageCache.pruneInterval` (default 15m) systemd timer, evicting the least-recently-accessed (atime) blob files first until back under the cap. It only ever deletes package artifacts (npm tarballs, PyPI wheels/sdists) it can already prove are safe to re-fetch: Verdaccio's whole storage dir, and only devpi's `+files` content-addressed subtree, never its `.sqlite` index. Both tools re-fetch a missing file transparently on the next request — the same self-healing property as the Docker mirror's `registry:2` storage.
- **Wiring:** `runner.npmMirror`/`runner.pipMirror` (additive, `""` = disabled, identical optionality to `runner.registryMirror`), `LANTERN_NPM_MIRROR`/`LANTERN_PIP_MIRROR` reach the runner container the same way `LANTERN_REGISTRY_MIRROR` does, and `images/runner/entrypoint.sh` only touches any of this when the corresponding var is set. `lantern.sh install --with-npm-mirror`/`--with-pip-mirror` follow `--with-mirror`'s exact structure (idempotent, network dependency, unit enable, warns if config exists without the field set).
**Consequences:**
- Every onboarded repo gets npm/bun and pip caching with zero workflow changes, generically (nothing here is tailored to today's dependency lists) and safely (a project's own explicit registry/index configuration is never silently overridden — verified per tool, not assumed).
- Two more always-on containers when opted in, each `--memory 512m --pids-limit 512` like the Docker mirror, each on the `lantern` bridge only (no published port), each with a fixed MAC admitted through `LANTERN_FW_ISOLATE_JOBS`'s per-service allow rule the same way the Docker mirror already is.
- `lantern-pip-mirror:local` is one more image `lantern.sh install`/`--rebuild-image` must build, alongside the runner image; unlike Verdaccio it cannot just be pulled.
