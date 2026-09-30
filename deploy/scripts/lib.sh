# shellcheck shell=bash
# Shared helpers for lantern.sh and deploy/scripts/*. Source it; don't run it.
#
# Conventions every caller relies on:
#   - LANTERN_DRY_RUN=1   mutating commands are printed, never executed.
#   - LANTERN_ASSUME_YES=1 confirmations are answered "yes".
#   - as_root is the only path to privilege. It prints every mutating command
#     before running it and uses sudo only when we are not already root.
#   - Output goes to stderr so stdout stays clean for data (e.g. --json).

if [[ -n "${_LANTERN_LIB_LOADED:-}" ]]; then
	return 0
fi
_LANTERN_LIB_LOADED=1

LANTERN_DRY_RUN="${LANTERN_DRY_RUN:-0}"
LANTERN_ASSUME_YES="${LANTERN_ASSUME_YES:-0}"
LANTERN_VERBOSE="${LANTERN_VERBOSE:-0}"

# ---------- output ----------

_lantern_init_colors() {
	C_RESET="" C_BOLD="" C_DIM="" C_RED="" C_GREEN="" C_YELLOW="" C_BLUE=""
	# https://no-color.org: any non-empty NO_COLOR disables colour.
	if [[ -z "${NO_COLOR:-}" && -t 2 && "${TERM:-dumb}" != "dumb" ]]; then
		C_RESET=$'\033[0m' C_BOLD=$'\033[1m' C_DIM=$'\033[2m'
		C_RED=$'\033[31m' C_GREEN=$'\033[32m' C_YELLOW=$'\033[33m' C_BLUE=$'\033[34m'
	fi
}
_lantern_init_colors

log_step() { printf '%s==>%s %s%s%s\n' "$C_BLUE$C_BOLD" "$C_RESET" "$C_BOLD" "$*" "$C_RESET" >&2; }
log_info() { printf '    %s\n' "$*" >&2; }
log_ok() { printf '%s  ok%s %s\n' "$C_GREEN" "$C_RESET" "$*" >&2; }
log_warn() { printf '%swarn%s %s\n' "$C_YELLOW$C_BOLD" "$C_RESET" "$*" >&2; }
log_error() { printf '%serror%s %s\n' "$C_RED$C_BOLD" "$C_RESET" "$*" >&2; }
log_debug() { [[ "$LANTERN_VERBOSE" == 1 ]] && printf '%s  .. %s%s\n' "$C_DIM" "$*" "$C_RESET" >&2 || true; }
# die exits 1. Inside a command substitution it exits 125 instead, so the
# caller's ERR trap can tell "already reported" from a real failure.
die() {
	log_error "$*"
	if ((BASH_SUBSHELL > 0)); then exit 125; fi
	exit 1
}

# quote_cmd prints a command line the way a shell would need to read it.
quote_cmd() {
	local out="" a
	for a in "$@"; do
		out+="$(printf '%q' "$a") "
	done
	printf '%s' "${out% }"
}

is_dry_run() { [[ "$LANTERN_DRY_RUN" == 1 ]]; }
# LANTERN_NO_ESCALATE=1 forbids sudo even for reads (doctor is read-only and
# must never prompt).
no_escalate() { is_dry_run || [[ "${LANTERN_NO_ESCALATE:-0}" == 1 ]]; }
is_root() { [[ "${EUID:-$(id -u)}" -eq 0 ]]; }
have() { command -v "$1" >/dev/null 2>&1; }

# ---------- privilege ----------

# as_root [--read] CMD...
#   Mutating (default): prints the command, skips it under --dry-run, and runs
#   it as root (sudo only when not root).
#   --read: a read-only query that may need root. It runs even under --dry-run,
#   but never escalates while dry-running (so a dry run cannot prompt for a
#   password); it is not echoed unless LANTERN_VERBOSE=1.
as_root() {
	local read_only=0
	if [[ "${1:-}" == "--read" ]]; then
		read_only=1
		shift
	fi
	if ((read_only)); then
		log_debug "read: $(quote_cmd "$@")"
		if is_root || no_escalate; then
			"$@"
		else
			_sudo "$@"
		fi
		return
	fi
	if is_dry_run; then
		printf '%s[dry-run]%s %s\n' "$C_YELLOW" "$C_RESET" "$(quote_cmd "$@")" >&2
		return 0
	fi
	printf '%s[root]%s %s\n' "$C_DIM" "$C_RESET" "$(quote_cmd "$@")" >&2
	if is_root; then
		"$@"
	else
		_sudo "$@"
	fi
}

