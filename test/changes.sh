#!/usr/bin/env bash
# Says what a change needs from CI, in five lines:
#   1. "untested", "docs-only" or "code"
#   2. "run: <why>" or "skip: <why>", for the video engine's shards
#   3. "all", or "only:" and the packages (./dir) of the integration shard "rest" whose
#      tests a pull request runs: nothing after "only:" runs no package of rest
#   4. "run: <why>" or "skip: <why>", for the browser tier on a pull request
#   5. "blocking: <why>", for a red engine shard: always, since the server sends what the
#      engine makes to viewers (D-20261204-engine-checks-advisory has ended). CI still reads
#      an "advisory: <why>" line, which no change gives now.
# Documents are .claude/, docs/ and Markdown anywhere: the application and its
# tests read none of them. A .go file, and anything under testdata/, is never one.
# All *.md and docs/ count so by name alone: a future //go:embed of a Markdown file would
# make a change to it skip every tier.
# A change of documents only is "docs-only", or "untested" when it leaves .claude/ alone: CI
# does not test that at all (owner, 2026-11-22). Anything else is "code".
#
# The engine's shards are skipped only when every other path is known to be outside what
# their tests are built from: a file of a Go package of this module that neither the dealt
# packages (test/shard.sh) nor a program the test scripts `go run` imports, directly or
# not, as the compiler lists it (go list -deps -test). A package they depend on counts
# whole, except its own _test.go files, which Go builds into no other package's tests.
# Everything else runs them: a path no package owns (go.mod, test/, .github/, compat/),
# internal/testenv/, a deleted or renamed file, and a diff or a go list that fails.
# go list reads the checkout, so the checkout must be the change's head.
# Only imports are seen: a file an engine test reads, or a program it builds, from a
# package it does not import would be missed.
#
# A pull request runs the tests of each package that has a changed file, and of each
# package whose tests are built from one (go list -deps -test), with the same exception
# for _test.go files. A program the code builds with the go command, named on that line,
# counts as imported by the package that builds it (the server, for the tests that start
# it); a go command whose package can't be read off its line runs everything. The browser
# tier runs when its packages (test/browser-list.sh) are among them. A path no package
# owns, a deleted or renamed file, and a failure run everything, as for the engine. The
# merge queue ignores lines 3 and 4 and runs every package: it catches what a test reads,
# not imports, from a package whose files changed.
# Usage: changes.sh <git diff arguments, e.g. base...head>
set -uo pipefail
cd "$(dirname "$0")/.."

# For when nothing can be told: test everything. Whether the engine's shards block is told
# from the diff alone, once it is read.
unsure() { printf 'code\nrun: %s\nall\nrun: %s\n%s\n' "$1" "$1" "${engine_touched:-blocking: $1}"; exit 0; }

list=$(mktemp)
trap 'rm -f "$list"' EXIT
git diff --no-renames --name-status -z "$@" >"$list" || unsure "the diff $* can't be read"
[[ -s $list ]] || unsure "the diff $* is empty"

