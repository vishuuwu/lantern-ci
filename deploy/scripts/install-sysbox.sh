#!/usr/bin/env bash
# install-sysbox.sh: install the sysbox container runtime, which lets every
# Lantern job run its own dockerd WITHOUT --privileged.
#
# Usage: install-sysbox.sh [--allow-docker-restart] [--preseed-docker-network]
#                          [--dry-run] [--yes] [--verbose]
#
# Impact on the host, read this first:
#   The sysbox package registers "sysbox-runc" in /etc/docker/daemon.json and
#   signals dockerd (SIGHUP, harmless). If daemon.json does not yet contain
#   "bip" and "default-address-pools", the installer also adds them and
#   RESTARTS docker. Without live-restore, a docker restart stops every
#   running container on this host, including production services.
#
#   The sysbox package itself refuses to restart docker while ANY container
#   exists (running or stopped), whatever live-restore says, and then fails
#   half-configured. So when containers exist, this script always preseeds:
#   it writes docker's CURRENT bip and default address pools into
#   daemon.json first. Nothing changes for running containers, and the
#   sysbox installer then only needs a SIGHUP. (--preseed-docker-network
#   forces this even with no containers.)
#
#   With no containers at all, the sysbox installer restarts docker itself;
#   that needs live-restore or --allow-docker-restart.
#
# Packages exist for Debian/Ubuntu (amd64, arm64) only. On other distros the
# script explains the alternatives and exits 3; Lantern then falls back to
# privileged docker-in-docker (runner.runtime: auto), see docs/security.md.
#
# Pinned version and SHA-256 (override with SYSBOX_VERSION / SYSBOX_SHA256).

set -Eeuo pipefail
HERE="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck source=deploy/scripts/lib.sh
. "$HERE/lib.sh"
trap 'log_error "failed at line $LINENO: $BASH_COMMAND"' ERR

SYSBOX_VERSION="${SYSBOX_VERSION:-0.7.1}"
declare -A SYSBOX_SHA=(
	[0.7.1/amd64]=9d6d5484f980d0a17f86c492c1262015c2afb66280bdb97215b79fde6a0261c5
	[0.7.1/arm64]=04ca894ae0b53f0fa54eaacc173ce40363c9a95ea5450f773716a84ef650a69b
)
DAEMON_JSON="${DOCKER_DAEMON_JSON:-/etc/docker/daemon.json}"

allow_restart=0 preseed=0
while (($#)); do
	case "$1" in
	--allow-docker-restart) allow_restart=1 ;;
	--preseed-docker-network) preseed=1 ;;
	-n | --dry-run) LANTERN_DRY_RUN=1 ;;
	-y | --yes) LANTERN_ASSUME_YES=1 ;;
	-v | --verbose) LANTERN_VERBOSE=1 ;;
	-h | --help)
		sed -n '2,32p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*) die "unknown flag: $1" ;;
	esac
	shift
done

log_step "sysbox $SYSBOX_VERSION"

# allow_sysboxfs_fuse: Ubuntu's fusermount3 AppArmor profile (24.10 and
# later) only allows FUSE mounts under home dirs, /mnt, /media, /tmp and
# /run/user. sysbox-fs mounts /var/lib/sysboxfs/<container>, so without this
# every sysbox container fails with "fusermount3: mount failed: Permission
# denied". Extend the profile through its local include (idempotent) and
# reload it.
allow_sysboxfs_fuse() {
	local profile=/etc/apparmor.d/fusermount3 local_file=/etc/apparmor.d/local/fusermount3 cur
	[[ -r "$profile" ]] || return 0
	if ! grep -q 'include if exists <local/fusermount3>' "$profile"; then
		log_warn "$profile has no local include; if sysbox containers fail with 'fusermount3: Permission denied', allow mounts under /var/lib/sysboxfs in it"
		return 0
	fi
	cur="$(as_root --read cat "$local_file" 2>/dev/null || true)"
	if grep -q 'BEGIN lantern-sysbox' <<<"$cur"; then
		log_ok "AppArmor lets sysbox-fs mount under /var/lib/sysboxfs"
		return 0
	fi
	log_info "allowing sysbox-fs FUSE mounts under /var/lib/sysboxfs in the fusermount3 AppArmor profile"
	printf '%s\n%s\n' "$cur" '# BEGIN lantern-sysbox (managed by Lantern install-sysbox.sh)
# sysbox-fs mounts one FUSE filesystem per system container here.
mount fstype=fuse options=(nosuid,nodev) options in (ro,rw,noatime,dirsync,nodiratime,noexec,sync) -> /var/lib/sysboxfs/**/,
umount /var/lib/sysboxfs/**/,
# END lantern-sysbox' | sed '/./,$!d' | write_root_file "$local_file" 0644 root:root
	if [[ "$(cat /sys/module/apparmor/parameters/enabled 2>/dev/null)" == Y ]]; then
		as_root apparmor_parser -r "$profile"
	fi
	log_ok "AppArmor profile fusermount3 updated"
}