_sudo() {
	have sudo || die "this step needs root and sudo is not installed; re-run as root"
	sudo -- "$@"
}

# run CMD...: an unprivileged command that changes something (build, tar...).
# Printed first; skipped under --dry-run.
run() {
	if is_dry_run; then
		printf '%s[dry-run]%s %s\n' "$C_YELLOW" "$C_RESET" "$(quote_cmd "$@")" >&2
		return 0
	fi
	printf '%s+%s %s\n' "$C_DIM" "$C_RESET" "$(quote_cmd "$@")" >&2
	"$@"
}

# as_root_sh SCRIPT [ARGS...]: run a small shell snippet as root. The snippet
# is shown verbatim; arguments are passed positionally (never interpolated).
as_root_sh() {
	local script="$1"
	shift
	as_root bash -Eeuo pipefail -c "$script" lantern-sh "$@"
}

# ---------- confirmation ----------

# confirm "question": returns 0 on yes. Non-interactive runs need --yes.
confirm() {
	local q="$1" reply
	if [[ "$LANTERN_ASSUME_YES" == 1 ]]; then
		log_info "$q -> yes (--yes)"
		return 0
	fi
	if is_dry_run; then
		log_info "$q -> assumed yes (--dry-run)"
		return 0
	fi
	[[ -t 0 ]] || die "$q: refusing to guess in a non-interactive shell; pass --yes to confirm"
	read -r -p "$q [y/N] " reply
	[[ "$reply" == [yY] || "$reply" == [yY][eE][sS] ]]
}

# ---------- files ----------

# write_root_file DEST MODE OWNER:GROUP < content
# Installs content atomically (temp file + rename in the same directory).
# Sets WRITE_CHANGED=1 when the file was created or changed, 0 when it was
# already identical, so callers can decide whether a daemon-reload is needed.
# shellcheck disable=SC2034 # read by callers
WRITE_CHANGED=0
write_root_file() {
	local dest="$1" mode="$2" owner="${3:-root:root}" tmp
	WRITE_CHANGED=0
	tmp="$(mktemp "${TMPDIR:-/tmp}/lantern-write.XXXXXX")"
	cat >"$tmp"
	if as_root --read test -f "$dest" 2>/dev/null && as_root --read cmp -s "$tmp" "$dest" 2>/dev/null; then
		log_debug "unchanged: $dest"
		rm -f "$tmp"
		return 0
	fi
	# shellcheck disable=SC2034 # read by callers
	WRITE_CHANGED=1
	if is_dry_run; then
		printf '%s[dry-run]%s write %s (mode %s, owner %s, %s bytes)\n' \
			"$C_YELLOW" "$C_RESET" "$dest" "$mode" "$owner" "$(wc -c <"$tmp" | tr -d ' ')" >&2
		if [[ "$LANTERN_VERBOSE" == 1 ]]; then
			sed 's/^/      | /' "$tmp" >&2
		fi
		rm -f "$tmp"
		return 0
	fi
	# install(1) reads the temp file, so it must be readable by root even
	# under a restrictive umask; it is removed right after.
	chmod 0644 "$tmp"
	if ! as_root install -D -m "$mode" -o "${owner%%:*}" -g "${owner##*:}" "$tmp" "$dest.lantern-new" ||
		! as_root mv -f "$dest.lantern-new" "$dest"; then
		rm -f "$tmp"
		die "failed to write $dest"
	fi
	rm -f "$tmp"
}

