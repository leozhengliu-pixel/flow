#!/usr/bin/env bash
set -eu
result=0
check() {
  expected=$1
  fields=$2
  actual=reject
  if output=$(printf 'config:\n  file:\n    server:\n      listReads: {%s}\n' "$fields" |
    helm template review deploy/helm/flow --show-only templates/configmap-file.yaml -f - 2>/dev/null)
  then
    actual=render
    if [ -n "${3:-}" ] && ! grep -Fq "$3" <<< "$output"; then actual=wrong-value; fi
  fi
  if [ "$actual" != "$expected" ]; then
    printf '%s expected %s, got %s\n' "$fields" "$expected" "$actual"
    result=1
  fi
}
check render 'refuse: false' 'refuse: false'
check render 'refuse: true' 'refuse: true'
check render 'refuse: off' 'refuse: false'
check render 'signal: null'
check render 'windowSeconds: 86400, signal: 1, refusal: 2147483647' 'refusal: 2147483647'
check reject 'refuse: "off"'
check reject 'refuse: nonsense'
check reject 'windowSeconds: 0'
check reject 'windowSeconds: 86401'
check reject 'signal: 0'
check reject 'refusal: 2147483648'
check reject 'unknown: 1'
check reject 'signal: 5, refusal: 5'
check reject 'refusal: 10'
check reject 'signal: 4200000'
exit "$result"
