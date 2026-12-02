#!/usr/bin/env bash
# Says what a change needs from CI, in two lines:
#   1. "plan", "docs-only" or "code"
#   2. "run: <why>" or "skip: <why>", for the video engine's shards
# Documents are .claude/, tasks/, docs/ and Markdown anywhere: the application and its
# tests read none of them. A .go file, and anything under testdata/, is never one.
# All *.md and docs/ count so by name alone: a future //go:embed of a Markdown file would
# make a change to it skip every tier.
# A change of documents only is "docs-only", or "plan" when it leaves .claude/ alone: CI
# does not test a plan change at all (owner, 2026-11-22). Anything else is "code".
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
# Usage: changes.sh <git diff arguments, e.g. base...head>
set -uo pipefail
cd "$(dirname "$0")/.."

# For when nothing can be told: test everything.
unsure() { printf 'code\nrun: %s\n' "$1"; exit 0; }

list=$(mktemp)
trap 'rm -f "$list"' EXIT
git diff --no-renames --name-status -z "$@" >"$list" || unsure "the diff $* can't be read"
[[ -s $list ]] || unsure "the diff $* is empty"

kind=plan
changed=() # "<status> <path>" of each path that is not a document
while IFS= read -r -d '' status && IFS= read -r -d '' file; do
  case $file in
  *.go | testdata/* | */testdata/*) ;;
  .claude/*) [[ $kind == code ]] || kind=docs-only; continue ;;
  tasks/* | docs/* | *.md) continue ;;
  esac
  kind=code
  changed+=("$status $file")
done <"$list"
if [[ $kind != code ]]; then
  printf '%s\nskip: only documents changed\n' "$kind"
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

for entry in "${changed[@]}"; do
  file=${entry#* }
  why=$(engine_needs "${entry%% *}" "$file") || unsure "classifying $file failed"
  [[ $why == skip ]] || unsure "${why:-classifying $file said nothing}"
done
printf 'code\nskip: the engine depends on nothing that changed (%d changed, documents aside)\n' "${#changed[@]}"
