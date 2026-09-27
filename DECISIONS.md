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
