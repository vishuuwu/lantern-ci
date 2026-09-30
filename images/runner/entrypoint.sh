#!/usr/bin/env bash
# lantern-entrypoint: boots one single-use GitHub Actions runner inside a
# Lantern job container and reports progress to the executor through the phase
# file protocol described in SPEC.md ("Runner container protocol").
#
# The script runs as root so it can start and stop the inner dockerd directly,
# then drops to the runner user with setpriv for run.sh. setpriv execs in
# place (no PAM session, no extra process), so the runner's pid is ours to
# signal and wait on, and nothing depends on the sudoers policy that jobs are
# free to change. If a derived image switches to a non-root USER, privileged
# steps fall back to `sudo -n`.
set -Eeuo pipefail

readonly META_DIR=${LANTERN_META_DIR:-/lantern}
readonly PHASE_FILE=$META_DIR/phase
readonly DOCKERD_LOG=$META_DIR/dockerd.log
readonly RUNNER_USER=runner
readonly RUNNER_HOME=/home/runner
readonly WORK_DIR=$RUNNER_HOME/_work
readonly TOOL_CACHE=${RUNNER_TOOL_CACHE:-/opt/hostedtoolcache}
readonly DOCKER_DATA_ROOT=/var/lib/docker
readonly DOCKERD_TIMEOUT_SECONDS=60
readonly DOCKERD_STOP_SECONDS=20
readonly DOCKERD_LOG_MAX_BYTES=${LANTERN_DOCKERD_LOG_MAX_BYTES:-10485760}
readonly MIN_FREE_BYTES=${LANTERN_MIN_FREE_BYTES:-1073741824}
# "" = min(25% of the data-root's filesystem, 4 GiB).
readonly CACHE_MIN_FREE=${LANTERN_CACHE_MIN_FREE:-}
readonly CACHE_MIN_FREE_CAP=$((4 << 30))
readonly PRUNE_TIMEOUT_SECONDS=600

readonly EX_CONFIG=64
readonly EX_DOCKERD=65
readonly EX_REGISTER=66
readonly EX_NODISK=67

dockerd_pid=""
runner_pid=""
watcher_pid=""
stopping=0
interrupted=0

log() { printf 'lantern-entrypoint: %s\n' "$*" >&2; }

# phase appends "<unix-ts> <phase> [detail]". Lines are far below PIPE_BUF, so
# O_APPEND writes from the watcher and the main shell never interleave.
phase() { printf '%s %s\n' "$(date +%s)" "$*" >>"$PHASE_FILE"; }

job_started() { grep -q '^[0-9]* job-start' "$PHASE_FILE" 2>/dev/null; }

# Command prefixes rather than wrapper functions: a function run with & is a
# forked subshell, so $! would name the subshell instead of the process we
# need to signal.
if ((EUID == 0)); then
	readonly -a AS_ROOT=()
	readonly -a AS_RUNNER=(setpriv --reuid="$RUNNER_USER" --regid="$RUNNER_USER" --init-groups --)
else
	readonly -a AS_ROOT=(sudo -n --)
	readonly -a AS_RUNNER=()
fi

as_root() { "${AS_ROOT[@]}" "$@"; }

# shellcheck disable=SC2329 # invoked from a trap
on_exit() {
	local rc=$?
	trap - EXIT TERM INT
	if [[ -n $watcher_pid ]]; then
		kill "$watcher_pid" 2>/dev/null || true
		wait "$watcher_pid" 2>/dev/null || true
	fi
	stop_dockerd
	phase "exit $rc" || true
	exit "$rc"
}

# shellcheck disable=SC2329 # invoked from a trap
on_signal() {
	stopping=1
	interrupted=1
	if [[ -n $runner_pid ]]; then
		log "stop requested; forwarding SIGTERM to the runner"
		kill -TERM "$runner_pid" 2>/dev/null || true
	else
		exit 143
	fi
}

