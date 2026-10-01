#!/usr/bin/env bash
# render.sh: resolve Lantern's host-dependent values and render deploy
# templates (deploy/systemd/*.tmpl) into concrete unit files.
#
# Values come from lantern.yaml. The authoritative resolver is
# `lanternd config resolve --json`, which applies exactly the same defaults and
# host-derived "auto" values the daemon uses at runtime. When lanternd is not
# available yet (first install from a source checkout), an equivalent bash
# computation is used and a warning says so.
#
# Usage:
#   render.sh [--config FILE] [--out DIR] [--values]
#     --values   print the resolved values (KEY=VALUE) instead of rendering
#     --out DIR  write rendered files to DIR (default: print to stdout)
#
# The file can also be sourced; it then only defines functions.

set -Eeuo pipefail

_RENDER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=deploy/scripts/lib.sh
. "$_RENDER_DIR/lib.sh"

LANTERN_DEPLOY_DIR="${LANTERN_DEPLOY_DIR:-$(cd "$_RENDER_DIR/.." && pwd)}"

# Resolved values, filled by resolve_config.
declare -gA RV=()

# yaml_get FILE KEY | FILE SECTION.KEY
# Minimal reader for the two-level scalar keys this script needs. It is only
# the fallback path; lanternd's real YAML parser is authoritative.
yaml_get() {
	local file="$1" path="$2" sec key
	[[ -r "$file" ]] || return 0
	if [[ "$path" == *.* ]]; then
		sec="${path%%.*}"
		key="${path#*.}"
	else
		sec=""
		key="$path"
	fi
	awk -v sec="$sec" -v key="$key" '
		function clean(v) {
			sub(/^[^:]*:[ \t]*/, "", v)
			if (v ~ /^"/) { sub(/^"/, "", v); sub(/".*$/, "", v); return v }
			if (v ~ /^\047/) { sub(/^\047/, "", v); sub(/\047.*$/, "", v); return v }
			sub(/[ \t]+#.*$/, "", v); sub(/[ \t]+$/, "", v)
			return v
		}
		/^[ \t]*(#|$)/ { next }
		{
			match($0, /^ */); ind = RLENGTH
			if (ind == 0) {
				name = $0; sub(/:.*/, "", name)
				insec = (sec != "" && name == sec); childind = -1
				if (sec == "" && name == key) { print clean($0); exit }
				next
			}
			if (!insec) next
			if (childind < 0) childind = ind
			if (ind != childind) next
			name = $0; sub(/^ */, "", name); sub(/:.*/, "", name)
			if (name == key) { print clean($0); exit }
		}
	' "$file"
}

# subtree_memory_min DIR: memory protection promised inside one cgroup
# subtree. systemd writes MemoryMin= on the unit's own cgroup (often a service
# deep inside system.slice), so a subtree counts the larger of its own
# memory.min and the sum of its children's. Mirrors internal/hostinfo.
subtree_memory_min() {
	local dir="$1" own=0 kids=0 d v
	if [[ -r "$dir/memory.min" ]]; then
		v="$(<"$dir/memory.min")"
		[[ "$v" =~ ^[0-9]+$ ]] && own="$v"
	fi
	for d in "$dir"/*/; do
		[[ -d "$d" ]] || continue
		kids=$((kids + $(subtree_memory_min "${d%/}")))
	done
	echo $((own > kids ? own : kids))
}

# slice_cgroup_path SLICE: the slice's path under /sys/fs/cgroup, splitting
# nested slices on "-" the way systemd does ("prod-lantern.slice" ->
# "prod.slice/prod-lantern.slice"). Mirrors internal/hostinfo.SlicePath.
slice_cgroup_path() {
	local slice="$1" name parts=() dirs=() i joined=""
	name="${slice%.slice}"
	[[ "$name" == "$slice" || -z "$name" || "$name" == "-" ]] && {
		echo "$slice"
		return 0
	}
	IFS='-' read -ra parts <<<"$name"
	for ((i = 0; i < ${#parts[@]}; i++)); do
		joined="$(
			IFS='-'
			echo "${parts[*]:0:i+1}"
		)"
		dirs+=("$joined.slice")
	done
	local IFS=/
	echo "${dirs[*]}"
}

# other_memory_min SLICE: protection promised to every top-level cgroup
# except Lantern's own slice.
other_memory_min() {
	local slice="$1" total=0 d
	for d in /sys/fs/cgroup/*/; do
		[[ -d "$d" ]] || continue
		[[ "$(basename "$d")" == "$slice" ]] && continue
		total=$((total + $(subtree_memory_min "${d%/}")))
	done
	echo "$total"
}

_find_lanternd() {
	local c
	for c in "${LANTERN_LANTERND:-}" "${LANTERN_ROOT:-}/bin/lanternd" "$LANTERN_BINDIR/lanternd"; do
		[[ -n "$c" && -x "$c" ]] && {
			echo "$c"
			return 0
		}
	done
	return 1
}

# _config_source: the config file to resolve from. On a fresh host the real
# config does not exist yet; use the example that install will copy.
_config_source() {
	local cfg="${1:-$LANTERN_CONFIG}"
	if as_root --read test -r "$cfg" 2>/dev/null; then
		echo "$cfg"
	elif [[ -n "${LANTERN_ROOT:-}" && -r "$LANTERN_ROOT/examples/lantern.yaml" ]]; then
		echo "$LANTERN_ROOT/examples/lantern.yaml"
	fi
}

_resolve_with_lanternd() {
	local bin="$1" src="$2" json args=(config resolve --json)
	[[ -n "$src" ]] && args+=(--config "$src")
	if [[ -n "$src" && ! -r "$src" ]]; then
		json="$(as_root --read "$bin" "${args[@]}" 2>/dev/null)" || return 1
	else
		json="$("$bin" "${args[@]}" 2>/dev/null)" || return 1
	fi
	have jq || {
		log_warn "jq not installed; cannot read 'lanternd config resolve' output"
		return 1
	}
	jq -e . >/dev/null 2>&1 <<<"$json" || return 1
	local k expr
	# Accept both the flat shape (cpus, memoryBudget, ...) and a nested Config.
	declare -A q=(
		[DATA_DIR]='.dataDir // .DataDir'
		[SLICE]='.slice // .resources.slice // .Resources.Slice'
		[CPUS]='.cpus // .resources.cpus // .Resources.CPUs'
		[MEMORY_BUDGET]='.memoryBudget // .resources.memoryBudget // .Resources.MemoryBudget'
		[MEMORY_MAX]='.memoryMax // .resources.memoryMax // .Resources.MemoryMax'
		[CPU_WEIGHT]='.cpuWeight // .resources.cpuWeight // .Resources.CPUWeight'
		[IO_WEIGHT]='.ioWeight // .resources.ioWeight // .Resources.IOWeight'
		[SOCKET]='.socket // .Socket'
		[METRICS_ADDR]='if has("metricsAddr") then .metricsAddr elif has("MetricsAddr") then .MetricsAddr else null end | if . == "" then "off" else . end'
		[CRED_DIR]='.credentialsDir // .CredentialsDir'
		[REPOS_DIR]='.reposDir // .ReposDir'
		[STATE_DB]='.stateDB // .StateDB'
		[NETWORK]='.network // .runner.network // .Runner.Network'
		[REGISTRY_MIRROR]='.registryMirror // .runner.registryMirror // .Runner.RegistryMirror'
		[NPM_MIRROR]='.npmMirror // .runner.npmMirror // .Runner.NpmMirror'
		[PIP_MIRROR]='.pipMirror // .runner.pipMirror // .Runner.PipMirror'
		[RUNNER_IMAGE]='.image // .runner.image // .Runner.Image'
		[INSTANCE]='.instance // .Instance'
	)
	for k in "${!q[@]}"; do
		expr="${q[$k]}"
		RV[$k]="$(jq -r "($expr) // empty | tostring" <<<"$json")"
	done
	# cache.sharedImages.images is a list, so it needs its own jq query
	# rather than the generic scalar "tostring" above: a disabled feature
	# renders an empty list regardless of what's configured, so the
	# populate script (which no-ops on an empty list either way) never
	# spends bandwidth pulling images nobody can use yet.
	RV[SHARED_IMAGES_LIST]="$(jq -r 'if .sharedImagesEnabled then (.sharedImagesImages // []) else [] end | join(" ")' <<<"$json")"
	RV[SHARED_IMAGES_MAX_BYTES]="$(jq -r '(.sharedImagesMaxBytes // empty) | tostring' <<<"$json")"
	RV[SHARED_IMAGES_REFRESH_INTERVAL]="$(jq -r '(.sharedImagesRefreshIntervalSeconds // empty) | floor | tostring' <<<"$json")"
	RV[RESOLVED_BY]="lanternd"
}

_resolve_fallback() {
	local src="$1" ncpu reserved mem_total other budget
	RV[RESOLVED_BY]="fallback"
	RV[DATA_DIR]="$(yaml_get "$src" dataDir)"
	RV[SOCKET]="$(yaml_get "$src" socket)"
	RV[METRICS_ADDR]="$(yaml_get "$src" metricsAddr)"
	RV[CRED_DIR]="$(yaml_get "$src" credentialsDir)"
	RV[REPOS_DIR]="$(yaml_get "$src" reposDir)"
	RV[STATE_DB]="$(yaml_get "$src" stateDB)"
	RV[SLICE]="$(yaml_get "$src" resources.slice)"
	RV[CPUS]="$(yaml_get "$src" resources.cpus)"
	RV[CPU_WEIGHT]="$(yaml_get "$src" resources.cpuWeight)"
	RV[IO_WEIGHT]="$(yaml_get "$src" resources.ioWeight)"
	RV[MEMORY_BUDGET]="$(yaml_get "$src" resources.memoryBudget)"
	RV[MEMORY_MAX]="$(yaml_get "$src" resources.memoryMax)"
	RV[NETWORK]="$(yaml_get "$src" runner.network)"
	RV[REGISTRY_MIRROR]="$(yaml_get "$src" runner.registryMirror)"
	RV[RUNNER_IMAGE]="$(yaml_get "$src" runner.image)"
	RV[INSTANCE]="$(yaml_get "$src" instance)"
	reserved="$(yaml_get "$src" resources.reservedCPUs)"

	: "${RV[SLICE]:=lantern.slice}"
	[[ "${RV[SLICE]}" == *.slice ]] || RV[SLICE]="${RV[SLICE]}.slice"

	# CPUs auto (same rule as internal/config Resolve): CPUs 0..R-1 stay for
	# the rest of the host, CI gets R..n-1, with R = reservedCPUs or
	# max(1, ncpu/4). ncpu is this process's affinity mask, like Go's NumCPU.
	if [[ -z "${RV[CPUS]}" ]]; then
		ncpu="$(nproc)"
		[[ -z "$reserved" ]] && reserved=0
		if ((reserved >= ncpu)); then
			die "resources.reservedCPUs: $reserved leaves no CPUs for CI on a $ncpu-CPU host"
		elif ((reserved == 0)); then
			reserved=$((ncpu / 4))
			((reserved < 1)) && reserved=1
			((reserved >= ncpu)) && reserved=$((ncpu - 1))
		fi
		if ((ncpu - 1 == reserved)); then
			RV[CPUS]="$reserved"
		else
			RV[CPUS]="$reserved-$((ncpu - 1))"
		fi
	fi

	# MemoryBudget auto (same rule as Resolve): 35% of the memory not
	# promised to other slices, at least 2Gi, always leaving 2Gi for the
	# host, rounded down to a MiB.
	if [[ -z "${RV[MEMORY_BUDGET]}" ]]; then
		local gib=$((1024 ** 3)) mib=$((1024 ** 2)) avail
		mem_total=$(($(awk '/^MemTotal:/ { print $2 }' /proc/meminfo) * 1024))
		other="$(other_memory_min "${RV[SLICE]}")"
		avail=$((mem_total - other))
		budget=$((avail * 35 / 100))
		((budget < 2 * gib)) && budget=$((2 * gib))
		((budget > avail - 2 * gib)) && budget=$((avail - 2 * gib))
		budget=$((budget / mib * mib))
		((budget > 0)) || die "no memory left for CI (total $(human_bytes "$mem_total"), reserved by other slices $(human_bytes "$other")); set resources.memoryBudget"
		RV[MEMORY_BUDGET]="$budget"
	fi
	log_warn "lanternd is not installed yet; resolved config with the bash fallback (re-run after install to use 'lanternd config resolve')"
}

# resolve_config [CONFIG]: fills RV with every value templates need.
resolve_config() {
	local src bin budget max
	src="$(_config_source "${1:-}")"
	RV[CONFIG_SOURCE]="${src:-<defaults>}"
	if bin="$(_find_lanternd)" && _resolve_with_lanternd "$bin" "$src"; then
		log_debug "resolved config with $bin"
	else
		_resolve_fallback "$src"
	fi

	: "${RV[DATA_DIR]:=/var/lib/lantern}"
	: "${RV[SLICE]:=lantern.slice}"
	: "${RV[CPU_WEIGHT]:=25}"
	: "${RV[IO_WEIGHT]:=25}"
	: "${RV[SOCKET]:=/run/lantern/lantern.sock}"
	: "${RV[METRICS_ADDR]:=127.0.0.1:9477}"
	: "${RV[CRED_DIR]:=$LANTERN_ETC_DIR/credentials}"
	: "${RV[REPOS_DIR]:=$LANTERN_ETC_DIR/repos.d}"
	: "${RV[STATE_DB]:=${RV[DATA_DIR]}/state.db}"
	: "${RV[NETWORK]:=lantern}"
	: "${RV[INSTANCE]:=default}"
	: "${RV[RUNNER_IMAGE]:=$LANTERN_RUNNER_IMAGE}"
	# cache.sharedImages (ADR-019): only resolved via lanternd above (the
	# image list can't be hand-parsed out of YAML the way packageCache's
	# scalar fields below are); before lanternd is built, this matches the
	# Go default of "disabled, nothing configured".
	: "${RV[SHARED_IMAGES_LIST]:=}"
	: "${RV[SHARED_IMAGES_MAX_BYTES]:=10737418240}"
	: "${RV[SHARED_IMAGES_REFRESH_INTERVAL]:=86400}"

	budget="$(to_bytes "${RV[MEMORY_BUDGET]}")" || die "cannot parse memoryBudget '${RV[MEMORY_BUDGET]}'"
	if [[ -n "${RV[MEMORY_MAX]:-}" ]]; then
		max="$(to_bytes "${RV[MEMORY_MAX]}")" || die "cannot parse memoryMax '${RV[MEMORY_MAX]}'"
	else
		max=$((budget + budget / 5))
	fi
	((max >= budget)) || die "memoryMax ($(human_bytes "$max")) is below memoryBudget ($(human_bytes "$budget"))"
	RV[MEMORY_BUDGET_BYTES]="$budget"
	RV[MEMORY_MAX_BYTES]="$max"
	# MemoryHigh at the admission budget: the kernel starts reclaiming and
	# throttling CI before the hard cap, instead of OOM-killing at once.
	RV[MEMORY_HIGH]="$(systemd_bytes "$budget")"
	RV[MEMORY_MAX]="$(systemd_bytes "$max")"
	RV[RUN_DIR]="$(dirname "${RV[SOCKET]}")"
	RV[MOUNT_UNIT]="$(systemd-escape -p --suffix=mount "${RV[DATA_DIR]}" 2>/dev/null || echo "")"
	RV[SLICE_CGROUP_PATH]="$(slice_cgroup_path "${RV[SLICE]}")"

	# packageCache is read directly from the YAML (not through
	# _resolve_with_lanternd/_resolve_fallback above): it isn't part of
	# `lanternd config resolve --json`'s stable summary, so this is the one
	# source of truth regardless of which resolve path ran.
	local pkg_cache_max pkg_cache_interval
	pkg_cache_max="$(yaml_get "$src" packageCache.maxBytes)"
	RV[PACKAGE_CACHE_MAX_BYTES]="$(to_bytes "${pkg_cache_max:-20Gi}")" ||
		die "cannot parse packageCache.maxBytes '$pkg_cache_max'"
	pkg_cache_interval="$(yaml_get "$src" packageCache.pruneInterval)"
	RV[PACKAGE_CACHE_PRUNE_INTERVAL]="$(to_seconds "${pkg_cache_interval:-15m}")" ||
		die "cannot parse packageCache.pruneInterval '$pkg_cache_interval'"

	# Static script-level values.
	RV[BINDIR]="$LANTERN_BINDIR"
	RV[LIBDIR]="$LANTERN_LIBDIR"
	RV[CONFIG]="$LANTERN_CONFIG"
	RV[ENV_FILE]="${LANTERN_ENV_FILE:-/etc/lantern/lantern.env}"
	RV[ETC_DIR]="$LANTERN_ETC_DIR"
	RV[USER]="$LANTERN_USER"
	RV[GROUP]="$LANTERN_GROUP"
	RV[DOCKER_GROUP]="$LANTERN_DOCKER_GROUP"
	RV[SERVICE_TYPE]="$LANTERN_SERVICE_TYPE"
	RV[DAEMON_MEMORY_MAX]="$LANTERN_DAEMON_MEMORY_MAX"
	RV[DAEMON_CAPS]="$LANTERN_DAEMON_CAPS"
	RV[TASKS_MAX]="$LANTERN_SLICE_TASKS_MAX"
	RV[OOMD_LIMIT]="$LANTERN_OOMD_PRESSURE_LIMIT"
	RV[MIRROR_NAME]="$LANTERN_MIRROR_NAME"
	RV[MIRROR_IMAGE]="$LANTERN_MIRROR_IMAGE"
	RV[MIRROR_UPSTREAM]="$LANTERN_MIRROR_UPSTREAM"
	RV[NPM_MIRROR_NAME]="$LANTERN_NPM_MIRROR_NAME"
	RV[NPM_MIRROR_IMAGE]="$LANTERN_NPM_MIRROR_IMAGE"
	RV[PIP_MIRROR_NAME]="$LANTERN_PIP_MIRROR_NAME"
	RV[PIP_MIRROR_IMAGE]="$LANTERN_PIP_MIRROR_IMAGE"
	RV[DOCKER]="$(command -v docker 2>/dev/null || echo /usr/bin/docker)"

	_resolve_credential_mode
	_resolve_rw_paths
}

# Credential store key (internal/credentials reads the systemd credential
# "lantern-key" from $CREDENTIALS_DIRECTORY), strongest option first:
#   encrypted  systemd >= 250 with systemd-creds: the key is sealed to this
#              host (and its TPM2 when present); systemd decrypts it at start.
#   loadcred   systemd >= 247: a root-only key file handed to the service
#              with LoadCredential=; the service user can't read the file.
#   file       older systemd: lanternd creates and reads its own key file.
# An existing key wins, so upgrading systemd never orphans credentials.
_resolve_credential_mode() {
	local sdv etc="$LANTERN_ETC_DIR"
	sdv="$(systemd_version)"
	RV[CRED_KEY_NAME]="lantern-key"
	RV[CRED_KEY_ENCRYPTED]="$etc/lantern-key.cred"
	RV[CRED_KEY_PLAIN]="$etc/lantern-key"
	if as_root --read test -e "${RV[CRED_KEY_ENCRYPTED]}" 2>/dev/null; then
		RV[CRED_MODE]=encrypted
	elif as_root --read test -e "${RV[CRED_KEY_PLAIN]}" 2>/dev/null && ((sdv >= 247)); then
		RV[CRED_MODE]=loadcred
	elif ((sdv >= 250)) && have systemd-creds; then
		RV[CRED_MODE]=encrypted
	elif ((sdv >= 247)); then
		RV[CRED_MODE]=loadcred
	else
		RV[CRED_MODE]="file"
	fi
	case "${RV[CRED_MODE]}" in
	encrypted) RV[CREDENTIAL_DIRECTIVE]="LoadCredentialEncrypted=${RV[CRED_KEY_NAME]}:${RV[CRED_KEY_ENCRYPTED]}" ;;
	loadcred) RV[CREDENTIAL_DIRECTIVE]="LoadCredential=${RV[CRED_KEY_NAME]}:${RV[CRED_KEY_PLAIN]}" ;;
	file) RV[CREDENTIAL_DIRECTIVE]="# systemd < 247 cannot pass credentials; lanternd keeps its own key file" ;;
	esac
}