# safe_rm_rf PATH: rm -rf as root with guards against catastrophic paths.
safe_rm_rf() {
	local p="${1%/}"
	case "$p" in
	"" | / | /bin | /boot | /dev | /etc | /home | /lib | /lib64 | /opt | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /usr/* | /var | /var/lib | /var/log)
		[[ "$p" == /usr/local/lib/* ]] || die "refusing to delete '$1'"
		;;
	/*) ;;
	*) die "refusing to delete relative path '$1'" ;;
	esac
	as_root rm -rf --one-file-system -- "$p"
}

# ---------- units and versions ----------

# to_bytes "10Gi" -> 10737418240. Accepts plain bytes, Kubernetes binary
# suffixes (Ki Mi Gi Ti), decimal suffixes (K M G T, k8s semantics) and a
# trailing "B". Prints nothing and returns 1 on garbage.
to_bytes() {
	local v="${1// /}" num suf mult
	v="${v%B}"
	[[ "$v" =~ ^([0-9]+)(\.[0-9]+)?([KMGTP]i?|k)?$ ]] || return 1
	num="${BASH_REMATCH[1]}${BASH_REMATCH[2]}"
	suf="${BASH_REMATCH[3]}"
	case "$suf" in
	"") mult=1 ;;
	k | K) mult=1000 ;;
	M) mult=1000000 ;;
	G) mult=1000000000 ;;
	T) mult=1000000000000 ;;
	P) mult=1000000000000000 ;;
	Ki) mult=1024 ;;
	Mi) mult=$((1024 ** 2)) ;;
	Gi) mult=$((1024 ** 3)) ;;
	Ti) mult=$((1024 ** 4)) ;;
	Pi) mult=$((1024 ** 5)) ;;
	esac
	awk -v n="$num" -v m="$mult" 'BEGIN { printf "%.0f\n", n * m }'
}

# to_seconds "15m" / "1h30m" / "90s" -> whole seconds, for systemd timer
# fields (which always accept a bare integer as seconds, avoiding any
# ambiguity in re-parsing a Go time.Duration string). Prints nothing and
# returns 1 on garbage.
to_seconds() {
	local v="$1" total=0 num unit
	[[ -n "$v" ]] || return 1
	while [[ "$v" =~ ^([0-9]+)(h|m|s)(.*)$ ]]; do
		num="${BASH_REMATCH[1]}"
		unit="${BASH_REMATCH[2]}"
		v="${BASH_REMATCH[3]}"
		case "$unit" in
		h) total=$((total + num * 3600)) ;;
		m) total=$((total + num * 60)) ;;
		s) total=$((total + num)) ;;
		esac
	done
	[[ -z "$v" ]] || return 1
	((total > 0)) || return 1
	echo "$total"
}

# human_bytes 10737418240 -> 10.0Gi
human_bytes() {
	awk -v b="$1" 'BEGIN {
		split("B Ki Mi Gi Ti Pi", u, " "); i = 1
		while (b >= 1024 && i < 6) { b /= 1024; i++ }
		if (i == 1) printf "%dB\n", b; else printf "%.1f%s\n", b, u[i]
	}'
}

# systemd_bytes N: a systemd-friendly size (systemd suffixes are base 1024).
systemd_bytes() {
	local b="$1"
	if ((b % (1024 ** 3) == 0)); then
		echo "$((b / 1024 ** 3))G"
	elif ((b % (1024 ** 2) == 0)); then
		echo "$((b / 1024 ** 2))M"
	else
		echo "$b"
	fi
}

# version_ge A B: true when A >= B (dotted versions, suffixes ignored).
version_ge() {
	local a="${1%%[-+~ ]*}" b="${2%%[-+~ ]*}"
	[[ "$(printf '%s\n%s\n' "$b" "$a" | sort -V | head -n1)" == "$b" ]]
}

systemd_version() {
	systemctl --version 2>/dev/null | awk 'NR == 1 { print $2; exit }' | grep -Eo '^[0-9]+' || echo 0
}

# ---------- host facts ----------

os_id() {
	# shellcheck disable=SC1091
	(. /etc/os-release 2>/dev/null && echo "${ID:-unknown}") || echo unknown
}
os_like() {
	# shellcheck disable=SC1091
	(. /etc/os-release 2>/dev/null && echo "${ID:-} ${ID_LIKE:-}") || echo unknown
}
os_pretty() {
	# shellcheck disable=SC1091
	(. /etc/os-release 2>/dev/null && echo "${PRETTY_NAME:-${ID:-unknown}}") || uname -s
}

# go_arch maps uname -m to Go/Debian architecture names.
go_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	armv7l) echo arm ;;
	ppc64le) echo ppc64le ;;
	s390x) echo s390x ;;
	*) uname -m ;;
	esac
}

# pkg_refresh: refresh apt package lists once per run. A broken third-party
# repository (for example a PPA with no release for this Ubuntu version) makes
# `apt-get update` exit non-zero even though the distro lists refreshed fine,
# so that is a warning, not a failure; a missing package still fails later.
LANTERN_PKG_REFRESHED=0
pkg_refresh() {
	have apt-get || return 0
	[[ "$LANTERN_PKG_REFRESHED" == 1 ]] && return 0
	LANTERN_PKG_REFRESHED=1
	if ! as_root apt-get update -qq; then
		log_warn "apt-get update reported errors (see the E: lines above); continuing with the package lists that did refresh"
		log_info "a repository listed in /etc/apt/sources.list.d is broken for this release; fix or disable it when convenient"
	fi
}

# pkg_install PKG...: install distro packages (Debian/Ubuntu, Fedora/RHEL,
# SUSE, Arch). Package names are passed through unchanged.
pkg_install() {
	local like
	like="$(os_like)"
	if have apt-get; then
		pkg_refresh
		as_root env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@"
	elif have dnf; then
		as_root dnf install -y "$@"
	elif have yum; then
		as_root yum install -y "$@"
	elif have zypper; then
		as_root zypper --non-interactive install "$@"
	elif have pacman; then
		as_root pacman -S --noconfirm --needed "$@"
	else
		die "don't know how to install packages on this distro ($like); install manually: $*"
	fi
}

nologin_shell() {
	local s
	for s in /usr/sbin/nologin /sbin/nologin /usr/bin/nologin; do
		[[ -x "$s" ]] && {
			echo "$s"
			return
		}
	done
	echo /bin/false
}

# Go template listing docker's registered runtimes, space separated.
# shellcheck disable=SC2016 # a docker template, not shell
DOCKER_RUNTIMES_FMT='{{range $k, $v := .Runtimes}}{{$k}} {{end}}'
export DOCKER_RUNTIMES_FMT

# docker_ok: can this process talk to dockerd without escalating?
docker_ok() { have docker && docker info >/dev/null 2>&1; }

# docker_cmd: a mutating docker command; root only when our user cannot
# reach the socket.
docker_cmd() {
	if ! is_root && docker_ok; then
		run docker "$@"
	else
		as_root docker "$@"
	fi
}
# docker_read: a read-only docker query (runs under --dry-run too).
docker_read() {
	if docker_ok; then
		docker "$@"
	else
		as_root --read docker "$@"
	fi
}

# ---------- env file ----------

# load_env_file FILE: KEY=VALUE lines for LANTERN_* script settings. The file
# is parsed, never sourced, so it cannot execute code. Variables already set
# in the environment win over the file.
load_env_file() {
	local file="$1" line key val
	[[ -r "$file" ]] || return 0
	while IFS= read -r line || [[ -n "$line" ]]; do
		line="${line#"${line%%[![:space:]]*}"}"
		[[ -z "$line" || "$line" == \#* ]] && continue
		line="${line#export }"
		if [[ ! "$line" =~ ^(LANTERN_[A-Z0-9_]+)=(.*)$ ]]; then
			log_warn "$file: ignoring line: $line"
			continue
		fi
		key="${BASH_REMATCH[1]}"
		val="${BASH_REMATCH[2]}"
		val="${val%"${val##*[![:space:]]}"}"
		if [[ "$val" =~ ^\"(.*)\"$ || "$val" =~ ^\'(.*)\'$ ]]; then
			val="${BASH_REMATCH[1]}"
		fi
		if [[ -z "${!key+x}" ]]; then
			printf -v "$key" '%s' "$val"
			export "${key?}"
		fi
	done <"$file"
}

# lantern_defaults: script-level settings (see deploy/lantern.env.example).
lantern_defaults() {
	: "${LANTERN_ETC_DIR:=/etc/lantern}"
	: "${LANTERN_CONFIG:=$LANTERN_ETC_DIR/lantern.yaml}"
	: "${LANTERN_BINDIR:=/usr/local/bin}"
	: "${LANTERN_LIBDIR:=/usr/local/lib/lantern}"
	: "${LANTERN_SBIN_LINK:=/usr/local/sbin/lantern}"
	: "${LANTERN_UNIT_DIR:=/etc/systemd/system}"
	: "${LANTERN_TMPFILES_DIR:=/etc/tmpfiles.d}"
	: "${LANTERN_USER:=lantern}"
	: "${LANTERN_GROUP:=lantern}"
	: "${LANTERN_DOCKER_GROUP:=docker}"
	: "${LANTERN_SERVICE_TYPE:=exec}"
	: "${LANTERN_DAEMON_MEMORY_MAX:=1G}"
	# CAP_SYS_RESOURCE lets the daemon write memory.high/memory.max on its
	# own slice's cgroup (ADR-013); ReadWritePaths carves out only that one
	# directory from ProtectControlGroups's blanket read-only mount.
	: "${LANTERN_DAEMON_CAPS:=CAP_CHOWN CAP_DAC_OVERRIDE CAP_DAC_READ_SEARCH CAP_FOWNER CAP_SYS_ADMIN CAP_SYS_RESOURCE}"
	: "${LANTERN_SLICE_TASKS_MAX:=65536}"
	: "${LANTERN_OOMD_PRESSURE_LIMIT:=60%}"
	: "${LANTERN_RUNNER_IMAGE:=lantern-runner:local}"
	: "${LANTERN_NETWORK_BRIDGE:=lantern0}"
	: "${LANTERN_NETWORK_SUBNET:=}"
	: "${LANTERN_MIRROR_NAME:=lantern-mirror}"
	: "${LANTERN_MIRROR_IMAGE:=docker.io/library/registry:2.8.3}"
	: "${LANTERN_MIRROR_UPSTREAM:=https://registry-1.docker.io}"
	# npm/bun pull-through cache (Verdaccio, pulled ready-made like the
	# Docker registry mirror above) and pip pull-through cache (devpi-server;
	# no official image is published, so it is built locally, see
	# images/pip-mirror). Both are pass-through + cache only, no publishing.
	: "${LANTERN_NPM_MIRROR_NAME:=lantern-npm-mirror}"
	: "${LANTERN_NPM_MIRROR_IMAGE:=docker.io/verdaccio/verdaccio:5.33.0}"
	: "${LANTERN_PIP_MIRROR_NAME:=lantern-pip-mirror}"
	: "${LANTERN_PIP_MIRROR_IMAGE:=lantern-pip-mirror:local}"
	: "${LANTERN_VOLUME_IMAGE_DIR:=/var/lib/lantern-images}"
	: "${LANTERN_HEALTH_TIMEOUT:=60}"
	: "${LANTERN_DRAIN_TIMEOUT:=3600}"
	: "${LANTERN_STOP_GRACE:=30}"
	: "${LANTERN_FW_ALLOW_TCP_PORTS:=}"
	: "${LANTERN_FW_ALLOW_CIDRS:=}"
	: "${LANTERN_FW_ISOLATE_JOBS:=1}"
	# Locally administered MACs pinned on each mirror so the job-isolation
	# rules can allow exactly those peers on the bridge.
	: "${LANTERN_MIRROR_MAC:=02:6c:61:6e:74:01}"
	: "${LANTERN_NPM_MIRROR_MAC:=02:6c:61:6e:74:02}"
	: "${LANTERN_PIP_MIRROR_MAC:=02:6c:61:6e:74:03}"
	: "${LANTERN_PACKAGE_CACHE_PRUNE_UNIT:=lantern-package-cache-prune}"
	export LANTERN_ETC_DIR LANTERN_CONFIG LANTERN_BINDIR LANTERN_LIBDIR LANTERN_SBIN_LINK \
		LANTERN_UNIT_DIR LANTERN_TMPFILES_DIR LANTERN_USER LANTERN_GROUP LANTERN_DOCKER_GROUP \
		LANTERN_SERVICE_TYPE LANTERN_DAEMON_MEMORY_MAX LANTERN_DAEMON_CAPS LANTERN_SLICE_TASKS_MAX \
		LANTERN_OOMD_PRESSURE_LIMIT LANTERN_RUNNER_IMAGE LANTERN_NETWORK_BRIDGE LANTERN_NETWORK_SUBNET \
		LANTERN_MIRROR_NAME LANTERN_MIRROR_IMAGE LANTERN_MIRROR_UPSTREAM \
		LANTERN_NPM_MIRROR_NAME LANTERN_NPM_MIRROR_IMAGE LANTERN_PIP_MIRROR_NAME LANTERN_PIP_MIRROR_IMAGE \
		LANTERN_VOLUME_IMAGE_DIR LANTERN_HEALTH_TIMEOUT LANTERN_DRAIN_TIMEOUT LANTERN_STOP_GRACE \
		LANTERN_FW_ALLOW_TCP_PORTS LANTERN_FW_ALLOW_CIDRS LANTERN_FW_ISOLATE_JOBS LANTERN_MIRROR_MAC \
		LANTERN_NPM_MIRROR_MAC LANTERN_PIP_MIRROR_MAC LANTERN_PACKAGE_CACHE_PRUNE_UNIT
}

# lantern_load_settings: env file (if any) then defaults.
lantern_load_settings() {
	load_env_file "${LANTERN_ENV_FILE:-/etc/lantern/lantern.env}"
	lantern_defaults
}
