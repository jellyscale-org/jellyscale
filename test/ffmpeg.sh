#!/usr/bin/env bash
# test/ffmpeg.sh [--browser] <command...> runs a command inside the pinned
# FFmpeg 9.1 Docker image (Dockerfile) used by production and CI.
#
#   test/ffmpeg.sh bash test/integration.sh
#   test/ffmpeg.sh --browser bash test/browser.sh
#   test/ffmpeg.sh go test -tags integration -count=1 ./internal/transcode
#
# Mounts the host's Go toolchain, module cache, Docker socket, and test work
# directories so integration and browser scripts behave identically locally and
# in CI. JELLYSCALE_TEST_CPUS=0-1 pins the container to those CPUs.
set -euo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)

target=test
if [[ ${1:-} == --browser ]]; then
  target=browser
  shift
fi

dockerfile_hash=$(sha256sum "$repo/Dockerfile" | cut -c1-12)
image=${JELLYSCALE_FFMPEG_IMAGE:-jellyscale-ffmpeg9-$target:$dockerfile_hash}
if ! docker image inspect "$image" >/dev/null 2>&1; then
  docker build --target "$target" -f "$repo/Dockerfile" -t "$image" "$repo" >&2
fi

goroot=$(go env GOROOT)
gomod=$(go env GOMODCACHE)
cache=$(go env GOCACHE)
test_root=${JELLYSCALE_TEST_ROOT:-/tmp/jellyscale-test}
mkdir -p "$gomod" "$cache" "$test_root"

mounts=(
  -v "$repo:$repo"
  -v "$goroot:$goroot:ro"
  -v "$gomod:/gomod"
  -v "$cache:/gocache"
  -v "$test_root:$test_root"
)
# Worktrees point .git at the shared repository's .git directory.
if git_common=$(git -C "$repo" rev-parse --path-format=absolute --git-common-dir 2>/dev/null); then
  case "$git_common" in
    "$repo"/*) ;;
    *) mounts+=(-v "$git_common:$git_common:ro") ;;
  esac
fi
if [[ -n ${JELLYSCALE_LOG_DIR:-} ]]; then
  mkdir -p "$JELLYSCALE_LOG_DIR"
  mounts+=(-v "$JELLYSCALE_LOG_DIR:$JELLYSCALE_LOG_DIR")
fi
if [[ -n ${PLAYWRIGHT_BROWSERS_PATH:-} ]]; then
  mkdir -p "$PLAYWRIGHT_BROWSERS_PATH"
  mounts+=(-v "$PLAYWRIGHT_BROWSERS_PATH:$PLAYWRIGHT_BROWSERS_PATH")
fi
if [[ -n ${GITHUB_STEP_SUMMARY:-} ]]; then
  summary_dir=$(dirname "$GITHUB_STEP_SUMMARY")
  mkdir -p "$summary_dir"
  mounts+=(-v "$summary_dir:$summary_dir")
fi

docker_opts=()
if [[ -S /var/run/docker.sock ]]; then
  docker_gid=$(stat -c '%g' /var/run/docker.sock)
  docker_opts+=(-v /var/run/docker.sock:/var/run/docker.sock --group-add "$docker_gid")
fi

pass=()
for name in $(compgen -e | grep -E '^(JELLYSCALE_|INTEGRATION_|SHARD_PACKAGES$|PLAYWRIGHT_BROWSERS_PATH$|GITHUB_ACTIONS$|GITHUB_STEP_SUMMARY$)' || true); do
  pass+=(-e "$name")
done

cpus=()
if [[ -n ${JELLYSCALE_TEST_CPUS:-} ]]; then
  cpus=(--cpuset-cpus "$JELLYSCALE_TEST_CPUS")
fi

exec docker run --rm --init "${cpus[@]}" --network host --user "$(id -u):$(id -g)" \
  "${docker_opts[@]}" "${mounts[@]}" -w "$repo" \
  -e GOMODCACHE=/gomod -e GOCACHE=/gocache -e HOME=/tmp -e GOTOOLCHAIN=local -e GOFLAGS=-buildvcs=false \
  -e PATH="$goroot/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
  "${pass[@]}" "$image" "$@"
