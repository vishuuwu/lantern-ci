# lantern-runner image

The generic job image Lantern starts for every GitHub Actions job: the official
[`actions/runner`](https://github.com/actions/runner) on Ubuntu 24.04, with its
own Docker engine, so workflows written for GitHub-hosted `ubuntu-24.04`
runners work without changes.

## What's inside

| Component | Source | Pinned by |
|---|---|---|
| Ubuntu 24.04 | `ubuntu:24.04@sha256:…` | `ARG UBUNTU_DIGEST` |
| actions/runner 2.337.0 | GitHub release tarball, sha256-verified | `ARG RUNNER_VERSION`, `RUNNER_SHA256`, `RUNNER_SHA256_ARM64` |
| Docker CE engine, CLI, containerd, buildx, compose plugin | Docker's apt repo | latest at build time |
| GitHub CLI `gh` | cli.github.com apt repo | latest at build time |
| Node.js 22.23.3 LTS with npm, npx, corepack in `/usr/local/bin` | nodejs.org linux tarball, sha256-verified | `ARG NODE_VERSION`, `NODE_SHA256`, `NODE_SHA256_ARM64` |
| git, git-lfs, curl, wget, jq, unzip, zip, xz-utils, rsync, gnupg, openssh-client, build-essential, python3 + pip + venv, sudo, tzdata, locales, iptables, fuse-overlayfs, file | Ubuntu archive | base image digest |
| xvfb, xauth, zstd, pkg-config, netcat-openbsd, dnsutils | Ubuntu archive | base image digest |

Beyond the runner's own needs, the image carries only tools that hosted
`ubuntu-latest` (and the `catthehacker/ubuntu:act-24.04` image the old fleets
used) provide and that CI of Node, Python and Docker projects commonly
assumes without installing:

- **Node.js** (`node`, `npm`, `npx`, `corepack`): test steps call `node`
  directly (lighthouseOS runs `node --check`). `actions/setup-node` still
  installs other versions into the tool cache.
- **xvfb, xauth:** headless X for browser, Electron and GUI tests (`Xvfb`,
  `xvfb-run -a`). Xvfb pulls in Mesa's software GL (about 180 MB), which
  headless browsers use too.
- **zstd:** `actions/cache` compresses with zstd when it is present and falls
  back to gzip, which is slower and misses caches saved by hosted runners.
- **pkg-config:** native npm and pip builds (node-gyp, `pip install` of C
  extensions) look up libraries with it.
- **netcat-openbsd** (`nc`), **dnsutils** (`dig`, `nslookup`): waiting for a
  service port and debugging DNS in service-container jobs.

- User `runner` (uid 1001) is in the `docker` and `sudo` groups and has
  passwordless sudo. Its uid is fixed so warm cache leases stay owned by the
  same uid from job to job.
- `RUNNER_TOOL_CACHE` and `AGENT_TOOLSDIRECTORY` are `/opt/hostedtoolcache`,
  so `actions/setup-*` behave as they do on hosted runners. `ImageOS=ubuntu24`
  and `ImageVersion=<image version>` are set in the environment and as labels.
- The locale is `en_US.UTF-8`.

## Entrypoint protocol

`/usr/local/bin/lantern-entrypoint` implements the runner container protocol in
[SPEC.md](../../SPEC.md). In brief:

1. It appends `<unix-ts> <phase> [detail]` lines to `/lantern/phase`: `boot`,
   `dockerd-ready`, `runner-start`, `job-start <job name>`, `job-done`, and
   `exit <code>`, plus `cache-pruned <bytes>` when it had to free space.
2. It validates the environment and exits with 64 if something is wrong.
   `ACTIONS_RUNNER_INPUT_JITCONFIG` and `LANTERN_RUNNER_ID` are required.
3. It hands the top level of the mounted `_work`, `~/.cache` and tool cache
   directories to `runner`. This is not recursive: lease contents already
   belong to uid 1001.
4. It exits with 67 when less than 1 GiB is free on `_work`. Set
   `LANTERN_MIN_FREE_BYTES` to change that threshold.
5. With `LANTERN_DOCKERD=1` it starts `dockerd` on `/var/lib/docker`.
   `LANTERN_REGISTRY_MIRROR` adds `--registry-mirror` and
   `LANTERN_DOCKERD_ARGS` adds more flags (split on whitespace). The log goes
   to `/lantern/dockerd.log`, capped at 10 MiB (`LANTERN_DOCKERD_LOG_MAX_BYTES`).
   If `docker info` doesn't answer within 60 s, it exits with 65 (67 if the
   data-root is short of space, which is usually why).