have docker || die "docker is not installed"
runtimes="$(docker_read info --format "$DOCKER_RUNTIMES_FMT" 2>/dev/null || true)"
if [[ " $runtimes " == *" sysbox-runc "* ]] && have sysbox-runc; then
	installed="$(sysbox-runc --version 2>/dev/null | awk '/version:/ { print $2; exit }')"
	log_ok "sysbox-runc ${installed:-?} is installed and registered with docker"
	[[ "$installed" == "$SYSBOX_VERSION" ]] || log_info "pinned version is $SYSBOX_VERSION; upgrading sysbox is a manual step (it restarts running sysbox containers)"
	allow_sysboxfs_fuse
	exit 0
fi

# ---- platform checks ----
arch="$(go_arch)"
like="$(os_like)"
if [[ " $like " != *" debian "* && " $like " != *" ubuntu "* ]]; then
	log_error "sysbox publishes packages only for Debian/Ubuntu (this is: $(os_pretty))."
	log_info "Options: build sysbox from source (github.com/nestybox/sysbox, docs/developers-guide/build.md),"
	log_info "or keep runner.runtime: auto, which falls back to privileged docker-in-docker (see docs/security.md)."
	exit 3
fi
[[ "$arch" == amd64 || "$arch" == arm64 ]] || die "no sysbox package for $arch"
version_ge "$(uname -r)" 5.12 || die "kernel $(uname -r) lacks ID-mapped mounts (need >= 5.12) and shiftfs is not supported here"
if have snap && snap list docker >/dev/null 2>&1; then
	die "docker is installed as a snap; sysbox requires the native docker package (apt)"
fi
sha="${SYSBOX_SHA256:-${SYSBOX_SHA[$SYSBOX_VERSION/$arch]:-}}"
[[ -n "$sha" ]] || die "no pinned checksum for sysbox $SYSBOX_VERSION/$arch; set SYSBOX_SHA256"

# ---- will docker be restarted? ----
live="$(docker_read info --format '{{.LiveRestoreEnabled}}' 2>/dev/null || echo unknown)"
cfg="$(as_root --read cat "$DAEMON_JSON" 2>/dev/null || echo '{}')"
have jq || pkg_install jq
jq -e . >/dev/null <<<"$cfg" || die "$DAEMON_JSON is not valid JSON; fix it first"
needs_restart=1
if jq -e 'has("bip") and has("default-address-pools")' >/dev/null <<<"$cfg"; then
	needs_restart=0
fi
nrun="$(docker_read ps -q 2>/dev/null | wc -l | tr -d ' ')"
nall="$(docker_read ps -aq 2>/dev/null | wc -l | tr -d ' ')"
if ((needs_restart && nall > 0 && !preseed)); then
	log_info "sysbox's own installer will not restart docker while containers exist ($nall here),"
	log_info "so docker's current network settings are pinned in $DAEMON_JSON instead: no restart needed"
	preseed=1
fi

