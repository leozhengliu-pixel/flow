import assert from 'node:assert/strict'
import { execFile, spawnSync } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { createServer } from 'node:net'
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

for (const command of ['seed', 'drive']) {
  for (const outcome of ['ok', 'failed', 'skipped', 'missing-json']) {
    test(`${command} checks the test result and fresh reports (${outcome})`, t => {
      const root = mkdtempSync(join(tmpdir(), 'flow-loadrig-result-'))
      t.after(() => rmSync(root, { recursive: true, force: true }))
      const bin = join(root, 'bin')
      const run = join(root, 'run')
      const reports = join(root, 'reports')
      const seed = join(root, 'data', 'sqlite-out')
      for (const path of [bin, run, reports, seed]) mkdirSync(path, { recursive: true })
      writeFileSync(join(root, 'secrets.env'), '')
      writeFileSync(join(run, 'current.env'), 'TOPOLOGY=sqlite\nBASES=\nMETRICS=\nPIDS=\n')
      writeFileSync(join(run, 'replica-0.log'), 'replica diagnostics\n')
      writeFileSync(join(bin, 'uptime'), '#!/bin/bash\necho "load average: 0.01, 0.01, 0.01"\n', { mode: 0o700 })
      writeFileSync(join(bin, 'flow-server'), '#!/bin/bash\nexit 99\n', { mode: 0o700 })
      const testName = command === 'seed' ? 'TestLoadRigSeed' : 'TestLoadRigDrive'
      const report = command === 'seed' ? 'data/sqlite-out/seed.json' : 'reports/check.json'
      const primary = command === 'seed' ? 'data/sqlite-out/fixture.json' : 'reports/check.md'
      writeFileSync(join(root, report), 'stale')
      writeFileSync(join(bin, 'loadrig.test'), `#!/bin/bash
set -eu
echo '{}' > "${primary}"
${outcome === 'missing-json' ? '' : `echo '{}' > "${report}"`}
echo '--- ${outcome === 'skipped' ? 'SKIP' : 'PASS'}: ${testName} (0.01s)'
exit ${outcome === 'failed' ? 7 : 0}
`, { mode: 0o700 })
      const result = spawnSync(loadrig, [command, command === 'seed' ? 'sqlite' : 'check'], {
        env: { HOME: root, PATH: `${bin}${delimiter}${process.env.PATH}`, LOADRIG_HOME: root },
        encoding: 'utf8',
        timeout: 10_000,
      })
      assert.ifError(result.error)
      assert.ok(existsSync(join(root, primary)), 'expected the stub to reach report creation')
      assert.ok(existsSync(join(reports, command === 'seed' ? 'seed-sqlite.log' : 'check.log')))
      if (command === 'drive') assert.ok(existsSync(join(reports, 'check.replica-0.log.gz')))
      if (outcome === 'ok') assert.equal(result.status, 0, result.stderr)
      else assert.ok(result.status > 0, result.stderr)
    })
  }
}

for (const [state, reply, ready] of [
  ['new', '+PONG\r\n', true],
  ['stopped', '+PONG\r\n', true],
  ['running', '+PONG\r\n', true],
  ['running', '-ERR\r\n', false],
  ['running', '+PONG\r', false],
]) {
  test(`Redis readiness checks the application port (${state}, ${JSON.stringify(reply)})`, async t => {
    const root = mkdtempSync(join(tmpdir(), 'flow-loadrig-redis-'))
    t.after(() => rmSync(root, { recursive: true, force: true }))
    const requests = []
    const server = createServer(socket => {
      let command = ''
      socket.setEncoding('utf8')
      socket.on('data', chunk => {
        command += chunk
        if (command.endsWith('PING\r\n')) {
          requests.push(command)
          socket.end(reply)
        }
      })
    })
    await new Promise((resolve, reject) => server.once('error', reject).listen(0, '127.0.0.1', resolve))
    t.after(() => server.close())
    const bin = join(root, 'bin')
    mkdirSync(bin)
    mkdirSync(join(root, 'data/mysql2-out'), { recursive: true })
    writeFileSync(join(root, 'data/mysql2-out/fixture.json'), '{}')
    // Stop at the first database command after readiness. No real containers or binaries.
    const scripts = {
      'flow-server': 'exit 99',
      'loadrig.test': 'exit 99',
      uptime: 'echo "load average: 0.01, 0.01, 0.01"',
      lsof: 'exit 1',
      seq: 'echo 1',
      sleep: 'exit 0',
      docker: `case "$1 $2" in
  "container inspect")
    if [ "\${!#}" = fixture-test-mysql ]; then echo true; exit 0; fi
    [ "${state}" != new ] || exit 1
    echo "${state === 'running'}" ;;
  "image inspect"|"start fixture-test-redis"|"run -d") exit 0 ;;
  "exec -e") exit 73 ;;
  *) exit 98 ;;
esac`,
    }
    for (const [name, script] of Object.entries(scripts)) {
      writeFileSync(join(bin, name), `#!/bin/bash\nset -eu\n${script}\n`, { mode: 0o700 })
    }
    const result = await new Promise(resolve => {
      execFile(loadrig, ['start', 'mysql2'], {
        env: {
          HOME: root, PATH: `${bin}${delimiter}${process.env.PATH}`, MODEL: 'off', LOADRIG_HOME: root,
          LOADRIG_CONTAINER_PREFIX: 'fixture-test', LOADRIG_REDIS_PORT: String(server.address().port),
        },
        timeout: 10_000,
      }, (error, stdout, stderr) => resolve({ code: error?.code, stderr }))
    })
    assert.equal(result.code, ready ? 73 : 1, result.stderr)
    if (!ready) assert.match(result.stderr, /Redis did not reply to PING/)
    assert.deepEqual(requests, ['*1\r\n$4\r\nPING\r\n'])
  })
}
