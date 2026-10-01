#!/usr/bin/env bash
# lantern.sh: install and operate Lantern, a self-hosted GitHub Actions runner
# service, on any systemd + cgroup v2 + Docker Linux host.
#
#   tar xzf lantern-*.tar.gz && cd lantern
#   ./lantern.sh doctor            # read-only host checks
#   ./lantern.sh install           # idempotent; see `install --help`
#   ./lantern.sh up
#
# Run `./lantern.sh help` for every command. Privileged steps go through one
# helper that prints each command and uses sudo only when not already root.

set -Eeuo pipefail

LANTERN_SELF="$(readlink -f "${BASH_SOURCE[0]}")"
LANTERN_ROOT="$(cd "$(dirname "$LANTERN_SELF")" && pwd)"
export LANTERN_ROOT
SCRIPTS="$LANTERN_ROOT/deploy/scripts"

# shellcheck source=deploy/scripts/lib.sh
. "$SCRIPTS/lib.sh"
# shellcheck source=deploy/scripts/render.sh
. "$SCRIPTS/render.sh"

on_err() {
	local rc=$?
	# 125: a die() inside $(...) already explained the problem.
	((rc == 125)) && exit 1
	((BASH_SUBSHELL > 0)) && exit "$rc"
	log_error "failed (exit $rc) at ${BASH_SOURCE[1]##*/}:${BASH_LINENO[0]}: ${BASH_COMMAND}"
	exit "$rc"
}
trap on_err ERR

# Temp dirs removed on exit, whatever path we exit through.
CLEANUP=()
cleanup() {
	local d
	for d in "${CLEANUP[@]}"; do rm -rf -- "$d"; done
}
trap cleanup EXIT

readonly DAEMON_UNIT=lanternd.service
readonly MIRROR_UNIT=lantern-mirror.service
readonly EGRESS_UNIT=lantern-egress.service
readonly NPM_MIRROR_UNIT=lantern-npm-mirror.service
readonly PIP_MIRROR_UNIT=lantern-pip-mirror.service
readonly PACKAGE_PRUNE_SERVICE=lantern-package-cache-prune.service
readonly PACKAGE_PRUNE_TIMER=lantern-package-cache-prune.timer
readonly IMAGE_SEED_SERVICE=lantern-image-seed-populate.service
readonly IMAGE_SEED_TIMER=lantern-image-seed-populate.timer
readonly MANAGED_LABEL=dev.lantern.managed=true

usage() {
	cat <<EOF
${C_BOLD}lantern.sh${C_RESET}: install and operate Lantern ($(lantern_version))

Usage: lantern.sh [global flags] <command> [args]

Host
  doctor                      Read-only host checks (PASS/WARN/FAIL); never changes anything
  install [flags]             Idempotent install; see 'install --help'
  uninstall [--purge]         Remove Lantern; keeps config and data unless --purge

Service
  up                          Start the slice, optional mirror/firewall and lanternd; health check
  down [--drain [--timeout S]] [--force]
                              Stop lanternd. Running jobs keep running and are
                              re-adopted on the next 'up'. --drain suspends every
                              repository and waits for running jobs first; --force
                              also stops Lantern job containers.
  restart                     Restart lanternd (jobs keep running)
  status                      systemd state, slice usage and 'lanternctl status'
  logs [-f] [-n N] [--since T] [--all]
                              lanternd journal (--all adds mirror and firewall)

Releases
  upgrade <tarball>           Swap binaries atomically, health check, auto-rollback
  rollback-binary             Swap back to the previous binaries (.prev)
  build [--arch A] [--no-image] [--image-only]
                              go build with version ldflags, plus the runner image
  dist [--arch A] [--with-image] [--no-build]
                              Build dist/lantern-<version>-linux-<arch>.tar.gz
  version                     Print the version of this checkout or tarball

Global flags
  -n, --dry-run               Print every change instead of making it
  -y, --yes                   Answer yes to confirmations (required when not on a TTY)
  -v, --verbose               Show read-only commands and rendered file contents
      --config FILE           lantern.yaml (default: /etc/lantern/lantern.yaml)
      --env-file FILE         script settings (default: /etc/lantern/lantern.env)
      --no-color              Plain output (NO_COLOR is honoured too)

Docs: $LANTERN_ROOT/docs (install.md, operations.md, onboarding.md, troubleshooting.md)
EOF
}

# ---------- small helpers ----------

lantern_version() {
	if [[ -r "$LANTERN_ROOT/VERSION" ]]; then
		local v
		read -r v <"$LANTERN_ROOT/VERSION" || true
		echo "${v:-unknown}"
	elif have git && git -C "$LANTERN_ROOT" rev-parse --git-dir >/dev/null 2>&1; then
		local d
		d="$(git -C "$LANTERN_ROOT" describe --tags --always --dirty 2>/dev/null || echo unknown)"
		# An untagged tree describes as a bare hash; keep versions sortable.
		[[ "$d" =~ ^v?[0-9]+\. ]] && echo "${d#v}" || echo "0.0.0-dev+${d}"
	else
		echo "0.0.0-dev"
	fi
}

unit_path() { echo "$LANTERN_UNIT_DIR/$1"; }
unit_installed() { [[ -f "$(unit_path "$1")" ]]; }
unit_active() { systemctl is-active --quiet "$1" 2>/dev/null; }

# lanternctl through the control socket. Operators in the lantern group can
# use it directly; everyone else goes through as_root.
ctl_bin() {
	local b="$LANTERN_BINDIR/lanternctl"
	[[ -x "$b" ]] || b="$LANTERN_ROOT/bin/lanternctl"
	echo "$b"
}
socket_ok() { [[ -S "${RV[SOCKET]}" && -w "${RV[SOCKET]}" ]]; }
ctl() {
	if socket_ok; then
		run "$(ctl_bin)" --socket "${RV[SOCKET]}" "$@"
	else
		as_root "$(ctl_bin)" --socket "${RV[SOCKET]}" "$@"
	fi
}
ctl_read() {
	if socket_ok; then
		"$(ctl_bin)" --socket "${RV[SOCKET]}" "$@"
	else
		as_root --read "$(ctl_bin)" --socket "${RV[SOCKET]}" "$@"
	fi
}

# bin_version BINARY: first line of its version output, or "unknown".
bin_version() {
	local v
	v="$("$1" --version 2>/dev/null || "$1" version 2>/dev/null || true)"
	v="${v%%$'\n'*}"
	echo "${v:-unknown}"
}
# bin_runs BINARY: the binary executes on this host (right arch, not corrupt).
bin_runs() { "$1" --version >/dev/null 2>&1 || "$1" version >/dev/null 2>&1 || "$1" --help >/dev/null 2>&1; }

# health_url turns metricsAddr into a URL reachable from this host.
health_url() {
	local addr="${RV[METRICS_ADDR]}" host port
	[[ -z "$addr" || "$addr" == off ]] && return 1
	port="${addr##*:}"
	host="${addr%:*}"
	case "$host" in
	"" | 0.0.0.0) host=127.0.0.1 ;;
	"[::]") host="[::1]" ;;
	esac
	echo "http://$host:$port/healthz"
}

http_ok() {
	if have curl; then
		curl -fsS -m 3 -o /dev/null "$1" 2>/dev/null
	elif have wget; then
		wget -q -T 3 -O /dev/null "$1" 2>/dev/null
	else
		return 2
	fi
}

# health_check [TIMEOUT]: wait until lanternd is active and healthy.
health_check() {
	local timeout="${1:-$LANTERN_HEALTH_TIMEOUT}" url deadline
	if is_dry_run; then
		log_info "[dry-run] would wait up to ${timeout}s for lanternd to become healthy"
		return 0
	fi
	url="$(health_url || true)"
	deadline=$((SECONDS + timeout))
	log_info "waiting up to ${timeout}s for lanternd to become healthy${url:+ ($url)}"
	while ((SECONDS < deadline)); do
		if systemctl is-failed --quiet "$DAEMON_UNIT"; then
			log_error "$DAEMON_UNIT failed"
			return 1
		fi
		if unit_active "$DAEMON_UNIT"; then
			if [[ -n "$url" ]]; then
				http_ok "$url" && return 0
			elif ctl_read status >/dev/null 2>&1; then
				return 0
			fi
		fi
		sleep 2
	done
	log_error "lanternd not healthy after ${timeout}s"
	return 1
}

show_recent_logs() {
	log_info "last lanternd log lines:"
	journal -u "$DAEMON_UNIT" -n "${1:-30}" --no-pager >&2 || true
}

journal() {
	if is_root || id -nG 2>/dev/null | grep -qwE 'systemd-journal|adm|wheel'; then
		journalctl "$@"
	else
		as_root --read journalctl "$@"
	fi
}

# managed_containers: IDs of running Lantern job containers (never the
# mirror or anything else; job containers alone carry this label) of this
# daemon's instance; unlabelled ones belong to "default".
managed_containers() {
	local inst="${RV[INSTANCE]:-default}"
	docker_read ps --filter "label=$MANAGED_LABEL" --format '{{.ID}} {{.Label "dev.lantern.instance"}}' 2>/dev/null |
		awk -v inst="$inst" '$2 == inst || ($2 == "" && inst == "default") { print $1 }' || true
}
count_managed() {
	local ids
	ids="$(managed_containers)"
	if [[ -z "$ids" ]]; then echo 0; else wc -l <<<"$ids" | tr -d ' '; fi
}

resolve_quiet() {
	# Operational commands only need paths; skip the fallback warning noise.
	resolve_config 2>/dev/null || resolve_config
}

require_installed() {
	if [[ ! -x "$LANTERN_BINDIR/lanternd" ]] || ! unit_installed "$DAEMON_UNIT"; then
		if is_dry_run; then
			log_warn "lanternd is not installed ($LANTERN_BINDIR/lanternd, $(unit_path "$DAEMON_UNIT")); continuing because of --dry-run"
			return 0
		fi
		die "Lantern is not installed on this host; run: $0 install"
	fi
}

# ---------- doctor ----------

DOC_PASS=0 DOC_WARN=0 DOC_FAIL=0
doc_section() { printf '\n%s%s%s\n' "$C_BOLD" "$1" "$C_RESET"; }
doc_line() { printf '  %s%-4s%s  %-24s %s\n' "$1" "$2" "$C_RESET" "$3" "$4"; }
pass() {
	DOC_PASS=$((DOC_PASS + 1))
	doc_line "$C_GREEN" PASS "$1" "$2"
}
warn() {
	DOC_WARN=$((DOC_WARN + 1))
	doc_line "$C_YELLOW" WARN "$1" "$2"
}
fail() {
	DOC_FAIL=$((DOC_FAIL + 1))
	doc_line "$C_RED" FAIL "$1" "$2"
}
info() { doc_line "$C_DIM" INFO "$1" "$2"; }
hint() { printf '        %s-> %s%s\n' "$C_DIM" "$*" "$C_RESET"; }