kind=untested
engine_touched=""
changed=() # "<status> <path>" of each path that is not a document
while IFS= read -r -d '' status && IFS= read -r -d '' file; do
  [[ -n $engine_touched || $file != internal/transcode/* ]] || engine_touched="blocking: $file is the engine's"
  case $file in
  *.go | testdata/* | */testdata/*) ;;
  .claude/*) [[ $kind == code ]] || kind=docs-only; continue ;;
  docs/* | *.md) continue ;;
  esac
  kind=code
  changed+=("$status $file")
done <"$list"
[[ -n $engine_touched ]] || engine_touched="blocking: the server sends what the engine makes to viewers"
if [[ $kind != code ]]; then
  printf '%s\nskip: only documents changed\nonly:\nskip: only documents changed\n%s\n' "$kind" "$engine_touched"
  exit 0
fi

root=$(go list -m -f '{{.Dir}}') || unsure "go list failed"
# The packages the engine tier tests, and the programs that report on it.
tops=$(bash test/shard.sh dealt && { grep -ohE 'go run (-[^ ]+ )*\./[A-Za-z0-9_/-]+' test/*.sh | awk '{ print $NF }'; }) || unsure "the engine's packages can't be listed"
# shellcheck disable=SC2086
top_dirs=$(go list -tags integration -f '{{.Dir}}' $tops) || unsure "go list failed"
# shellcheck disable=SC2086
engine_dirs=$(go list -tags integration -deps -test -f '{{if and .Module .Module.Main}}{{.Dir}}{{end}}' $tops) || unsure "go list failed"
# Every package of the module as "<dir>|", then "<dir>|<file>" for each file it embeds.
all=$(go list -tags integration,browser -f '{{$dir := .Dir}}{{$dir}}|{{range .EmbedFiles}}{{"\n"}}{{$dir}}|{{.}}{{end}}{{range .TestEmbedFiles}}{{"\n"}}{{$dir}}|{{.}}{{end}}{{range .XTestEmbedFiles}}{{"\n"}}{{$dir}}|{{.}}{{end}}' ./...) || unsure "go list failed"

declare -A top=() engine=() package=() embedded=()
while read -r dir; do [[ -z $dir ]] || top[${dir#"$root"/}]=1; done <<<"$top_dirs"
while read -r dir; do [[ -z $dir ]] || engine[${dir#"$root"/}]=1; done <<<"$engine_dirs"
while IFS='|' read -r dir file; do
  dir=${dir#"$root"/}
  package[$dir]=1
  [[ -z $file ]] || embedded[$dir/$file]=$dir
done <<<"$all"
[[ ${#top[@]} -gt 0 && ${#engine[@]} -gt 0 ]] || unsure "go list named no package of the engine"

# The directory of the package a file belongs to, nothing if no package is known to own it.
owner_of() {
  [[ -z ${embedded[$1]:-} ]] || { echo "${embedded[$1]}"; return; }
  local dir=${1%%/testdata/*}
  [[ $dir != "$1" ]] || { [[ $1 == */*.go ]] || return 0; dir=${1%/*}; }
  [[ -z ${package[$dir]:-} ]] || echo "$dir"
}
# "skip" if a changed path can't touch the engine's tests, else why it needs them. Only
# that word skips: a failure here, or saying nothing, runs them.
engine_needs() { # <git status> <path>
  [[ $1 != D ]] || { echo "$2 was deleted or renamed"; return; }
  [[ $2 != internal/testenv/* ]] || { echo "$2 is a test helper"; return; }
  local owner
  owner=$(owner_of "$2") || return 1
  [[ -n $owner ]] || { echo "$2 belongs to no Go package of the module"; return; }
  [[ -n ${engine[$owner]:-} ]] || { echo skip; return; }
  [[ $2 == *_test.go && -z ${top[$owner]:-} ]] && { echo skip; return; }
  echo "$2: the engine's tests are built from $owner"
}

# The packages with a changed file: whole, as built into every test that imports them, or
# only their own _test.go files, which Go builds into no other package's tests.
declare -A whole=() own_tests=()
engine_line=""
for entry in "${changed[@]}"; do
  status=${entry%% *} file=${entry#* }
  why=$(engine_needs "$status" "$file") || unsure "classifying $file failed"
  [[ -n $why ]] || unsure "classifying $file said nothing"
  [[ $why == skip || -n $engine_line ]] || engine_line="run: $why"
  [[ $status != D ]] || unsure "$file was deleted or renamed"
  owner=$(owner_of "$file") || unsure "classifying $file failed"
  [[ -n $owner ]] || unsure "$file belongs to no Go package of the module"
  if [[ $file == *_test.go && $file != */testdata/* ]]; then own_tests[$owner]=1; else whole[$owner]=1; fi
done
[[ -n $engine_line ]] || engine_line=$(printf 'skip: the engine depends on nothing that changed (%d changed, documents aside)' "${#changed[@]}")

mod=$(go list -m) || unsure "go list failed"
# A program the code builds with the go command is part of the tests of the package that
# builds it, though not imported: "<builder's dir>" -> " <dir>..." of what it is built from.
declare -A builds=()
while IFS=: read -r file _ text; do
  built=$(grep -oE "\"$mod/[^\"]+\"" <<<"$text" | tr -d '"')
  [[ -n $built ]] || unsure "$file runs the go command on a package its line does not name"
  owner=$(owner_of "$file") || unsure "classifying $file failed"
  [[ -n $owner ]] || unsure "$file belongs to no Go package of the module"
  # shellcheck disable=SC2086
  deps=$(go list -deps -f '{{if and .Module .Module.Main}}{{.ImportPath}}{{end}}' $built) || unsure "go list failed"
  for dep in $deps; do builds[$owner]+=" ${dep#"$mod"/}"; done
done < <(git grep -nE '"go", "(build|run|install|test)"' -- '*.go')

# One line for each package with tests: its directory, then each package of the module
# its test binary is built from.
test_graph() { # <build tags> <packages>...
  go list -tags "$1" -test -f '{{.ImportPath}}{{range .Deps}}|{{.}}{{end}}' "${@:2}" | awk -F'|' -v mod="$mod/" '
    $1 !~ /\.test$/ { next }
    index($1, mod) != 1 { exit 1 }
    {
      line = substr($1, length(mod) + 1, length($1) - length(mod) - 5)
      for (i = 2; i <= NF; i++) { sub(/ .*/, "", $i); if (index($i, mod) == 1) line = line " " substr($i, length(mod) + 1) }
      print line
    }'
}
# Whether a change reaches the tests of a line of test_graph.
reached() { # <dir> <dir>...
  [[ -z ${own_tests[$1]:-} ]] || return 0
  local dir built
  for dir; do
    [[ -z ${whole[$dir]:-} ]] || return 0
    for built in ${builds[$dir]:-}; do [[ -z ${whole[$built]:-} ]] || return 0; done
  done
  return 1
}

declare -A dealt=()
for dir in $(bash test/shard.sh dealt) ; do dealt[${dir#./}]=1; done
[[ ${#dealt[@]} -gt 0 ]] || unsure "the dealt packages can't be listed"
graph=$(test_graph integration ./...) || unsure "go list failed"
[[ -n $graph ]] || unsure "go list named no package with tests"
rest_line=only:
while read -ra dirs; do
  reached "${dirs[@]}" && [[ -z ${dealt[${dirs[0]}]:-} ]] && rest_line+=" ./${dirs[0]}"
done <<<"$graph"

browser_packages=$(bash test/browser-list.sh packages) || unsure "the browser tier's packages can't be listed"
# shellcheck disable=SC2086
graph=$(test_graph browser $browser_packages) || unsure "go list failed"
[[ -n $graph ]] || unsure "go list named no package of the browser tier"
browser_line="skip: the browser tier is built from nothing that changed"
while read -ra dirs; do
  reached "${dirs[@]}" && { browser_line="run: the browser tests of ${dirs[0]} are built from what changed"; break; }
done <<<"$graph"

printf 'code\n%s\n%s\n%s\n%s\n' "$engine_line" "$rest_line" "$browser_line" "$engine_touched"
