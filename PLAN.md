# Lantern CI — plan

Lantern is a self-hosted runner service for GitHub Actions on `fastcode-nuc`. You onboard a repository, and its existing workflows run here with no YAML changes. Checks and statuses show up on PRs exactly as they do with GitHub-hosted runners. The reasoning behind each choice is in [DECISIONS.md](DECISIONS.md).

## 1. Why the current setup breaks

We have two home-made fleets. `lhos-ci-runner@1..4` serves lighthouseOS and Billy, and `billy-ci-runner@1..5` serves lighthouse-notetaker. Both run privileged dind pairs on the host's Docker daemon.

| Symptom | Root cause |
|---|---|
| Jobs sit in the queue | Capacity is a fixed number of **slots**, one job each. Slots 3–4 and billy-ci 1–5 are currently stopped by hand. Billy's `deploy-staging` has been queued for more than 24 h because no runner anywhere has its label. |
| High CPU, host stalls | Memory is overcommitted. 4 × 8 GB (lhos) + 15.5 GB (billy) of CI caps sit on a 30 GB host that also reserves 11.5 GB for billybot. On Sep 26 this pushed load to 490, filled swap and forced a reboot. CPU is pinned per slot (`cpuset 0-3` …), so 4 cores sit idle while another slot is saturated. |
| Rebuild/register loop when disk filled | The loop kept re-registering on ENOSPC (up to about 715 registrations/hour/slot). Nothing prunes automatically, so the disk hit 100% on Sep 24 and the host rebooted. Guards were added afterwards, piecemeal. |
| Slow jobs | There is **zero cache between jobs**: the dind volume is deleted every time. Each notetaker run does about 5 uncached `docker build`s, plus torch and Playwright downloads. |

## 2. What Lantern does differently

