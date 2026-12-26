import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { CancelWatcher, FlowRuntimeClient, RuntimeApiError, type RunStatus } from '../src/runtime-client.js'
import { FlowAgentWorker } from '../src/worker.js'

type Answer = number | Error | 'cancel' | 'ok' | 'slow' | 'hang'

// Run the entry point once per scenario. Drain after one claim so completion ends the real queue loop.
async function queue(t: TestContext, answers: Answer[], leaseMs?: number, wall = 0) {
  const env = process.env
  process.env = { FLOW_WORKER_API_KEY: 'test', FLOW_WORKER_SECRET: 'test' }
  t.after(() => { process.env = env })
  t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] })
  let elapsed = 0
  t.mock.method(performance, 'now', () => elapsed)
  t.mock.method(Date, 'now', () => elapsed + (elapsed < 30_000 ? wall : -wall))
  t.mock.method(console, 'log', () => {})
  const signals = (['SIGTERM', 'SIGINT'] as const).map(signal => ({ signal, before: process.listeners(signal) }))
  const client = FlowRuntimeClient.prototype
  t.mock.method(client, 'claim', async () => {
    for (const { signal, before } of signals) {
      const drain = process.listeners(signal).find(fn => !before.includes(fn))!
      process.off(signal, drain)
      if (signal === 'SIGTERM') drain(signal)
    }
    elapsed = 5_000
    return { runs: [{ id: 'run', sessionId: 'session', attempts: 1, leaseUntil: 100_000 }], leaseMs }
  })
  t.mock.method(client, 'token', async () => ({ token: 'test' }))
  t.mock.method(client, 'payload', async () => ({}))
  t.mock.method(CancelWatcher.prototype, 'run', async () => {})
  const beats: number[] = []
  t.mock.method(client, 'heartbeat', async () => {
    beats.push(elapsed - 5_000)
    const answer = answers.shift()
    if (typeof answer === 'number') throw new RuntimeApiError(answer, 'heartbeat refused')
    if (answer instanceof Error) throw answer
    if (answer === 'slow') elapsed += 5_000
    if (answer === 'hang') return new Promise<never>(() => {})
    return { cancel: answer === 'cancel', leaseUntil: 100_000 }
  })
  const completions: RunStatus[] = []
  t.mock.method(client, 'complete', async (_: string, status: RunStatus) => { completions.push(status) })
  let finish!: (status: string) => void
  let started!: () => void
  const ready = new Promise<void>(resolve => { started = resolve })
  t.mock.method(FlowAgentWorker.prototype, 'session', () => ({
    send: () => new Promise(resolve => {
      finish = status => resolve({ status })
      started()
    }),
    stop: () => finish('canceled'),
    close: async () => {},
  }))
  const running = import(`../src/queue-worker.ts?case=${encodeURIComponent(t.name)}`)
  await Promise.race([ready, running])
  for (let i = 0; i < 5 && !completions.length; i++) {
    elapsed = 5_000 + (i + 1) * 15_000
    t.mock.timers.tick(15_000)
    await new Promise<void>(resolve => setImmediate(resolve))
  }
  finish('response')
  await running
  return { beats, completions, stoppedAt: elapsed - 5_000 }
}

test('queue survives 30s offline', async t => {
  const result = await queue(t, [new TypeError('offline'), 503, 'ok'])
  assert.deepEqual(result.completions, ['done'])
  assert.deepEqual(result.beats, [15_000, 30_000, 45_000, 60_000, 75_000])
})

test('queue stops prolonged outages', async t => {
  const result = await queue(t, [408, 429, 502, 503, 503])
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.completions, ['canceled'])
})

test('queue bounds a hung heartbeat', async t => {
  const result = await queue(t, ['hang'])
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.beats, [15_000])
  assert.deepEqual(result.completions, ['canceled'])
})

test('queue stops on lease loss', async t => {
  const result = await queue(t, [409])
  assert.equal(result.stoppedAt, 15_000)
  assert.deepEqual(result.completions, ['canceled'])
})

test('queue completes cancellation', async t => {
  const result = await queue(t, ['cancel'])
  assert.equal(result.stoppedAt, 15_000)
  assert.deepEqual(result.completions, ['canceled'])
})

test('queue ignores wall clock skew', async t => {
  const result = await queue(t, ['slow', new DOMException('timeout', 'TimeoutError'), 500], 45_000, 3_600_000)
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.completions, ['canceled'])
})
