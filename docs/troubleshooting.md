# Troubleshooting

Start with these three commands. Together they answer most questions:

```bash
lantern status                     # units, slice usage, job count, lanternctl status
lanternctl describe repo NAME      # conditions and findings, each with a fix; events
lantern logs -n 200                # daemon journal
```

`lantern doctor` re-checks the host at any time. It is read-only.

## Install and startup

**`install`: "host requirements not met".** `doctor` names the failing requirement. The usual ones:

| Requirement | Fix |
|---|---|
| cgroup v1 | boot with `systemd.unified_cgroup_hierarchy=1` |
| docker not installed | install Docker Engine from docs.docker.com |
| no `docker` group | install Docker from the official packages, not the snap |

**`install`: "no binaries in bin/".** You are in a source checkout. Run `make build` first, or use a release tarball.

**`install --with-volume`: "... is not empty; refusing to mount over it".** The data dir already has content, probably an earlier install. To keep that data, stop Lantern, move the content aside, provision the volume, and move the content back onto the volume. To discard it instead, run `lantern uninstall --purge` first.

**`install --with-sysbox`: "refusing: live-restore is off".** This protects your running containers. See [install.md](install.md#sysbox) for the three options; `deploy/scripts/enable-live-restore.sh` is the painless one.

**`install-sysbox.sh` exits 3 ("packages only for Debian/Ubuntu").** Build sysbox from source, or accept the privileged fallback ([security.md](security.md)).

**`up`: "lanternd did not become healthy".** `up` prints the last log lines. Common causes:

| Log says | Cause | Fix |
|---|---|---|
| `config: ...` / `resolve` error | invalid `lantern.yaml` | `lanternd config resolve --config /etc/lantern/lantern.yaml`, fix, `lantern up` |
| `Failed to set up mount namespacing` / `RequiresMountsFor` | data volume not mounted | `systemctl status var-lib-lantern.mount`; `journalctl -u var-lib-lantern.mount` |
| `credentials: systemd credential lantern-key` / `Failed to set up credentials` | key missing or sealed to another host | restore the key ([operations.md](operations.md#backup-and-restore)) |
| `permission denied ... docker.sock` | the `lantern` user is not in the docker group | `usermod -aG docker lantern`, `lantern restart` |
| `address already in use` | metrics port taken | change `metricsAddr` |
| `start request repeated too quickly` | start limit hit after 5 crashes | fix the cause, `systemctl reset-failed lanternd`, `lantern up` |

## Repositories

**Phase `Blocked`.** Read the Findings in `describe`: each gives the exact fix. The frequent ones:

| Finding | Fix |
|---|---|
| `RepoNotFound` (404) | the fine-grained token does not include the repository, or the org hasn't approved the token yet |
| `MissingPermission` | add the named permission to the token or App (see [onboarding.md](onboarding.md#permissions)), then `lanternctl preflight NAME` |
| `RunnersDisabledByPolicy` | an org owner must allow repository-level self-hosted runners (Org settings → Actions → Runners) |
| `ForkApprovalTooWeak` | require approval for all outside contributors, or keep `forkPolicy: deny` and move fork jobs to GitHub-hosted runners |
| `NoJobsOnLantern` | no job's `runs-on` matches `spec.labels`; align the labels, or adopt the cutover toggle |

**Jobs queued on GitHub and never picked up.** Follow the checklist in [operations.md](operations.md#jobs-stuck-queued-on-github). The most common cause is labels: a job only lands here when **all** of its `runs-on` labels are in `spec.labels`.

**Jobs picked up but waiting ("Pending Jobs" > 0).** Admission is holding them; `lanternctl status` → `Last Denial` gives the reason:

| Reason | Meaning and fix |
|---|---|
| `memory budget` | reservations of running jobs fill the budget. Wait, lower the profiles, or raise `resources.memoryBudget`. |
| `disk N% >= 85%` / `free ... < minFree` | see disk full in [operations.md](operations.md#disk-full-or-disk-n--85-denials) |
| `memory pressure N` | the host is under real memory pressure; find the cause (`systemd-cgtop`), don't raise thresholds blindly |
| `device N busy P%` | the physical disk backing `dataDir` is genuinely contended (ADR-015); check `lanternctl status`'s `Budget.Disk I/O` line before raising `resources.maxDeviceIOBusyPercent` |
| `io pressure N` | shown only when the device above could not be resolved (network filesystem, exotic setup): host-wide PSI is the fallback, and also counts unrelated network-mount waits |
| `fair share` | this repo already holds more than its share while another repo waits, and admitting more would leave that repo without enough room (ADR-016); wait, or check whether the other repo is stuck |
| `best-fit ordering` | a smaller pending request from another repo is being preferred for now; this repo is guaranteed to be admitted within the starvation bound (3m) regardless (ADR-016) |
| `max runners` / `repo cap` | `resources.maxRunners` or `spec.maxConcurrentJobs` reached |
| breaker open | `describe` shows the retry time and the last infrastructure failure |

## Runner failures (infrastructure failures in events)

| Exit / reason | Meaning | Fix |
|---|---|---|
| 64 | bad config or environment passed to the runner | check `spec.env` / `runner.extraEnv` for invalid names; image or daemon version mismatch |
| 65 | inner dockerd didn't start within 60s | sysbox not running (`systemctl status sysbox`), kernel too old, or a disk quota already full; check the runner logs in `lantern logs` |
| 66 | runner failed to register or connect | GitHub unreachable (DNS, egress firewall too strict), JIT config expired because admission waited too long, runner version deprecated (rebuild the image: `lantern install --rebuild-image`) |
| 67 | out of disk | per-job quota (`profiles.*.diskQuota`) too small, the volume full, or a cache lease still full after the entrypoint pruned it (`cache-pruned` in the phase file); raise `spec.cache.maxBytes` |
| OOMKilled | job exceeded its limit (`resources.memoryMax` unless `memoryLimit` is set) or the CI slice was full | the `JobOOMKilled` event gives the peak; Lantern raises the repo's reservation (`status.memoryReserve`) automatically. Remove old `memoryLimit: 2Gi/4Gi` lines from lantern.yaml |
| image not found | runner image missing | `lantern install --rebuild-image`, or fix `runner.image` |

These failures open the repository's breaker after `breaker.threshold` (3) consecutive failures. It retries on the backoff schedule and closes on the next success.

## Host behaviour

**The host feels slow while CI runs.** Check `systemctl status lantern.slice` and `systemd-cgtop`. By design, CI yields CPU (`CPUWeight=25`) and IO (`IOWeight=25`) and is capped by `MemoryHigh`/`MemoryMax`, so production should keep priority. If production still suffers:

- lower `resources.memoryBudget`;
- move `resources.cpus` away from the cores production uses;
- lower the profiles' `cpuLimit`.

Then run `lantern install && lantern restart`.

**systemd-oomd killed a job.** `journalctl -u systemd-oomd` shows it. The slice stayed above `LANTERN_OOMD_PRESSURE_LIMIT` memory pressure. Admission should prevent that; if it keeps happening, lower the budget or the concurrency.

**Jobs can't reach an internal service.** The egress firewall blocks private ranges on purpose. To allow a specific destination, set it in `/etc/lantern/lantern.env`:

```bash
LANTERN_FW_ALLOW_CIDRS=10.1.2.3/32
LANTERN_FW_ALLOW_TCP_PORTS=3128      # a port on this host
```

Then `systemctl reload lantern-egress`. `egress-firewall.sh render` shows the ruleset that would be loaded.

**Mirror not used.** Work through these checks:

1. `runner.registryMirror` must be `http://lantern-mirror:5000`.
2. `systemctl status lantern-mirror` must be active.
3. `docker logs lantern-mirror` should show traffic.
4. The mirror only caches Docker Hub; other registries are pulled directly.

## Upgrades

**`upgrade` rolled back automatically.** The new version failed its health check. The log excerpt printed during the upgrade shows why, and the old version is running again. Fix the cause (often a config field the new version rejects), then retry.

**Need the previous version after a successful upgrade.** Run `lantern rollback-binary`.

## Getting more detail

- `lantern --verbose <command>`: shows read-only probes and rendered file contents.
- `lantern --dry-run <command>`: shows exactly what would be changed.
- `logLevel: debug` in `lantern.yaml`, then `lantern restart`: verbose daemon logs, which never include tokens.
- `lanternctl get repo NAME -o yaml`: the full stored resource, including status.

## `apt-get update` errors during install

A broken third-party apt repository, such as a PPA with no release for your Ubuntu version (`does not have a Release file`), makes `apt-get update` fail even when the distro lists refreshed. The installer warns and continues. It only stops if a package it needs can't be installed. To make the error go away, fix or remove the file under `/etc/apt/sources.list.d/` that it names.
