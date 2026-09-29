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
| Disk "used >= stopAtPercent" | `disk.stopAtPercent`, `cache.maxBytesPerRepo`, `cache.maxTotalBytes`, or a bigger volume | Caches are evicted from `evictAtPercent` upward. |
| One repository starves others | `spec.maxConcurrentJobs` | Queues are FIFO per repository and round-robin across repositories. |

After changing `resources.*`, run `sudo lantern install && sudo lantern restart`. `install` re-renders the slice, and running jobs are not disturbed.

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
| `Pressure (avg10)` | PSI "some" percentages; admission pauses above the thresholds. |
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