validate() {
	local var
	for var in ACTIONS_RUNNER_INPUT_JITCONFIG LANTERN_RUNNER_ID; do
		if [[ -z ${!var:-} ]]; then
			log "$var is required"
			exit "$EX_CONFIG"
		fi
	done
	if [[ ! $LANTERN_RUNNER_ID =~ ^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$ ]]; then
		log "LANTERN_RUNNER_ID must be a DNS label"
		exit "$EX_CONFIG"
	fi
	case ${LANTERN_DOCKERD:-0} in
	0 | 1) ;;
	*)
		log "LANTERN_DOCKERD must be 0 or 1"
		exit "$EX_CONFIG"
		;;
	esac
	for var in DOCKERD_LOG_MAX_BYTES MIN_FREE_BYTES; do
		if [[ ! ${!var} =~ ^[0-9]+$ ]]; then
			log "$var must be a byte count"
			exit "$EX_CONFIG"
		fi
	done
	if [[ -n $CACHE_MIN_FREE && ! $CACHE_MIN_FREE =~ ^[0-9]+$ ]]; then
		log "LANTERN_CACHE_MIN_FREE must be a byte count"
		exit "$EX_CONFIG"
	fi
	if [[ ! -x $RUNNER_HOME/run.sh ]]; then
		log "$RUNNER_HOME/run.sh not found; is this a lantern runner image?"
		exit "$EX_CONFIG"
	fi
	if ! id "$RUNNER_USER" >/dev/null 2>&1; then
		log "user $RUNNER_USER does not exist"
		exit "$EX_CONFIG"
	fi
	if ((EUID != 0)) && ! sudo -n true 2>/dev/null; then
		log "must run as root or have passwordless sudo"
		exit "$EX_CONFIG"
	fi
	if [[ ${LANTERN_DOCKERD:-0} == 1 ]] && ! command -v dockerd >/dev/null; then
		log "LANTERN_DOCKERD=1 but dockerd is not installed"
		exit "$EX_CONFIG"
	fi
}

# df_bytes FIELD PATH; under an XFS project quota df reports the quota.
df_bytes() {
	df --output="$1" -B1 "$2" | tail -n 1 | tr -d '[:space:]'
}

check_disk() {
	local path=$1 need=${2:-$MIN_FREE_BYTES} avail
	avail=$(df_bytes avail "$path")
	if ((avail < need)); then
		log "only $avail bytes free on $path (need $need)"
		exit "$EX_NODISK"
	fi
}

docker_min_free() {
	if [[ -n $CACHE_MIN_FREE ]]; then
		echo "$CACHE_MIN_FREE"
		return
	fi
	local quarter
	quarter=$(($(df_bytes size "$DOCKER_DATA_ROOT") / 4))
	echo $((quarter < CACHE_MIN_FREE_CAP ? quarter : CACHE_MIN_FREE_CAP))
}

# Docker 28 renamed --keep-storage to --reserved-space.
builder_prune() {
	as_root timeout "$PRUNE_TIMEOUT_SECONDS" docker builder prune -af --keep-storage "$1" >/dev/null 2>&1 ||
		as_root timeout "$PRUNE_TIMEOUT_SECONDS" docker builder prune -af --reserved-space "$1" >/dev/null 2>&1 ||
		log "docker builder prune failed"
}

# free_docker_space prunes the inner dockerd (never anything outside this
# container) when the data-root, usually a warm cache lease, is short of space.
free_docker_space() {
	local need=$1 before avail size step
	before=$(df_bytes avail "$DOCKER_DATA_ROOT")
	if ((before >= need)); then
		return 0
	fi
	size=$(df_bytes size "$DOCKER_DATA_ROOT")
	log "only $before bytes free on $DOCKER_DATA_ROOT (want $need); pruning this job's docker cache"
	for step in builder images system; do
		case $step in
		builder) builder_prune $((size / 2)) ;;
		images)
			as_root timeout "$PRUNE_TIMEOUT_SECONDS" docker image prune -af --filter until=72h >/dev/null 2>&1 ||
				log "docker image prune failed"
			;;
		system)
			as_root timeout "$PRUNE_TIMEOUT_SECONDS" docker system prune -af >/dev/null 2>&1 ||
				log "docker system prune failed"
			;;
		esac
		avail=$(df_bytes avail "$DOCKER_DATA_ROOT")
		log "after $step prune: $avail bytes free"
		if ((avail >= need)); then
			break
		fi
	done
	local freed=$((avail - before))
	if ((freed < 0)); then
		freed=0
	fi
	log "freed $freed bytes on $DOCKER_DATA_ROOT"
	phase "cache-pruned $freed"
}

