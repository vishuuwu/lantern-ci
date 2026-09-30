# Installing Lantern

This guide installs Lantern on one Linux host. Everything specific to the host comes from `/etc/lantern/lantern.yaml` (daemon behaviour) and `/etc/lantern/lantern.env` (install locations and host plumbing). Nothing in the tooling is hardcoded to a particular server.

## 1. Requirements

| Requirement | Why | How `doctor` checks it |
|---|---|---|
| Linux kernel 5.15 or later | PSI, cgroup v2 features, ID-mapped mounts for sysbox | `uname -r` |
| systemd v247 or later as PID 1 (v250 or later recommended) | slices, `ManagedOOM*`, `LoadCredential`; v250 adds `LoadCredentialEncrypted` | `systemctl --version` |
| cgroup v2 (unified hierarchy) with cpu, cpuset, memory, io and pids | the slice's CPU, memory and IO limits | `/sys/fs/cgroup/cgroup.controllers` |
| Docker Engine 20.10 or later (24 or later recommended) with the systemd cgroup driver | job containers are placed in `lantern.slice` with `--cgroup-parent` | `docker info` |
| `jq`, `curl`, `nft` (for the firewall), `xfsprogs` (for the volume) | tooling | installed on demand where possible |
| Outbound HTTPS to `api.github.com`, `github.com` and `*.actions.githubusercontent.com` | long poll, JIT config, runner traffic | `curl` probe |

