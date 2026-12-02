#!/usr/bin/env bash
# Checks that parallel shards added up to what had to run, from the records they leave
# (CI downloads each shard's file into <dir>). A test that no shard ran, a shard
# that ran nothing, a shard that is missing and one nobody named all fail.
#   check-shards.sh integration <dir> <total> <shard>...
#       Records are lines "integration <shard> <ran>". Each <shard> named must have
#       one, and the ran counts must sum to <total>, the tests `go test -list`
#       finds for those shards.
set -uo pipefail
kind=${1:-} dir=${2:-}
usage() { sed -n '2,/^set /p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2; exit 2; }
[[ $kind == integration && -d $dir ]] || usage
total=${3:?check-shards.sh integration <dir> <total> <shard>...}
shift 3
[[ $# -gt 0 ]] || usage
expected=" $* "
shopt -s nullglob
files=("$dir"/*.txt)
[[ ${#files[@]} -gt 0 ]] || { echo "FAIL  no shard left a record in $dir" >&2; exit 1; }
status=0
bad() { echo "FAIL  $*" >&2; status=1; }

sum=0 seen=" "
while read -r tier shard ran; do
  [[ $tier == integration ]] || { bad "unexpected record: $tier $shard $ran"; continue; }
  [[ $seen == *" $shard "* ]] && bad "shard $shard reported twice"
  seen+="$shard "
  [[ $expected == *" $shard "* ]] || bad "shard $shard is not one of:$expected"
  (( ran > 0 )) || bad "shard $shard ran no test"
  sum=$((sum + ran))
done < <(cat "${files[@]}")
for shard in "$@"; do
  [[ $seen == *" $shard "* ]] || bad "shard $shard left no record"
done
(( sum == total )) || bad "the shards ran $sum tests between them, and had $total to run"
[[ $status -eq 0 ]] && echo "integration: ${#files[@]} shards ran $sum of $total tests"
exit $status