cmd_doctor() {
	[[ "${1:-}" == -h || "${1:-}" == --help ]] && {
		echo "Usage: lantern.sh doctor   (read-only; exits 1 when any check FAILs)"
		return 0
	}
	# Doctor is strictly read-only and must never prompt for a password.
	export LANTERN_NO_ESCALATE=1
	resolve_config 2>/dev/null || true

	printf '%sLantern doctor%s  %s on %s (%s), %s\n' "$C_BOLD" "$C_RESET" "$(lantern_version)" \
		"$(hostname 2>/dev/null || uname -n)" "$(os_pretty)" "$(go_arch)"
	is_root || printf '%s(not root: some checks are limited; nothing here needs root)%s\n' "$C_DIM" "$C_RESET"

	doctor_host
	doctor_resources
	doctor_docker
	doctor_storage
	doctor_network
	doctor_existing_runners
	doctor_lantern

	printf '\n%sSummary:%s %s%d pass%s, %s%d warn%s, %s%d fail%s\n' "$C_BOLD" "$C_RESET" \
		"$C_GREEN" "$DOC_PASS" "$C_RESET" "$C_YELLOW" "$DOC_WARN" "$C_RESET" "$C_RED" "$DOC_FAIL" "$C_RESET"
	((DOC_FAIL == 0)) || exit 1
}

doctor_host() {
	local kv sdv ctrls missing c
	doc_section "Host"
	kv="$(uname -r)"
	if version_ge "$kv" 5.15; then pass kernel "$kv (>= 5.15)"; else
		fail kernel "$kv; Lantern needs >= 5.15 (PSI, cgroup v2 features, idmapped mounts for sysbox)"
	fi

	if [[ -d /run/systemd/system ]]; then
		sdv="$(systemd_version)"
		if ((sdv >= 250)); then pass systemd "v$sdv"
		elif ((sdv >= 247)); then warn systemd "v$sdv: works; credentials key is not sealed (systemd-creds needs >= 250)"
		else fail systemd "v$sdv: need >= 247 (ManagedOOM*, LoadCredential)"; fi
	else
		fail systemd "PID 1 is not systemd; Lantern needs systemd"
	fi

	if [[ -f /sys/fs/cgroup/cgroup.controllers ]]; then
		ctrls="$(</sys/fs/cgroup/cgroup.controllers)"
		missing=""
		for c in cpu cpuset memory io pids; do
			[[ " $ctrls " == *" $c "* ]] || missing+="$c "
		done
		if [[ -z "$missing" ]]; then pass "cgroup v2" "unified hierarchy; controllers: $ctrls"
		else warn "cgroup v2" "missing controllers: $missing"; fi
	else
		fail "cgroup v2" "not on the unified hierarchy; boot with systemd.unified_cgroup_hierarchy=1"
	fi

	if [[ -r /proc/pressure/memory ]]; then pass PSI "/proc/pressure available (admission uses it)"
	else warn PSI "no /proc/pressure; admission cannot see pressure (boot with psi=1)"; fi

	if unit_active systemd-oomd.service; then pass systemd-oomd "active (kills CI under slice memory pressure)"
	else
		warn systemd-oomd "not running; ManagedOOMMemoryPressure on the slice has no effect"
		hint "install/enable systemd-oomd (package systemd-oomd on Debian/Ubuntu)"
	fi

	if have systemd-creds && (($(systemd_version) >= 250)); then
		if systemd-creds has-tpm2 >/dev/null 2>&1; then pass systemd-creds "credentials key sealed with host key + TPM2"
		else pass systemd-creds "credentials key sealed with the host key (no TPM2)"; fi
	else
		warn systemd-creds "unavailable; the credentials key will be a root-only file"
	fi

	if [[ "$(timedatectl show -p NTPSynchronized --value 2>/dev/null)" == yes ]]; then
		pass "clock" "NTP synchronised (GitHub App JWTs need an accurate clock)"
	else
		warn "clock" "not NTP-synchronised; GitHub App tokens may be rejected"
	fi
}