Supported distributions: Debian 12 or later, Ubuntu 22.04 or later, Fedora 38 or later, and RHEL/Alma/Rocky 9 or later. Other systemd distributions generally work. sysbox packages exist only for Debian and Ubuntu (see [sysbox](#sysbox)).

Start with the read-only check. It changes nothing and never prompts:

```bash
./lantern.sh doctor
```

Fix every `FAIL`. Read each `WARN`: each one says what degrades and how to fix it.

## 2. Install

```bash
tar xzf lantern-<version>-linux-<arch>.tar.gz
cd lantern
./lantern.sh --dry-run install --with-volume 200Gi --with-sysbox --with-mirror --with-firewall   # preview
./lantern.sh install --with-volume 200Gi --with-sysbox --with-mirror --with-firewall
./lantern.sh up
```

Add `--with-npm-mirror --with-pip-mirror` to also run the npm/bun and pip pull-through caches (see "npm/bun and pip mirrors" below).

`install` is idempotent. Re-running it converges the host again and re-renders the units from the current `lantern.yaml`. It never starts or restarts `lanternd`; if the daemon is running with a now-stale unit, `install` tells you to run `lantern restart`. Running jobs are never touched.

`install` performs these steps, in order:

1. **Preflight.** Checks for systemd, cgroup v2, docker and the `docker` group, and for binaries in `bin/`.
2. **sysbox** (`--with-sysbox`). See [sysbox](#sysbox).
3. **Service account.** Creates a system user and group `lantern`. The user is a member of `docker`, has no login shell, and its home directory is the data dir.
4. **Data volume** (`--with-volume SIZE`). See [data volume](#data-volume).
5. **Directories:**

   | Directory | Owner and mode |
   |---|---|
   | `/etc/lantern` | `root:lantern 0750` |
   | `/etc/lantern/credentials` | `lantern 0700` |
   | `/etc/lantern/repos.d` | `root:lantern 0750` |
   | the data dir | `lantern 0750` |

6. **Binaries.** Installs `lanternd` and `lanternctl` to `/usr/local/bin`, swapped atomically. The previous version is kept as `*.prev`.
7. **Tooling.** Copies `lantern.sh`, `deploy/`, `docs/`, `examples/` and `images/runner/` to `/usr/local/lib/lantern`, and symlinks `/usr/local/sbin/lantern` to it.
8. **Config.** Copies `examples/lantern.yaml` to `/etc/lantern/lantern.yaml` only if the file is absent, pointing `runner.image` at the locally built image. It also writes `/etc/lantern/lantern.env` from `deploy/lantern.env.example` if absent, then validates the config with `lanternd config resolve`.
9. **Credentials key.** Generates the key that encrypts stored GitHub credentials, once. See [credentials key](#credentials-key).
10. **Units.** Renders and installs `lanternd.service`, the slice, the optional mirror and firewall units, and `/etc/tmpfiles.d/lantern.conf`, then enables `lanternd`.
11. **Docker network.** Creates `lantern`, a bridge named `lantern0`.
12. **Runner image.** Loads `images/lantern-runner.tar.gz` if the tarball ships one; otherwise builds `images/runner` as `lantern-runner:local`. Skip this with `--no-image`, or force a rebuild with `--rebuild-image`.

Other `install` flags:

| Flag | Effect |
|---|---|
| `--no-image` | skip building or loading the runner image |
| `--rebuild-image` | rebuild the runner image even if present |
| `--allow-docker-restart` | let the sysbox install restart docker without live-restore (see [sysbox](#sysbox)) |
| `--preseed-docker-network` | pin docker's current network settings so sysbox needs no docker restart |
| `--volume-device DEV` | use a dedicated block device for the data volume |
| `--force` | continue past failed host requirements |

Global flags, accepted by every command:

| Flag | Effect |
|---|---|
| `--dry-run` | print every privileged command and every file it would write; change nothing |
| `--yes` | answer confirmations; needed without a TTY |
| `--verbose` | also show rendered file contents and read-only probes |
| `--config FILE`, `--env-file FILE` | use non-default config locations |

Every privileged action goes through one helper that prints the command first and uses `sudo` only when you are not root.

### What ends up where

| Path | Content |
|---|---|
| `/usr/local/bin/lanternd`, `lanternctl` (+ `.prev`) | binaries |
| `/usr/local/lib/lantern/` (+ `.prev` after an upgrade) | tooling, templates, docs |
| `/usr/local/sbin/lantern` | symlink to the installed `lantern.sh` |
| `/etc/lantern/lantern.yaml` | daemon config (never overwritten) |
| `/etc/lantern/lantern.env` | script-level settings (never overwritten) |
| `/etc/lantern/lantern-key.cred` or `lantern-key` | credentials key (sealed or root-only) |
| `/etc/lantern/credentials/` | encrypted GitHub credentials |
| `/etc/lantern/repos.d/` | optional Repository YAML applied at boot |
| `/etc/systemd/system/lanternd.service` | the daemon (in `system.slice`) |
| `/etc/systemd/system/lantern.slice` | where job containers run |
| `/etc/systemd/system/lantern-mirror.service` | optional registry mirror |
| `/etc/systemd/system/lantern-npm-mirror.service` | optional npm/bun mirror |
| `/etc/systemd/system/lantern-pip-mirror.service` | optional pip mirror |
| `/etc/systemd/system/lantern-package-cache-prune.service`, `.timer` | optional npm/pip mirror storage cap |
| `/etc/systemd/system/lantern-egress.service` | optional firewall loader |
| `/etc/systemd/system/var-lib-lantern.mount` | optional data volume |
| `/etc/tmpfiles.d/lantern.conf` | creates `/run/lantern` (control socket) |
| `/var/lib/lantern/` | `state.db`, `jobs/`, `cache/`, `mirror/` |
| `/var/lib/lantern-images/lantern-data.img` | loop image, when no device is given |

### Settings

Daemon behaviour lives in `lantern.yaml` (see the comments in `examples/lantern.yaml`). The values that also shape the systemd units are:

| `lantern.yaml` | Unit setting |
|---|---|
| `resources.cpus` / `reservedCPUs` | slice `AllowedCPUs` |
| `resources.cpuWeight` | `CPUWeight` |
| `resources.ioWeight` | `IOWeight` |
| `resources.memoryBudget` | `MemoryHigh` |
| `resources.memoryMax` | `MemoryMax` |
| `dataDir`, `socket`, `credentialsDir`, `stateDB` | `ReadWritePaths` and `RequiresMountsFor` |

The installer resolves "auto" values with `lanternd config resolve --json`, so the units always match what the daemon computes. For example, auto CPUs means every CPU except the first `max(1, ncpu/4)`, and the auto budget is 35% of the memory not reserved by other slices' `MemoryMin`.

After editing any of these, run:

```bash
sudo lantern install      # re-renders units; running jobs are not affected
sudo lantern restart
```

Slice changes apply on `daemon-reload`, which `install` runs. Script-level settings (paths, service user, mirror image, firewall allowlists, timeouts) are documented in `deploy/lantern.env.example`.

## Data volume

Without a dedicated volume, `/var/lib/lantern` sits on the root filesystem. A runaway job could then fill `/`, and per-job quotas are off. `--with-volume` fixes both by running `deploy/scripts/provision-volume.sh`, which you can also run directly:

```bash
sudo lantern install --with-volume 200Gi                            # sparse image, loop-mounted
sudo lantern install --with-volume 200Gi --volume-device /dev/sdb   # spare disk (formatted!)
```

The volume is XFS mounted with `prjquota`, through a systemd `.mount` unit (no fstab edits). `lanternd.service` has `RequiresMountsFor=` on it, so the daemon never starts on the bare root filesystem.

The provisioning script refuses when:

- the mount point is not empty. Provision before the first `up`, or move the data away first.
- the device is mounted, or already holds a filesystem or partition table.
- a sparse image would be larger than the free space under it. An overcommitted image can fill the host filesystem, the very thing the volume prevents; override with `--allow-overcommit`.

Re-running on a provisioned host only verifies it. Sizes use Kubernetes units: `200Gi` = 200 × 2^30 bytes, `200G` = 200 × 10^9 bytes.

## sysbox

Without sysbox, each job's inner `dockerd` runs in a `--privileged` container (`runner.runtime: auto` falls back to this and `lanternctl status` warns about it). sysbox gives jobs real Docker without privilege; see [security.md](security.md).

`deploy/scripts/install-sysbox.sh` (run by `--with-sysbox`) installs a pinned version, verifying its SHA-256. Beware of its impact on the host: the sysbox package edits `/etc/docker/daemon.json`. If that file lacks `bip` and `default-address-pools`, the package also **restarts docker**, and without live-restore a docker restart stops every container on the host.

The script therefore refuses when a restart would happen, unless one of these holds:

1. **live-restore is enabled** (recommended). Run `deploy/scripts/enable-live-restore.sh` first. It enables live-restore with a docker reload, which restarts no containers.
2. **`--preseed-docker-network`**. The script writes docker's current `bip` and default address pools into `daemon.json`, which changes nothing at runtime, so the sysbox installer has no reason to restart docker.
3. **`--allow-docker-restart`**. You accept the outage.

sysbox packages exist for Debian and Ubuntu (amd64 and arm64) only. On Fedora or RHEL, build sysbox from source or keep the privileged fallback.

## Registry mirror

`--with-mirror` runs `registry:2` as a Docker Hub pull-through cache (`lantern-mirror.service`). It publishes no host port: jobs reach it on the `lantern` network at `http://lantern-mirror:5000`. On a fresh install the copied config already sets `runner.registryMirror`. On an existing config, set it yourself and restart. To raise Docker Hub rate limits, put Docker Hub credentials in `/etc/lantern/mirror.env`. The cache lives on the data volume (`<dataDir>/mirror`).

## npm/bun and pip mirrors

`--with-npm-mirror` runs Verdaccio as an npm/bun pull-through cache (`lantern-npm-mirror.service`), reachable only on the `lantern` network at `http://lantern-npm-mirror:4873`. `--with-pip-mirror` runs devpi in pull-through mode (`lantern-pip-mirror.service`), at `http://lantern-pip-mirror:3141/root/pypi/+simple/`; unlike the other two mirrors it is built locally (`images/pip-mirror`, no official image is published), the same way the runner image is — `--no-image` skips that build too, `--rebuild-image` forces it. On a fresh install the copied config already sets `runner.npmMirror`/`runner.pipMirror`; on an existing config, set them yourself and restart.

Both are pass-through + cache only: neither accepts publishing, and every cached artifact is addressed by exact name+version (npm/bun) or upstream file hash (pip), so nothing here can serve one repo's package to a request that doesn't match. Either flag also enables `lantern-package-cache-prune.timer`, which runs `deploy/scripts/prune-package-cache.sh` on `packageCache.pruneInterval` (default 15m) to evict the least-recently-used cached files once a mirror's storage passes `packageCache.maxBytes` (default 20Gi, applied per mirror). See ADR-017 for the full precedence and safety argument, and `images/runner/entrypoint.sh` for exactly how a job's registry/index config is set without overriding a project's own.

## Egress firewall

`--with-firewall` installs `lantern-egress.service`, which loads `deploy/scripts/egress-firewall.sh apply` at boot, before `lanternd` starts. For the policy and its allowlists, see [security.md](security.md#egress). To inspect the rules:

```bash
sudo /usr/local/lib/lantern/deploy/scripts/egress-firewall.sh render   # what would be loaded
sudo /usr/local/lib/lantern/deploy/scripts/egress-firewall.sh show     # what is loaded
```

## Credentials key

GitHub credentials stored with `lanternctl creds set` are encrypted with a 32-byte key that the daemon receives as the systemd credential `lantern-key`:

| systemd | Storage | Unit directive |
|---|---|---|
| v250 or later with `systemd-creds` | `/etc/lantern/lantern-key.cred`, sealed to this host's key (and TPM2 when present) | `LoadCredentialEncrypted=` |
| v247 to v249 | `/etc/lantern/lantern-key`, root-only | `LoadCredential=` |
| older | the daemon manages its own key file | none |

The key is generated once and never rotated by the installer. **Back it up** as described in [operations.md](operations.md#backup-and-restore).

## Uninstall

```bash
sudo lantern uninstall            # removes units, binaries, tooling; keeps config, credentials, data, user
sudo lantern uninstall --purge    # also deletes /etc/lantern, the data dir and volume, network, image, user
```

`--purge` refuses while Lantern jobs are running (`lantern down --drain` first) and asks twice.
