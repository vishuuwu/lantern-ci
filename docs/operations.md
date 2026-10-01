# Operations runbook

`lantern` is the installed copy of `lantern.sh` (`/usr/local/sbin/lantern`). Commands that change the host need root and use `sudo` when needed. Every command accepts `--dry-run`.

## Daily commands

| I want to... | Run |
|---|---|
| See overall health | `lantern status` |
| See budget, pressure, breakers, warnings | `lanternctl status` |
| See repositories and their phase | `lanternctl get repos` (`-o wide` for more) |
| Understand one repository | `lanternctl describe repo NAME` |
| See runners (running and recent) | `lanternctl runners [NAME]` |
| See events | `lanternctl events [NAME]` |
| Follow daemon logs | `lantern logs -f` (`--all` adds mirror and firewall) |
| Open the web console | `lanternctl ui url`, sign in with `lanternctl ui key` |

Operators in the `lantern` group can use `lanternctl` without sudo: `sudo usermod -aG lantern $USER`, then log in again. **Treat membership as admin rights on Lantern.**

## Web console

`lanternd` serves a web console on `console.addr` (default `127.0.0.1:9480`; `off` disables it). It covers onboarding, per-job selection, token replacement, suspend/resume, runs, checks and events.

- **Key.** One API key, no user accounts. It lives in `console.keyFile` (default `/etc/lantern/console.key`, `lk_…`), created on first start with mode 0640 and group `lantern` (0600 when the group is missing). If the daemon cannot write there (the systemd unit only grants the credentials directory), it uses `<credentialsDir>/console.key` and logs a warning. `lanternctl ui key` prints the key; `lanternctl ui key --rotate` replaces it and signs every browser out. Both go through the control socket, so the `lantern` group is what guards the key.
- **Sessions.** Browsers get an HttpOnly, SameSite=Strict cookie that lasts 7 days ("remember me") or until the browser closes. It is an HMAC over its expiry keyed by the API key, so rotating the key ends every session. Sign-in attempts are limited to 10 a minute.
- **Scripts.** `curl -H "Authorization: Bearer $(lanternctl ui key)" http://127.0.0.1:9480/api/status`. Mutating requests also need `-H 'X-Lantern-Console: 1'`.
- **Remote access.** The console speaks plain HTTP. Keep it on loopback and use `ssh -L 9480:127.0.0.1:9480 HOST`, or put a TLS proxy in front. `lanternd config check` warns about a non-loopback address.
- **If it does not start** (for example, the port is taken), the runner service keeps going. `lanternctl ui url` then says the console is disabled; the reason is in `lantern logs`.

## Start, stop, drain

The daemon and the jobs are deliberately decoupled. Job containers are owned by `dockerd`, and `lanternd.service` uses `KillMode=process`, so stopping or restarting the daemon never kills a job. On start, `lanternd` re-adopts running job containers by label.

| Command | Effect on running jobs | Use it when |
|---|---|---|
| `lantern up` | Adopted. Starts the slice, firewall, mirror and `lanternd`, then waits for `/healthz` (`LANTERN_HEALTH_TIMEOUT`, 60s), and resumes repositories suspended by a drain. | Normal start |
| `lantern restart` | Unaffected; re-adopted. | Config changes, after `lantern install` |
| `lantern down` | Keep running; re-adopted on `up`. | Short maintenance on the daemon |
| `lantern down --drain [--timeout S]` | Suspends every repository (new jobs stay queued on GitHub), waits for running jobs to finish, then stops. | Host reboot, docker or kernel upgrade |
| `lantern down --force` | Stopped (`docker stop`, grace `LANTERN_STOP_GRACE`); their GitHub jobs fail. Only containers labelled `dev.lantern.managed=true` are touched. Also stops the mirror. | Emergency: runaway load |

If a drain times out, repositories stay suspended and the daemon keeps running. Re-run the drain, or escalate to `--force`. The suspended list is recorded in `<dataDir>/.drain-suspended`, and `lantern up` resumes exactly those repositories. Repositories you had suspended yourself stay suspended.

**Host reboot:** run `lantern down --drain`, reboot, then `lantern up`. `lanternd` is enabled, so it also starts on boot by itself.

## Upgrades

```bash
sha256sum -c lantern-X-linux-amd64.tar.gz.sha256
sudo lantern upgrade lantern-X-linux-amd64.tar.gz
```

The upgrade performs these steps:

