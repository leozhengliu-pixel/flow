#!/usr/bin/env bash
# Run one machine's share of the browser tests as two copies side by side.
#
#   browser-tests.sh MACHINE MACHINES     (from the web folder)
#
# Playwright runs one test at a time in each copy, because the tests of a copy
# share one server and database. The second copy has its own ports, database,
# development-server cache, log, and output. Fails when either copy fails.
set -euo pipefail

machine=${1:?usage: browser-tests.sh MACHINE MACHINES}
machines=${2:?usage: browser-tests.sh MACHINE MACHINES}
second=${RUNNER_TEMP:?}/browser-copy-2
mkdir -p "$second"
export FLOW_E2E_TEST_TIMEOUT=60000
node ../scripts/ci/browser-lists.mjs "$((machines * 2))" "$second"

FLOW_E2E_PORT_OFFSET=100 \
  FLOW_E2E_DATABASE_PATH=$second/flow-e2e.db \
  FLOW_E2E_API_LOG=$second/flow-e2e-api.log \
  VITE_CACHE_DIR=$second/vite \
  PLAYWRIGHT_HTML_OUTPUT_DIR=$second/report \
  npm run test:e2e -- --test-list="$second/copy-$((machine + machines)).txt" --output="$second/results" \
  > "$second/output.log" 2>&1 &
pid=$!

first=0
npm run test:e2e -- --test-list="$second/copy-$machine.txt" || first=$?
other=0
wait "$pid" || other=$?

echo "::group::Second copy"
cat "$second/output.log"
echo "::endgroup::"
echo "First copy: exit $first. Second copy: exit $other."
[ "$first" = 0 ] && [ "$other" = 0 ]
