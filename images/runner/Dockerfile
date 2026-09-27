# syntax=docker/dockerfile:1
#
# Lantern generic job image: the official GitHub actions/runner on Ubuntu
# 24.04 with its own Docker engine and the tools GitHub-hosted ubuntu images
# provide that workflows commonly assume. See README.md for how to bump
# versions and how to extend the image.

# Bump: docker buildx imagetools inspect ubuntu:24.04 | awk '/^Digest:/{print $2}'
ARG UBUNTU_DIGEST=sha256:008173c23f95b170204355c12626cb5a965d779a7e1283b09e9cffbb1bf33ca3

FROM ubuntu:24.04@${UBUNTU_DIGEST}

# Bump: https://github.com/actions/runner/releases (the release notes publish
# the sha256 of every tarball between "BEGIN SHA linux-<arch>" markers).
ARG RUNNER_VERSION=2.337.0
ARG RUNNER_SHA256=70920811a4f8ad4328818682bca5c6469c1c942fab52448868071d0063816613
ARG RUNNER_SHA256_ARM64=9b1dc70626422526e3c94767cf024896beb15da5342a3f4819bf2feac13e0393
# Bump: https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt (the .tar.xz lines).
ARG NODE_VERSION=22.23.3
ARG NODE_SHA256=df450af89261115ef9f9e3830c3eeb2cc9213b63c720b1af623cb5dcbe2e02de
ARG NODE_SHA256_ARM64=a44aeb94849a299b22df10b9e622ec2f605c2183501bc40590705131de7c740f
ARG RUNNER_UID=1001
ARG IMAGE_VERSION=dev
ARG TARGETARCH

LABEL org.opencontainers.image.title="lantern-runner" \
      org.opencontainers.image.description="Generic GitHub Actions job image for Lantern" \
      org.opencontainers.image.base.name="docker.io/library/ubuntu:24.04" \
      org.opencontainers.image.version="${IMAGE_VERSION}" \
      dev.lantern.runner-version="${RUNNER_VERSION}" \
      dev.lantern.node-version="${NODE_VERSION}" \
      dev.lantern.image-os="ubuntu24" \
      dev.lantern.image-version="${IMAGE_VERSION}"

ENV DEBIAN_FRONTEND=noninteractive \
    LANG=en_US.UTF-8 \
    LC_ALL=en_US.UTF-8 \
    RUNNER_TOOL_CACHE=/opt/hostedtoolcache \
    AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache \
    ImageOS=ubuntu24 \
    ImageVersion=${IMAGE_VERSION}

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

# Base CI tooling (Ubuntu archive).
RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      build-essential ca-certificates curl wget git git-lfs gnupg jq \
      unzip zip xz-utils sudo python3 python3-pip python3-venv \
      openssh-client tzdata locales rsync iptables fuse-overlayfs \
      procps iproute2 lsb-release software-properties-common file \
      zstd pkg-config netcat-openbsd dnsutils xvfb xauth \
 && locale-gen en_US.UTF-8 \
 && git lfs install --system \
 && rm -rf /var/lib/apt/lists/*

# Docker CE engine, CLI, buildx and compose from Docker's apt repository, and
# the GitHub CLI from GitHub's. Both keys are fetched over TLS from the
# vendors' own hosts and scoped to their repository with signed-by.
RUN install -m 0755 -d /etc/apt/keyrings \
 && curl -fsSL https://download.docker.com/linux/ubuntu/gpg -o /etc/apt/keyrings/docker.asc \
 && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg -o /etc/apt/keyrings/githubcli.gpg \
 && chmod a+r /etc/apt/keyrings/docker.asc /etc/apt/keyrings/githubcli.gpg \
 && . /etc/os-release \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu ${VERSION_CODENAME} stable" \
      > /etc/apt/sources.list.d/docker.list \
 && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli.gpg] https://cli.github.com/packages stable main" \
      > /etc/apt/sources.list.d/github-cli.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends \
      docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin gh \
 && rm -rf /var/lib/apt/lists/*

# Node.js LTS from nodejs.org, verified against its SHASUMS256.txt.
RUN case "${TARGETARCH:-amd64}" in \
      amd64) arch=x64;   sum="${NODE_SHA256}" ;; \
      arm64) arch=arm64; sum="${NODE_SHA256_ARM64}" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && tarball="node-v${NODE_VERSION}-linux-${arch}.tar.xz" \
 && curl -fsSL -o "/tmp/${tarball}" "https://nodejs.org/dist/v${NODE_VERSION}/${tarball}" \
 && echo "${sum}  /tmp/${tarball}" | sha256sum -c - \
 && tar -xJf "/tmp/${tarball}" -C /usr/local --strip-components=1 --no-same-owner \
 && rm -f "/tmp/${tarball}" /usr/local/CHANGELOG.md /usr/local/LICENSE /usr/local/README.md \
 && node --version && npm --version && npx --version && corepack --version

# The job user. uid is fixed so cache leases written by one job are owned by
# the same uid in the next.
RUN useradd --create-home --uid "${RUNNER_UID}" --shell /bin/bash --groups sudo,docker runner \
 && echo 'runner ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/runner \
 && chmod 0440 /etc/sudoers.d/runner \
 && echo 'Defaults env_keep += "DEBIAN_FRONTEND"' > /etc/sudoers.d/env_keep \
 && chmod 0440 /etc/sudoers.d/env_keep \
 && mkdir -p /opt/hostedtoolcache /home/runner/_work /home/runner/.cache /lantern \
 && chown runner:runner /opt/hostedtoolcache /home/runner/_work /home/runner/.cache

# actions/runner, verified against the checksum published with the release.
WORKDIR /home/runner
RUN case "${TARGETARCH:-amd64}" in \
      amd64) arch=x64;   sum="${RUNNER_SHA256}" ;; \
      arm64) arch=arm64; sum="${RUNNER_SHA256_ARM64}" ;; \
      *) echo "unsupported architecture: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && tarball="actions-runner-linux-${arch}-${RUNNER_VERSION}.tar.gz" \
 && curl -fsSL -o "/tmp/${tarball}" "https://github.com/actions/runner/releases/download/v${RUNNER_VERSION}/${tarball}" \
 && echo "${sum}  /tmp/${tarball}" | sha256sum -c - \
 && tar -xzf "/tmp/${tarball}" -C /home/runner \
 && rm -f "/tmp/${tarball}" \
 && apt-get update \
 && ./bin/installdependencies.sh \
 && rm -rf /var/lib/apt/lists/* \
 && chown -R runner:runner /home/runner

COPY --chmod=0755 entrypoint.sh /usr/local/bin/lantern-entrypoint

# The executor mounts a cache lease or a per-job directory here. Declaring the
# volume keeps the inner data-root off overlayfs when nothing is mounted.
VOLUME /var/lib/docker

# The entrypoint starts as root (dockerd needs it) and drops to the runner user
# for run.sh. Signals arrive via `docker run --init`.
USER root
ENTRYPOINT ["/usr/local/bin/lantern-entrypoint"]
