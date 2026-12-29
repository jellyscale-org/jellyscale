#!/usr/bin/env bash
# One line for each integration shard: the seconds of the top-level tests it ran,
# summed from its own tests.json (CI downloads each shard's artifact apart, since
# every shard's file has the same name). When the slowest shard in a dealt group
# (engine shards <i>of<n>, or rest shards rest<i>of<n>) is more than 1.25 times the
# fastest in that group, it adds "refresh test/shard-times.txt": the times that deal
# the tests are out of date. Bare rest is printed, not compared: test/shard.sh does
# not deal it. Engine and rest shards are compared separately because they run with
# different process counts (INTEGRATION_PROCS).
# A shard with no tests.json is named as missing, never counted as 0 seconds.
# It is a notice and always exits 0.
#   shard-summary.sh <dir> <shard name>...     e.g. shard-logs 0of12 1of12 rest0of4
dir=${1:-}
[[ -d $dir ]] || { sed -n '2,/^# *shard-summary/p' "$0" | sed 's/^# \{0,1\}//' >&2; exit 0; }
shift
eng_min='' eng_max='' rest_min='' rest_max=''
for name in "$@"; do
  files=()
  while IFS= read -r f; do files+=("$f"); done < <(find "$dir" -mindepth 2 -path "$dir/*-$name/*" -name tests.json 2>/dev/null | LC_ALL=C sort)
  if [[ ${#files[@]} -eq 0 ]]; then
    echo "integration shard $name: no tests.json (missing)"
    continue
  fi
  secs=$(jq -R -r 'fromjson? | select((.Action == "pass" or .Action == "fail") and .Test != null and (.Test | contains("/") | not)) | .Elapsed' "${files[@]}" | awk '{ s += $1 } END { printf "%.6f", s }')
  echo "integration shard $name: $(awk -v s="$secs" 'BEGIN { printf "%.0f", s }')s of tests"
  if [[ $name =~ ^[0-9]+of[0-9]+$ ]]; then
    [[ -z $eng_min ]] || awk -v a="$secs" -v b="$eng_min" 'BEGIN { exit !(a < b) }' && eng_min=$secs
    [[ -z $eng_max ]] || awk -v a="$secs" -v b="$eng_max" 'BEGIN { exit !(a > b) }' && eng_max=$secs
  elif [[ $name =~ ^rest[0-9]+of[0-9]+$ ]]; then
    [[ -z $rest_min ]] || awk -v a="$secs" -v b="$rest_min" 'BEGIN { exit !(a < b) }' && rest_min=$secs
    [[ -z $rest_max ]] || awk -v a="$secs" -v b="$rest_max" 'BEGIN { exit !(a > b) }' && rest_max=$secs
  fi
done
check_spread() {
  local label=$1 lo=$2 hi=$3
  if [[ -n $lo ]] && awk -v lo="$lo" -v hi="$hi" 'BEGIN { exit !(hi > 1.25 * lo) }'; then
    echo "refresh test/shard-times.txt: the slowest $label shard ran $(awk -v s="$hi" 'BEGIN { printf "%.0f", s }')s of tests and the fastest $(awk -v s="$lo" 'BEGIN { printf "%.0f", s }')s (more than 1.25 times)"
  fi
}
check_spread engine "$eng_min" "$eng_max"
check_spread rest "$rest_min" "$rest_max"
exit 0
