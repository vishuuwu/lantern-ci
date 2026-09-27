# Security model

Lantern runs code from pull requests on a host that also runs other things. This document states what it protects, against whom, and where the limits are.

## Assets and trust boundaries

| Asset | Protected by |
|---|---|
| The host and its production workloads | job isolation (runtime), resource fencing (slice, quotas), egress firewall |
| GitHub credentials (PAT or App key) | encrypted at rest with a host-sealed key; never given to jobs |
| Other repositories' jobs and caches | per-job containers, per-repository cache leases, network isolation between jobs |
| The LAN and cloud metadata | egress firewall |

The trust boundary is the **repository**. Anyone who can make a workflow run on Lantern for repository R can:

- read and write R's warm caches;
- use R's secrets (GitHub injects them into the job, as on any runner);
- consume up to R's share of resources.

They must not be able to reach other repositories' jobs, caches or credentials, the host, or the LAN.

## Threats and mitigations

### 1. Malicious or compromised job code

This is the main threat: a PR that runs arbitrary commands.

- **Single-use runners.** Each job gets a fresh container from a JIT config that works for exactly one job. Nothing survives into the next job except the repository's cache lease.
- **No host Docker socket, ever.** Jobs run their own `dockerd` inside the runner container. The host's `/var/run/docker.sock` is root on the host and is never mounted.
- **Runtime:**
  - **sysbox** (`runner.runtime: sysbox`, chosen automatically when installed). The container's root is an unprivileged user on the host (user namespace with ID-mapped mounts). The inner `dockerd` works without `--privileged`. An escape from the job lands as an unprivileged host user. This is the intended mode.
  - **privileged** (the fallback when sysbox is missing, `lanternctl status` warns). Inner docker needs `--privileged`, which gives the container effectively full access to host devices and kernel interfaces. A malicious job can escape to host root. Use it only for repositories whose every contributor you trust with root on this host, and install sysbox (`lantern install --with-sysbox`).
  - **none**. No docker inside jobs, no privilege; suits jobs that don't build images.
- **Resource fencing.** The `lantern.slice` cgroup caps memory (no swap), CPU weight and IO weight, and systemd-oomd kills CI cgroups under pressure before production. Each job's container has a memory limit, a CPU limit, a pids limit and `oom_score_adj=800`. XFS project quotas cap each job's disk use, and the data volume keeps CI off `/`. A fork bomb, memory bomb or disk filler hurts only its own job.
- **Time limits.** `runner.maxJobDuration` (6h) hard-kills runners, and runners that never get a job are removed after `idleTimeout`.

### 2. Fork pull requests

On a public repository, anyone can open a PR. By default GitHub runs fork PR workflows only after approval for first-time contributors, so a stranger's second PR runs without anyone looking at it.

- `spec.forkPolicy: deny` (the default). Preflight **blocks** the repository (`ForkApprovalTooWeak` / `ForkPRsRunWithoutApproval`) if fork PRs could run on Lantern without maintainer approval. Keep fork PRs on GitHub-hosted runners: jobs triggered by forks should use `runs-on: ubuntu-latest`, and self-hosted labels only for trusted events.
- `require-approval`: accepted only when the repository requires approval for **all** outside contributors (Settings → Actions → General → Fork pull request workflows).
- `allow`: an explicit, documented risk acceptance. It suits private repositories where forks come only from members.
- Warm cache leases are per repository, not per trigger. A runner leases its cache before GitHub tells Lantern which job it will run, so a fork PR that does run here (after approval, or under `allow`) uses the same cache as main-branch builds and could poison it. This is why `deny` is the default; after running untrusted code, clear the cache with `lanternctl cache purge NAME`.
- `pull_request_target` workflows run with the base repository's secrets and write token. Never check out and run PR code in them on any runner, Lantern included.

### 3. Secrets

- **GitHub credentials.** Stored with `lanternctl creds set`, which reads from stdin or a file, never from arguments, so they stay out of shell history. They are encrypted with AES-256-GCM under a 32-byte key. That key is sealed with `systemd-creds` to the host key (and TPM2 when present) and handed to `lanternd` by systemd (`LoadCredentialEncrypted=lantern-key`); it is never written in clear. Tokens, JIT configs and private keys are never logged.
- **Jobs never see credentials.** A runner receives only its single-use JIT config, so a compromised job cannot mint runners, read other repositories or keep access after the job.
- **Workflow secrets** reach the job as on any runner; they are the repository's own. Lantern adds no new secret sinks: `spec.env` and `runner.extraEnv` are for non-secret values only.
- **The control socket** (`/run/lantern/lantern.sock`) is accessible to root and the `lantern` group. Membership lets you add repositories and credentials, so it is equivalent to administering CI. The daemon's user is in the `docker` group because it manages containers, and that is root-equivalent on the host. This is why the daemon runs under systemd hardening: `ProtectSystem=strict`, `NoNewPrivileges`, a capability bounding set limited to what it needs, and a syscall filter.

### 4. Egress

Without a firewall, a job can reach anything the host can: the LAN, other containers' published ports, services bound to the host, and the cloud metadata endpoint (169.254.169.254, which on cloud VMs hands out instance credentials).

`lantern install --with-firewall` loads nftables rules for the job bridge (`lantern0`), in dedicated tables that never touch Docker's or anyone else's rules:

| Traffic from jobs | Verdict |
|---|---|
| DNS (53/udp+tcp) to any resolver | allow |
| Public internet | allow |
| RFC1918, CGNAT (100.64/10), loopback, link-local incl. metadata, multicast, reserved, IPv6 ULA/link-local | **reject** |
| Host services (any port on any host address) | **reject**, except `LANTERN_FW_ALLOW_TCP_PORTS` |
| Specific internal CIDRs you need (package proxy, artifact store) | allow via `LANTERN_FW_ALLOW_CIDRS` |
| Another job container on the bridge | **drop** (`LANTERN_FW_ISOLATE_JOBS=1`) |
| The registry mirror (pinned MAC, port 5000) | allow |

Limits of the firewall:

- It does not stop exfiltration to the internet; nothing short of an allowlist proxy does.
- Job isolation relies on the mirror's pinned MAC. A job that forges that MAC in its own network namespace could at most inject traffic on port 5000.
- IPv6 is covered by the blocklist, but the job network is IPv4 by default.

### 5. Supply chain

- The runner image is built locally from `images/runner` (the official `actions/runner` release, pinned) and rebuilt regularly because GitHub deprecates old runner versions.
- sysbox is installed from a pinned version and verified against a pinned SHA-256.
- Release tarballs ship a `.sha256`; verify it before `lantern upgrade`.
- The registry mirror caches Docker Hub content as-is. It narrows exposure to upstream outages, not to malicious images.

### 6. The host operator

Root on the host can read everything, including decrypting credentials through systemd. Lantern does not defend against the host's own administrators.

## Hardening checklist

- [ ] `lantern doctor` shows no FAIL; the sysbox runtime passes (no privileged fallback).
- [ ] The data volume is XFS with `prjquota` (`lantern doctor`: data volume PASS).
- [ ] The egress firewall is installed (`systemctl is-active lantern-egress`).
- [ ] Every repository has `forkPolicy: deny` unless reviewed.
- [ ] Credentials use a GitHub App or short-lived fine-grained PATs with exactly the documented permissions.
- [ ] The credentials key is backed up offline ([operations.md](operations.md#backup-and-restore)).
- [ ] Only CI administrators are in the `lantern` group.
- [ ] `metricsAddr` stays on localhost (default), or is protected if exposed.
- [ ] Deploy and other host-mutating jobs stay on dedicated runners (`ignoreJobs`).
