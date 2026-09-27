#!/usr/bin/env bash
# provision-volume.sh: give Lantern's data dir its own XFS filesystem with
# project quotas, so per-job disk quotas work and CI can never fill /.
#
# Usage:
#   provision-volume.sh SIZE [flags]          sparse image file, loop-mounted
#   provision-volume.sh --device /dev/X [flags]  dedicated block device (formatted!)
#
# Flags:
#   --mount DIR           mount point (default: dataDir from lantern.yaml)
#   --image PATH          image file (default: $LANTERN_VOLUME_IMAGE_DIR/lantern-data.img)
#   --owner USER:GROUP    owner of the mounted root (default: lantern:lantern)
#   --preallocate         allocate the image up front instead of sparse
#   --allow-overcommit    allow a sparse image larger than the free space
#   --dry-run, --yes, --verbose
#
# SIZE uses Kubernetes units: 200Gi = 200 x 2^30 bytes, 200G = 200 x 10^9.
#
# Idempotent: re-running on a provisioned host only verifies it. It refuses to
# touch a non-empty mount point, a mounted device or a device that already
# holds a filesystem or partition table. The mount is a systemd .mount unit
# (no fstab edits); lanternd.service has RequiresMountsFor= on the data dir,
# so the daemon never starts on the bare root filesystem.

set -Eeuo pipefail
HERE="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck source=deploy/scripts/lib.sh
. "$HERE/lib.sh"
# shellcheck source=deploy/scripts/render.sh
. "$HERE/render.sh"
trap 'log_error "failed at line $LINENO: $BASH_COMMAND"' ERR

readonly FS_LABEL=lantern-data

usage() { sed -n '2,24p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; }

size="" device="" mount="" image="" owner="" prealloc=0 overcommit=0
while (($#)); do
	case "$1" in
	--device) device="${2:?--device needs a path}"; shift ;;
	--mount) mount="${2:?}"; shift ;;
	--image) image="${2:?}"; shift ;;
	--owner) owner="${2:?}"; shift ;;
	--preallocate) prealloc=1 ;;
	--allow-overcommit) overcommit=1 ;;
	-n | --dry-run) LANTERN_DRY_RUN=1 ;;
	-y | --yes) LANTERN_ASSUME_YES=1 ;;
	-v | --verbose) LANTERN_VERBOSE=1 ;;
	-h | --help) usage; exit 0 ;;
	-*) die "unknown flag: $1" ;;
	*) [[ -z "$size" ]] || die "unexpected argument: $1"; size="$1" ;;
	esac
	shift
done
lantern_load_settings
: "${LANTERN_ROOT:=$(cd "$HERE/../.." && pwd)}"
if [[ -z "$mount" ]]; then
	resolve_config 2>/dev/null
	mount="${RV[DATA_DIR]}"
