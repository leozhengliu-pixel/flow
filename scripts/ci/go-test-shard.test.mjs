import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { copyFileSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import test from 'node:test'

test('race plans include unmeasured tests and overhead without changing plain weights', t => {
  const dir = mkdtempSync(join(tmpdir(), 'shard-'))
  t.after(() => rmSync(dir, { recursive: true, force: true }))
  const script = join(dir, 'go-test-shard.sh')
  copyFileSync(new URL('go-test-shard.sh', import.meta.url), script)
  mkdirSync(join(dir, 'pkg'))
  const binary = join(dir, 'names')
  writeFileSync(binary, '#!/bin/sh\necho TestA\necho TestC\n', { mode: 0o755 })
  writeFileSync(join(dir, 'go-test-selections.tsv'), '')
  writeFileSync(join(dir, 'go-test-timings.json'), '{"./pkg":{"TestRemoved":1000}}')
  writeFileSync(join(dir, 'go-test-timings-plain.json'), '{"./pkg":{"TestA":1,"TestC":2}}')
  writeFileSync(join(dir, 'go-test-shards.json'), JSON.stringify({
    racePlan: { './pkg': { overheadSeconds: 3, unmeasuredSeconds: 12.5 } },
  }))
  const plan = scope => execFileSync('bash', [script, 'plan', './pkg', '2'], {
    cwd: dir,
    env: { PATH: process.env.PATH, GO_TEST_BINARY: binary, SHARD_SCOPE: scope },
    encoding: 'utf8',
  })
  const race = plan('race')
  assert.equal(race.match(/1 tests \(1 without timing\), predicted\s+15\.5 s/g)?.length, 2)
  assert.match(race, /total 31\.0 s/)
  assert.match(plan('plain'), /total 3\.0 s, .*slowest 2\.0 s/)
})
