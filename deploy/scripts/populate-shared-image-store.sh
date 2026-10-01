#!/usr/bin/env bash
# populate-shared-image-store.sh: (re)build the shared, read-only pool of
# pre-pulled base-image layers that internal/cache seeds every freshly
# created lease's docker/ data-root from (cache.sharedImages, ADR-019), so
# heavy multi-image repos with several concurrent leases don't store N
# independent copies of the same base layers.
#
# A real dockerd has to actually pull the images for their layers to exist
# on disk in dockerd's own on-disk format (verified by hand: there is no way
# to populate overlay2/image/containerd state any other way, e.g. a bare
# `docker save`/tar extraction does not reproduce it). This script therefore
# runs one, throwaway, inside a privileged container started from the same
# image (and so the same dockerd version) every job's inner dockerd runs
# from, with its data-root bind-mounted to a staging directory on the host.
# Only dockerd's overlay2/, image/ and containerd/ subtrees end up mattering
# to internal/cache's seeding step (between them they cover both of
# dockerd's on-disk layouts -- the classic overlay2 graphdriver, and
# containerd-snapshotter integration, which images/runner's actual dockerd
# [29.8.1] defaults to, where overlay2/ doesn't exist at all and everything
# lives under containerd/daemon/ instead); the rest of a data-root
# (containers/, network/, volumes/, ...) is per-instance runtime state
# nobody needs here.
#
# The live store is only ever replaced by renaming a fully-built staging
# directory over it, never written in place, so a lease being seeded
# concurrently (internal/cache) always sees either the complete previous
# store or the complete new one. There is a brief window, only while this
# script itself runs, where the live directory does not exist between the
# two renames; a lease created in that window simply seeds nothing for this
# one acquisition, exactly as if sharing were disabled (internal/cache fails
# closed on a missing store).
#
# Usage: populate-shared-image-store.sh DATA_DIR RUNNER_IMAGE MAX_BYTES DOCKER_BIN IMAGE...
set -Eeuo pipefail

log() { printf 'populate-shared-image-store: %s\n' "$*" >&2; }

data_dir=${1:?"usage: populate-shared-image-store.sh DATA_DIR RUNNER_IMAGE MAX_BYTES DOCKER_BIN IMAGE..."}
runner_image=${2:?"usage: populate-shared-image-store.sh DATA_DIR RUNNER_IMAGE MAX_BYTES DOCKER_BIN IMAGE..."}
max_bytes=${3:?"usage: populate-shared-image-store.sh DATA_DIR RUNNER_IMAGE MAX_BYTES DOCKER_BIN IMAGE..."}
docker_bin=${4:?"usage: populate-shared-image-store.sh DATA_DIR RUNNER_IMAGE MAX_BYTES DOCKER_BIN IMAGE..."}
shift 4
images=("$@")

if ((${#images[@]} == 0)); then
	log "cache.sharedImages.images is empty; nothing to populate"
	exit 0
fi
if [[ ! $max_bytes =~ ^[0-9]+$ ]]; then
	log "MAX_BYTES must be a non-negative integer, got '$max_bytes'"
	exit 64
fi

live=$data_dir/shared-image-store
staging=$data_dir/shared-image-store.new
previous=$data_dir/shared-image-store.prev

rm -rf "$staging"
mkdir -p "$staging"

# Runs inside the throwaway populate container as its own dockerd, pulls
# every configured image, then drops anything no longer referenced by a tag
# (dangling layers from a changed/removed entry) so the store doesn't grow
# unbounded as cache.sharedImages.images changes over time. Exits non-zero
# only when NOT ONE image could be pulled, so one bad reference never wipes
# out an otherwise-good populate run.
# shellcheck disable=SC2016 # interpreted by the nested `sh -c`, not here
inner_script='
set -u
dockerd --data-root=/var/lib/docker --host=unix:///var/run/docker.sock >/var/log/dockerd-populate.log 2>&1 &
dpid=$!
ready=0
for _ in $(seq 1 60); do
	docker info >/dev/null 2>&1 && { ready=1; break; }
	kill -0 "$dpid" 2>/dev/null || break
	sleep 1
done
if [ "$ready" != 1 ]; then
	echo "populate: dockerd did not start" >&2
	tail -n 40 /var/log/dockerd-populate.log >&2 || true
	exit 1
fi
ok=0
fail=0
for img in "$@"; do
	if docker pull "$img" >&2; then
		ok=$((ok + 1))
	else
		fail=$((fail + 1))
		echo "populate: failed to pull $img" >&2
	fi
done
docker image prune -af >/dev/null 2>&1 || true
kill -TERM "$dpid" 2>/dev/null || true
wait "$dpid" 2>/dev/null || true
echo "populate: pulled $ok image(s), $fail failed" >&2
[ "$ok" -gt 0 ]
'

if ! "$docker_bin" run --rm --privileged \
	--label dev.lantern.component=image-seed-populate \
	-v "$staging:/var/lib/docker" \
	--entrypoint /bin/sh \
	"$runner_image" -c "$inner_script" -- "${images[@]}"; then
	log "no configured image could be pulled; leaving the existing store untouched"
	rm -rf "$staging"
	exit 1
fi

used=$(du -sb --apparent-size -- "$staging" 2>/dev/null | cut -f1) || true
used=${used:-0}
if ((used > max_bytes)); then
	log "WARNING: the shared image store is $used bytes, over the cache.sharedImages.maxBytes cap of $max_bytes; trim cache.sharedImages.images"
fi

rm -rf "$previous"
if [[ -d $live ]]; then
	mv "$live" "$previous"
fi
mv "$staging" "$live"
rm -rf "$previous"

log "populated $live ($used bytes, cap $max_bytes)"