# fix_ownership hands mounted directories to the runner user. It is
# deliberately not recursive: lease contents were written by the same uid in
# earlier jobs, and a recursive chown of a warm Docker data-root would cost
# minutes.
fix_ownership() {
	local uid dir
	uid=$(id -u "$RUNNER_USER")
	for dir in "$WORK_DIR" "$RUNNER_HOME/.cache" "$TOOL_CACHE"; do
		as_root mkdir -p "$dir"
		if [[ $(stat -c %u "$dir") != "$uid" ]]; then
			as_root chown "$RUNNER_USER:$RUNNER_USER" "$dir"
		fi
	done
}

# setup_package_mirrors points bun/npm and pip at their pull-through mirrors
# as a DEFAULT only, never overriding a project's own explicit choice:
#
#   - npm: NPM_CONFIG_REGISTRY is higher precedence than a project's own
#     .npmrc, so it would silently override an explicit `registry=` there
#     (verified: `npm config get registry` with NPM_CONFIG_REGISTRY set
#     reports the project's line "overridden by env"). NPM_CONFIG_GLOBALCONFIG
#     instead points npm at a "global config" file, which ranks BELOW a
#     project's own .npmrc (verified the reverse: with NPM_CONFIG_GLOBALCONFIG
#     set, a project .npmrc's `registry=` reports "overridden by project" and
#     wins; a project with no `registry=` line falls through to ours). A
#     scoped registry (`@scope:registry=...`) is an entirely different config
#     key either way, so it is never touched by either mechanism.
#   - bun: same shape, different file. BUN_CONFIG_REGISTRY overrides a
#     project's bunfig.toml (verified with a real `bun install` against a
#     throwaway HTTP server: the env var won, contacting our server instead
#     of the project's declared registry), so it is not used either. Bun
#     falls back to a global $HOME/.bunfig.toml only when the project (cwd
#     upward) has none (verified both directions the same way), which is
#     exactly RUNNER_HOME here since job repos check out under WORK_DIR, a
#     different directory.
#   - pip: pip has no per-project config file it discovers on its own (no
#     analogue of .npmrc's directory walk; `pip config debug` lists only
#     global/site/user locations plus PIP_CONFIG_FILE). A project's actual
#     override mechanism is a `--index-url`/`--extra-index-url` line inside
#     requirements.txt (or its own PIP_INDEX_URL in the workflow), which pip
#     treats as a command-line option and so always outranks an env var
#     (verified: with PIP_INDEX_URL set to a mirror, a requirements.txt
#     carrying its own `--index-url` still logged "Looking in indexes:" that
#     project URL, and the mirror's access log stayed empty). PIP_INDEX_URL
#     is therefore set directly; PIP_EXTRA_INDEX_URL is left untouched, so a
#     project's additional index stays additive. A plain-HTTP mirror also
#     needs PIP_TRUSTED_HOST (verified: without it pip refuses the index
#     entirely, "is not a trusted or secure host ... being ignored").
#
# Every artifact either mirror serves is content-addressed by exact
# name+version (bun/npm) or by upstream file hash (pip), so caching here can
# never serve one repo's package to a request that doesn't match on
# name+version+hash, regardless of which repos share the mirror.
setup_package_mirrors() {
	if [[ -n ${LANTERN_NPM_MIRROR:-} ]]; then
		local npmrc=$META_DIR/npmrc-global bunfig=$RUNNER_HOME/.bunfig.toml
		printf 'registry=%s\n' "$LANTERN_NPM_MIRROR" >"$npmrc"
		chmod 0644 "$npmrc"
		export NPM_CONFIG_GLOBALCONFIG=$npmrc
		printf '[install]\nregistry = "%s"\n' "$LANTERN_NPM_MIRROR" >"$bunfig"
		as_root chown "$RUNNER_USER:$RUNNER_USER" "$bunfig"
		chmod 0644 "$bunfig"
	fi
	if [[ -n ${LANTERN_PIP_MIRROR:-} ]]; then
		export PIP_INDEX_URL=$LANTERN_PIP_MIRROR
		# Strip scheme and everything from the first / on, leaving host[:port].
		local host=${LANTERN_PIP_MIRROR#*://}
		host=${host%%/*}
		export PIP_TRUSTED_HOST=${host%%:*}
	fi
}

# enable_cgroup_nesting lets the inner dockerd create child cgroups on a
# cgroup v2 host: controllers can only be delegated from a cgroup with no
# processes, so ours move into a leaf first (same as docker's dind script).
# sysbox already provides a delegated hierarchy; failures here are harmless.
enable_cgroup_nesting() {
	local root=/sys/fs/cgroup
	[[ -f $root/cgroup.controllers && -w $root/cgroup.subtree_control ]] || return 0
	mkdir -p "$root/init" 2>/dev/null || return 0
	xargs -rn1 <"$root/cgroup.procs" >"$root/init/cgroup.procs" 2>/dev/null || true
	sed -e 's/ / +/g' -e 's/^/+/' <"$root/cgroup.controllers" >"$root/cgroup.subtree_control" 2>/dev/null || true
}

# cap_log copies stdin to $1, keeping at most $2 bytes. It keeps reading after
# the cap so the writer never blocks or dies of SIGPIPE.
cap_log() {
	awk -v max="$2" '
		{ n += length($0) + 1 }
		n <= max { print; fflush(); next }
		!truncated { print "[lantern: log truncated]"; fflush(); truncated = 1 }
	' >"$1"
}

start_dockerd() {
	local -a args=(
		--data-root="$DOCKER_DATA_ROOT"
		--host=unix:///var/run/docker.sock
		--group=docker
		--shutdown-timeout=10
	)
	local -a extra=()
	if [[ -n ${LANTERN_REGISTRY_MIRROR:-} ]]; then
		args+=(--registry-mirror="$LANTERN_REGISTRY_MIRROR")
	fi
	if [[ -n ${LANTERN_DOCKERD_ARGS:-} ]]; then
		read -r -a extra <<<"$LANTERN_DOCKERD_ARGS"
		args+=("${extra[@]}")
	fi

	if ((EUID == 0)); then enable_cgroup_nesting; fi
	"${AS_ROOT[@]}" dockerd "${args[@]}" > >(cap_log "$DOCKERD_LOG" "$DOCKERD_LOG_MAX_BYTES") 2>&1 &
	dockerd_pid=$!

	local deadline=$((SECONDS + DOCKERD_TIMEOUT_SECONDS))
	until as_root timeout 5 docker info >/dev/null 2>&1; do
		if ! as_root kill -0 "$dockerd_pid" 2>/dev/null; then
			dockerd_pid=""
			log "dockerd exited during startup; last log lines:"
			tail -n 20 "$DOCKERD_LOG" >&2 || true
			dockerd_failed
		fi
		if ((SECONDS >= deadline)); then
			log "dockerd not ready after ${DOCKERD_TIMEOUT_SECONDS}s; last log lines:"
			tail -n 20 "$DOCKERD_LOG" >&2 || true
			dockerd_failed
		fi
		sleep 1
	done
	phase dockerd-ready
}

# A dockerd that fails on a full data-root is out of disk (67), not 65.
dockerd_failed() {
	local avail need
	avail=$(df_bytes avail "$DOCKER_DATA_ROOT" 2>/dev/null || echo 0)
	need=$(docker_min_free 2>/dev/null || echo "$MIN_FREE_BYTES")
	if ((avail < need)); then
		log "only $avail bytes free on $DOCKER_DATA_ROOT (need $need); treating the dockerd failure as out of disk"
		exit "$EX_NODISK"
	fi
	exit "$EX_DOCKERD"
}

# shellcheck disable=SC2329 # invoked from a trap
stop_dockerd() {
	[[ -n $dockerd_pid ]] || return 0
	local pid=$dockerd_pid i
	dockerd_pid=""
	as_root kill -TERM "$pid" 2>/dev/null || return 0
	for ((i = 0; i < DOCKERD_STOP_SECONDS * 2; i++)); do
		as_root kill -0 "$pid" 2>/dev/null || break
		sleep 0.5
	done
	if as_root kill -0 "$pid" 2>/dev/null; then
		log "dockerd did not stop in ${DOCKERD_STOP_SECONDS}s; killing it"
		as_root kill -KILL "$pid" 2>/dev/null || true
	fi
	wait "$pid" 2>/dev/null || true
}

# record_job_start appends job-start once the runner's diagnostic logs show
# a job: the listener logs "Running job: <name>" when it accepts one, and a
# Worker_*.log appears once the job's worker starts. Returns 1 if no job yet.
record_job_start() {
	local diag=$RUNNER_HOME/_diag name
	job_started && return 0
	name=$(grep -ohs -m 1 'Running job: .*' "$diag"/Runner_*.log | head -n 1 || true)
	if [[ -z $name ]] && ! compgen -G "$diag/Worker_*.log" >/dev/null; then
		return 1
	fi
	name=${name#Running job: }
	phase "job-start${name:+ ${name//[$'\r\n']/}}"
}

watch_job_start() {
	while kill -0 "$runner_pid" 2>/dev/null; do
		record_job_start && return 0
		sleep 1
	done
}

run_runner() {
	local jit_config=$1 rc
	"${AS_RUNNER[@]}" env -u ACTIONS_RUNNER_INPUT_JITCONFIG \
		HOME="$RUNNER_HOME" USER="$RUNNER_USER" LOGNAME="$RUNNER_USER" \
		RUNNER_MANUALLY_TRAP_SIG=1 \
		"$RUNNER_HOME/run.sh" --jitconfig "$jit_config" &
	runner_pid=$!
	phase runner-start

	watch_job_start &
	watcher_pid=$!

	# wait returns early (>128) when a trapped signal arrives; wait again for
	# the runner's own status (bash keeps it even if the child was reaped
	# meanwhile).
	while :; do
		rc=0
		interrupted=0
		wait "$runner_pid" || rc=$?
		((rc > 128 && interrupted)) || break
	done
	runner_pid=""
	kill "$watcher_pid" 2>/dev/null || true
	wait "$watcher_pid" 2>/dev/null || true
	watcher_pid=""

	# A job that finished within one poll interval is only visible now.
	if record_job_start; then
		phase job-done
		exit "$rc"
	fi
	# run.sh folds every listener error (bad or consumed JIT config, session
	# conflict, auth failure) into exit 0, so the exit code cannot tell a
	# registration failure apart. A single-use runner that stops before
	# running a job without being asked to has failed to register or connect.
	if ((stopping == 0)); then
		log "runner exited ($rc) before a job was assigned; treating as a registration failure"
		exit "$EX_REGISTER"
	fi
	exit "$rc"
}

main() {
	if ! mkdir -p "$META_DIR" || ! : >>"$PHASE_FILE"; then
		log "cannot write $PHASE_FILE"
		exit "$EX_CONFIG"
	fi
	trap on_exit EXIT
	trap on_signal TERM INT
	trap 'log "failed at line $LINENO: $BASH_COMMAND"' ERR

	phase boot
	validate

	# Keep the JIT config out of every child's environment (including dockerd
	# and the job steps); it is passed to run.sh as an argument only.
	local jit_config=$ACTIONS_RUNNER_INPUT_JITCONFIG
	unset ACTIONS_RUNNER_INPUT_JITCONFIG

	fix_ownership
	setup_package_mirrors
	check_disk "$WORK_DIR"
	if [[ ${LANTERN_DOCKERD:-0} == 1 ]]; then
		# Checked after dockerd starts: only a running daemon can prune it.
		start_dockerd
		local need
		need=$(docker_min_free)
		free_docker_space "$need"
		check_disk "$DOCKER_DATA_ROOT" "$need"
	fi

	cd "$RUNNER_HOME"
	run_runner "$jit_config"
}

main "$@"