# Writable paths. "-" tolerates a missing path so a typo in one optional
# directory (or, for the cgroup path, a slice not created yet: no jobs
# running) doesn't stop the daemon from starting. Most of these carve
# exceptions out of ProtectSystem=strict; the cgroup path carves one out of
# ProtectControlGroups=yes's blanket read-only mount instead (ADR-013), and
# is scoped to exactly lantern.slice's own directory, never the rest of
# /sys/fs/cgroup.
_resolve_rw_paths() {
	local p paths=() seen=" "
	for p in "${RV[DATA_DIR]}" "${RV[RUN_DIR]}" "${RV[CRED_DIR]}" "$(dirname "${RV[STATE_DB]}")" \
		"/sys/fs/cgroup/${RV[SLICE_CGROUP_PATH]}"; do
		[[ "$seen" == *" $p "* ]] && continue
		seen+="$p "
		paths+=("-$p")
	done
	RV[RW_PATHS]="${paths[*]}"
}

# render_template SRC: substitute @@KEY@@ from RV and print the result.
render_template() {
	local src="$1" content k
	[[ -r "$src" ]] || die "template not found: $src"
	content="$(<"$src")"
	for k in "${!RV[@]}"; do
		content="${content//@@${k}@@/${RV[$k]}}"
	done
	if [[ "$content" =~ @@[A-Z0-9_]+@@ ]]; then
		die "$src: unresolved placeholder ${BASH_REMATCH[0]}"
	fi
	printf '%s\n' "$content"
}