doctor_resources() {
	local ncpu mem swap other budget
	doc_section "CPU and memory"
	ncpu="$(nproc)"
	mem=$(($(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024))
	swap=$(($(awk '/^SwapTotal:/ { print $2 }' /proc/meminfo) * 1024))
	other="$(other_memory_min "${RV[SLICE]:-lantern.slice}" 2>/dev/null || echo 0)"
	info cpus "$ncpu online; CI cpuset ${RV[CPUS]:-?} (weight ${RV[CPU_WEIGHT]:-?})"
	info memory "$(human_bytes "$mem") total, $(human_bytes "$swap") swap, $(human_bytes "$other") promised to other slices (MemoryMin)"
	budget="${RV[MEMORY_BUDGET_BYTES]:-0}"
	if ((budget >= 4 * 1024 ** 3)); then
		pass "CI memory budget" "$(human_bytes "$budget") (slice MemoryMax $(human_bytes "${RV[MEMORY_MAX_BYTES]}"); resolved by ${RV[RESOLVED_BY]:-?})"
	elif ((budget > 0)); then
		warn "CI memory budget" "$(human_bytes "$budget"): room for about $((budget / (2 * 1024 ** 3))) default-profile jobs at once"
		hint "set resources.memoryBudget in lantern.yaml if the host can spare more"
	else
		fail "CI memory budget" "could not resolve; check lantern.yaml"
	fi
	if ((ncpu < 4)); then warn cpus "only $ncpu CPUs; CI and the host will contend"; fi
}

doctor_docker() {
	local ver driver cgv live runtimes nrun swarm root_dir img
	doc_section "Docker"
	if ! have docker; then
		fail docker "not installed; install Docker Engine (docs.docker.com/engine/install)"
		return
	fi
	if ! docker_ok; then
		if systemctl is-active --quiet docker.service 2>/dev/null; then
			warn docker "running, but this user cannot reach the socket; docker checks skipped"
			hint "re-run doctor as root or as a member of the docker group"
		else
			fail docker "dockerd is not running (systemctl status docker)"
		fi
		return
	fi
	IFS=$'\t' read -r ver driver cgv live swarm root_dir < <(docker info --format \
		'{{.ServerVersion}}{{"\t"}}{{.CgroupDriver}}{{"\t"}}{{.CgroupVersion}}{{"\t"}}{{.LiveRestoreEnabled}}{{"\t"}}{{.Swarm.LocalNodeState}}{{"\t"}}{{.DockerRootDir}}' 2>/dev/null) || true
	runtimes="$(docker info --format "$DOCKER_RUNTIMES_FMT" 2>/dev/null)"
	nrun="$(docker ps -q 2>/dev/null | wc -l | tr -d ' ')"

	if version_ge "$ver" 20.10; then pass "docker engine" "$ver, $nrun containers running"
	else warn "docker engine" "$ver is old; >= 20.10 is required, >= 24 recommended"; fi

	if [[ "$driver" == systemd ]]; then pass "cgroup driver" "systemd (jobs can be placed in ${RV[SLICE]:-lantern.slice})"
	else
		fail "cgroup driver" "$driver: job containers cannot be placed in a systemd slice"
		hint "set \"exec-opts\": [\"native.cgroupdriver=systemd\"] in /etc/docker/daemon.json (needs a docker restart)"
	fi
	[[ "$cgv" == 2 ]] || warn "docker cgroup" "docker reports cgroup v$cgv"

	if [[ "$live" == true ]]; then
		pass "live-restore" "enabled: docker restarts (sysbox install, upgrades) keep containers running"
	else
		warn "live-restore" "disabled: installing sysbox or editing daemon.json restarts docker and kills all $nrun running containers"
		hint "deploy/scripts/enable-live-restore.sh turns it on with a reload, no container restarts"
	fi
	if [[ "$swarm" == active ]]; then warn swarm "swarm mode is active; live-restore is incompatible with swarm"; fi

	if [[ " $runtimes " == *" sysbox-runc "* ]]; then pass "sysbox runtime" "sysbox-runc registered (unprivileged docker-in-docker)"
	else
		warn "sysbox runtime" "not registered; jobs fall back to privileged docker-in-docker (weaker isolation)"
		hint "install with: $0 install --with-sysbox (see docs/security.md)"
	fi

	info "docker root" "$root_dir ($(df -h --output=avail "$root_dir" 2>/dev/null | tail -1 | tr -d ' ') free)"

	if docker network inspect "${RV[NETWORK]:-lantern}" >/dev/null 2>&1; then
		pass "job network" "'${RV[NETWORK]:-lantern}' exists"
	else
		info "job network" "'${RV[NETWORK]:-lantern}' not created yet (install creates it)"
	fi
	img="${RV[RUNNER_IMAGE]:-$LANTERN_RUNNER_IMAGE}"
	if docker image inspect "$img" >/dev/null 2>&1; then pass "runner image" "$img present"
	else
		warn "runner image" "$img not present locally"
		hint "install builds or loads it; or: $0 build --image-only"
	fi
}

doctor_storage() {
	local dd target fstype opts source avail size pct ipct base
	doc_section "Storage"
	dd="${RV[DATA_DIR]:-/var/lib/lantern}"
	base="$dd"
	while [[ ! -e "$base" && "$base" != / ]]; do base="$(dirname "$base")"; done
	read -r target fstype opts source < <(findmnt -n -o TARGET,FSTYPE,OPTIONS,SOURCE -T "$base" 2>/dev/null || echo "? ? ? ?")
	[[ -e "$dd" ]] || info "data dir" "$dd does not exist yet (checked $base)"
	if [[ "$fstype" == xfs && ",$opts," =~ ,(prjquota|pquota), ]]; then
		pass "data volume" "$dd on $source ($target, xfs, project quotas on)"
	elif [[ "$target" == / ]]; then
		warn "data volume" "$dd is on the root filesystem ($fstype): a runaway job can fill /"
		hint "provision a dedicated XFS volume: $0 install --with-volume 200G"
	else
		warn "data volume" "$dd on $target ($fstype) without XFS project quotas; per-job disk quotas are off"
	fi
	read -r avail size pct < <(df -B1 --output=avail,size,pcent "$base" 2>/dev/null | tail -1) || true
	ipct="$(df --output=ipcent "$base" 2>/dev/null | tail -1 | tr -d ' %' || true)"
	if [[ -n "${avail:-}" ]]; then
		if ((avail < 20 * 1024 ** 3)); then
			fail "data free space" "$(human_bytes "$avail") free of $(human_bytes "$size"); admission needs >= 20Gi (disk.minFree)"
		elif ((${pct%\%} >= 85)); then
			warn "data free space" "$pct used; admission stops at 85% (disk.stopAtPercent)"
		else
			pass "data free space" "$(human_bytes "$avail") free of $(human_bytes "$size") ($pct used)"
		fi
	fi
	if [[ "$ipct" =~ ^[0-9]+$ ]] && ((ipct >= 95)); then warn inodes "$ipct% of inodes used on $target"; fi

	if have mkfs.xfs && have xfs_quota; then pass xfsprogs "mkfs.xfs and xfs_quota available"
	else info xfsprogs "not installed (install --with-volume installs it)"; fi
	if [[ "$target" == / || ! -e "$dd" ]]; then
		base="$LANTERN_VOLUME_IMAGE_DIR"
		while [[ ! -e "$base" && "$base" != / ]]; do base="$(dirname "$base")"; done
		info "volume image space" "$(df -h --output=avail "$base" 2>/dev/null | tail -1 | tr -d ' ') free under $base for a loop-image volume"
	fi
}

doctor_network() {
	local port url code listeners
	doc_section "Network"
	if have nft; then pass nftables "nft available (egress firewall)"
	else warn nftables "nft not installed; the egress firewall cannot be applied"; fi

	port="${RV[METRICS_ADDR]##*:}"
	if [[ "${RV[METRICS_ADDR]:-}" == off || -z "${RV[METRICS_ADDR]:-}" ]]; then
		info "metrics port" "metrics disabled (metricsAddr: off)"
	elif have ss; then
		listeners="$(ss -Hltn "sport = :$port" 2>/dev/null || true)"
		if [[ -z "$listeners" ]]; then pass "metrics port" "$port free (${RV[METRICS_ADDR]})"
		elif unit_active "$DAEMON_UNIT"; then pass "metrics port" "$port in use (lanternd is running)"
		else fail "metrics port" "$port is taken by another process; change metricsAddr in lantern.yaml"; fi
	fi

	if getent hosts api.github.com >/dev/null 2>&1; then
		url=https://api.github.com/zen
		code="$(curl -sS -m 5 -o /dev/null -w '%{http_code}' "$url" 2>/dev/null || true)"
		if [[ "$code" == 200 ]]; then pass github "api.github.com reachable"
		else warn github "api.github.com resolved but HTTPS returned '${code:-no answer}' (proxy/firewall?)"; fi
	else
		fail github "cannot resolve api.github.com"
	fi
}

# Generic detection of GitHub runners that are not Lantern's: any process
# running Runner.Listener, grouped by container or systemd unit, plus units
# created by the runner's svc.sh (actions.runner.*).
doctor_existing_runners() {
	local pid cmd cg cid unit active sub n=0 n_active=0 mem total_mem=0 name tmpl
	local -A ctrs=() units=()
	doc_section "Existing CI runners"
	for pid in /proc/[0-9]*; do
		# Match the executable itself (argv[0]), not any command line that
		# merely mentions it (a grep, an editor). Processes can exit while we
		# scan; ignore those.
		cmd=""
		IFS= read -r -d '' cmd 2>/dev/null <"$pid/cmdline" || true
		[[ "${cmd##*/}" == Runner.Listener ]] || continue
		n=$((n + 1))
		cg="$(cat 2>/dev/null <"$pid/cgroup" || true)"
		if [[ "$cg" =~ docker-([0-9a-f]{64})\.scope || "$cg" =~ /docker/([0-9a-f]{64}) ]]; then
			cid="${BASH_REMATCH[1]}"
			ctrs[${cid:0:12}]=1
		elif [[ "$cg" =~ /([^/]+\.service) ]]; then
			units[${BASH_REMATCH[1]}]="active/running"
		fi
	done
	# Units created by the runner's svc.sh, plus anything named like a runner
	# (home-made fleets are usually templated units such as ci-runner@N).
	while read -r unit _ active sub _; do
		if [[ -n "$unit" && "$unit" != lantern* ]]; then units[$unit]="$active/$sub"; fi
	done < <(systemctl list-units --all --plain --no-legend --type=service 'actions.runner.*' '*runner*' 2>/dev/null || true)
	for unit in "${!units[@]}"; do
		if [[ "${units[$unit]}" == active/* ]]; then n_active=$((n_active + 1)); fi
	done

	if ((n == 0 && ${#units[@]} == 0)); then
		pass "other runners" "no GitHub runner processes or units found"
	else
		warn "other runners" "$n Runner.Listener processes (${#ctrs[@]} in containers); ${#units[@]} runner units, $n_active active"
		hint "they compete with Lantern for memory; plan their retirement with docs/migration.md"
	fi
	if ((${#ctrs[@]})) && docker_ok; then
		for cid in "${!ctrs[@]}"; do
			read -r name mem < <(docker inspect -f '{{.Name}} {{.HostConfig.Memory}}' "$cid" 2>/dev/null || echo "$cid 0") || true
			total_mem=$((total_mem + ${mem:-0}))
			info "  container" "${name#/} (memory limit $( ((${mem:-0} > 0)) && human_bytes "$mem" || echo none))"
		done
	fi
	for unit in $(printf '%s\n' "${!units[@]}" | sort); do
		mem="$(systemctl show -p MemoryMax --value "$unit" 2>/dev/null || echo infinity)"
		if [[ "$mem" =~ ^[0-9]+$ ]]; then
			total_mem=$((total_mem + mem))
			mem="$(human_bytes "$mem")"
		fi
		info "  unit" "$unit (${units[$unit]}, MemoryMax $mem)"
	done
	# Enabled templates without loaded instances would come back at boot.
	while read -r tmpl active _; do
		[[ -z "$tmpl" || "$tmpl" == lantern* ]] && continue
		if ! printf '%s\n' "${!units[@]}" | grep -q "^${tmpl%@.service}@"; then
			info "  unit template" "$tmpl ($active, no instances loaded)"
		fi
	done < <(systemctl list-unit-files --no-legend --type=service '*runner*@.service' 2>/dev/null || true)
	if ((total_mem > 0)); then
		info "  memory limits" "$(human_bytes "$total_mem") committed to existing runners"
	fi
	if docker_ok; then
		info "lantern jobs" "$(count_managed) Lantern job containers running"
	fi
}

doctor_lantern() {
	local cfg
	doc_section "Lantern"
	if [[ -x "$LANTERN_BINDIR/lanternd" ]]; then
		pass installed "$LANTERN_BINDIR/lanternd $(bin_version "$LANTERN_BINDIR/lanternd")"
		if unit_active "$DAEMON_UNIT"; then pass service "$DAEMON_UNIT active"
		elif unit_installed "$DAEMON_UNIT"; then info service "$DAEMON_UNIT installed, $(systemctl is-active "$DAEMON_UNIT" 2>/dev/null || true)"
		else warn service "$DAEMON_UNIT not installed; run $0 install"; fi
	else
		info installed "not installed (next: $0 install)"
	fi
	cfg="$LANTERN_CONFIG"
	if [[ -r "$cfg" ]]; then pass config "$cfg (resolved by ${RV[RESOLVED_BY]:-?})"
	elif [[ -e "$cfg" ]]; then info config "$cfg exists (not readable by this user)"
	else info config "$cfg absent (install copies examples/lantern.yaml)"; fi
}

# ---------- install ----------

install_usage() {
	cat <<EOF
Usage: lantern.sh install [flags]

Idempotent: safe to re-run; it converges the host to the desired state and
re-renders units from lantern.yaml. It does not start lanternd (use 'up').

  --with-volume SIZE        provision a dedicated XFS data volume with project
                            quotas (loop image under $LANTERN_VOLUME_IMAGE_DIR)
  --volume-device DEV       use block device DEV for the volume instead (wiped!)
  --with-sysbox             install sysbox (unprivileged docker-in-docker)
  --allow-docker-restart    let the sysbox install restart docker even without
                            live-restore (kills running containers)
  --preseed-docker-network  pin docker's current bip/address pools so the sysbox
                            installer does not need a docker restart
  --with-mirror             run a registry pull-through mirror for jobs
  --with-npm-mirror         run an npm/bun pull-through mirror for jobs
                            (Verdaccio; set runner.npmMirror to use it)
  --with-pip-mirror         run a pip pull-through mirror for jobs (devpi;
                            set runner.pipMirror to use it). Builds
                            lantern-pip-mirror:local (images/pip-mirror) the
                            same way the runner image is built; --no-image
                            skips it too.
  --with-firewall           install the nftables egress firewall for jobs
  --operator USER           add USER to the '$LANTERN_GROUP' group so they can use
                            lanternctl and the console key (repeatable; also
                            LANTERN_OPERATORS="a b" in lantern.env)
  --no-image                skip building/loading the runner image
  --rebuild-image           rebuild the runner image even if present
  --force                   continue past failed host requirements
EOF
}

cmd_install() {
	local vol_size="" vol_dev="" sysbox=0 mirror=0 npm_mirror=0 pip_mirror=0 firewall=0
	local image=1 rebuild=0 force=0
	local sysbox_args=() units_changed=0 operators=()
	while (($#)); do
		case "$1" in
		--with-volume) vol_size="${2:?--with-volume needs a size, e.g. 200G}"; shift ;;
		--volume-device) vol_dev="${2:?--volume-device needs a device}"; shift ;;
		--with-sysbox) sysbox=1 ;;
		--allow-docker-restart | --preseed-docker-network) sysbox_args+=("$1") ;;
		--with-mirror) mirror=1 ;;
		--with-npm-mirror) npm_mirror=1 ;;
		--with-pip-mirror) pip_mirror=1 ;;
		--with-firewall) firewall=1 ;;
		--operator) operators+=("${2:?--operator needs a user name}"); shift ;;
		--no-image) image=0 ;;
		--rebuild-image) rebuild=1 ;;
		--force) force=1 ;;
		-h | --help) install_usage; return 0 ;;
		*) die "install: unknown flag $1 (see install --help)" ;;
		esac
		shift
	done
	[[ -n "$vol_dev" && -z "$vol_size" ]] && vol_size=device

	log_step "Lantern $(lantern_version): install$(is_dry_run && echo ' (dry run)')"
	install_preflight "$force"
	resolve_config

	if ((sysbox)); then
		log_step "sysbox"
		"$SCRIPTS/install-sysbox.sh" "${sysbox_args[@]}"
	fi

	install_user
	# shellcheck disable=SC2206 # LANTERN_OPERATORS is a space-separated list
	operators+=(${LANTERN_OPERATORS:-})
	install_operators "${operators[@]}"
	if [[ -n "$vol_size" ]]; then
		log_step "Data volume"
		local vargs=(--mount "${RV[DATA_DIR]}" --owner "$LANTERN_USER:$LANTERN_GROUP")
		[[ -n "$vol_dev" ]] && vargs+=(--device "$vol_dev")
		[[ "$vol_size" != device ]] && vargs=("$vol_size" "${vargs[@]}")
		"$SCRIPTS/provision-volume.sh" "${vargs[@]}"
	fi
	install_dirs
	install_files "$LANTERN_ROOT"
	install_config "$mirror" "$npm_mirror" "$pip_mirror"
	# Re-resolve with the freshly installed lanternd so units use exactly the
	# values the daemon will compute.
	resolve_config
	install_credentials_key
	install_units "$mirror" "$npm_mirror" "$pip_mirror" "$firewall" && units_changed=1
	install_network
	if ((image)); then
		install_runner_image "$LANTERN_ROOT" "$rebuild"
		if ((pip_mirror)); then install_pip_mirror_image "$LANTERN_ROOT" "$rebuild"; fi
	fi

	if ((firewall)); then
		as_root systemctl enable "$EGRESS_UNIT"
		as_root systemctl reload-or-restart "$EGRESS_UNIT"
	fi
	if ((mirror)); then
		as_root systemctl enable "$MIRROR_UNIT"
	fi
	if ((npm_mirror)); then
		as_root systemctl enable "$NPM_MIRROR_UNIT"
	fi
	if ((pip_mirror)); then
		as_root systemctl enable "$PIP_MIRROR_UNIT"
	fi
	if ((npm_mirror || pip_mirror)); then
		as_root systemctl enable --now "$PACKAGE_PRUNE_TIMER"
	fi
	# cache.sharedImages (ADR-019) is a lantern.yaml knob, not an install
	# flag: the timer is always enabled, and populate-shared-image-store.sh
	# itself no-ops instantly whenever cache.sharedImages.images is empty
	# (the default), so this is harmless on a host that never configures it.
	as_root systemctl enable --now "$IMAGE_SEED_TIMER"
	if unit_active "$DAEMON_UNIT" && ((units_changed)); then
		log_warn "lanternd is running with the previous unit; apply with: $0 restart (jobs keep running)"
	fi

	log_step "Installed"
	cat >&2 <<EOF
    Next steps:
      1. Review $LANTERN_CONFIG (and optionally $LANTERN_ETC_DIR/lantern.env)
      2. Add operators to the '$LANTERN_GROUP' group to use lanternctl without sudo
      3. $0 up
      4. lanternctl creds set <name> ...   then   lanternctl apply -f repo.yaml
         (docs/onboarding.md walks through both)
EOF
}

install_preflight() {
	local force="$1" problems=()
	[[ -d /run/systemd/system ]] || problems+=("systemd is not PID 1")
	[[ -f /sys/fs/cgroup/cgroup.controllers ]] || problems+=("cgroup v2 unified hierarchy not mounted")
	have docker || problems+=("docker is not installed")
	getent group "$LANTERN_DOCKER_GROUP" >/dev/null || problems+=("group '$LANTERN_DOCKER_GROUP' does not exist (is Docker installed?)")
	have jq || log_warn "jq is not installed; some commands (drain, upgrade checks) need it"
	if ! is_root && ! is_dry_run; then
		log_info "not running as root: privileged steps will use sudo"
	fi
	if ((${#problems[@]})); then
		local p
		for p in "${problems[@]}"; do log_error "$p"; done
		((force)) || die "host requirements not met (run '$0 doctor'; --force to continue anyway)"
		log_warn "continuing despite failed requirements (--force)"
	fi
	if [[ ! -x "$LANTERN_ROOT/bin/lanternd" || ! -x "$LANTERN_ROOT/bin/lanternctl" ]]; then
		if is_dry_run; then
			log_warn "no binaries in $LANTERN_ROOT/bin (run '$0 build' in a source checkout); continuing because of --dry-run"
		else
			die "no binaries in $LANTERN_ROOT/bin; use a release tarball or run '$0 build' first"
		fi
	fi
}

install_user() {
	log_step "User and group"
	if getent group "$LANTERN_GROUP" >/dev/null; then
		log_ok "group $LANTERN_GROUP exists"
	else
		as_root groupadd --system "$LANTERN_GROUP"
	fi
	if id -u "$LANTERN_USER" >/dev/null 2>&1; then
		log_ok "user $LANTERN_USER exists"
		if ! id -nG "$LANTERN_USER" | grep -qw "$LANTERN_DOCKER_GROUP"; then
			as_root usermod -aG "$LANTERN_DOCKER_GROUP" "$LANTERN_USER"
		fi
	else
		as_root useradd --system --gid "$LANTERN_GROUP" --groups "$LANTERN_DOCKER_GROUP" \
			--home-dir "${RV[DATA_DIR]}" --no-create-home --shell "$(nologin_shell)" \
			--comment "Lantern CI runner service" "$LANTERN_USER"
	fi
}

# install_operators USER...: add operators to the lantern group (idempotent).
install_operators() {
	local u
	for u in "$@"; do
		[[ -n "$u" ]] || continue
		id -u "$u" >/dev/null 2>&1 || die "operator $u: no such user"
		if id -nG "$u" | grep -qw "$LANTERN_GROUP"; then
			log_ok "operator $u is in $LANTERN_GROUP"
		else
			as_root usermod -aG "$LANTERN_GROUP" "$u"
			log_info "added $u to $LANTERN_GROUP (takes effect at their next login, or run: newgrp $LANTERN_GROUP)"
		fi
	done
}

# ensure_dir PATH MODE OWNER:GROUP
ensure_dir() {
	local path="$1" mode="$2" owner="$3" cur
	cur="$(as_root --read stat -c '%a %U:%G' "$path" 2>/dev/null || true)"
	if [[ "$cur" == "${mode#0} $owner" ]]; then
		log_debug "dir ok: $path"
		return 0
	fi
	as_root install -d -m "$mode" -o "${owner%%:*}" -g "${owner##*:}" "$path"
}

install_dirs() {
	log_step "Directories"
	ensure_dir "$LANTERN_ETC_DIR" 0750 "root:$LANTERN_GROUP"
	ensure_dir "${RV[CRED_DIR]}" 0700 "$LANTERN_USER:$LANTERN_GROUP"
	ensure_dir "${RV[REPOS_DIR]}" 0750 "root:$LANTERN_GROUP"
	ensure_dir "${RV[DATA_DIR]}" 0750 "$LANTERN_USER:$LANTERN_GROUP"
	if [[ "$(dirname "${RV[STATE_DB]}")" != "${RV[DATA_DIR]}" ]]; then
		ensure_dir "$(dirname "${RV[STATE_DB]}")" 0750 "$LANTERN_USER:$LANTERN_GROUP"
	fi
	log_ok "directories in place"
}

# install_binaries SRC_BIN_DIR: atomic swap, keeping the old binary as .prev.
install_binaries() {
	local src="$1" b dest
	for b in lanternd lanternctl; do
		dest="$LANTERN_BINDIR/$b"
		if [[ ! -x "$src/$b" ]]; then
			is_dry_run && {
				log_warn "missing $src/$b (dry run)"
				continue
			}
			die "missing binary $src/$b"
		fi
		if [[ -f "$dest" ]] && cmp -s "$src/$b" "$dest"; then
			log_ok "$dest up to date"
			continue
		fi
		as_root install -D -m 0755 -o root -g root "$src/$b" "$dest.lantern-new"
		# A hard link keeps the running version reachable as .prev; the
		# rename that follows is atomic, so there is never a missing binary.
		[[ -f "$dest" ]] && as_root ln -f "$dest" "$dest.prev"
		as_root mv -f "$dest.lantern-new" "$dest"
	done
}

# install_libdir SRC_ROOT: a copy of the tooling (lantern.sh, templates, docs)
# so `lantern` works from anywhere and upgrades can re-render units.
install_libdir() {
	local src="$1" item stage="$LANTERN_LIBDIR.lantern-new"
	if [[ "$(readlink -f "$src")" == "$(readlink -f "$LANTERN_LIBDIR" 2>/dev/null || true)" ]]; then
		log_ok "running from $LANTERN_LIBDIR; tooling copy already current"
		return 0
	fi
	[[ -e "$stage" ]] && safe_rm_rf "$stage"
	as_root install -d -m 0755 "$stage" "$stage/images"
	for item in lantern.sh deploy docs examples README.md VERSION; do
		[[ -e "$src/$item" ]] && as_root cp -a "$src/$item" "$stage/"
	done
	[[ -d "$src/images/runner" ]] && as_root cp -a "$src/images/runner" "$stage/images/"
	[[ -d "$src/images/pip-mirror" ]] && as_root cp -a "$src/images/pip-mirror" "$stage/images/"
	[[ -f "$src/VERSION" ]] || printf '%s\n' "$(lantern_version)" | write_root_file "$stage/VERSION" 0644
	as_root chown -R root:root "$stage"
	if [[ -d "$LANTERN_LIBDIR" ]]; then
		[[ -e "$LANTERN_LIBDIR.prev" ]] && safe_rm_rf "$LANTERN_LIBDIR.prev"
		as_root mv "$LANTERN_LIBDIR" "$LANTERN_LIBDIR.prev"
	fi
	as_root mv "$stage" "$LANTERN_LIBDIR"
}

install_files() {
	local src="$1"
	log_step "Binaries and tooling"
	install_binaries "$src/bin"
	install_libdir "$src"
	if [[ "$(readlink "$LANTERN_SBIN_LINK" 2>/dev/null || true)" != "$LANTERN_LIBDIR/lantern.sh" ]]; then
		as_root ln -sfn "$LANTERN_LIBDIR/lantern.sh" "$LANTERN_SBIN_LINK"
	fi
	log_ok "binaries in $LANTERN_BINDIR, tooling in $LANTERN_LIBDIR ($LANTERN_SBIN_LINK)"
}

# Exact memoryLimit lines of the example config shipped before job memory
# became burstable. An install copied them verbatim, which pins jobs to small
# hard limits; when all three are still unedited they are removed.
LEGACY_LIMIT_LINES=(
	'    memoryLimit: 2Gi     # hard container limit (swap disabled)'
	'    memoryLimit: 4Gi'
	'    memoryLimit: 8Gi'
)

# set_mirror_field FIELD URL LABEL: passing --with-*-mirror is an explicit
# request to use that mirror, so unlike migrate_config (which fires
# unconditionally on a known-stale default) this only fills FIELD in when it
# is still exactly the untouched default ("") -- never overwrites a value the
# operator set themselves, even to something other than URL. Backs up first.
set_mirror_field() {
	local field="$1" url="$2" label="$3" cur tmp mode
	cur="$(as_root --read cat "$LANTERN_CONFIG")"
	if grep -qE "^  $field: \"\"\s*\$" <<<"$cur"; then
		mode=fill # present, still the untouched "" default
	elif grep -qE "^  $field:" <<<"$cur"; then
		grep -qE "^  $field: \"?http" <<<"$cur" ||
			log_warn "runner.$field in $LANTERN_CONFIG is already set to something else; leaving it (this is $label)"
		return 0
	elif grep -qxE "^runner:\s*\$" <<<"$cur"; then
		mode=append # a config written before this field existed
	else
		log_warn "$LANTERN_CONFIG has no runner: section; set runner.$field: $url yourself to use $label"
		return 0
	fi
	confirm "Set runner.$field: $url in $LANTERN_CONFIG to use $label?" || {
		log_warn "set runner.$field: $url in $LANTERN_CONFIG yourself to use $label"
		return 0
	}
	tmp="$(mktemp)"
	if [[ "$mode" == fill ]]; then
		sed -E "s#^(  $field: )\"\"\s*\$#\1$url#" <<<"$cur" >"$tmp"
	else
		awk -v field="$field" -v url="$url" '
			{ print }
			!done && $0 ~ /^runner:[[:space:]]*$/ { print "  " field ": " url; done=1 }
		' <<<"$cur" >"$tmp"
	fi
	as_root cp -a "$LANTERN_CONFIG" "$LANTERN_CONFIG.bak.$(date +%Y%m%d%H%M%S)"
	write_root_file "$LANTERN_CONFIG" 0640 "root:$LANTERN_GROUP" <"$tmp"
	rm -f "$tmp"
	log_ok "set runner.$field (backup kept next to $LANTERN_CONFIG)"
}

migrate_config() {
	local cur l n=0 tmp
	cur="$(as_root --read cat "$LANTERN_CONFIG")"
	for l in "${LEGACY_LIMIT_LINES[@]}"; do
		grep -qxF -- "$l" <<<"$cur" && n=$((n + 1))
	done
	((n == ${#LEGACY_LIMIT_LINES[@]})) || return 0
	log_info "removing the old example's fixed job memory limits (2Gi/4Gi/8Gi) so jobs can use free CI memory"
	tmp="$(mktemp)"
	printf '%s\n' "$cur" | grep -vxF -f <(printf '%s\n' "${LEGACY_LIMIT_LINES[@]}") >"$tmp" || true
	as_root cp -a "$LANTERN_CONFIG" "$LANTERN_CONFIG.bak.$(date +%Y%m%d%H%M%S)"
	write_root_file "$LANTERN_CONFIG" 0640 "root:$LANTERN_GROUP" <"$tmp"
	rm -f "$tmp"
	log_ok "migrated $LANTERN_CONFIG (backup kept next to it)"
}

install_config() {
	local mirror="$1" npm_mirror="$2" pip_mirror="$3" example="$LANTERN_ROOT/examples/lantern.yaml" tmp
	log_step "Configuration"
	if as_root --read test -e "$LANTERN_CONFIG"; then
		log_ok "$LANTERN_CONFIG exists; keeping your settings"
		migrate_config
		((mirror)) && set_mirror_field registryMirror "http://$LANTERN_MIRROR_NAME:5000" "the Docker registry mirror"
		((npm_mirror)) && set_mirror_field npmMirror "http://$LANTERN_NPM_MIRROR_NAME:4873" "the npm/bun mirror"
		((pip_mirror)) && set_mirror_field pipMirror "http://$LANTERN_PIP_MIRROR_NAME:3141/root/pypi/+simple/" "the pip mirror"
	else
		[[ -r "$example" ]] || die "missing $example"
		tmp="$(mktemp)"
		# The example defaults to a published image; this install builds or
		# loads the runner image locally, so point the config at it.
		sed -E "s#^(  image: )lantern-runner:local#\1$LANTERN_RUNNER_IMAGE#" "$example" >"$tmp"
		if ((mirror)); then
			sed -i -E "s#^(  registryMirror: )\"\"#\1http://$LANTERN_MIRROR_NAME:5000#" "$tmp"
		fi
		if ((npm_mirror)); then
			sed -i -E "s#^(  npmMirror: )\"\"#\1http://$LANTERN_NPM_MIRROR_NAME:4873#" "$tmp"
		fi
		if ((pip_mirror)); then
			sed -i -E "s#^(  pipMirror: )\"\"#\1http://$LANTERN_PIP_MIRROR_NAME:3141/root/pypi/+simple/#" "$tmp"
		fi
		write_root_file "$LANTERN_CONFIG" 0640 "root:$LANTERN_GROUP" <"$tmp"
		rm -f "$tmp"
		log_ok "wrote $LANTERN_CONFIG from the example"
	fi
	if ! as_root --read test -e "${LANTERN_ENV_FILE:-/etc/lantern/lantern.env}"; then
		write_root_file "${LANTERN_ENV_FILE:-/etc/lantern/lantern.env}" 0644 root:root <"$LANTERN_ROOT/deploy/lantern.env.example"
	fi
	if ((mirror)) && ! as_root --read test -e "$LANTERN_ETC_DIR/mirror.env"; then
		write_root_file "$LANTERN_ETC_DIR/mirror.env" 0600 root:root <<'EOF'
# Optional Docker Hub credentials for the pull-through mirror (raises the
# anonymous pull rate limit). Read by lantern-mirror.service.
#REGISTRY_PROXY_USERNAME=
#REGISTRY_PROXY_PASSWORD=
EOF
	fi
	# Validate: lanternd refuses configs it cannot resolve.
	if [[ -x "$LANTERN_BINDIR/lanternd" ]] && as_root --read test -e "$LANTERN_CONFIG"; then
		if ! "$LANTERN_BINDIR/lanternd" config resolve --help >/dev/null 2>&1; then
			log_warn "this lanternd has no 'config resolve'; config not validated before start"
		elif ! as_root --read "$LANTERN_BINDIR/lanternd" config resolve --json --config "$LANTERN_CONFIG" >/dev/null; then
			die "$LANTERN_CONFIG does not resolve; fix it and re-run install"
		else
			log_ok "$LANTERN_CONFIG resolves"
		fi
	fi
}

# The credentials key encrypts stored GitHub credentials. It is generated once
# and never rotated by the installer: a new key would orphan every stored
# credential. Contents: 32 random bytes, base64-encoded.
install_credentials_key() {
	log_step "Credentials key (${RV[CRED_MODE]})"
	case "${RV[CRED_MODE]}" in
	encrypted)
		if as_root --read test -e "${RV[CRED_KEY_ENCRYPTED]}"; then
			log_ok "${RV[CRED_KEY_ENCRYPTED]} exists"
			return 0
		fi
		# shellcheck disable=SC2016 # $1/$2 expand in the root shell
		as_root_sh 'umask 077; head -c 32 /dev/urandom | base64 | systemd-creds encrypt --name="$1" - "$2"' \
			"${RV[CRED_KEY_NAME]}" "${RV[CRED_KEY_ENCRYPTED]}"
		;;
	loadcred)
		if as_root --read test -e "${RV[CRED_KEY_PLAIN]}"; then
			log_ok "${RV[CRED_KEY_PLAIN]} exists"
			return 0
		fi
		# shellcheck disable=SC2016 # $1 expands in the root shell
		as_root_sh 'umask 077; head -c 32 /dev/urandom | base64 > "$1"' "${RV[CRED_KEY_PLAIN]}"
		;;
	file)
		log_info "systemd is too old to pass credentials; lanternd creates its own key file on first start"
		return 0
		;;
	esac
	log_warn "back up the credentials key now (docs/operations.md, 'Backup and restore'); without it stored credentials are unrecoverable"
}

# install_units MIRROR NPM_MIRROR PIP_MIRROR FIREWALL [TEMPLATE_ROOT]: render
# and install units. Returns 0 when anything changed.
install_units() {
	local mirror="$1" npm_mirror="$2" pip_mirror="$3" firewall="$4" troot="${5:-$LANTERN_ROOT}"
	local changed=0 t name dest content
	log_step "systemd units"
	for t in "$troot"/deploy/systemd/*.tmpl; do
		name="$(rendered_name "$t")"
		case "$name" in
		data.mount) continue ;;
		lantern-mirror.service) ((mirror)) || unit_installed "$name" || continue ;;
		lantern-npm-mirror.service) ((npm_mirror)) || unit_installed "$name" || continue ;;
		lantern-pip-mirror.service) ((pip_mirror)) || unit_installed "$name" || continue ;;
		lantern-package-cache-prune.service | lantern-package-cache-prune.timer)
			((npm_mirror || pip_mirror)) || unit_installed "$name" || continue
			;;
		lantern-egress.service) ((firewall)) || unit_installed "$name" || continue ;;
		esac
		if [[ "$name" == lantern.tmpfiles ]]; then
			dest="$LANTERN_TMPFILES_DIR/lantern.conf"
		else
			dest="$(unit_path "$name")"
		fi
		# Render first: a template error must abort, never write a partial unit.
		content="$(render_template "$t")"
		write_root_file "$dest" 0644 root:root <<<"$content"
		if ((WRITE_CHANGED)); then
			changed=1
			log_info "updated $dest"
		fi
	done
	as_root systemd-tmpfiles --create "$LANTERN_TMPFILES_DIR/lantern.conf"
	if ((changed)); then
		as_root systemctl daemon-reload
	fi
	if ! systemctl is-enabled --quiet "$DAEMON_UNIT" 2>/dev/null; then
		as_root systemctl enable "$DAEMON_UNIT"
	fi
	log_ok "units installed (slice ${RV[SLICE]}: cpus ${RV[CPUS]}, MemoryHigh ${RV[MEMORY_HIGH]}, MemoryMax ${RV[MEMORY_MAX]})"
	((changed))
}

install_network() {
	local net="${RV[NETWORK]}" args cur icc bridge managed attached
	log_step "Docker network"
	# A fixed bridge name lets the egress firewall match the interface
	# without depending on docker's generated br-<id> name. The managed label
	# and disabled inter-container traffic match what lanternd's executor
	# creates, so one job cannot reach another.
	#
	# Pull-through mirror reachability (ADR-018) needs no second network
	# here: lanternd's executor creates and tears down one private network
	# per job that uses a mirror, entirely at runtime, so there is nothing
	# for install to provision beyond this one job network.
	args=(network create --driver bridge --label dev.lantern.component=network
		--label dev.lantern.managed=true
		-o "com.docker.network.bridge.name=$LANTERN_NETWORK_BRIDGE"
		-o com.docker.network.bridge.enable_icc=false)
	[[ -n "$LANTERN_NETWORK_SUBNET" ]] && args+=(--subnet "$LANTERN_NETWORK_SUBNET")

	if cur="$(docker_read network inspect "$net" --format \
		'{{index .Options "com.docker.network.bridge.enable_icc"}}|{{index .Options "com.docker.network.bridge.name"}}|{{index .Labels "dev.lantern.managed"}}|{{len .Containers}}' 2>/dev/null)"; then
		# '|'-separated: missing options print as empty fields, which a
		# whitespace split would collapse and shift.
		IFS='|' read -r icc bridge managed attached <<<"$cur"
		if [[ "$icc" == false && "$bridge" == "$LANTERN_NETWORK_BRIDGE" && "$managed" == true ]]; then
			log_ok "network $net exists with the expected settings"
			return 0
		fi
		if ((attached > 0)); then
			log_warn "network $net has outdated settings (icc=${icc:-unset} bridge=${bridge:-auto} managed=${managed:-unset}) but $attached container(s) use it"
			log_info "run 'lantern down --drain' and re-run install to replace it"
			return 0
		fi
		log_info "network $net has outdated settings (icc=${icc:-unset} bridge=${bridge:-auto} managed=${managed:-unset}); replacing it (no containers attached)"
		docker_cmd network rm "$net"
	fi
	docker_cmd "${args[@]}" "$net"
}

# install_runner_image SRC_ROOT REBUILD: docker load from the tarball when it
# ships a saved image, else build from images/runner.
install_runner_image() {
	local src="$1" rebuild="$2" img="$LANTERN_RUNNER_IMAGE" saved
	log_step "Runner image"
	if ((!rebuild)) && docker_read image inspect "$img" >/dev/null 2>&1; then
		log_ok "$img present (use --rebuild-image to rebuild)"
		return 0
	fi
	saved="$(compgen -G "$src/images/lantern-runner*.tar*" | head -n1 || true)"
	if [[ -n "$saved" ]]; then
		if docker_ok; then run docker load -i "$saved"; else as_root docker load -i "$saved"; fi
	elif [[ -x "$src/images/runner/build.sh" ]]; then
		log_info "building the runner image (several minutes on first build)"
		if docker_ok; then run "$src/images/runner/build.sh"; else as_root "$src/images/runner/build.sh"; fi
	else
		log_warn "no saved image or images/runner/build.sh; set runner.image to a pullable image"
		return 0
	fi
	if [[ "$img" != lantern-runner:local ]] && ! is_dry_run && ! docker_read image inspect "$img" >/dev/null 2>&1; then
		docker_cmd tag lantern-runner:local "$img"
	fi
}

# install_pip_mirror_image SRC_ROOT REBUILD: build the pip mirror image
# (images/pip-mirror). No usable published image exists (see the Dockerfile
# comment), so unlike the npm mirror (verdaccio/verdaccio, pulled ready-made
# by docker run on first start) this always builds locally.
install_pip_mirror_image() {
	local src="$1" rebuild="$2" img="$LANTERN_PIP_MIRROR_IMAGE"
	log_step "pip mirror image"
	if [[ "$img" != lantern-pip-mirror:local ]]; then
		log_info "runner.pipMirror image is $img (not the built-in lantern-pip-mirror:local); skipping build"
		return 0
	fi
	if ((!rebuild)) && docker_read image inspect "$img" >/dev/null 2>&1; then
		log_ok "$img present (use --rebuild-image to rebuild)"
		return 0
	fi
	if [[ -x "$src/images/pip-mirror/build.sh" ]]; then
		log_info "building the pip mirror image"
		if docker_ok; then run "$src/images/pip-mirror/build.sh"; else as_root "$src/images/pip-mirror/build.sh"; fi
	else
		log_warn "no images/pip-mirror/build.sh; set runner.pipMirror's image to a pullable one"
	fi
}

# ---------- service lifecycle ----------

cmd_up() {
	[[ "${1:-}" == -h || "${1:-}" == --help ]] && {
		echo "Usage: lantern.sh up   (starts slice, firewall, mirror and lanternd, then health checks)"
		return 0
	}
	require_installed
	resolve_quiet
	log_step "Starting Lantern"
	as_root systemctl start "${RV[SLICE]}"
	unit_installed "$EGRESS_UNIT" && as_root systemctl start "$EGRESS_UNIT"
	unit_installed "$MIRROR_UNIT" && as_root systemctl start "$MIRROR_UNIT"
	unit_installed "$NPM_MIRROR_UNIT" && as_root systemctl start "$NPM_MIRROR_UNIT"
	unit_installed "$PIP_MIRROR_UNIT" && as_root systemctl start "$PIP_MIRROR_UNIT"
	unit_installed "$PACKAGE_PRUNE_TIMER" && as_root systemctl start "$PACKAGE_PRUNE_TIMER"
	unit_installed "$IMAGE_SEED_TIMER" && as_root systemctl start "$IMAGE_SEED_TIMER"
	as_root systemctl start "$DAEMON_UNIT"
	if ! health_check; then
		show_recent_logs
		die "lanternd did not become healthy; see '$0 logs' and docs/troubleshooting.md"
	fi
	resume_drained
	log_ok "lanternd is up"
	ctl_read status 2>/dev/null || true
}

drain_state_file() { echo "${RV[DATA_DIR]}/.drain-suspended"; }

# set_suspend NAME true|false. Prefers dedicated lanternctl verbs and falls
# back to re-applying the resource with spec.suspend set.
set_suspend() {
	local name="$1" val="$2" verb=resume
	[[ "$val" == true ]] && verb=suspend
	if ctl_read --help 2>/dev/null | grep -qE "^[[:space:]]+${verb}[[:space:]]"; then
		ctl "$verb" "$name"
	else
		have jq || die "jq is required to toggle spec.suspend"
		ctl_read get repo "$name" -o json | jq --argjson v "$val" 'del(.status) | .spec.suspend = $v' |
			ctl apply -f -
	fi
}

drain_all() {
	local timeout="$1" names name n deadline last=0 state
	have jq || die "--drain needs jq"
	state="$(drain_state_file)"
	if unit_active "$DAEMON_UNIT"; then
		names="$(ctl_read get repos -o json | jq -r '
			(if type == "array" then .[] else (.items // [])[] end)
			| select((.spec.suspend // false) | not) | .metadata.name')"
		if [[ -n "$names" ]]; then
			log_step "Suspending $(wc -l <<<"$names" | tr -d ' ') repositories (new jobs stay queued on GitHub)"
			# Record which repos we suspended so 'up' resumes exactly those.
			{
				as_root --read cat "$state" 2>/dev/null || true
				printf '%s\n' "$names"
			} | sort -u | write_root_file "$state" 0640 "root:$LANTERN_GROUP"
			while read -r name; do
				set_suspend "$name" true
			done <<<"$names"
		fi
	else
		log_warn "lanternd is not running; cannot suspend repositories, only waiting for jobs"
	fi
	is_dry_run && return 0
	deadline=$((SECONDS + timeout))
	while n="$(count_managed)" && ((n > 0)); do
		if ((SECONDS >= deadline)); then
			die "$n jobs still running after ${timeout}s. Repositories stay suspended. Wait and re-run 'down --drain', or 'down --force' to stop them"
		fi
		if ((SECONDS - last >= 30)); then
			log_info "$n jobs still running ($((deadline - SECONDS))s left)"
			last=$SECONDS
		fi
		sleep 5
	done
	log_ok "no Lantern jobs running"
}

resume_drained() {
	local state names name
	state="$(drain_state_file)"
	as_root --read test -f "$state" 2>/dev/null || return 0
	names="$(as_root --read cat "$state")"
	if [[ -n "$names" ]]; then
		log_step "Resuming repositories suspended by 'down --drain'"
		while read -r name; do
			if [[ -n "$name" ]]; then set_suspend "$name" false; fi
		done <<<"$names"
	fi
	as_root rm -f "$state"
}

cmd_down() {
	local drain=0 force=0 timeout="$LANTERN_DRAIN_TIMEOUT" ids n
	while (($#)); do
		case "$1" in
		--drain) drain=1 ;;
		--force) force=1 ;;
		--timeout) timeout="${2:?--timeout needs seconds}"; shift ;;
		-h | --help)
			echo "Usage: lantern.sh down [--drain [--timeout SECONDS]] [--force]"
			return 0
			;;
		*) die "down: unknown flag $1" ;;
		esac
		shift
	done
	[[ "$timeout" =~ ^[0-9]+$ ]] || die "--timeout must be seconds"
	require_installed
	resolve_quiet
	if ((drain)); then drain_all "$timeout"; fi

	log_step "Stopping lanternd"
	as_root systemctl stop "$DAEMON_UNIT"

	n="$(count_managed)"
	if ((force)); then
		if ((n > 0)); then
			confirm "Stop $n running Lantern job containers? Their GitHub jobs will fail" ||
				die "aborted; lanternd is stopped, jobs keep running"
			ids="$(managed_containers)"
			# shellcheck disable=SC2086 # ids is a whitespace-separated list
			docker_cmd stop --time "$LANTERN_STOP_GRACE" $ids
		fi
		unit_installed "$MIRROR_UNIT" && as_root systemctl stop "$MIRROR_UNIT"
		unit_installed "$NPM_MIRROR_UNIT" && as_root systemctl stop "$NPM_MIRROR_UNIT"
		unit_installed "$PIP_MIRROR_UNIT" && as_root systemctl stop "$PIP_MIRROR_UNIT"
	elif ((n > 0)); then
		log_info "$n Lantern jobs keep running; lanternd re-adopts them on '$0 up'"
	fi
	log_ok "lanternd stopped"
}

cmd_restart() {
	require_installed
	resolve_quiet
	log_step "Restarting lanternd (running jobs are not affected)"
	as_root systemctl restart "$DAEMON_UNIT"
	health_check || {
		show_recent_logs
		die "lanternd did not become healthy after restart"
	}
	log_ok "lanternd restarted"
}

cmd_status() {
	local u st
	resolve_quiet
	printf '%sLantern %s%s\n' "$C_BOLD" "$(lantern_version)" "$C_RESET"
	for u in "$DAEMON_UNIT" "${RV[SLICE]}" "$MIRROR_UNIT" "$NPM_MIRROR_UNIT" "$PIP_MIRROR_UNIT" \
		"$PACKAGE_PRUNE_TIMER" "$IMAGE_SEED_TIMER" "$EGRESS_UNIT"; do
		if [[ "$u" == "$DAEMON_UNIT" || "$u" == "${RV[SLICE]}" ]] || unit_installed "$u"; then
			st="$(systemctl is-active "$u" 2>/dev/null || true)"
			case "$st" in
			active) printf '  %-26s %s%s%s\n' "$u" "$C_GREEN" "$st" "$C_RESET" ;;
			failed) printf '  %-26s %s%s%s\n' "$u" "$C_RED" "$st" "$C_RESET" ;;
			*) printf '  %-26s %s\n' "$u" "${st:-unknown}" ;;
			esac
		fi
	done
	if [[ -r "/sys/fs/cgroup/${RV[SLICE]}/memory.current" ]]; then
		printf '  %-26s memory %s / high %s / max %s, cpus %s\n' "slice usage" \
			"$(human_bytes "$(<"/sys/fs/cgroup/${RV[SLICE]}/memory.current")")" \
			"${RV[MEMORY_HIGH]}" "${RV[MEMORY_MAX]}" "${RV[CPUS]}"
	fi
	printf '  %-26s %s\n' "job containers" "$(count_managed)"
	echo
	if unit_active "$DAEMON_UNIT"; then
		ctl_read status || log_warn "lanternctl status failed"
	else
		systemctl --no-pager --lines=10 status "$DAEMON_UNIT" 2>/dev/null || true
	fi
}

cmd_logs() {
	local args=(--no-pager -n 200) unit_args=(-u "$DAEMON_UNIT")
	while (($#)); do
		case "$1" in
		-f | --follow) args+=(-f) ;;
		-n | --lines) args+=(-n "${2:?}"); shift ;;
		--since) args+=(--since "${2:?}"); shift ;;
		--all) unit_args+=(-u "$MIRROR_UNIT" -u "$NPM_MIRROR_UNIT" -u "$PIP_MIRROR_UNIT" -u "$EGRESS_UNIT") ;;
		-h | --help)
			echo "Usage: lantern.sh logs [-f] [-n N] [--since TIME] [--all]"
			return 0
			;;
		*) die "logs: unknown flag $1" ;;
		esac
		shift
	done
	journal "${unit_args[@]}" "${args[@]}"
}

# ---------- upgrade / rollback ----------

cmd_upgrade() {
	local tarball="" tmp new newver oldver
	while (($#)); do
		case "$1" in
		-h | --help)
			echo "Usage: lantern.sh upgrade <lantern-VERSION-linux-ARCH.tar.gz>"
			return 0
			;;
		*) tarball="$1" ;;
		esac
		shift
	done
	[[ -n "$tarball" ]] || die "upgrade: pass the release tarball"
	[[ -f "$tarball" ]] || die "no such file: $tarball"
	require_installed
	resolve_quiet

	tmp="$(mktemp -d)"
	CLEANUP+=("$tmp")
	tar -xzf "$tarball" -C "$tmp"
	new="$(find "$tmp" -mindepth 1 -maxdepth 2 -name lantern.sh -printf '%h\n' | head -n1)"
	[[ -n "$new" ]] || die "$tarball does not look like a Lantern release (no lantern.sh)"
	for b in lanternd lanternctl; do
		[[ -x "$new/bin/$b" ]] || die "$tarball has no bin/$b"
	done
	bin_runs "$new/bin/lanternd" || die "$new/bin/lanternd does not run here (wrong architecture?)"
	newver="$(cat "$new/VERSION" 2>/dev/null || echo unknown)"
	oldver="$(bin_version "$LANTERN_BINDIR/lanternd")"
	if [[ -x "$LANTERN_BINDIR/lanternd" ]] && cmp -s "$new/bin/lanternd" "$LANTERN_BINDIR/lanternd" &&
		cmp -s "$new/bin/lanternctl" "$LANTERN_BINDIR/lanternctl"; then
		log_ok "binaries already at $newver; refreshing tooling and units only"
	fi
	confirm "Upgrade Lantern ($oldver -> $newver)? lanternd restarts; running jobs continue" || die "aborted"

	# Load a shipped runner image before touching the service.
	if compgen -G "$new/images/lantern-runner*.tar*" >/dev/null; then
		install_runner_image "$new" 1
	fi

	log_step "Upgrading to $newver"
	as_root systemctl stop "$DAEMON_UNIT"
	install_binaries "$new/bin"
	install_libdir "$new"
	resolve_quiet
	install_units 0 0 0 0 "$new" || true
	unit_installed "$IMAGE_SEED_TIMER" && as_root systemctl enable --now "$IMAGE_SEED_TIMER"
	as_root systemctl start "$DAEMON_UNIT"
	if health_check; then
		log_ok "upgraded to $newver (previous binaries kept as .prev; '$0 rollback-binary' reverts)"
		return 0
	fi

	log_error "upgrade failed the health check; rolling back"
	show_recent_logs 40
	as_root systemctl stop "$DAEMON_UNIT" || true
	swap_prev_binaries
	if as_root --read test -d "$LANTERN_LIBDIR.prev"; then
		safe_rm_rf "$LANTERN_LIBDIR"
		as_root mv "$LANTERN_LIBDIR.prev" "$LANTERN_LIBDIR"
	fi
	install_units 0 0 0 0 "$LANTERN_LIBDIR" || true
	as_root systemctl reset-failed "$DAEMON_UNIT" || true
	as_root systemctl start "$DAEMON_UNIT"
	if health_check; then
		die "upgrade to $newver failed and was rolled back to $oldver"
	fi
	die "upgrade failed AND the rollback is unhealthy; see '$0 logs' and docs/troubleshooting.md"
}

# swap_prev_binaries: exchange current and .prev, so a second rollback rolls
# forward again.
swap_prev_binaries() {
	local b dest
	for b in lanternd lanternctl; do
		dest="$LANTERN_BINDIR/$b"
		as_root --read test -f "$dest.prev" || is_dry_run || die "no previous binary at $dest.prev"
	done
	for b in lanternd lanternctl; do
		dest="$LANTERN_BINDIR/$b"
		as_root ln -f "$dest" "$dest.swap"
		as_root mv -f "$dest.prev" "$dest"
		as_root mv -f "$dest.swap" "$dest.prev"
	done
}

cmd_rollback_binary() {
	[[ "${1:-}" == -h || "${1:-}" == --help ]] && {
		echo "Usage: lantern.sh rollback-binary   (swap lanternd/lanternctl with their .prev copies)"
		return 0
	}
	require_installed
	resolve_quiet
	local cur prev b
	cur="$(bin_version "$LANTERN_BINDIR/lanternd")"
	prev="$(bin_version "$LANTERN_BINDIR/lanternd.prev")"
	for b in lanternd lanternctl; do
		[[ -f "$LANTERN_BINDIR/$b.prev" ]] || is_dry_run || die "no previous binary at $LANTERN_BINDIR/$b.prev; nothing to roll back to"
	done
	confirm "Roll lanternd back ($cur -> $prev)? Running jobs continue" || die "aborted"
	as_root systemctl stop "$DAEMON_UNIT"
	swap_prev_binaries
	as_root systemctl reset-failed "$DAEMON_UNIT" 2>/dev/null || true
	as_root systemctl start "$DAEMON_UNIT"
	health_check || {
		show_recent_logs
		die "rolled back binaries are unhealthy; '$0 rollback-binary' again restores $cur"
	}
	log_ok "rolled back to $prev"
}

# ---------- uninstall ----------

cmd_uninstall() {
	local purge=0 u n mount_unit
	while (($#)); do
		case "$1" in
		--purge) purge=1 ;;
		-h | --help)
			echo "Usage: lantern.sh uninstall [--purge]   (--purge also deletes config, credentials, data and the lantern user)"
			return 0
			;;
		*) die "uninstall: unknown flag $1" ;;
		esac
		shift
	done
	resolve_quiet
	n="$(count_managed)"
	if ((purge && n > 0)); then
		die "$n Lantern jobs are running; stop them first: $0 down --drain (or --force)"
	fi
	confirm "Uninstall Lantern from this host? Config and data are kept unless --purge" || die "aborted"

	log_step "Removing services"
	for u in "$DAEMON_UNIT" "$MIRROR_UNIT" "$NPM_MIRROR_UNIT" "$PIP_MIRROR_UNIT" \
		"$PACKAGE_PRUNE_TIMER" "$PACKAGE_PRUNE_SERVICE" "$IMAGE_SEED_TIMER" "$IMAGE_SEED_SERVICE" "$EGRESS_UNIT"; do
		if unit_installed "$u"; then
			as_root systemctl disable --now "$u" || true
			as_root rm -f "$(unit_path "$u")"
		fi
	done
	# Removing the slice unit does not disturb jobs still inside it; systemd
	# drops it once the last container exits.
	unit_installed "${RV[SLICE]}" && as_root rm -f "$(unit_path "${RV[SLICE]}")"
	as_root rm -f "$LANTERN_TMPFILES_DIR/lantern.conf"
	as_root systemctl daemon-reload

	log_step "Removing binaries and tooling"
	as_root rm -f "$LANTERN_BINDIR/lanternd" "$LANTERN_BINDIR/lanternctl" \
		"$LANTERN_BINDIR/lanternd.prev" "$LANTERN_BINDIR/lanternctl.prev" "$LANTERN_SBIN_LINK"
	[[ -d "$LANTERN_LIBDIR.prev" ]] && safe_rm_rf "$LANTERN_LIBDIR.prev"
	# The running script may live in LIBDIR; bash has already read what it
	# needs for the remaining steps only if we delete it last.
	local libdir_to_remove=""
	[[ -d "$LANTERN_LIBDIR" ]] && libdir_to_remove="$LANTERN_LIBDIR"

	if ((!purge)); then
		((n > 0)) && log_info "$n job containers are still running; they exit when their jobs finish"
		[[ -n "$libdir_to_remove" ]] && safe_rm_rf "$libdir_to_remove"
		log_ok "uninstalled. Kept: $LANTERN_ETC_DIR, ${RV[DATA_DIR]}, user $LANTERN_USER, docker network ${RV[NETWORK]}, image $LANTERN_RUNNER_IMAGE"
		return 0
	fi

	confirm "PERMANENTLY delete $LANTERN_ETC_DIR (config, credentials key) and ${RV[DATA_DIR]} (state, caches)?" || die "aborted before purge"
	log_step "Purging data"
	if docker_read network inspect "${RV[NETWORK]}" >/dev/null 2>&1; then
		docker_cmd network rm "${RV[NETWORK]}" || log_warn "could not remove network ${RV[NETWORK]}"
	fi
	# Per-job mirror networks (ADR-018) are created and torn down by lanternd
	# itself as jobs start and finish; this only mops up any left behind by a
	# daemon that was killed mid-job.
	local leftover
	leftover="$(docker_read network ls --filter label=dev.lantern.runner -q)"
	if [[ -n "$leftover" ]]; then
		# shellcheck disable=SC2086 # word-split on purpose: one ID per line
		docker_cmd network rm $leftover || log_warn "could not remove some leftover per-job mirror networks"
	fi
	if docker_read container inspect "$LANTERN_MIRROR_NAME" >/dev/null 2>&1; then
		docker_cmd rm -f "$LANTERN_MIRROR_NAME" || true
	fi
	if docker_read container inspect "$LANTERN_NPM_MIRROR_NAME" >/dev/null 2>&1; then
		docker_cmd rm -f "$LANTERN_NPM_MIRROR_NAME" || true
	fi
	if docker_read container inspect "$LANTERN_PIP_MIRROR_NAME" >/dev/null 2>&1; then
		docker_cmd rm -f "$LANTERN_PIP_MIRROR_NAME" || true
	fi
	if docker_read image inspect "$LANTERN_RUNNER_IMAGE" >/dev/null 2>&1; then
		docker_cmd rmi "$LANTERN_RUNNER_IMAGE" || log_warn "runner image still in use; left in place"
	fi
	if docker_read image inspect lantern-pip-mirror:local >/dev/null 2>&1; then
		docker_cmd rmi lantern-pip-mirror:local || log_warn "pip mirror image still in use; left in place"
	fi
	mount_unit="${RV[MOUNT_UNIT]}"
	if [[ -n "$mount_unit" ]] && unit_installed "$mount_unit" && as_root --read grep -q 'provision-volume.sh' "$(unit_path "$mount_unit")"; then
		as_root systemctl disable --now "$mount_unit"
		as_root rm -f "$(unit_path "$mount_unit")"
		as_root rm -f "$LANTERN_VOLUME_IMAGE_DIR/lantern-data.img"
		as_root systemctl daemon-reload
	fi
	if mountpoint -q "${RV[DATA_DIR]}" 2>/dev/null; then
		die "${RV[DATA_DIR]} is still a mount point (not ours?); unmount it and re-run uninstall --purge"
	fi
	safe_rm_rf "${RV[DATA_DIR]}"
	safe_rm_rf "$LANTERN_ETC_DIR"
	if id -u "$LANTERN_USER" >/dev/null 2>&1; then as_root userdel "$LANTERN_USER"; fi
	if getent group "$LANTERN_GROUP" >/dev/null; then as_root groupdel "$LANTERN_GROUP" || true; fi
	[[ -n "$libdir_to_remove" ]] && safe_rm_rf "$libdir_to_remove"
	log_ok "Lantern purged"
}

# ---------- build / dist ----------

# go_bin finds a Go toolchain: $GO if it resolves, then PATH, then the usual
# per-user and system install locations (also for the invoking user under sudo).
go_bin() {
	local c home
	if [[ -n "${GO:-}" ]] && c="$(command -v "$GO" 2>/dev/null)"; then echo "$c"; return; fi
	if have go; then command -v go; return; fi
	home="$HOME"
	if [[ -n "${SUDO_USER:-}" ]]; then home="$(getent passwd "$SUDO_USER" | cut -d: -f6)"; fi
	for c in /usr/local/go/bin/go "$home/.local/go/bin/go" "$home/go/bin/go" "$home/sdk/go/bin/go"; do
		if [[ -x "$c" ]]; then echo "$c"; return; fi
	done
	die "Go toolchain not found (looked in PATH, /usr/local/go/bin, ~/.local/go/bin); set GO=/path/to/go"
}

# build_binaries ARCH OUTDIR
build_binaries() {
	local arch="$1" out="$2" ver commit date ldflags c go
	go="$(go_bin)"
	ver="$(lantern_version)"
	commit="$(git -C "$LANTERN_ROOT" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
	# SOURCE_DATE_EPOCH keeps builds reproducible (defaults to the commit time).
	date="${SOURCE_DATE_EPOCH:-$(git -C "$LANTERN_ROOT" log -1 --format=%ct 2>/dev/null || date +%s)}"
	date="$(date -u -d "@$date" +%Y-%m-%dT%H:%M:%SZ)"
	ldflags="-s -w -X main.version=$ver -X main.commit=$commit -X main.date=$date"
	for c in lanternd lanternctl; do
		log_info "go build ./cmd/$c ($ver, linux/$arch)"
		(cd "$LANTERN_ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" run "$go" build -trimpath \
			-ldflags "$ldflags" -o "$out/$c" "./cmd/$c")
	done
}

cmd_build() {
	local arch images=1 bins=1
	arch="$(go_arch)"
	while (($#)); do
		case "$1" in
		--arch) arch="${2:?}"; shift ;;
		--no-image) images=0 ;;
		--image-only) bins=0 ;;
		-h | --help)
			echo "Usage: lantern.sh build [--arch amd64|arm64] [--no-image] [--image-only]"
			return 0
			;;
		*) die "build: unknown flag $1" ;;
		esac
		shift
	done
	if ((bins)); then
		log_step "Building binaries"
		build_binaries "$arch" "$LANTERN_ROOT/bin"
		log_ok "bin/lanternd bin/lanternctl ($(lantern_version))"
	fi
	if ((images)); then
		log_step "Building runner image"
		[[ -x "$LANTERN_ROOT/images/runner/build.sh" ]] || die "images/runner/build.sh not found"
		docker_ok || die "cannot reach docker as this user; add yourself to the docker group or run as root"
		run "$LANTERN_ROOT/images/runner/build.sh"
	fi
}

cmd_dist() {
	local arch with_image=0 build=1 ver name stage out tarball
	arch="$(go_arch)"
	while (($#)); do
		case "$1" in
		--arch) arch="${2:?}"; shift ;;
		--with-image) with_image=1 ;;
		--no-build) build=0 ;;
		-h | --help)
			echo "Usage: lantern.sh dist [--arch amd64|arm64] [--with-image] [--no-build]"
			return 0
			;;
		*) die "dist: unknown flag $1" ;;
		esac
		shift
	done
	ver="$(lantern_version)"
	name="lantern-$ver-linux-$arch"
	out="$LANTERN_ROOT/dist"
	stage="$out/stage/lantern"
	tarball="$out/$name.tar.gz"
	log_step "Packaging $name"
	run rm -rf "$out/stage"
	run mkdir -p "$stage/bin" "$stage/images"
	if ((build)); then
		build_binaries "$arch" "$stage/bin"
	else
		local b
		for b in lanternd lanternctl; do
			[[ -x "$LANTERN_ROOT/bin/$b" ]] || die "--no-build: bin/$b missing; run '$0 build' first"
			run cp "$LANTERN_ROOT/bin/$b" "$stage/bin/"
		done
	fi
	run cp -a "$LANTERN_ROOT/lantern.sh" "$LANTERN_ROOT/deploy" "$LANTERN_ROOT/docs" "$stage/"
	[[ -d "$LANTERN_ROOT/examples" ]] && run cp -a "$LANTERN_ROOT/examples" "$stage/"
	[[ -f "$LANTERN_ROOT/README.md" ]] && run cp "$LANTERN_ROOT/README.md" "$stage/"
	[[ -f "$LANTERN_ROOT/LICENSE" ]] && run cp "$LANTERN_ROOT/LICENSE" "$stage/"
	[[ -d "$LANTERN_ROOT/images/runner" ]] && run cp -a "$LANTERN_ROOT/images/runner" "$stage/images/"
	[[ -d "$LANTERN_ROOT/images/pip-mirror" ]] && run cp -a "$LANTERN_ROOT/images/pip-mirror" "$stage/images/"
	is_dry_run || printf '%s\n' "$ver" >"$stage/VERSION"
	if ((with_image)); then
		docker_ok || die "--with-image needs docker access"
		docker image inspect lantern-runner:local >/dev/null 2>&1 ||
			die "lantern-runner:local not built; run '$0 build --image-only' first"
		log_info "saving lantern-runner:local into the tarball (large)"
		is_dry_run || docker save lantern-runner:local | gzip -1 >"$stage/images/lantern-runner.tar.gz"
	fi
	# Deterministic archive: sorted, fixed owner and mtime.
	run tar --sort=name --owner=0 --group=0 --numeric-owner \
		--mtime="@${SOURCE_DATE_EPOCH:-$(git -C "$LANTERN_ROOT" log -1 --format=%ct 2>/dev/null || date +%s)}" \
		-C "$out/stage" -czf "$tarball" lantern
	if ! is_dry_run; then
		(cd "$out" && sha256sum "$name.tar.gz" >"$name.tar.gz.sha256")
		rm -rf "$out/stage"
		log_ok "$tarball ($(du -h "$tarball" | cut -f1)), checksum in $name.tar.gz.sha256"
	fi
}

# ---------- main ----------

main() {
	local cmd="" args=()
	while (($#)); do
		case "$1" in
		-n | --dry-run) LANTERN_DRY_RUN=1 ;;
		-y | --yes) LANTERN_ASSUME_YES=1 ;;
		-v | --verbose) LANTERN_VERBOSE=1 ;;
		--no-color)
			NO_COLOR=1
			_lantern_init_colors
			;;
		--config) LANTERN_CONFIG="${2:?--config needs a file}"; shift ;;
		--config=*) LANTERN_CONFIG="${1#*=}" ;;
		--env-file) LANTERN_ENV_FILE="${2:?--env-file needs a file}"; shift ;;
		--env-file=*) LANTERN_ENV_FILE="${1#*=}" ;;
		--version) cmd=version ;;
		--)
			shift
			args+=("$@")
			break
			;;
		*)
			if [[ -z "$cmd" && "$1" != -* ]]; then cmd="$1"; else args+=("$1"); fi
			;;
		esac
		shift
	done
	export LANTERN_DRY_RUN LANTERN_ASSUME_YES LANTERN_VERBOSE
	[[ -n "${LANTERN_CONFIG:-}" ]] && export LANTERN_CONFIG
	[[ -n "${LANTERN_ENV_FILE:-}" ]] && export LANTERN_ENV_FILE
	lantern_load_settings

	case "$cmd" in
	doctor) cmd_doctor "${args[@]}" ;;
	install) cmd_install "${args[@]}" ;;
	uninstall) cmd_uninstall "${args[@]}" ;;
	up | start) cmd_up "${args[@]}" ;;
	down | stop) cmd_down "${args[@]}" ;;
	restart) cmd_restart "${args[@]}" ;;
	status) cmd_status "${args[@]}" ;;
	logs) cmd_logs "${args[@]}" ;;
	upgrade) cmd_upgrade "${args[@]}" ;;
	rollback-binary) cmd_rollback_binary "${args[@]}" ;;
	build) cmd_build "${args[@]}" ;;
	dist) cmd_dist "${args[@]}" ;;
	version) lantern_version ;;
	"" | help | -h | --help) usage ;;
	*)
		log_error "unknown command: $cmd"
		usage >&2
		exit 64
		;;
	esac
}

main "$@"