6. Once dockerd is up it checks the Docker data-root, usually a warm cache
   lease that earlier jobs of the repository filled. With less than
   `LANTERN_CACHE_MIN_FREE` bytes free (default: 25% of the data-root's
   filesystem, i.e. the lease quota, or 4 GiB, whichever is smaller) it
   prunes the job's own inner daemon, never anything outside the container:
   `docker builder prune -af --keep-storage <half the data-root>`, then
   `docker image prune -af --filter until=72h`, then, if still short,
   `docker system prune -af`. It logs what each step freed and appends
   `cache-pruned <bytes>` to the phase file. Only if the data-root is still
   short does it exit with 67.
7. It runs `run.sh --jitconfig …` as `runner`. The JIT config is removed from
   the environment first, so neither dockerd nor the job steps inherit it. A
   background loop watches `_diag/` for `Running job:` or a `Worker_*.log` and
   records `job-start`.
8. It exits with 66 when the runner stops before a job starts without being
   asked to. `run.sh` turns every listener error into exit code 0, so an
   unrequested early stop is the only reliable sign of a failed registration.
   After a job, the runner's own exit code is passed through, and 0 means the
   job ran, whatever its result.
9. On SIGTERM (sent through `docker run --init`) it forwards the signal to the
   runner, waits for it, and then stops dockerd cleanly (inner containers get
   10 s).

The entrypoint runs as root and drops to `runner` with `setpriv`. dockerd
needs root anyway. `setpriv` execs in place, so the entrypoint can signal and
wait on the runner itself without depending on a sudoers policy that the job
is free to change. If a derived image ends with `USER runner`, the privileged
steps fall back to `sudo -n`.

## Building

```sh
images/runner/build.sh                        # lantern-runner:<runner>-<date> and :local
images/runner/build.sh --version 2.337.0-1    # explicit version tag
images/runner/build.sh --push registry.example.com/ci   # also push, print the digest
images/runner/build.sh -- --no-cache          # extra docker build flags after --
```

Point `runner.image` in `lantern.yaml` (or `spec.image` on a Repository) at
the tag you want.

Entrypoint changes only reach runners after a rebuild. On an installed host,
run `lantern.sh install --rebuild-image` (it rebuilds `lantern-runner:local`
and the dated tag); runners started afterwards use the new image.

## Extending

Add tools in a derived image and keep the entrypoint:

```Dockerfile
FROM lantern-runner:local
RUN apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client \
 && rm -rf /var/lib/apt/lists/*
# Leave USER as root; the entrypoint drops to `runner` itself.
```

Tools for a single user should go under `/home/runner` or
`/opt/hostedtoolcache`, owned by uid 1001.

## Bumping versions

Rebuild at least weekly. GitHub stops accepting runner versions some time
after a new release (ADR-001).

- **Runner:** take the version from
  <https://github.com/actions/runner/releases/latest>. Each release's notes
  list the sha256 of every tarball between `BEGIN SHA linux-x64` and
  `BEGIN SHA linux-arm64` markers. Update `RUNNER_VERSION`, `RUNNER_SHA256`
  and `RUNNER_SHA256_ARM64`. For example:

  ```sh
  curl -s https://api.github.com/repos/actions/runner/releases/latest \
    | jq -r '.tag_name, (.body | capture("BEGIN SHA linux-x64 -->(?<x>[0-9a-f]+)").x)'
  ```

- **Node.js:** take the newest v22 from
  <https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt> and update
  `NODE_VERSION`, `NODE_SHA256` (`linux-x64.tar.xz`) and `NODE_SHA256_ARM64`
  (`linux-arm64.tar.xz`):

  ```sh
  curl -s https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt | grep -E 'linux-(x64|arm64)\.tar\.xz'
  ```

- **Base image:** run
  `docker buildx imagetools inspect ubuntu:24.04 | awk '/^Digest:/{print $2}'`
  and put the result in `UBUNTU_DIGEST`.
- **Docker, gh and apt packages:** these pick up the latest version on every
  rebuild. Use `--no-cache` to force it.
