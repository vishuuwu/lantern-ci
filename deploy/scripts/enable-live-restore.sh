#!/usr/bin/env bash
# enable-live-restore.sh: turn on docker's live-restore, so later docker
# restarts (sysbox install, docker upgrades, daemon.json changes) keep running
# containers alive instead of stopping them all.
#
# Usage: enable-live-restore.sh [--restart] [--dry-run] [--yes] [--verbose]
#
# How it is applied:
#   live-restore is one of the few daemon.json options dockerd re-reads on
#   SIGHUP, so this script merges "live-restore": true into daemon.json and
#   RELOADS docker (systemctl reload docker). A reload does not stop, restart
#   or pause any container.
#
#   Only if the reload does not take effect (very old docker, or dockerd
#   started with a conflicting --live-restore=false flag) is one docker
#   restart needed. That single restart still stops every running container,
#   because live-restore is not active yet at that moment. This script only
#   performs it with --restart, after asking; otherwise it tells you and stops.
#
# Not compatible with swarm mode.

set -Eeuo pipefail
HERE="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck source=deploy/scripts/lib.sh
. "$HERE/lib.sh"
trap 'log_error "failed at line $LINENO: $BASH_COMMAND"' ERR

DAEMON_JSON="${DOCKER_DAEMON_JSON:-/etc/docker/daemon.json}"
do_restart=0
while (($#)); do
	case "$1" in
	--restart) do_restart=1 ;;
	-n | --dry-run) LANTERN_DRY_RUN=1 ;;
	-y | --yes) LANTERN_ASSUME_YES=1 ;;
	-v | --verbose) LANTERN_VERBOSE=1 ;;
	-h | --help)
		sed -n '2,21p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
		exit 0
		;;
	*) die "unknown flag: $1" ;;
	esac
	shift
done

live_restore() { docker_read info --format '{{.LiveRestoreEnabled}}' 2>/dev/null || echo unknown; }

log_step "docker live-restore"
have docker || die "docker is not installed"
if [[ "$(live_restore)" == true ]]; then
	log_ok "live-restore is already enabled"
	exit 0
fi
if [[ "$(docker_read info --format '{{.Swarm.LocalNodeState}}' 2>/dev/null)" == active ]]; then
	die "this node is in swarm mode; live-restore is not supported with swarm"
fi
if pgrep -a -x dockerd 2>/dev/null | grep -q -- '--live-restore'; then
	die "dockerd has --live-restore on its command line; change the flag in the docker unit instead of daemon.json"
fi

have jq || pkg_install jq
cfg="$(as_root --read cat "$DAEMON_JSON" 2>/dev/null || echo '{}')"
[[ -n "$cfg" ]] || cfg='{}'
jq -e . >/dev/null <<<"$cfg" || die "$DAEMON_JSON is not valid JSON; fix it first"
new="$(jq '. + {"live-restore": true}' <<<"$cfg")"

log_info "merging \"live-restore\": true into $DAEMON_JSON, then reloading docker (no container is restarted)"
confirm "Enable docker live-restore?" || die "aborted"
if as_root --read test -e "$DAEMON_JSON"; then
	as_root cp -a "$DAEMON_JSON" "$DAEMON_JSON.lantern-bak.$(date +%Y%m%d%H%M%S)"
fi
printf '%s\n' "$new" | write_root_file "$DAEMON_JSON" 0644 root:root

# Validate before signalling so a bad file never reaches a running dockerd.
if ! is_dry_run && dockerd --help 2>/dev/null | grep -q -- '--validate'; then
	as_root dockerd --validate --config-file "$DAEMON_JSON" >/dev/null || die "dockerd rejects $DAEMON_JSON; restore the .lantern-bak copy"
fi

as_root systemctl reload docker
is_dry_run && exit 0
sleep 2
if [[ "$(live_restore)" == true ]]; then
	log_ok "live-restore enabled by reload; running containers were not touched"
	exit 0
fi

nrun="$(docker_read ps -q | wc -l | tr -d ' ')"
log_warn "the reload did not enable live-restore; one docker restart is needed"
log_warn "that restart stops all $nrun running containers (live-restore is not active yet)"
if ((!do_restart)); then
	log_info "schedule a maintenance window, then run: $0 --restart"
	exit 2
fi
confirm "Restart docker now and stop $nrun containers?" || die "aborted"
as_root systemctl restart docker
[[ "$(live_restore)" == true ]] || die "live-restore still disabled after restart; check 'journalctl -u docker'"
log_ok "live-restore enabled; future docker restarts keep containers running"
