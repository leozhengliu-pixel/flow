import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'

const script = new URL('./evidence.mjs', import.meta.url).pathname
const route = '/api/issue-records/bootstrap'

// summarize runs evidence.mjs over one bootstrap request whose trace carries
// the given image build fields (and child stages), and returns its exit code
// with the image build counts it reports.
async function summarize(t, fields, stages = [], browserSummary) {
  const dir = await mkdtemp(join(tmpdir(), 'flow-evidence-'))
  t.after(() => rm(dir, { recursive: true, force: true }))
  const lines = rows => rows.map(row => JSON.stringify(row)).join('\n') + '\n'
  await writeFile(join(dir, 'gateway.jsonl'), lines([
    { path: route, method: 'GET', status: 200, ms: 40, firstByteMs: 30, at: 1_000, requestId: 'request-1' },
  ]))
  await writeFile(join(dir, 'stage.jsonl'), lines([
    { kind: 'rss', at: 900, bytes: 200 << 20 },
    { kind: 'span', root: true, name: 'HTTP request', id: 'trace-1', at: 1_000, end: 1_040, durationMs: 40, fields: {
      'http.route': route, 'flow.method': 'GET', 'flow.status': '2xx', 'flow.bootstrap.image.lookup': 'miss', ...fields,
    } },
    ...stages.map(name => ({ kind: 'span', root: false, name, id: 'trace-1', at: 1_005, end: 1_010, durationMs: 5, fields: {} })),
  ]))
  await writeFile(join(dir, 'server.log'), '')
  if (browserSummary) {
    const browser = ms => JSON.stringify({ expectedScenarios: 1, scenarios: [{ name: 'desktop-en', journeys: [
      { name: 'create', actions: [{ write: true, feedbackMs: ms, writeRequests: [] }] },
    ] }] })
    await writeFile(join(dir, 'browser.json'), browser(320))
    await writeFile(join(dir, 'browser-summary.json'), JSON.stringify(browserSummary))
    await mkdir(join(dir, 'repeat'))
    await writeFile(join(dir, 'repeat/browser.json'), browser(110))
  }
  const run = spawnSync(process.execPath, [script, 'summarize', dir, dir], { encoding: 'utf8' })
  assert.equal(run.stderr, '')
  const evidence = JSON.parse(await readFile(join(dir, 'server-evidence.json'), 'utf8'))
  if (browserSummary) {
    assert.deepEqual(evidence.browserSummary, browserSummary)
    assert.deepEqual(evidence.journeyWrites.map(row => [row.scenario, row.feedbackMs]), [['desktop-en', 320], ['desktop-en-repeat', 110]])
  }
  return { status: run.status, fullWorkspaceDecodes: evidence.fullWorkspaceDecodeCount, bootstrapBuilds: evidence.bootstrapImageBuildCount }
}

const built = (scope, cause = 'stale') => ({
  'flow.bootstrap.image.build': 'built', 'flow.bootstrap.image.decode_us': 486, 'flow.bootstrap.image.bytes': 416731,
  'flow.bootstrap.image.scope': scope, 'flow.bootstrap.image.cause': cause,
  'flow.bootstrap.image.collections': 'documents=117836B/0ms,projects=75097B/0ms,notificationPreferences=54657B/0ms',
})

// The paged bootstrap's image (bootstrap_stripped) decodes the bootstrap
// projection's collections without project and document bodies: a bootstrap
// build, as in the nightly run on b195702bb, not a full workspace decode.
test('a stripped bootstrap image build is a bootstrap build', async t => {
  for (const cause of ['cold', 'stale']) {
    assert.deepEqual(await summarize(t, built('bootstrap_stripped', cause)), { status: 0, fullWorkspaceDecodes: 0, bootstrapBuilds: 1 })
  }
  assert.deepEqual(await summarize(t, built('bootstrap')), { status: 0, fullWorkspaceDecodes: 0, bootstrapBuilds: 1 })
})

test('evidence reports both attempts and uses the combined browser result', async t => {
  for (const failed of [false, true]) {
    assert.equal((await summarize(t, built('bootstrap'), [], { repeated: ['desktop-en'], failed })).status, Number(failed))
  }
})

test('full workspace image builds still fail the summary', async t => {
  const full = async (fields, stages) => {
    const { status, fullWorkspaceDecodes } = await summarize(t, fields, stages)
    return { status, fullWorkspaceDecodes }
  }
  const failed = { status: 1, fullWorkspaceDecodes: 1 }
  assert.deepEqual(await full(built('workspace')), failed)
  // A scope the classifier does not know is a full decode until it is listed.
  assert.deepEqual(await full(built('other')), failed)
  assert.deepEqual(await full({ ...built('bootstrap'), 'flow.bootstrap.image.scope': undefined }), failed)
  // A workspace image decode stage counts whatever the image scope says.
  assert.deepEqual(await full(built('bootstrap_stripped'), ['workspace.image.decode']), failed)
  assert.deepEqual(await full(built('bootstrap'), ['workspace.image.decode']), failed)
  assert.deepEqual(await full({}, ['workspace.image.decode']), failed)
})

test('reused images are not builds', async t => {
  assert.deepEqual(await summarize(t, { 'flow.bootstrap.image.build': 'skipped', 'flow.bootstrap.image.lookup': 'hit' }),
    { status: 0, fullWorkspaceDecodes: 0, bootstrapBuilds: 0 })
})
