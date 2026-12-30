import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'

test('a full page of pushes without timings cannot hide nightly results', t => {
  const root = mkdtempSync(join(tmpdir(), 'timings-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const ci = join(root, 'scripts/ci')
  mkdirSync(ci, { recursive: true })
  const script = 'update-go-test-timings.sh'
  copyFileSync(new URL(script, import.meta.url), join(ci, script))
  const target = join(ci, 'go-test-timings.json')
  writeFileSync(target, JSON.stringify({ './cmd/server': { TestPending: 9, TestDone: 1 } }))
  writeFileSync(join(root, 'gh'), `#!/bin/bash
set -eu
case "$2" in
  list)
    case " $* " in
      *" --event schedule "*) echo '4 3 2 1' ;;
      *) echo '50' ;;
    esac ;;
  download)
    case "$3" in 1|2|3) ;; *) exit 1 ;; esac
    run=$3
    while [ "$1" != --dir ]; do shift; done
    mkdir -p "$2"
    echo '{"./cmd/server":{"TestDone":'$run'}}' > "$2/go-test-timings.json" ;;
  *) exit 1 ;;
esac
`, { mode: 0o755 })
  execFileSync('bash', [join(ci, script)], { cwd: root, env: { PATH: `${root}:${process.env.PATH}` } })
  assert.deepEqual(JSON.parse(readFileSync(target)), { './cmd/server': { TestDone: 2, TestPending: 9 } })
})
