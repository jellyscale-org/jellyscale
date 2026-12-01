#!/usr/bin/env bash
# Checks that every browser of the browser tier ran, from the records its job leaves
# (CI downloads each job's file into <dir>). A browser that left no record, a record that
# ran no pass, and a browser nobody named all fail.
#   check-browsers.sh <dir> <browser>...
#       Records are lines "browser <name> <ran>": ran is the passes (a check, a browser and a
#       screen size) that ran to the end (test/browser.sh).
set -uo pipefail
dir=${1:-}
[[ -d $dir && $# -ge 2 ]] || { sed -n '2,/^set /p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2; exit 2; }
shift
status=0
bad() { echo "FAIL  $*" >&2; status=1; }

declare -A ran=()
shopt -s nullglob
for file in "$dir"/browser-*.txt; do
  while read -r tier name count; do
    [[ $tier == browser && -n $name && $count =~ ^[0-9]+$ ]] || { bad "unexpected record in $file: $tier $name $count"; continue; }
    [[ -z ${ran[$name]:-} ]] || bad "browser $name reported twice"
    ran[$name]=$count
  done <"$file"
done

for name in "$@"; do
  [[ -n ${ran[$name]:-} ]] || { bad "browser $name left no record"; continue; }
  (( ran[$name] > 0 )) || bad "browser $name ran no pass"
done
for name in "${!ran[@]}"; do
  [[ " $* " == *" $name "* ]] || bad "browser $name is not one of: $*"
done
[[ $status -eq 0 ]] && echo "browser: $* each ran to the end ($(for name in "$@"; do printf '%s %s; ' "$name" "${ran[$name]}"; done | sed 's/; $//') passes)"
exit $status