fi
: "${owner:=$LANTERN_USER:$LANTERN_GROUP}"
: "${image:=$LANTERN_VOLUME_IMAGE_DIR/lantern-data.img}"
[[ "$mount" == /* ]] || die "--mount must be an absolute path"
[[ -n "$size" || -n "$device" ]] || {
	usage >&2
	exit 64
}

unit="$(systemd-escape -p --suffix=mount "$mount")"
unit_file="$LANTERN_UNIT_DIR/$unit"

# is_ours DEV_OR_FILE: holds an XFS filesystem labelled by us.
is_ours() {
	[[ "$(as_root --read blkid -p -o value -s TYPE "$1" 2>/dev/null || true)" == xfs &&
		"$(as_root --read blkid -p -o value -s LABEL "$1" 2>/dev/null || true)" == "$FS_LABEL" ]]
}

verify_mounted() {
	local fstype opts
	read -r fstype opts < <(findmnt -n -o FSTYPE,OPTIONS --mountpoint "$mount" 2>/dev/null) || return 1
	[[ "$fstype" == xfs && ",$opts," =~ ,(prjquota|pquota), ]] ||
		die "$mount is mounted as $fstype ($opts), not XFS with prjquota; refusing to change it"
	return 0
}

finish() {
	as_root chown "$owner" "$mount"
	as_root chmod 0750 "$mount"
	log_ok "$mount: $(findmnt -n -o SOURCE,FSTYPE,SIZE,OPTIONS --mountpoint "$mount" 2>/dev/null || echo mounted)"
	log_info "project quota state: $(as_root --read xfs_quota -x -c 'state -p' "$mount" 2>/dev/null | grep -m1 -i 'enforcement' | xargs || echo unknown)"
}

log_step "XFS data volume for $mount"

# 1. Already provisioned?
if findmnt -n --mountpoint "$mount" >/dev/null 2>&1; then
	verify_mounted
	log_ok "$mount is already an XFS mount with project quotas"
	if [[ -f "$unit_file" ]] && ! systemctl is-enabled --quiet "$unit" 2>/dev/null; then
		as_root systemctl enable "$unit"
	fi
	is_dry_run || finish
	exit 0
fi
if [[ -f "$unit_file" ]]; then
	log_info "$unit exists but is not mounted; starting it"
	as_root systemctl daemon-reload
	as_root systemctl enable --now "$unit"
	if is_dry_run || verify_mounted; then
		is_dry_run || finish
		exit 0
	fi
	die "$unit did not mount; see: systemctl status $unit"
fi

# 2. Never mount over existing data.
if as_root --read test -e "$mount"; then
	as_root --read test -d "$mount" || die "$mount exists and is not a directory"
	if [[ -n "$(as_root --read find "$mount" -mindepth 1 -maxdepth 1 -print -quit 2>/dev/null || true)" ]]; then
		die "$mount is not empty; refusing to mount over it. Move its contents away (or stop and 'uninstall --purge' an old install) and retry"
	fi
fi

if ! have mkfs.xfs || ! have xfs_quota; then
	log_info "installing xfsprogs"
	pkg_install xfsprogs
fi

render_unit() {
	RV[WHAT]="$1" RV[OPTIONS]="$2" RV[EXTRA_UNIT]="$3" RV[WHERE]="$mount"
	: "${RV[LIBDIR]:=$LANTERN_LIBDIR}"
	local content
	content="$(render_template "$HERE/../systemd/data.mount.tmpl")"
	write_root_file "$unit_file" 0644 root:root <<<"$content"
}

if [[ -n "$device" ]]; then
	# 3a. Dedicated block device.
	[[ -b "$device" ]] || die "$device is not a block device"
	if [[ -n "$(lsblk -nro MOUNTPOINT "$device" 2>/dev/null | grep -v '^$' || true)" ]]; then
		die "$device (or a partition on it) is mounted; refusing"
	fi
	if is_ours "$device"; then
		log_ok "$device already holds a $FS_LABEL XFS filesystem; reusing it"
	else
		sig="$(as_root --read blkid -p -o export "$device" 2>/dev/null | grep -E '^(TYPE|PTTYPE)=' | tr '\n' ' ' || true)"
		if [[ -n "$sig" ]]; then
			die "$device already contains data ($sig); refusing to format it. If you are certain: wipefs -a $device"
		fi
		[[ -n "$size" ]] && log_info "SIZE is ignored with --device; the whole device is used"
		confirm "Format $device ($(lsblk -dnro SIZE "$device" 2>/dev/null || echo '?')) as XFS? Everything on it is lost" || die "aborted"
		as_root mkfs.xfs -q -L "$FS_LABEL" "$device"
	fi
	uuid="$(as_root --read blkid -p -o value -s UUID "$device" 2>/dev/null || true)"
	what="${uuid:+/dev/disk/by-uuid/$uuid}"
	: "${what:=$device}"
	# nofail: a missing disk must not block boot; lanternd then refuses to
	# start (RequiresMountsFor) instead of writing to the root filesystem.
	render_unit "$what" "prjquota,noatime,nofail" "# block device $device"
else
	# 3b. Image file on an existing filesystem, loop-mounted.
	bytes="$(to_bytes "$size")" || die "invalid SIZE '$size' (examples: 200Gi, 500G)"
	((bytes >= 1024 ** 3)) || die "SIZE must be at least 1Gi"
	((bytes >= 50 * 1024 ** 3)) || log_warn "$(human_bytes "$bytes") is small for CI (each default job may use up to 25Gi)"
	imgdir="$(dirname "$image")"
	if as_root --read test -e "$image"; then
		is_ours "$image" || die "$image exists and is not a $FS_LABEL XFS image; refusing"
		log_ok "$image exists; reusing it"
	else
		base="$imgdir"
		while [[ ! -e "$base" && "$base" != / ]]; do base="$(dirname "$base")"; done
		avail="$(df -B1 --output=avail "$base" | tail -1 | tr -d ' ')"
		host_fs="$(findmnt -n -o TARGET -T "$base")"
		if ((bytes > avail)); then
			msg="$(human_bytes "$bytes") image but only $(human_bytes "$avail") free on $host_fs"
			((overcommit)) || die "$msg. A sparse image that outgrows its filesystem fills $host_fs, which is what this volume exists to prevent. Use a smaller SIZE, --device, or --allow-overcommit"
			log_warn "$msg (--allow-overcommit)"
		elif ((bytes > avail * 9 / 10)); then
			log_warn "the image may grow to $(human_bytes "$bytes"), leaving under 10% free on $host_fs"
		fi
		confirm "Create a $(human_bytes "$bytes") XFS image at $image and mount it on $mount?" || die "aborted"
		as_root install -d -m 0700 -o root -g root "$imgdir"
		if ((prealloc)); then
			as_root fallocate -l "$bytes" "$image"
		else
			as_root truncate -s "$bytes" "$image"
		fi
		as_root chmod 0600 "$image"
		as_root mkfs.xfs -q -L "$FS_LABEL" "$image"
	fi
	render_unit "$image" "loop,prjquota,noatime" "RequiresMountsFor=$imgdir"
fi

# 4. Mount it.
as_root install -d -m 0750 "$mount"
as_root systemctl daemon-reload
as_root systemctl enable --now "$unit"
if is_dry_run; then
	log_ok "[dry-run] would mount $mount via $unit"
	exit 0
fi
verify_mounted || die "$unit started but $mount is not mounted; see: systemctl status $unit"
finish
