#!/usr/bin/env bash
# Builds the Lantern runner image and tags it lantern-runner:<version> and
# lantern-runner:local. With --push REGISTRY it also pushes
# REGISTRY/lantern-runner:<version> and prints the registry digest.
set -Eeuo pipefail

usage() {
	cat <<'EOF'
usage: build.sh [--version VERSION] [--push REGISTRY] [-- DOCKER_BUILD_ARGS...]

  --version VERSION   image version tag (default: <runner-version>-<UTC date>)
  --push REGISTRY     also tag and push REGISTRY/lantern-runner:<version>
  -h, --help          show this help

Anything after "--" is passed to docker build (e.g. --build-arg, --no-cache).
EOF
}

readonly NAME=lantern-runner
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
readonly here

version=""
registry=""
extra=()
while (($#)); do
	case $1 in
	--version)
		version=${2:?--version needs a value}
		shift 2
		;;
	--push)
		registry=${2:?--push needs a registry}
		registry=${registry%/}
		shift 2
		;;
	-h | --help)
		usage
		exit 0
		;;
	--)
		shift
		extra=("$@")
		break
		;;
	*)
		usage >&2
		exit 64
		;;
	esac
done

if [[ -z $version ]]; then
	runner_version=$(sed -n 's/^ARG RUNNER_VERSION=//p' "$here/Dockerfile")
	version="${runner_version}-$(date -u +%Y%m%d)"
fi

docker build \
	--build-arg IMAGE_VERSION="$version" \
	--tag "$NAME:$version" \
	--tag "$NAME:local" \
	"${extra[@]}" \
	"$here"

if [[ -z $registry ]]; then
	echo "built $NAME:$version $(docker image inspect --format '{{.Id}}' "$NAME:$version")"
	exit 0
fi

remote="$registry/$NAME:$version"
docker tag "$NAME:$version" "$remote"
docker push "$remote"
digest=$(docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$remote" |
	grep -F "$registry/$NAME@" | head -n 1)
echo "pushed ${digest:-$remote}"