1. Extracts the tarball and checks that the new `lanternd` runs on this host.
2. Loads a shipped runner image, if the tarball has one.
3. Stops `lanternd`. Jobs keep running.
4. Swaps the binaries atomically, keeping the old ones as `*.prev`, and swaps the tooling in `/usr/local/lib/lantern`, keeping `.prev`.
5. Re-renders the units and starts `lanternd`.
6. Health-checks `/healthz`. **On failure it rolls back automatically** (binaries, tooling and units) and restarts the old version.

To go back manually later:

```bash
sudo lantern rollback-binary   # swaps current <-> .prev; running it twice rolls forward again
```

State migrations are handled by `lanternd` on start. Downgrading across a schema change is not supported, so restore `state.db` from backup in that case.

## Backup and restore

| What | Where | How often | Notes |
|---|---|---|---|
| Credentials key | `/etc/lantern/lantern-key.cred` (or `lantern-key`) | once, after install | Without it, stored credentials are unrecoverable. |
| Credentials | `/etc/lantern/credentials/*.cred` | after each `creds set` | Encrypted with the key; useless without it. |
| Config | `/etc/lantern/lantern.yaml`, `lantern.env`, `repos.d/` | on change | Keep them in git if you like. |
| State | `<dataDir>/state.db` | daily | Repositories, status, runner history, events. |

Caches, job directories and the mirror are disposable and are not worth backing up.

**The credentials key.** A `.cred` file is sealed to this host (and its TPM2). The file alone cannot be restored onto another machine, so keep a plaintext copy in your password manager:

```bash
sudo systemd-creds decrypt --name=lantern-key /etc/lantern/lantern-key.cred -   # prints the base64 key; store it safely
```

To restore on a new host, before `lantern up`:

```bash
printf '%s\n' '<base64 key>' | sudo systemd-creds encrypt --name=lantern-key - /etc/lantern/lantern-key.cred
sudo chmod 0600 /etc/lantern/lantern-key.cred
```

On hosts using the plain `lantern-key` file, copy it with mode 0600 and owner root.

**state.db.** An online copy is safe with SQLite's backup API:

```bash
sudo sqlite3 /var/lib/lantern/state.db ".backup '/backup/lantern-state-$(date +%F).db'"
```

Without the `sqlite3` CLI, run `lantern down` (jobs keep running), copy `state.db` together with any `state.db-wal` and `state.db-shm` files, then `lantern up`.

To restore:

1. `lantern down`.
2. Replace `state.db` and remove any stale `-wal` and `-shm` files.
3. `chown lantern:lantern`.
4. `lantern up`.

Repositories declared in `repos.d/` are re-applied on boot anyway. After a restore, `lanternd` reconciles with GitHub: it deletes stale runner registrations and adopts or reaps containers.

**Full host rebuild:**

1. Install Lantern on the new host.
2. Restore the key, the credentials, the config and `state.db`.
3. `lantern up`.
4. Run `lanternctl get repos` and wait for each repository to reach `Ready`.

## Capacity tuning

Start from `lanternctl status`: it shows reserved memory against the budget, runners, disk use, PSI and the last admission denial with its reason.

