#!/usr/bin/env bash
# retire-runner-fleet.sh: remove a home-grown self-hosted runner fleet from
# this host once Lantern has taken over its repositories.
#
# Usage: retire-runner-fleet.sh [--dry-run] [--yes] [--force] [--keep-images]
#                               [--backup-dir DIR] NAME [NAME...]
#
# NAME is the fleet's name prefix, e.g. "lhos-ci" for units lhos-ci-*.service
# and containers lhos-ci-*. Only objects whose names start with "NAME-" (and
# the unit NAME.slice) are touched. For each fleet it:
#   1. refuses if one of its runner containers is running a job (--force
#      overrides);
#   2. backs up its systemd units and drop-ins, /opt/NAME and /etc/NAME to
#      DIR/NAME-<timestamp>.tgz (default /var/backups/lantern-retired);
#   3. stops and disables its timers and services and waits for their stop
#      hooks;
#   4. removes its leftover containers, networks and volumes, and its images
#      (unless --keep-images);
#   5. removes its unit files, /opt/NAME and /etc/NAME, and reloads systemd.
# At the end it prints the command that restores the backup.
#
# Runner registrations on GitHub: the fleet's ephemeral runners go offline
# here, and GitHub removes offline ephemeral registrations by itself. Stale
# ones can also be deleted under the repo's Settings → Actions → Runners.

set -Eeuo pipefail
HERE="$(cd "$(dirname "$(readlink -f "${BASH_SOURCE[0]}")")" && pwd)"
# shellcheck source=deploy/scripts/lib.sh
. "$HERE/lib.sh"
trap 'log_error "failed at line $LINENO: $BASH_COMMAND"' ERR

backup_dir=/var/backups/lantern-retired force=0 keep_images=0
names=()
while (($#)); do
	case "$1" in
	--backup-dir) backup_dir="${2:?--backup-dir needs a directory}"; shift ;;
	--force) force=1 ;;
	--keep-images) keep_images=1 ;;
	-n | --dry-run) LANTERN_DRY_RUN=1 ;;
	-y | --yes) LANTERN_ASSUME_YES=1 ;;
	-v | --verbose) LANTERN_VERBOSE=1 ;;
	-h | --help) sed -n '2,24p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 0 ;;
	-*) die "unknown flag: $1" ;;
	*) names+=("$1") ;;
	esac
	shift
done
((${#names[@]})) || die "name at least one fleet prefix, e.g. lhos-ci (see --help)"

# unit_files NAME: installed unit files that belong to the fleet.
unit_files() {
	local name="$1"
	# list-unit-files exits 1 when any pattern matches nothing (e.g. no
	# NAME.slice), even though it prints the units that did match.
	{ systemctl list-unit-files --no-legend --no-pager "$name-*" "$name.slice" 2>/dev/null || true; } | awk '{print $1}'
}

# busy_containers NAME: runner containers whose log shows a job after the
# last "Listening for Jobs".
busy_containers() {
	local name="$1" c
	for c in $(docker_read ps --format '{{.Names}}' | grep -E "^$name-" || true); do
		if docker_read logs --tail 50 "$c" 2>&1 |
			awk '/Listening for Jobs/{busy=0} /Running job:/{busy=1} END{exit !busy}'; then
			echo "$c"
		fi
	done
}

retire() {
	local name="$1" units busy stamp archive paths=() u f
	[[ "$name" =~ ^[a-z0-9][a-z0-9-]*$ ]] || die "fleet name must be lowercase letters, digits and dashes: $name"
	[[ "$name" != lantern* ]] || die "refusing to retire Lantern itself ($name)"
	log_step "Retire fleet $name"

	units="$(unit_files "$name")"
	local containers
	containers="$(docker_read ps -a --format '{{.Names}}' | grep -E "^$name-" || true)"
	if [[ -z "$units" && -z "$containers" && ! -e "/opt/$name" && ! -e "/etc/$name" ]]; then
		log_ok "nothing named $name-* on this host"
		return 0
	fi
	log_info "units:      $(echo "$units" | xargs)"
	log_info "containers: $(echo "$containers" | xargs)"

	busy="$(busy_containers "$name")"
	if [[ -n "$busy" ]]; then
		if ((force)); then
			log_warn "running a job right now (stopping anyway, --force): $(echo "$busy" | xargs)"
		else
			die "running a job right now: $(echo "$busy" | xargs). Wait for it to finish, or pass --force"
		fi
	fi
	confirm "Stop and remove fleet $name (backup first)?" || die "aborted"

	# 1. Back up everything we are about to delete.
	for u in $units; do
		for f in "/etc/systemd/system/$u" "/etc/systemd/system/$u.d"; do
			as_root --read test -e "$f" && paths+=("$f")
		done
	done
	for f in "/opt/$name" "/etc/$name"; do
		as_root --read test -e "$f" && paths+=("$f")
	done
	stamp="$(date +%Y%m%d-%H%M%S)"
	archive="$backup_dir/$name-$stamp.tgz"
	if ((${#paths[@]})); then
		as_root install -d -m 0700 "$backup_dir"
		as_root tar -czf "$archive" "${paths[@]}"
		as_root chmod 0600 "$archive"
		log_ok "backup: $archive"
	fi

	# 2. Stop timers first so nothing restarts a runner, then the services.
	# Stopping runs each unit's own ExecStopPost reaper.
	local timers services=()
	timers="$(echo "$units" | grep -E '\.timer$' || true)"
	mapfile -t services < <(systemctl list-units --all --no-legend --no-pager "$name-*.service" 2>/dev/null | awk '{print $1}' | sed 's/^●//' | grep . || true)
	for u in $timers; do as_root systemctl disable --now "$u"; done
	((${#services[@]})) && as_root systemctl stop "${services[@]}"
	for u in $units; do
		[[ "$u" == *.slice ]] && continue
		as_root systemctl disable "$u" >/dev/null 2>&1 || true
	done

	# 3. Docker leftovers, strictly by name prefix.
	local objs=()
	mapfile -t objs < <(docker_read ps -a --format '{{.Names}}' | grep -E "^$name-" || true)
	((${#objs[@]})) && docker_cmd rm -f -v "${objs[@]}"
	mapfile -t objs < <(docker_read network ls --format '{{.Name}}' | grep -E "^$name-" || true)
	((${#objs[@]})) && docker_cmd network rm "${objs[@]}"
	mapfile -t objs < <(docker_read volume ls --format '{{.Name}}' | grep -E "^$name-" || true)
	((${#objs[@]})) && docker_cmd volume rm "${objs[@]}"
	if ((!keep_images)); then
		mapfile -t objs < <(docker_read images --format '{{.Repository}}:{{.Tag}}' | grep -E "^$name-" || true)
		((${#objs[@]})) && docker_cmd rmi "${objs[@]}"
	fi

	# 4. Unit files, drop-ins and fleet directories.
	for u in $units; do
		as_root rm -rf "/etc/systemd/system/$u" "/etc/systemd/system/$u.d"
	done
	as_root rm -rf "/opt/$name" "/etc/$name"
	as_root systemctl daemon-reload
	as_root systemctl reset-failed "$name-*" >/dev/null 2>&1 || true
	log_ok "fleet $name retired"
	if ((${#paths[@]})); then
		log_info "undo: sudo tar -xzf $archive -C / && sudo systemctl daemon-reload, then enable its units again"
	fi
}

for n in "${names[@]}"; do retire "$n"; done
