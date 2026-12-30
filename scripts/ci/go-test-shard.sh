#!/usr/bin/env bash
# Split the tests of one Go package across CI shards.
#
#   go-test-shard.sh run   PACKAGE INDEX TOTAL   print the -run regex for shard INDEX (1-based)
#   go-test-shard.sh list  PACKAGE INDEX TOTAL   print the test names of shard INDEX, one per line
#   go-test-shard.sh check PACKAGE TOTAL         fail unless the shards partition the package's tests
#   go-test-shard.sh plan  PACKAGE TOTAL         print each shard's test count and predicted seconds
#   go-test-shard.sh known PACKAGE SCOPE         print the known-failing tests of PACKAGE in SCOPE
#   go-test-shard.sh baseline                    fail unless the known-failing list is well formed
#   go-test-shard.sh selection SUITE PACKAGE     print the -run regex for a named suite
#
# Run it from the Go module root (api/). PACKAGE is an import path or a relative
# path such as ./cmd/server. Extra flags for `go test -list` come from
# GO_TEST_LIST_FLAGS; pass the flags the real run uses (for example -race) so the
# test binary is compiled once and served from the build cache afterwards.
# GO_TEST_BINARY may name a precompiled package test binary. When set, the
# binary's -test.list output supplies the names without recompiling the package.
#
# How a test gets its shard
#
# scripts/ci/go-test-timings.json holds measured seconds per top-level test and
# package ({"./cmd/server": {"TestName": 1.23, ...}}; GO_TEST_TIMINGS points at
# another file). Plain runs keep their own baseline in go-test-timings-plain.json
# so refreshing race times leaves pull request assignments unchanged.
# The dialect file groups packages by SHARD_SCOPE. Its optional
# firstShardSeconds records extra tests CI runs on shard 1 before the suite.
# The tests listed there are packed greedily, longest first, each
# onto the shard with the least predicted time so far (ties go to the lowest
# shard; names break ties between equal times). A <scope>-alone selection
# reserves the last shards for individual large fixtures in that scope.
# Only runnable tests take part in the packing. Each counts for at least
# 50 ms so near-instant tests still spread out across shards.
#
# Race plans allow for job overhead and pack tests without a time at the
# package's average for newly timed tests (racePlan in go-test-shards.json).
# Other modes place missing tests by a hash of the name. Refresh the file with
# update-go-test-timings.sh. Needs jq when a timings file exists.
# The shard counts per mode live in scripts/ci/go-test-shards.json; the CI
# workflow builds its matrices and its partition checks from that file.
#
# Which tests take part
#
# GO_TEST_SHARD_SELECTION keeps only the named suite in go-test-selections.tsv.
# GO_TEST_SHARD_FILTER (an extended regex, optional) filters the remaining
# names. GO_TEST_SHARD_SKIP (space-separated <package>/<test> names, printed by
# nightly-tests.sh) leaves out the tests a pull request does not repeat.
# SHARD_SCOPE (race, plain, postgres or mysql) leaves out the tests that scripts/ci/known-failing-tests.txt
# (KNOWN_FAILING points at another file) lists for this package and scope: the
# "Known failing (tracked)" job runs those instead. The check command fails when
# a listed test no longer exists, so a fixed and renamed or deleted test cannot
# linger in the list. Nothing else is left out.
#
# Only top-level Test*, Fuzz* and Example* functions are assigned; their subtests
# run with their parent. Benchmarks are not run by `go test` without -bench and are
# left out. A -run pattern longer than MAX_PATTERN_BYTES fails (the Linux limit
# for one argument is 128 KiB).
set -euo pipefail

MAX_PATTERN_BYTES=100000
timings_file=${GO_TEST_TIMINGS:-$(dirname "$0")/go-test-timings.json}
if [ "${SHARD_SCOPE:-}" = plain ] && [ -z "${GO_TEST_TIMINGS:-}" ]; then
  timings_file=$(dirname "$0")/go-test-timings-plain.json
fi
known_file=${KNOWN_FAILING:-$(dirname "$0")/known-failing-tests.txt}
selections_file=$(dirname "$0")/go-test-selections.tsv
nightly_file=$(dirname "$0")/nightly-tests.tsv
known_packages='./cmd/server ./internal/store'
known_scopes='race plain postgres mysql'