1. **Elastic, not slotted.** Lantern keeps one long-poll listener per repo (GitHub's official `actions/scaleset` API, the same one ARC uses, without Kubernetes). When a job is assigned, it starts a single-use JIT runner container. There are no idle slots and no fixed count.
2. **Admission by resource budget.** A job starts when its *memory reservation* fits the CI budget and disk and IO pressure are healthy. Otherwise it waits in *our* queue, visible and ordered, and never crash-loops.
3. **Share cores, don't pin them.** Every job lands in one `lantern.slice` over a shared pool of cores with a low CPU weight. Any number of jobs run concurrently and time-share the pool at the kernel level. Production services always win contention because they have a higher weight.
4. **Warm caches by lease.** Each repo keeps a small pool of persistent cache directories (the inner Docker data-root plus bun, pip and Playwright caches). A job leases one exclusively and returns it at the end. Docker layers survive between jobs of the same repo. A registry pull-through mirror serves base images.
5. **Disk is fenced.** All CI data lives on a dedicated XFS volume, not on `/`. Each job gets a hard 25 GB project quota. LRU eviction of cache leases runs *before* admission is refused. A full CI volume can never fill the root filesystem.
6. **Circuit breakers instead of loops.** Infrastructure failures (runner didn't boot, ENOSPC, DNS) trip a per-repo breaker with backoff of 1 → 5 → 15 → 60 min and send one Slack alert. Test failures are the repo's business and never trip it.
7. **Kubernetes-style control.** Repos are declared as `kind: Repository` YAML and managed with `lanternctl apply / get / describe`. The schema is CRD-compatible, so it can move onto a real cluster later without a rewrite.

### What "one core, deep parallelism" means in practice

We will not pin CI to a single core. We will get the property you're after, *every PR check starts immediately instead of queueing*:

- **Processes aren't pinned.** Jobs share CPU time through cgroup weights. 20 jobs on 12 cores all make progress, and mostly-idle jobs (network, waiting on services) cost almost nothing.
- **Memory is the real limit on concurrency, not cores.** Admission therefore counts memory reservations, not CPU.
- **CPU-bound work still costs CPU.** A 17-minute `tsc + bun test` pinned to one core would take about an hour. Caching is what cuts real CPU: expect a 40–70% reduction on repeat runs, based on the uncached docker builds and torch installs above.

## 3. Resource budget (starting values, tunable in `lantern.yaml`)

| Resource | Setting | Why |
|---|---|---|
| Cores | `AllowedCPUs=4-15`, `CPUWeight=25`, per-job ceiling 4 CPUs | Cores 0–3 stay free for prod. CI gets idle CPU but yields under contention. |
| Memory | slice `MemoryHigh=10G`, `MemoryMax=12G`, swap 0. Per-job reservation: light 1 GB, default 2 GB, heavy 4 GB (hard cap 6 GB) | 30 GB − 11.5 GB billybot − about 6 GB prod/others. Admission sums reservations up to 10 GB. |
| OOM | `oom_score_adj=800` on job containers; systemd-oomd on the slice (PSI) | CI dies before prod does. |
| IO | `IOWeight=25`, latency target on the NVMe | CI yields to prod IO. |
| Disk | 180 GB XFS loop volume at `/var/lib/lantern` with `pquota` | Per-job 25 GB quota. Caches are evicted at 70%. Admission stops at 85%. |
| Job time | default `timeout 60m` if the workflow sets none; hard kill at 6 h | No immortal jobs. |

## 4. Onboarding a repository

```yaml
apiVersion: lantern.fastcode.dev/v1alpha1
kind: Repository
metadata: { name: lighthouse-notetaker }
spec:
  github: stencilman/lighthouse-notetaker
  credentialRef: notetaker-pat        # stored with systemd-creds, never in YAML
  labels: [self-hosted, billy-ci]     # match what the workflows already use
  profile: default                    # light | default | heavy
  maxConcurrentJobs: 8
  forkPolicy: github-hosted           # never run fork PRs here
```

`lanternctl apply -f` runs the preflight. `lanternctl describe repo <name>` shows each condition with the fix:

| Condition | Checks | Example message when it fails |
|---|---|---|
| `CredentialValid` | token works, not expired (alert when under 7 days) | "Token expires 2026-10-02. Rotate it and run `lanternctl creds set notetaker-pat`." |
| `RepoAccessible` | 404 vs 403 distinguished | "404: the repo isn't granted to this fine-grained token, or the org hasn't approved it." |
| `PermissionsSufficient` | probes Administration:write, Actions:read, Contents:read | "Missing *Administration: write* (from `X-Accepted-GitHub-Permissions`)." |
| `ActionsPolicyOK` | Actions enabled, repo-level runners allowed, fork-approval setting | "Org policy disables repo-level self-hosted runners. Ask an org owner…" |
| `WorkflowsCompatible` | actionlint + our `runs-on` resolver per job, including matrix, `vars`, reusable workflows | "`ci.yml` job `e2e` runs on `ubuntu-latest`, so it will stay on GitHub. `deploy-staging` needs `lighthouse-staging`, which no runner provides, so it will queue for 24 h." |
| `RunnerRegistered` | scale set created, listener session live | — |
| `CanaryPassed` | passive by default: first real job completes on Lantern. Opt-in active: `workflow_dispatch` on a workflow you name | "No job assigned in 30 min after a push; check the labels above." |

**Switching is a toggle.** Repos that already use self-hosted labels need **zero changes**, because Lantern registers those labels. Repos still on `ubuntu-latest` get one optional one-line PR, `runs-on: ${{ fromJSON(vars.LANTERN_RUNNER || '"ubuntu-latest"') }}`. After that, `lanternctl cutover` and `lanternctl rollback` just set or delete the repo variable. Required-check names are unaffected because they come from job names.

## 5. Scope boundaries

- **Deploy jobs stay out.** `lighthouse-staging/prod` and Billy's deploy labels mutate hosts through the host Docker daemon and `git reset` in `/opt`. Lantern refuses host-mutating work by design, so these keep their dedicated runners. Preflight reports them as "served elsewhere", not as an error.
- **No host Docker socket, ever.** Jobs get their own dockerd inside a **sysbox** container: Docker-in-Docker without `--privileged`.
- **Fork PRs** go to GitHub-hosted runners (`forkPolicy`).

## 6. Delivery phases

| Phase | Output | Parallel workstream |
|---|---|---|
| **0. Stop the bleeding** (day 1, independent of Lantern) | Right-size the existing fleets: total CI memory ≤ 12 GB, install the missing prune timer, fix the loop backoff. | me |
| **1. Spike** (2 days) | Prove that `actions/scaleset` + JIT + `[self-hosted, billy-ci]` label matching + sysbox dind work on this host. Measure the idle footprint. | 1 agent |
| **2. Core daemon** | `lanternd`: listener, admission, executor (systemd scope + sysbox), reaper, breaker, SQLite state | 3 agents: GitHub layer · scheduler/admission · executor/cgroups |
| **3. Caches** | Lease pool, registry mirror, package caches, LRU GC | 1 agent |
| **4. Control plane** | `lanternctl`, the `Repository` schema, preflight checks, actionlint integration, `systemd-creds` | 1 agent |
| **5. Host provisioning** | Idempotent installer: XFS volume, slice, sysbox, units, nftables egress rules, metrics | 1 agent |
| **6. Migrate** | notetaker (its fleet is already stopped) → Billy → lighthouseOS, each running in shadow for a day, then the old units are removed | me + you |

Parallel work runs in git worktrees, one Claude session per workstream in tmux. The Go interfaces (`Listener`, `Admitter`, `Executor`, `CacheStore`) are frozen in Phase 1 so the workstreams don't collide.

## 7. Edge cases covered

- **GitHub or DNS outage:** listener backoff with jitter. JIT tokens are minted only after admission, so we never create orphan registrations. A reconcile loop deletes stale runners.
- **Lantern crash or restart:** job containers run in their own systemd scopes and survive a daemon restart. On boot, Lantern re-adopts containers by label and reaps anything unknown.
- **Host reboot mid-job:** the runner never reports back. GitHub marks the job failed and you re-run it. Nothing loops.
- **Disk full mid-job:** the per-job quota fails that job only, and the breaker counts it as an infra failure.
- **Token rotated or revoked:** `CredentialValid` flips, the listener pauses for that repo only, and an alert goes out.
- **Job exceeds its memory reservation:** `MemoryHigh` throttles it, then OOM kills that job only. The repo's profile is bumped with a suggestion.
- **Too many jobs at once:** they wait in Lantern's FIFO queue per repo, with round-robin across repos so one repo can't starve another. GitHub shows them as queued.
- **Poisoned cache:** leases are per-repo and never shared with forks. `lanternctl cache purge <repo>` clears them.
- **Runner version drift:** GitHub deprecates old runner versions, so the image is rebuilt weekly with the pinned runner version bumped.

## 8. Open questions for you

1. **Kubernetes:** true k3s + CRD (about 1.4 GB idle RAM on an already tight host), or kubectl-style YAML + CLI with a CRD-compatible schema? *Recommended: the CLI now, a CRD later if a cluster ever exists.*
2. **sysbox:** OK to install it on the host? It needs root once. The fallback is to keep privileged dind, which is weaker isolation.
3. **Auth:** keep per-repo PATs, or create one GitHub App? *Recommended: the App (no expiry, no personal token).* PATs remain supported.
4. **CI memory budget:** is 12 GB of the 30 GB acceptable?
