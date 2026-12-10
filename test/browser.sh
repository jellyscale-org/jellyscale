#!/usr/bin/env bash
# Runs the browser tier (build tag browser): Go tests that start the real server, a
# disposable PocketID and Postgres, and drive Chromium and Firefox with Playwright
# (test/browser) through a test proxy. Needs Docker, Go, Node 20 or later with npm, ffmpeg and ffprobe, the
# browsers installed for the Playwright version of test/browser/package-lock.json, and the
# system libraries they load (a browser that can't start says which is missing).
# A test that lacks any of them fails; none is skipped, and this script says exactly
# what is missing.
# JELLYSCALE_BROWSERS names the browsers to run (default: chromium firefox). CI runs one
# in each job. None named is a failure, not an empty run.
# Install a browser with: (cd test/browser && npx playwright-core install chromium-headless-shell firefox)
# JELLYSCALE_LOG_DIR keeps the test results after the run. A failed check leaves its
# screenshots, console and network record and the server's log in it, under the check's name.
# A full run records its result under .results (test/lib.sh), and in CI leaves
# browser-<name>.txt for the job that adds the browsers up (test/check-browsers.sh).
set -uo pipefail
source "$(dirname "$0")/lib.sh"

missing=()
for tool in docker go node npm ffmpeg ffprobe; do command -v "$tool" >/dev/null || missing+=("$tool"); done
if [[ ${#missing[@]} -gt 0 ]]; then
  echo "test/browser.sh needs ${missing[*]} on PATH (it needs docker, go, ffmpeg, ffprobe, and node 20 or later with npm)" >&2
  exit 1
fi
node_major=$(node --version | sed 's/^v\([0-9]*\).*/\1/')
[[ $node_major -ge 20 ]] || { echo "test/browser.sh needs node 20 or later (Playwright's own floor); this is $(node --version)" >&2; exit 1; }
docker info >/dev/null 2>&1 || { echo "test/browser.sh needs a running Docker daemon for Postgres and PocketID" >&2; exit 1; }

browsers=${JELLYSCALE_BROWSERS:-chromium firefox}
browsers=${browsers//,/ }
for name in $browsers; do
  [[ $name == chromium || $name == firefox ]] || { echo "JELLYSCALE_BROWSERS names $name, and the tier drives chromium and firefox" >&2; exit 1; }
done
[[ -n ${browsers// /} ]] || { echo "JELLYSCALE_BROWSERS names no browser" >&2; exit 1; }

# From the lockfile, so the version tested is the version committed.
(cd "$repo/test/browser" && npm ci --ignore-scripts --no-audit --no-fund >/dev/null) || { echo "test/browser.sh could not install test/browser's dependencies with npm ci" >&2; exit 1; }
(cd "$repo/test/browser" && node check.mjs $browsers) || exit 1

make_work browser || exit 1
pg=jellyscale-browser-pg-$$
export JELLYSCALE_IT_RUN=$$ # Labels the PocketID containers, so a killed run leaves none behind.
clean() {
  docker rm -fv "$pg" >/dev/null 2>&1
  docker ps -aq --filter "label=jellyscale-it-run=$$" | xargs -r docker rm -fv >/dev/null 2>&1
}
finish() {
  local status=$?
  trap '' TERM HUP INT
  for pid in $(jobs -p); do pkill -TERM -P "$pid" 2>/dev/null; kill "$pid" 2>/dev/null; done
  clean; result_finish $status; rm -rf "$work"
}
clean; trap finish EXIT; trap 'exit 143' TERM HUP INT
result_start
[[ $# -eq 0 ]] && result_name=browser

# Disposable Postgres in RAM with fsync and full_page_writes off so no check waits on disk.
docker run -d --rm --name "$pg" --tmpfs /var/lib/postgresql:rw,noexec,nosuid,size=2g \
  -e POSTGRES_PASSWORD=it -p 127.0.0.1::5432 mirror.gcr.io/library/postgres:18-alpine -c max_connections=200 -c fsync=off -c full_page_writes=off -c max_wal_size=256MB >/dev/null || exit 1
port=$(docker port "$pg" 5432/tcp | head -1 | sed 's/.*://')
ready=0
for _ in $(seq 1 120); do
  # The image restarts Postgres once after its first start: wait for TCP twice in a row.
  if docker exec "$pg" psql -h 127.0.0.1 -U postgres -Atc 'select 1' >/dev/null 2>&1 && (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    ready=$((ready + 1)); [ "$ready" -ge 2 ] && break
  else
    ready=0
  fi
  sleep 0.5
done
[ "$ready" -ge 2 ] || { echo "postgres never became reachable on port $port" >&2; exit 1; }
export JELLYSCALE_TEST_DATABASE_URL=postgres://postgres:it@127.0.0.1:$port/postgres
mkdir -p "$work/fixtures"
export JELLYSCALE_TEST_FIXTURE_CACHE="$work/fixtures"

cd "$repo" || exit 1
results=${JELLYSCALE_LOG_DIR:-$(result_logdir browser)}
rm -rf "$results" && mkdir -p "$results"
result_log=$results
export JELLYSCALE_BROWSERS=$browsers JELLYSCALE_BROWSER_LOG_DIR=$results
mapfile -t packages < <(bash test/browser-list.sh packages) && [[ ${#packages[@]} -gt 0 ]] || { echo "test/browser.sh found no package with a *_browser_test.go file" >&2; exit 1; }
go tool gotestsum --format testname --jsonfile "$results/tests.json" -- -tags browser -p 1 -count=1 -timeout 30m "${packages[@]}" "$@"
status=$?

tier=browser
[[ $# -gt 0 ]] && tier=
bash test/report.sh go "$results/tests.json" "go test (browser tier: $browsers)" "$tier" | tee "$work/report.out"
[[ ${PIPESTATUS[0]} -eq 0 ]] || status=1
result_summary=$(sed -n 1p "$work/report.out")

# Each check must have run a scenario to its end in every browser named and every screen size it planned.
if [[ $# -eq 0 ]]; then
  ran=0
  mapfile -t checks < <(bash test/browser-list.sh checks)
  for name in $browsers; do
    for check in "${checks[@]}"; do
      planned=$(grep -cx "plan $check $name .*" "$results/ran.txt" 2>/dev/null); planned=${planned:-0}
      finished=$(grep -cx "ran $check $name .*" "$results/ran.txt" 2>/dev/null); finished=${finished:-0}
      if [[ $planned -eq 0 || $finished -lt $planned ]]; then
        echo "FAIL  $check planned $planned passes in $name and ran $finished scenarios to the end" >&2; status=1
      fi
      ran=$((ran + planned))
    done
  done
  if [[ $status -eq 0 ]]; then
    echo "browser: $ran passes ran to the end in: $browsers"
    # CI uploads this for the job that adds the browsers up.
    echo "browser ${browsers// /+} $ran" >"$results/browser-${browsers// /+}.txt"
  fi
fi
exit $status