# rendered_name TEMPLATE: the installed file name for a template.
rendered_name() {
	local base
	base="$(basename "$1" .tmpl)"
	case "$base" in
	lantern.slice) echo "${RV[SLICE]}" ;;
	*) echo "$base" ;;
	esac
}

print_values() {
	local k
	for k in $(printf '%s\n' "${!RV[@]}" | sort); do
		printf '%s=%s\n' "$k" "${RV[$k]}"
	done
}

_render_main() {
	local out="" values=0 cfg="" t
	while (($#)); do
		case "$1" in
		--config)
			cfg="$2"
			shift 2
			;;
		--out)
			out="$2"
			shift 2
			;;
		--values)
			values=1
			shift
			;;
		-h | --help)
			sed -n '2,17p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'
			return 0
			;;
		*) die "unknown argument: $1" ;;
		esac
	done
	lantern_load_settings
	: "${LANTERN_ROOT:=$(cd "$LANTERN_DEPLOY_DIR/.." && pwd)}"
	resolve_config "$cfg"
	if ((values)); then
		print_values
		return 0
	fi
	for t in "$LANTERN_DEPLOY_DIR"/systemd/*.tmpl; do
		[[ "$(basename "$t")" == data.mount.tmpl ]] && continue
		if [[ -n "$out" ]]; then
			mkdir -p "$out"
			render_template "$t" >"$out/$(rendered_name "$t")"
			log_ok "rendered $out/$(rendered_name "$t")"
		else
			printf '# ---- %s ----\n' "$(rendered_name "$t")"
			render_template "$t"
		fi
	done
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	_render_main "$@"
fi
