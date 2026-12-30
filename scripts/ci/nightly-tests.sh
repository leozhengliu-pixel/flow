#!/usr/bin/env bash
# Print the tests a pull request leaves to the nightly PostgreSQL and MySQL runs.
#
#   git diff --name-only BASE HEAD | nightly-tests.sh
#
# Reads changed paths from stdin and writes one line of space-separated
# <package>/<test> names from nightly-tests.tsv whose area the paths do not
# touch. The line is empty when every test has to run: for database code, for
# the Go module files, and for changes to the checks themselves.
set -euo pipefail

list=$(dirname "$0")/nightly-tests.tsv
names=
while IFS= read -r path; do
  case "$path" in
    # A line per test, which every change with a new test adds to.
    scripts/ci/go-test-selections.tsv) continue ;;
    .github/* | scripts/ci/* | api/go.mod | api/go.sum)
      echo
      exit 0
      ;;
    api/*) ;;
    *) continue ;;
  esac
  name=${path##*/}
  if [[ "$path" =~ (migrat|schema|dialect|mysql|postgres|sqlite|\.sql$) ]]; then
    echo
    exit 0
  fi
  names+="$name"$'\n'
done

CHANGED=$names awk -F '\t' '
  BEGIN { count = split(ENVIRON["CHANGED"], changed, "\n") }
  /^#/ || NF < 3 { next }
  {
    for (i = 1; i <= count; i++) if (changed[i] != "" && changed[i] ~ $3) next
    line = line (line == "" ? "" : " ") $1 "/" $2
  }
  END { print line }
' "$list"
