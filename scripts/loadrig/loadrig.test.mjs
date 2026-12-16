import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { delimiter, join } from 'node:path'
import { test } from 'node:test'
import { fileURLToPath } from 'node:url'
import { gzipSync } from 'node:zlib'

const loadrig = fileURLToPath(new URL('./loadrig.sh', import.meta.url))
const name = 'flow_seed_small'
const seedSQL = 'CREATE TABLE auth_sessions (user_id INT);\nINSERT INTO auth_sessions VALUES (1);\n'

function mysqlRig(t, extraStubs = {}) {
  const root = mkdtempSync(join(tmpdir(), 'flow-loadrig-test-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  const bin = join(root, 'mock-bin')
  const data = join(root, 'data')
  const snapshots = join(data, 'snapshots')
  const fixture = join(data, 'mysql2-out')
  mkdirSync(bin)
  mkdirSync(snapshots, { recursive: true })
  mkdirSync(fixture)
  writeFileSync(join(fixture, 'fixture.json'), '{}')
  writeFileSync(join(data, 'seed.sql'), seedSQL)

  // Model docker exec's detached stdin unless the caller passes -i.
  const stubs = {
    docker: `
if [ "$1 $2" = "container inspect" ]; then
  printf 'true\n'
  exit 0
fi
[ "$1" = exec ]
shift
attached=0
if [ "$1" = -i ]; then attached=1; shift; fi
[ "$1" = -e ] && [ "$3" = fixture-test-mysql ]
shift 3
if [ "$attached" = 1 ]; then exec "$@"; fi
exec "$@" </dev/null`,
    mysql: `
if [ "$2" = -e ]; then exit 0; fi
cat > "$LOADRIG_DATA_ROOT/$2.imported.sql"`,
    mysqldump: `
cat "$LOADRIG_DATA_ROOT/seed.sql"
if [ -f "$LOADRIG_DATA_ROOT/fail-dump-\${!#}" ]; then exit 1; fi`,
    ...extraStubs,
  }
  for (const [command, script] of Object.entries(stubs)) {
    writeFileSync(join(bin, command), `#!/bin/bash\nset -eu\n${script}\n`, { mode: 0o700 })
  }
  return {
    data,
    snapshot: join(snapshots, `${name}.sql`),
    marker: join(fixture, 'snapshot-name'),
    imported: join(data, `${name}.imported.sql`),
    run(command) {
      const result = spawnSync(loadrig, [command, 'mysql2', name], {
        env: {
          HOME: process.env.HOME,
          PATH: `${bin}${delimiter}${process.env.PATH}`,
          LOADRIG_HOME: root,
          LOADRIG_DATA_ROOT: data,
          LOADRIG_CONTAINER_PREFIX: 'fixture-test',
        },
        encoding: 'utf8',
        timeout: 10_000,
      })
      assert.ifError(result.error)
      return result
    },
  }
}

for (const compressed of [false, true]) {
  test(`MySQL restore streams ${compressed ? 'gzip' : 'plain SQL'} session rows into the database`, t => {
    const rig = mysqlRig(t)
    writeFileSync(rig.snapshot + (compressed ? '.gz' : ''), compressed ? gzipSync(seedSQL) : seedSQL)

    const result = rig.run('restore')
    assert.equal(result.status, 0, result.stderr)
    assert.equal(readFileSync(rig.imported, 'utf8'), seedSQL)
    assert.equal(readFileSync(rig.marker, 'utf8'), `${name}\n`)
  })
}

test('MySQL restore rejects a truncated gzip stream even if the importer succeeds', t => {
  const rig = mysqlRig(t)
  writeFileSync(`${rig.snapshot}.gz`, gzipSync(seedSQL).subarray(0, -8))

  const result = rig.run('restore')
  assert.equal(result.status, 1, result.stderr)
  assert.equal(existsSync(rig.marker), false)
})

test('MySQL restore rejects a gzip broken pipe even if the importer succeeds', t => {
  const rig = mysqlRig(t, { gzip: 'kill -PIPE "$$"' })
  writeFileSync(`${rig.snapshot}.gz`, gzipSync(seedSQL))

  const result = rig.run('restore')
  assert.equal(result.status, 1, result.stderr)
  assert.equal(existsSync(rig.marker), false)
})

for (const source of ['flow_seed', name]) {
  test(`MySQL snapshot rejects a failed dump of ${source}`, t => {
    const rig = mysqlRig(t)
    writeFileSync(join(rig.data, `fail-dump-${source}`), '')

    const result = rig.run('snapshot')
    assert.equal(result.status, 1, result.stderr)
    assert.equal(existsSync(`${rig.snapshot}.gz`), false)
    assert.equal(existsSync(rig.marker), false)
  })
}

for (const command of ['restore', 'snapshot']) {
  test(`PostgreSQL ${command} analyzes the snapshot database before runs copy it`, t => {
    const root = mkdtempSync(join(tmpdir(), 'flow-loadrig-test-'))
    t.after(() => rmSync(root, { recursive: true, force: true }))
    const bin = join(root, 'mock-bin')
    const data = join(root, 'data')
    mkdirSync(bin)
    mkdirSync(join(data, 'snapshots'), { recursive: true })
    mkdirSync(join(data, 'pg2-out'))
    writeFileSync(join(data, 'pg2-out', 'fixture.json'), '{}')
    writeFileSync(join(data, 'snapshots', `${name}.sql`), seedSQL)
    const log = join(root, 'psql.log')
    writeFileSync(join(bin, 'docker'), `#!/bin/bash
set -eu
if [ "$1 $2" = "container inspect" ]; then printf 'true\\n'; exit 0; fi
[ "$1" = exec ]
shift
[ "$1" = -i ] && shift
shift
printf '%s\\n' "$*" >> "${log}"
cat >/dev/null || true
`, { mode: 0o700 })

    const result = spawnSync(loadrig, [command, 'pg2', name], {
      env: { HOME: process.env.HOME, PATH: `${bin}${delimiter}${process.env.PATH}`, LOADRIG_HOME: root, LOADRIG_DATA_ROOT: data, LOADRIG_CONTAINER_PREFIX: 'fixture-test' },
      encoding: 'utf8',
      timeout: 10_000,
    })
    assert.ifError(result.error)
    assert.equal(result.status, 0, result.stderr)
    const commands = readFileSync(log, 'utf8').trim().split('\n')
    const created = commands.findIndex(line => line.includes(`CREATE DATABASE ${name}`))
    const analyze = commands.findIndex(line => line.includes(`-d ${name}`) && line.endsWith('-c ANALYZE'))
    const loaded = commands.findIndex(line => line.startsWith('psql') && line.endsWith(`-d ${name}`))
    assert.ok(created >= 0 && analyze > created && analyze > loaded, commands.join('\n'))
  })
}
