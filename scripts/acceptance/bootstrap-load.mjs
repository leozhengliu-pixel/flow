import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { api, drain, fullReaders } from './load.mjs'
import { writeJSON } from './observe.mjs'

assert.equal(new URL(process.env.ACCEPTANCE_URL).hostname, '127.0.0.1')
const loadJSON = async name => JSON.parse(await readFile(join(process.env.ACCEPTANCE_SEED_DIR, name), 'utf8'))
const seed = await loadJSON('seed.json')
const sessions = await loadJSON('sessions.json')
assert.ok(sessions.length, 'legacy seed did not supply load sessions')

const percentile = (values, p) => values.toSorted((a, b) => a - b)[Math.ceil(values.length * p) - 1] ?? null
const stats = values => ({ p50: percentile(values, .5), p95: percentile(values, .95) })
async function bootstrap(client, session) {
  const read = api(session, seed.workspace, client, true)
  const start = performance.now()
  const response = await read('GET', '/api/issue-records/bootstrap')
  const firstByteMs = Math.round(performance.now() - start)
  const timing = response.headers.get('Server-Timing') ?? ''
  const duration = name => {
    const match = timing.match(new RegExp(`(?:^|,\\s*)${name};dur=([\\d.]+)`))
    return match ? Number(match[1]) : null
  }
  await drain(response)
  return { status: response.status, firstByteMs, elapsedMs: Math.round(performance.now() - start),
    queueMs: duration('queue'), readPrepareMs: duration('bootstrap'), retryAfter: response.headers.get('Retry-After'),
    firstByteDeadline: timing.includes('first-byte-deadline;'), deadlineQueueMs: duration('first-byte-queue') }
}

const warmup = await bootstrap('bootstrap-warmup', sessions[0])
assert.equal(warmup.status, 200, 'single bootstrap warmup failed')
const attempts = await Promise.all(Array.from({ length: fullReaders }, (_, index) =>
  bootstrap(`bootstrap-reader-${index}`, sessions[index % sessions.length]).catch(error => ({ error: error.name }))))
const completed = attempts.filter(attempt => attempt.status)
const ok = completed.filter(attempt => attempt.status === 200)
const gateBusy = completed.filter(attempt => attempt.status === 503 && !attempt.firstByteDeadline && Number(attempt.retryAfter) > 0)
const result = {
  readers: fullReaders, sessions: Math.min(fullReaders, sessions.length), warmup,
  completed: completed.length, ok: ok.length, fiveXX: completed.filter(attempt => attempt.status >= 500).length,
  firstByteDeadlines: completed.filter(attempt => attempt.firstByteDeadline).length, retryableBusy: gateBusy.length,
  firstByteMs: stats(completed.map(attempt => attempt.firstByteMs)), elapsedMs: stats(completed.map(attempt => attempt.elapsedMs)),
  successMs: stats(ok.map(attempt => attempt.elapsedMs)),
  queueMs: stats(completed.flatMap(({ queueMs }) => queueMs === null ? [] : [queueMs])),
  attempts,
}
await writeJSON(join(process.env.ACCEPTANCE_ARTIFACTS, 'bootstrap-load.json'), result)
console.log(`${result.ok}/${result.readers} bootstrap responses succeeded. ${result.fiveXX} 5xx, ${result.firstByteDeadlines} first-byte deadline responses.`)
if (completed.length !== fullReaders || !ok.length || completed.some(attempt =>
  attempt.status !== 200 && (attempt.status !== 503 || !(Number(attempt.retryAfter) > 0)))) process.exitCode = 1
