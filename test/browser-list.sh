#!/usr/bin/env bash
# Lists what the browser tier (build tag browser) holds, from the *_browser_test.go files
# (the file name and the tag must agree, so a mistyped tag hides no test).
#   browser-list.sh packages   the packages (./dir) that have such a file
#   browser-list.sh checks     the names of the Test functions in those files
# A tier that holds nothing is a failure, not an empty run.
set -uo pipefail
repo=$(cd "$(dirname "$0")/.." && pwd)
cd "$repo" || exit 1
files=$(find cmd internal tools -name '*_browser_test.go' | sort)
[[ -n $files ]] || { echo "the browser tier has no *_browser_test.go file" >&2; exit 1; }
case ${1:-} in
packages) while read -r file; do echo "./$(dirname "$file")"; done <<<"$files" | sort -u ;;
checks) grep -h '^func Test' $files | sed 's/^func \(Test[A-Za-z0-9_]*\).*/\1/' ;;
*) sed -n '2,/^set /p' "$0" | sed '$d' | sed 's/^# \{0,1\}//' >&2; exit 2 ;;
esac
