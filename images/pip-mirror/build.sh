#!/usr/bin/env bash
# Builds the lantern-pip-mirror image (devpi-server pinned by
# DEVPI_SERVER_VERSION in the Dockerfile) and tags it lantern-pip-mirror:local.
# No official devpi-server image is published, unlike the npm mirror
# (verdaccio/verdaccio) and the Docker registry mirror (registry), which are
# pulled ready-made; this one is built the same way images/runner is.
set -Eeuo pipefail

readonly NAME=lantern-pip-mirror
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here

docker build --tag "$NAME:local" "$here"
echo "built $NAME:local $(docker image inspect --format '{{.Id}}' "$NAME:local")"