usage() {
  sed -n '4,10p' "$0" | sed 's/^# \{0,1\}//' >&2
  exit 2
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Every runnable top-level test name of a package, sorted and unique.
full_tests() {
  local package=$1
  if [ -n "${GO_TEST_BINARY:-}" ]; then
    (
      cd "$package"
      "$GO_TEST_BINARY" -test.list '^(Test|Fuzz|Example)'
    )
  else
    # shellcheck disable=SC2086
    go test ${GO_TEST_LIST_FLAGS:-} -count=1 -list '^(Test|Fuzz|Example)' "$package"
  fi |
    grep -E '^(Test|Fuzz|Example)[A-Za-z0-9_]*$' |
    LC_ALL=C sort -u
}

# The entries of the known-failing list as "<package> <test> <scope>" lines, one
# per scope. Blank lines and lines starting with # are ignored; a # starts the
# comment (reason and owner) of an entry.
known_entries() {
  [ -f "$known_file" ] || return 0
  sed -e 's/#.*//' "$known_file" | awk 'NF { n = split($3, scopes, ","); for (i = 1; i <= n; i++) print $1, $2, scopes[i] }'
}

# The known-failing tests of a package in a scope, sorted.
known_tests() {
  local package=$1 scope=$2
  known_entries | awk -v package="$(timings_key "$package")" -v scope="$scope" '$1 == package && $3 == scope { print $2 }' | LC_ALL=C sort -u
}

# The sorted top-level names of one named suite.
selected_tests() {
  awk -v suite="$1" -v package="$(timings_key "$2")" '$1 == suite && $2 == package { print $3 }' "$selections_file" |
    LC_ALL=C sort -u
}

# The tests this run shards, with the scope's known failures left out.
all_tests() {
  local package=$1 candidates="$work/full"
  full_tests "$package" > "$work/full"
  if [ -n "${GO_TEST_SHARD_SELECTION:-}" ]; then
    selected_tests "$GO_TEST_SHARD_SELECTION" "$package" > "$work/selected"
    if [ ! -s "$work/selected" ]; then
      echo "$package: no tests for selection $GO_TEST_SHARD_SELECTION" >&2
      return 1
    fi
    LC_ALL=C comm -23 "$work/selected" "$work/full" > "$work/missing"
    if [ -s "$work/missing" ]; then
      echo "$package: missing tests in selection $GO_TEST_SHARD_SELECTION:" >&2
      cat "$work/missing" >&2
      return 1
    fi
    candidates="$work/selected"
  fi
  if [ -n "${GO_TEST_SHARD_FILTER:-}" ]; then
    grep -E "$GO_TEST_SHARD_FILTER" "$candidates" > "$work/filtered" || true
  else
    cp "$candidates" "$work/filtered"
  fi
  if [ -n "${GO_TEST_SHARD_SKIP:-}" ]; then
    tr ' ' '\n' <<< "$GO_TEST_SHARD_SKIP" | awk -v prefix="$(timings_key "$package")/" '
      index($0, prefix) == 1 { print substr($0, length(prefix) + 1) }' | LC_ALL=C sort -u > "$work/skip"
    LC_ALL=C comm -23 "$work/filtered" "$work/skip" > "$work/daily"
    mv "$work/daily" "$work/filtered"
  fi
  if [ -n "${SHARD_SCOPE:-}" ]; then
    known_tests "$package" "$SHARD_SCOPE" > "$work/known"
    LC_ALL=C comm -23 "$work/filtered" "$work/known"
  else
    cat "$work/filtered"
  fi
}

# Fail unless every line of the known-failing list is "<package> <Test> <scopes>"
# with a reason comment, a known package and scopes, and no test listed twice.
check_baseline() {
  [ -f "$known_file" ] || return 0
  awk -v packages="$known_packages" -v scopes="$known_scopes" '
    BEGIN { split(packages, p, " "); for (i in p) okp[p[i]]; split(scopes, s, " "); for (i in s) oks[s[i]] }
    /^[[:space:]]*(#|$)/ { next }
    {
      line = $0; comment = index(line, "#")
      if (comment == 0 || substr(line, comment + 1) !~ /[^[:space:]]/) { print FILENAME ":" NR ": an entry needs a # reason and owner" > "/dev/stderr"; bad = 1 }
      body = comment ? substr(line, 1, comment - 1) : line
      n = split(body, f, " ")
      if (n != 3) { print FILENAME ":" NR ": want <package> <TestName> <scope,...>" > "/dev/stderr"; bad = 1; next }
      if (!(f[1] in okp)) { print FILENAME ":" NR ": package " f[1] " is not sharded" > "/dev/stderr"; bad = 1 }
      if (f[2] !~ /^Test[A-Za-z0-9_]*$/) { print FILENAME ":" NR ": " f[2] " is not a top-level test name" > "/dev/stderr"; bad = 1 }
      if ((f[1] " " f[2]) in seen) { print FILENAME ":" NR ": " f[2] " is listed twice" > "/dev/stderr"; bad = 1 }
      seen[f[1] " " f[2]]
      m = split(f[3], sc, ",")
      for (i = 1; i <= m; i++) if (!(sc[i] in oks)) { print FILENAME ":" NR ": unknown scope " sc[i] > "/dev/stderr"; bad = 1 }
    }
    END { exit bad }
  ' "$known_file"
}

# Timings are keyed by the package path relative to the module ("./cmd/server").
# An import path such as flow/api/cmd/server is mapped onto that.
timings_key() {
  local package=$1 module
  case $package in
    . | ./*) printf '%s\n' "$package" ;;
    *)
      module=$(go list -m)
      printf '.%s\n' "${package#"$module"}"
      ;;
  esac
}

# Write "<name> <milliseconds> [estimated]" to $work/weights,
# longest first and by name among equals.
load_weights() {
  local package=$1 key scope=${SHARD_SCOPE:-} estimate=0 plan
  first_shard_ms=0
  overhead_ms=0
  : > "$work/alone"
  if [ -n "$scope" ]; then
    selected_tests "$scope-alone" "$package" > "$work/reserved"
    LC_ALL=C comm -12 "$work/reserved" "$work/all" > "$work/alone"
  fi
  : > "$work/weights"
  [ -s "$timings_file" ] || return 0
  key=$(timings_key "$package")
  # MySQL shard 1 also runs the application capture checks.
  if [ "${GO_TEST_SHARD_SELECTION:-}" = dialect ]; then
    first_shard_ms=$(jq -r --arg key "$key" --arg scope "$scope" '
      (.[$scope].firstShardSeconds[$key] // 0) * 1000 | round' "$timings_file")
  fi
  if [ "$scope" = race ] && [ -z "${GO_TEST_TIMINGS:-}" ]; then
    plan=$(jq -r --arg key "$key" '
      .racePlan[$key] | [.overheadSeconds, .unmeasuredSeconds] | map((. // 0) * 1000 | round) | @tsv
    ' "$(dirname "$0")/go-test-shards.json")
    read -r overhead_ms estimate <<< "$plan"
  fi
  # Only active names take part. Mark estimates separately in the plan.
  jq -r --arg key "$key" --arg scope "$scope" --argjson estimate "$estimate" --rawfile active "$work/all" '
    (.[$scope][$key] // .[$key] // {}) as $times
    | $active | split("\n")[] | select(length > 0) as $name
    | if $times[$name] != null then "\($name) \($times[$name] * 1000 | round)"
      elif $estimate > 0 then "\($name) \($estimate) estimated"
      else empty end' "$timings_file" |
    LC_ALL=C sort -k2,2nr -k1,1 > "$work/weights"
}

# Print "<shard> <name> <ms> [estimated]" for every test from stdin. <ms> is the
# predicted time in milliseconds, or -1 for a test without a timing. The hash is
# a plain polynomial over the characters of the name so it is the same under mawk,
# gawk and BSD awk. Integer milliseconds keep the packing identical everywhere.
assign() {
  local total=$1 weights=""
  if [ -s "$work/weights" ]; then
    weights=$work/weights
  fi
  awk -v total="$total" -v alone="$work/alone" -v weights="$weights" -v first="$first_shard_ms" '
    BEGIN {
      chars = "_0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
      for (s = 1; s <= total; s++) load[s] = 0
      load[1] = first
      # Keep a one-shard listing usable for local runs and CI selections.
      while ((getline name < alone) > 0 && total > 1) {
        shard[name] = total--
        ms[name] = -1
      }
      close(alone)
      if (weights != "") {
        # The weights file is sorted: longest first, then by name.
        while ((getline line < weights) > 0) {
          split(line, f, " ")
          if (f[3] == "estimated") estimated[f[1]] = 1
          if (f[1] in shard) {
            ms[f[1]] = f[2]
            continue
          }
          best = 1
          for (s = 2; s <= total; s++) if (load[s] < load[best]) best = s
          shard[f[1]] = best
          ms[f[1]] = f[2]
          load[best] += (f[2] < 50 ? 50 : f[2])
        }
        close(weights)
      }
    }
    {
      if ($0 in shard) {
        print shard[$0], $0, ms[$0], estimated[$0] + 0
        next
      }
      h = 7
      for (i = 1; i <= length($0); i++) {
        h = (h * 131 + index(chars, substr($0, i, 1))) % 2147483629
      }
      print (h % total) + 1, $0, -1
    }
  '
}

# Names of shard $1 from the assignment lines on stdin.
names_of() {
  awk -v want="$1" '$1 == want { print $2 }'
}

# The -run regex for the names on stdin.
regex_of() {
  printf '^(%s)$' "$(paste -sd'|' -)"
}

validate_shard() {
  case ${1:-}${2:-} in
    '' | *[!0-9]*) usage ;;
  esac
  if [ "$1" -lt 1 ] || [ "$1" -gt "$2" ]; then
    echo "shard index $1 is outside 1..$2" >&2
    exit 2
  fi
}

command=${1:-}
case $command in
  selection)
    [ "$#" -eq 3 ] || usage
    selected_tests "$2" "$3" > "$work/selected"
    if [ ! -s "$work/selected" ]; then
      echo "$3: no tests for selection $2" >&2
      exit 1
    fi
    regex_of < "$work/selected"
    ;;
  run | list)
    [ "$#" -eq 4 ] || usage
    package=$2 index=$3 total=$4
    validate_shard "$index" "$total"
    all_tests "$package" > "$work/all"
    load_weights "$package"
    assign "$total" < "$work/all" | names_of "$index" > "$work/names"
    if [ ! -s "$work/names" ]; then
      echo "shard $index/$total of $package has no tests" >&2
      exit 1
    fi
    if [ "$command" = list ]; then
      cat "$work/names"
    else
      regex=$(regex_of < "$work/names")
      if [ "${#regex}" -gt "$MAX_PATTERN_BYTES" ]; then
        echo "shard $index/$total of $package: -run pattern is ${#regex} bytes, over the limit of $MAX_PATTERN_BYTES" >&2
        exit 1
      fi
      printf '%s\n' "$regex"
    fi
    ;;
  plan)
    [ "$#" -eq 3 ] || usage
    package=$2 total=$3
    validate_shard 1 "$total"
    all_tests "$package" > "$work/all"
    load_weights "$package"
    assign "$total" < "$work/all" > "$work/assigned"
    if [ ! -s "$work/assigned" ]; then
      echo "$package has no tests" >&2
      exit 1
    fi
    awk -v total="$total" -v first="$first_shard_ms" -v overhead="$overhead_ms" '
      BEGIN {
        all = first + total * overhead
        for (s = 1; s <= total; s++) sum[s] = overhead
        sum[1] += first
      }
      {
        n[$1]++
        if ($3 < 0 || $4) unknown[$1]++
        if ($3 >= 0) { sum[$1] += $3; all += $3 }
      }
      END {
        for (s = 1; s <= total; s++) {
          printf "shard %d/%d: %4d tests (%d without timing), predicted %8.1f s\n", s, total, n[s], unknown[s], sum[s] / 1000
          if (sum[s] > max) max = sum[s]
          if (min == "" || sum[s] < min) min = sum[s]
        }
        printf "total %.1f s, ideal %.1f s per shard, slowest %.1f s, fastest %.1f s\n", all / 1000, all / 1000 / total, max / 1000, min / 1000
      }
    ' "$work/assigned"
    ;;
  known)
    [ "$#" -eq 3 ] || usage
    known_tests "$2" "$3"
    ;;
  baseline)
    [ "$#" -eq 1 ] || usage
    check_baseline
    echo "OK: $(known_entries | awk '{ print $1, $2 }' | sort -u | wc -l | tr -d ' ') known-failing tests are well formed"
    ;;
  check)
    [ "$#" -eq 3 ] || usage
    package=$2 total=$3
    validate_shard 1 "$total"
    check_baseline
    all_tests "$package" > "$work/all"
    load_weights "$package"
    if [ ! -s "$work/all" ]; then
      echo "$package has no tests" >&2
      exit 1
    fi
    # The nightly list may only name tests the database suites really run.
    if [ "${GO_TEST_SHARD_SELECTION:-}" = dialect ]; then
      awk -F '\t' -v package="$(timings_key "$package")" '!/^#/ && $1 == package { print $2 }' "$nightly_file" | LC_ALL=C sort > "$work/nightly"
      missing=$(selected_tests dialect "$package" | LC_ALL=C comm -23 "$work/nightly" -)
      if [ -n "$missing" ]; then
        echo "tests of $package in $nightly_file that the dialect suite does not run once:" >&2
        printf '%s\n' "$missing" >&2
        exit 1
      fi
    fi
    # A listed test that no longer exists must leave the known-failing list.
    known_entries | awk -v package="$(timings_key "$package")" '$1 == package { print $2 }' | LC_ALL=C sort -u > "$work/listed"
    missing=$(LC_ALL=C comm -23 "$work/listed" "$work/full")
    if [ -n "$missing" ]; then
      echo "known-failing tests of $package that no longer exist (remove them from $known_file):" >&2
      printf '%s\n' "$missing" >&2
      exit 1
    fi
    echo "known failing: $(wc -l < "$work/listed" | tr -d ' ') tests of $package listed; scope ${SHARD_SCOPE:-none} leaves out $( [ -n "${SHARD_SCOPE:-}" ] && known_tests "$package" "$SHARD_SCOPE" | wc -l | tr -d ' ' || echo 0)"
    if [ -s "$work/weights" ]; then
      listed=$(awk '$3 != "estimated" { n++ } END { print n+0 }' "$work/weights")
      echo "timings: $listed runnable tests listed for $package"
    else
      echo "timings: none for $package, assigning by name hash"
    fi
    assign "$total" < "$work/all" > "$work/assigned"
    : > "$work/union"
    all_tests_count=$(wc -l < "$work/all" | tr -d ' ')
    for index in $(seq 1 "$total"); do
      names_of "$index" < "$work/assigned" > "$work/shard-$index"
      cat "$work/shard-$index" >> "$work/union"
      regex=$(regex_of < "$work/shard-$index")
      echo "shard $index/$total: $(wc -l < "$work/shard-$index" | tr -d ' ') of $all_tests_count tests, -run pattern ${#regex} bytes"
      if [ "${#regex}" -gt "$MAX_PATTERN_BYTES" ]; then
        echo "shard $index -run pattern is over the limit of $MAX_PATTERN_BYTES bytes" >&2
        exit 1
      fi
      # Each shard's pattern must select exactly the shard's tests and nothing else.
      # `go test -list` applies the pattern the same way -run does.
      if [ -n "${CHECK_PATTERNS:-}" ]; then
        if [ -n "${GO_TEST_BINARY:-}" ]; then
          (
            cd "$package"
            "$GO_TEST_BINARY" -test.list "$regex"
          )
        else
          # shellcheck disable=SC2086
          go test ${GO_TEST_LIST_FLAGS:-} -count=1 -list "$regex" "$package"
        fi |
          grep -E '^(Test|Fuzz|Example)[A-Za-z0-9_]*$' | LC_ALL=C sort > "$work/selected-$index"
        if ! diff -u "$work/shard-$index" "$work/selected-$index" > /dev/null; then
          echo "shard $index pattern selects a different set than the shard list" >&2
          diff -u "$work/shard-$index" "$work/selected-$index" >&2 || true
          exit 1
        fi
      fi
    done
    LC_ALL=C sort "$work/union" > "$work/union.sorted"
    if ! diff -u "$work/all" "$work/union.sorted"; then
      echo "the union of the $total shards differs from the test list of $package (filter ${GO_TEST_SHARD_FILTER:-none}, scope ${SHARD_SCOPE:-none})" >&2
      exit 1
    fi
    if [ -n "$(LC_ALL=C sort "$work/union" | uniq -d)" ]; then
      echo "tests assigned to more than one shard:" >&2
      LC_ALL=C sort "$work/union" | uniq -d >&2
      exit 1
    fi
    echo "OK: $total shards cover all $(wc -l < "$work/all" | tr -d ' ') tests of $package exactly once"
    ;;
  *)
    usage
    ;;
esac