| Symptom | Knob (`lantern.yaml`) | Notes |
|---|---|---|
| Jobs wait with "memory budget" while the host has free RAM | `resources.memoryBudget` (the floor), or check the elastic ceiling below | The budget is the sum of **reservations**, not usage. Raise the floor gradually and watch PSI. If the ceiling should already be covering this, check `lanternctl status`'s `Budget.Ceiling` and the daemon log for "cannot adjust slice limits live". |
| Jobs wait with "memory pressure N" | `resources.maxMemoryPressure`, or lower the budget | Pressure means the host really is short of memory; don't just raise the threshold. |
| Jobs OOM-killed | `resources.memoryMax`, or a `profiles.*.memoryLimit` that fences jobs below it | `lanternctl describe` shows the OOM events with the job's peak; `status.memoryReserve` is the learned reservation, based on resident memory (page cache excluded) and never above 60% of the budget (ADR-012). |
| Jobs slow while the host is busy | expected: `resources.cpuWeight` (25) makes CI yield | Raise the weight only if CI may compete with production. |
| Jobs slow on an idle host | `profiles.*.cpuLimit`, `resources.cpus` / `reservedCPUs` | `cpuLimit` is a ceiling per job, not a pin. |
| Jobs wait with "device N busy%" but the disk looks idle | `resources.maxDeviceIOBusyPercent` | Check `lanternctl status`'s `Budget.Disk I/O` line for the actual busy% before raising the threshold; this is local device contention, not a neighbor's network I/O (see [ADR-015](#disk-io-admission-gate-adr-015)). |
| Disk "used >= stopAtPercent" | `disk.stopAtPercent`, `cache.maxBytesPerRepo`, `cache.maxTotalBytes`, or a bigger volume | Caches are evicted from `evictAtPercent` upward. |
| npm/pip mirror storage keeps growing | `packageCache.maxBytes` | Each mirror (npm, pip) is capped independently and evicted LRU by `lantern-package-cache-prune.timer`; see below. |
| A repo with several concurrent leases and many base images wastes disk on duplicate layers | `cache.sharedImages` | Opt-in shared base-image pool; see below. |
| One repository starves others | `spec.maxConcurrentJobs` | Queues are FIFO per repository and round-robin across repositories. |

After changing `resources.*`, run `sudo lantern install && sudo lantern restart`. `install` re-renders the slice, and running jobs are not disturbed.

### Disk I/O admission gate (ADR-015)

Admission's disk I/O check gates on the *physical* device backing `dataDir`, not host-wide `/proc/pressure/io`: a neighbor's NFS or other network-mount waits count toward host-wide IO PSI even though they say nothing about local disk contention, and can pause CI for no real reason. `resources.maxDeviceIOBusyPercent` (default 80) is the primary gate: lanternd resolves the whole block device backing `dataDir` once at startup (through any loop device and partition layers; see `lanternctl status`'s `Budget.Disk I/O` line for the resolved name) and samples its live busy% from `/proc/diskstats` once per admission tick. `resources.maxIOPressure` becomes the fallback, used only when the device cannot be resolved (a network filesystem, an unsupported device-mapper/LVM topology, or any other exotic setup) — logged once, never a crash.

### Admission ordering: waste-fix, best-fit and anti-starvation (ADR-016)

Two refinements to admission beyond the plain memory-budget check:

- The **fair-share check** no longer denies a request that would actually fit alongside every other waiting repository's pending need. It used to compare a repo's held reservation to a flat `budget / contenders` share and deny anything over that share while others waited, even when granting it would not have cost those waiters anything — wasted capacity. It now only denies when granting the request would genuinely leave less than what the other waiters are asking for.
- **Best-fit ordering** prefers a smaller pending request over a larger one when both are contending for the same newly-freed capacity, so more jobs proceed per GiB freed. This is a soft preference (`best_fit_yield` in `lantern_admission_denials_total`), not a queue: a yielded request's own caller just retries.
- **Anti-starvation**: a request that keeps losing to smaller ones ages, and is guaranteed admission once it has waited continuously for 3 minutes (the starvation bound), regardless of what else is pending. `lantern_admission_starvation_wait_seconds{repo}` tracks how long each repo has been continuously denied.

### Package mirror storage (ADR-017)

`runner.npmMirror` (Verdaccio) and `runner.pipMirror` (devpi) each get their own `packageCache.maxBytes` budget (default 20Gi), enforced by `lantern-package-cache-prune.timer` every `packageCache.pruneInterval` (default 15m). Neither tool has a built-in hard byte cap, so the timer runs `deploy/scripts/prune-package-cache.sh` against each mirror's data dir and deletes the least-recently-accessed (atime) cached files first until back under the cap — for the npm/bun mirror that's its whole `<dataDir>/npm-mirror/storage`; for the pip mirror it's only `<dataDir>/pip-mirror/+files` (the content-addressed release files), never devpi's own `.sqlite` index. A missing directory (mirror not enabled) is a silent no-op. Every eviction is safe: the deleted file is always a re-fetchable upstream artifact, never mirror state, so the next request for it is simply a cache miss, not an error. Check `systemctl status lantern-package-cache-prune.timer` and `journalctl -u lantern-package-cache-prune.service` if a mirror's storage looks stuck near its cap.

### Shared base-image layer pool (ADR-019)

Each cache lease's inner dockerd has its own private data-root (ADR-007), so a repo with several concurrent leases that all build from the same base images (ubuntu, postgres, node, ...) stores one independent copy of those layers per lease. `cache.sharedImages` closes that gap generically — it is not tailored to any one repo's stack:

1. Set the images your fleet actually needs, and turn the feature on:
   ```yaml
   cache:
     sharedImages:
       enabled: true
       images:
         - ubuntu:24.04
         - postgres:17
         - node:22
   ```
2. `sudo lantern install` picks up the config; `lantern-image-seed-populate.timer` (installed unconditionally, like the package-cache-prune timer, but a no-op whenever `cache.sharedImages.images` is empty) runs the populate script within `OnBootSec=10m` and every `cache.sharedImages.refreshInterval` (default 24h) after that. It can also be run by hand: `sudo systemctl start lantern-image-seed-populate.service`, then `journalctl -u lantern-image-seed-populate.service` to watch it pull.
3. From then on, **every freshly created cache lease** (not existing ones — see below) is seeded from the pool before its first job runs, so the first build to use e.g. `node:22` in that lease does not pull it.

Mechanics, if you need to reason about disk usage or a stuck populate run: the timer runs a real, throwaway dockerd (so the images actually exist on disk in dockerd's own format — there is no shortcut through `docker save`) inside a privileged container started from `runner.image`, pulls every configured image into a staging directory under `<dataDir>/shared-image-store.new`, then atomically renames it into place. `internal/cache` seeds a new lease by cloning files with `FICLONE` (copy-on-write) where the filesystem supports it — true on Lantern's own XFS data volume (ADR-005) — so the shared layers genuinely occupy disk once, not once per lease, until a lease's own dockerd diverges one. A lease already warm when you enable this, or when you add an image to the list, is not retroactively reseeded; either wait for it to cycle out normally or force it with `lanternctl cache purge <repo>`.

`cache.sharedImages.maxBytes` (default 10Gi) is a sanity cap the populate script logs a warning against if exceeded — it is not enforced by deleting anything, so an operator notices a runaway image list instead of being silently capped. If the store is missing, not yet populated, or a copy fails partway, lease creation is completely unaffected: the lease is created exactly as it would be with the feature disabled, and the job simply pulls what wasn't seeded.

### Elastic memory ceiling (ADR-013)

CI may use more than `resources.memoryBudget` (the floor) when the host has memory truly idle, up to `resources.memoryMaxCeiling` (default: the floor doubled). lanternd recomputes this ceiling every `resources.memoryCeilingInterval` (default 4s) from `/proc/meminfo`'s `MemAvailable` minus `resources.memorySafetyMargin` (default 2Gi), and writes `memory.high`/`memory.max` straight to `lantern.slice`'s live cgroup — so already-running jobs are squeezed by reclaim, not killed, within one interval of another service needing that memory back. `lanternctl status` shows the floor, the current ceiling and the configured max on the `Elastic Ceiling` line; the ceiling equals the floor whenever growth is off or unavailable.

This needs `lanternd.service` to hold `CAP_SYS_RESOURCE` and a `ReadWritePaths` entry for `lantern.slice`'s own cgroup directory (both rendered by `lantern install`/`upgrade`; see the unit's comments). If the daemon was started before that grant — an older install not yet upgraded, or a distro that blocks the capability — the first live write fails, the daemon logs "cannot adjust slice limits live; falling back to the static floor as the ceiling" once, and the ceiling stays pinned at the floor: exactly today's behavior, never a crash. Re-run `sudo lantern install` to pick up the grant, then `sudo lantern restart`.

To grow the loop-image volume:

1. `lantern down --drain`.
2. `sudo truncate -s <new size> /var/lib/lantern-images/lantern-data.img`.
3. `sudo losetup -c $(findmnt -no SOURCE /var/lib/lantern)`.
4. `sudo xfs_growfs /var/lib/lantern`.
5. `lantern up`.

## Reading status

In `lanternctl status`:

| Field | Meaning |
|---|---|
| `Runtime` | `sysbox` is the goal; `privileged` means sysbox is missing (see [security.md](security.md)). |
| `Budget.Memory` | reserved against the live ceiling. A full bar with an idle host means the reservations in the profiles are too high. |
| `Budget.Elastic Ceiling` | floor / current ceiling / configured max (see [Elastic memory ceiling](#elastic-memory-ceiling-adr-013)); "now" equals the floor when growth is off or unavailable. |
| `Pressure (avg10)` | host-wide PSI "some" percentages; the disk I/O fallback when the device is unresolved (see below). |
| `Budget.Disk I/O` | the resolved physical device and its live busy% (see [Disk I/O admission gate](#disk-io-admission-gate-adr-015)), or "device unresolved" when it falls back to host-wide io pressure. |
| `Last Denial` | why the most recent job had to wait. |
| `Breakers` | repositories paused by infrastructure failures, with the retry time and last reason. |
| `Warnings` | degraded configuration (no quotas, privileged runtime, cgroupfs driver...). |

For repository phases and conditions, see [onboarding.md](onboarding.md#reading-describe).

## Alerts

`lanternd` sends deduplicated alerts to Slack (`alerts.slackWebhookFile`) and/or a command (`alerts.command`, alert JSON on stdin), at most once per `alerts.minInterval` per key. Expect alerts for:

- a circuit breaker opening,
- a token expiring within 7 days, or a credential that became invalid,
- preflight turning a repository `Blocked`,
- disk crossing `stopAtPercent`.

Prometheus metrics are served on `metricsAddr` (default `127.0.0.1:9477/metrics`), under the `lantern_` prefix. Suggested rules:

```yaml
groups:
- name: lantern
  rules:
  - alert: LanternDown
    expr: up{job="lantern"} == 0
    for: 5m
  - alert: LanternBreakerOpen
    expr: max by (repo) (lantern_breaker_open) == 1
    for: 15m
  - alert: LanternDiskHigh
    expr: lantern_disk_used_ratio > 0.8
    for: 10m
  - alert: LanternQueueWaitHigh
    expr: histogram_quantile(0.9, sum by (le, repo) (rate(lantern_queue_wait_seconds_bucket[30m]))) > 600
    for: 30m
  - alert: LanternMemoryPressure
    expr: lantern_psi_some_avg10{resource="memory"} > 20
    for: 10m
```

## Common failures

### Disk full, or "disk N% >= 85%" denials

1. Check `lanternctl status` (Disk) and `df -h /var/lib/lantern`.
2. Caches are evicted automatically from `evictAtPercent` upward. To force it, run `lanternctl cache purge NAME` for the biggest repository (`lanternctl status` lists cache bytes per repository).
3. Leftover job directories come from crashed runners; the reaper removes them. If the daemon was down for a long time, `lantern restart` triggers reconciliation.
4. Long term, raise `cache.maxBytesPerRepo` / `maxTotalBytes` or grow the volume (see above).

If the data dir is on `/` (no volume), treat this as urgent and provision a volume (`lantern doctor` warns about it).

### Breaker open (repository `Degraded`)

1. Run `lanternctl describe repo NAME`. The events show the infrastructure failures: exit 65 (inner dockerd didn't start), 66 (runner failed to register), 67 (out of disk), or an image missing.
2. Fix the cause: see [troubleshooting.md](troubleshooting.md).
3. The breaker retries by itself after the backoff (1m, then 5m, 15m, 60m) and closes on the first success. Test failures never open it.

### Token expiring or invalid

`CredentialValid` turns `False` (or `True` with reason `ExpiresSoon`). Only that repository's listener pauses. To fix it, create the new token (or App key), then:

```bash
lanternctl creds set REF --pat-stdin < new-token.txt
lanternctl preflight NAME
```

No restart is needed.

### Jobs stuck "Queued" on GitHub

Work down this list:

1. `lanternctl describe repo NAME`. Is the phase `Ready`? Blocked conditions come with a fix.
2. **Labels.** The job's `runs-on` must be a subset of `spec.labels`. `WorkflowsCompatible` lists the jobs that will never match (`UnservedLabel`), and the jobs that stay on GitHub-hosted runners (`HostedLabel`).
   **Job selection.** A `JobSkipped` event (`lanternctl events NAME`) means `spec.jobs` left that job for other runners: it is unticked, or new while `newJobs: manual`. Tick it in the console (Jobs tab) or edit `spec.jobs.run`.
3. **Admission.** `lanternctl status` shows `Last Denial`. Memory budget, disk or pressure keeps jobs in Lantern's queue (the repository's `Pending Jobs`).
4. **Breaker open, or the repository suspended** (`spec.suspend`, or a drain that was never resumed: run `lantern up`).
5. **Runner group or org policy.** Check `ActionsPolicyOK`.
6. **The daemon.** `lantern status`, then `lantern logs`.

### Runner image missing

The error reads "image lantern-runner:local not found" and events show infrastructure failures. To fix it:

```bash
sudo lantern install --rebuild-image
# or: lantern build --image-only
# or: docker load -i images/lantern-runner.tar.gz
```

Then `lanternctl preflight NAME`. Make sure `runner.image` in `lantern.yaml` names an image that exists locally or is pullable.

### lanternd will not start

Run `lantern logs -n 100`. The most frequent causes:

| Cause | Fix |
|---|---|
| a config error | `lanternd config resolve --config /etc/lantern/lantern.yaml` prints it |
| the data volume isn't mounted | `systemctl status var-lib-lantern.mount` |
| the credentials key can't be decrypted (host key changed) | restore it from your plaintext backup |
| the start limit was hit | `systemctl reset-failed lanternd`, then `lantern up` |
