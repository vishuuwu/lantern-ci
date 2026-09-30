#!/usr/bin/env bash
# prune-package-cache.sh: enforce a hard byte cap on a package mirror's blob
# cache by evicting the least-recently-accessed files first, until the
# directory is back under the cap.
#
# Neither Verdaccio nor devpi-server has a built-in hard byte-cap with LRU
# eviction (Verdaccio has no retention policy at all; devpi's own retention
# is about index history, not total bytes), so lantern-package-cache-prune
# .timer runs this once per packageCache.pruneInterval, once per mirror.
#
# Eviction is safe by construction: every evicted file is an upstream
# package artifact (an npm tarball or a PyPI wheel/sdist), never mirror
# metadata, and both tools re-fetch a missing artifact transparently on the
# next request that needs it (the same self-healing property as Lantern's
# Docker registry mirror). DIR must therefore point at exactly the blob
# subtree:
#   - npm/bun (Verdaccio): <dataDir>/npm-mirror/storage (the whole storage
#     dir is package tarballs + small per-package metadata JSON)
#   - pip (devpi): <dataDir>/pip-mirror/+files (content-addressed release
#     files ONLY; devpi's .sqlite index and node state live one level up
#     and must never be touched by this script)
#
# LRU is by atime, so the data dir must not be mounted noatime; under the
# Linux default (relatime) that is still a good-enough approximation. If it
# is noatime, eviction degrades to oldest-written-first, which is still safe
# (just a worse ordering), never incorrect.
#
# Usage: prune-package-cache.sh DIR MAX_BYTES
set -Eeuo pipefail

dir=${1:?"usage: prune-package-cache.sh DIR MAX_BYTES"}
max_bytes=${2:?"usage: prune-package-cache.sh DIR MAX_BYTES"}

log() { printf 'prune-package-cache: %s\n' "$*" >&2; }

if [[ ! $max_bytes =~ ^[0-9]+$ ]]; then
	log "MAX_BYTES must be a non-negative integer, got '$max_bytes'"
	exit 64
fi
if [[ ! -d $dir ]]; then
	log "$dir does not exist yet; nothing to prune"
	exit 0
fi

used=$(du -sb --apparent-size -- "$dir" 2>/dev/null | cut -f1)
used=${used:-0}
if ((used <= max_bytes)); then
	log "$dir is $used bytes, under the $max_bytes cap"
	exit 0
fi

freed=0
evicted=0
while IFS= read -r -d '' rec; do
	((used - freed <= max_bytes)) && break
	rest=${rec#* }   # "size path"
	size=${rest%% *} # leading integer
	path=${rest#* }
	if rm -f -- "$path" 2>/dev/null; then
		freed=$((freed + size))
		evicted=$((evicted + 1))
	fi
done < <(find "$dir" -type f -printf '%A@ %s %p\0' | sort -z -n)

# Prune directories left empty by the file eviction above (best effort; a
# concurrent writer re-populating one is not an error).
find "$dir" -mindepth 1 -type d -empty -delete 2>/dev/null || true

log "evicted $evicted file(s), freed $freed bytes from $dir (was $used, cap $max_bytes)"