if ((needs_restart && preseed)); then
	# A daemon.json key that is also a dockerd flag stops docker from
	# starting at all, so never preseed over command-line settings.
	if pgrep -a -x dockerd 2>/dev/null | grep -qE -- '--(bip|default-address-pool)'; then
		die "dockerd sets --bip/--default-address-pool on its command line; preseeding $DAEMON_JSON would conflict. Use live-restore instead"
	fi
	# Pin what docker already uses, so writing it changes nothing at runtime.
	bip="$(ip -o -4 addr show dev docker0 2>/dev/null | awk '{ print $4; exit }')"
	[[ -n "$bip" ]] || die "cannot read docker0's address to preseed bip"
	# Docker's built-in default pools (moby/libnetwork ipamutils).
	pools='[{"base":"172.17.0.0/16","size":16},{"base":"172.18.0.0/16","size":16},{"base":"172.19.0.0/16","size":16},{"base":"172.20.0.0/14","size":16},{"base":"172.24.0.0/14","size":16},{"base":"172.28.0.0/14","size":16},{"base":"192.168.0.0/16","size":20}]'
	new="$(jq --arg bip "$bip" --argjson pools "$pools" \
		'. + {bip: (.bip // $bip), "default-address-pools": (.["default-address-pools"] // $pools)}' <<<"$cfg")"
	log_info "preseeding $DAEMON_JSON with the current bip ($bip) and docker's default address pools"
	confirm "Write bip/default-address-pools to $DAEMON_JSON (no restart now; identical to current behaviour)?" || die "aborted"
	if as_root --read test -e "$DAEMON_JSON"; then
		as_root cp -a "$DAEMON_JSON" "$DAEMON_JSON.lantern-bak.$(date +%Y%m%d%H%M%S)"
	fi
	printf '%s\n' "$new" | write_root_file "$DAEMON_JSON" 0644 root:root
	needs_restart=0
fi

if ((needs_restart)); then
	log_warn "the sysbox installer will RESTART docker ($DAEMON_JSON lacks bip/default-address-pools)"
	if [[ "$live" == true ]]; then
		log_info "live-restore is enabled: the $nrun running containers keep running through the restart"
	elif ((allow_restart)); then
		log_warn "live-restore is OFF: all $nrun running containers on this host will be stopped by the restart"
		confirm "Proceed and accept stopping $nrun containers?" || die "aborted"
	else
		log_error "refusing: live-restore is off, so a docker restart would stop all $nrun running containers."
		log_info "Pick one:"
		log_info "  1. $HERE/enable-live-restore.sh   (reload only), then re-run this script"
		log_info "  2. re-run with --preseed-docker-network   (no restart needed)"
		log_info "  3. re-run with --allow-docker-restart     (accept the outage)"
		exit 2
	fi
fi

# ---- download, verify, install ----
deb="sysbox-ce_${SYSBOX_VERSION}.linux_${arch}.deb"
url="https://github.com/nestybox/sysbox/releases/download/v${SYSBOX_VERSION}/${deb}"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
if is_dry_run; then
	log_info "[dry-run] would download $url and verify sha256 $sha"
else
	log_info "downloading $url"
	curl -fsSL --retry 3 -o "$tmp/$deb" "$url"
	echo "$sha  $tmp/$deb" | sha256sum -c --quiet - || die "checksum mismatch for $deb; not installing"
	log_ok "sha256 verified"
	chmod 0644 "$tmp/$deb"
	chmod 0755 "$tmp"
fi
pkg_refresh
pkg_install jq
# A previous attempt may have left the package unpacked but not configured
# (its postinst refused to restart docker); finish configuring it instead.
status="$(dpkg-query -W -f='${Status}' sysbox-ce 2>/dev/null || true)"
if [[ "$status" == *half-configured* || "$status" == *unpacked* ]]; then
	log_info "sysbox-ce is $status from an earlier attempt; configuring it"
	as_root dpkg --configure sysbox-ce
else
	as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y "$tmp/$deb"
fi

allow_sysboxfs_fuse
if is_dry_run; then
	exit 0
fi
as_root systemctl is-active --quiet sysbox || die "sysbox.service is not active; see: systemctl status sysbox"
runtimes="$(docker_read info --format "$DOCKER_RUNTIMES_FMT")"
[[ " $runtimes " == *" sysbox-runc "* ]] || die "docker does not list sysbox-runc; check $DAEMON_JSON and 'systemctl reload docker'"
log_ok "sysbox $SYSBOX_VERSION installed; lanternd picks sysbox-runc on its next start (runner.runtime: auto)"
