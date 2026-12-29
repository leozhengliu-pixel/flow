import assert from 'node:assert/strict'
import { test, type TestContext } from 'node:test'
import { CancelWatcher, FlowRuntimeClient, RuntimeApiError, type RunStatus } from '../src/runtime-client.js'
import { FlowAgentWorker, type ActivitySink, type SessionOptions } from '../src/worker.js'

type Answer = number | Error | 'cancel' | 'ok' | 'slow' | 'hang'
type Start = {
  kind: string
  attempts?: number
  payload?: object
  tokenErrors?: (number | Error)[]
  payloadErrors?: (number | Error)[]
  details?: object
  claimMs?: number
  payloadMs?: number
  leaseMs?: number
  cancel?: boolean
  sessionError?: Error
  stall?: boolean
  finishLoop?: boolean
  responseErrors?: number[]
  thoughts?: number
  earlyDelta?: boolean
  stalledActivity?: boolean
}

// Run the entry point once per scenario. Drain after one claim so completion ends the real queue loop.
async function queue(t: TestContext, answers: Answer[], options: {
  leaseMs?: number
  wall?: number
  start?: Start
  stallRequests?: boolean
  completionErrors?: (number | Error)[]
} = {}) {
  const { start, wall = 0, leaseMs = start?.leaseMs, completionErrors } = options
  const env = process.env
  process.env = { FLOW_WORKER_API_KEY: 'test', FLOW_WORKER_SECRET: 'test' }
  t.after(() => { process.env = env })
  t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] })
  const claimMs = start?.claimMs ?? 5_000
  let elapsed = 0
  t.mock.method(performance, 'now', () => elapsed)
  t.mock.method(Date, 'now', () => elapsed + (elapsed < 30_000 ? wall : -wall))
  const logs: string[] = []
  t.mock.method(console, 'log', (line: string) => { logs.push(line) })
  const signals = (['SIGTERM', 'SIGINT'] as const).map(signal => ({ signal, before: process.listeners(signal) }))
  const client = FlowRuntimeClient.prototype
  t.mock.method(client, 'claim', async () => {
    for (const { signal, before } of signals) {
      const drain = process.listeners(signal).find(fn => !before.includes(fn))!
      process.off(signal, drain)
      if (signal === 'SIGTERM') drain(signal)
    }
    elapsed = claimMs
    if (start) started()
    const kind = start?.kind ?? 'chat'
    const payload = start ? start.payload ?? { [kind === 'delegation' ? 'thread' : kind]: {} } : { prompt: 'hello' }
    return { runs: [{ id: 'run', sessionId: 'session', kind, payload, attempts: start?.attempts ?? 1, leaseUntil: 100_000 }], leaseMs }
  })
  const tokens: number[] = [], reads: number[] = []
  function attempt(times: number[], errors?: (number | Error)[]) {
    times.push(elapsed - claimMs)
    const error = errors?.shift()
    if (typeof error === 'number') throw new RuntimeApiError(error, 'private detail')
    if (error) throw error
  }
  if (!start?.attempts) t.mock.method(client, 'token', async () => { attempt(tokens, start?.tokenErrors); return { token: 'test' } })
  t.mock.method(client, 'payload', async (_: string, signal?: AbortSignal) => {
    attempt(reads, start?.payloadErrors)
    if (start?.payloadMs) {
      await new Promise(resolve => setTimeout(resolve, start.payloadMs))
      signal?.throwIfAborted()
    }
    if (start?.stall) {
      return new Promise<never>((_, reject) => {
        signal?.addEventListener('abort', () => reject(signal.reason))
        setTimeout(() => reject(new TypeError('offline')), 5000)
      })
    }
    return start?.details ?? {}
  })
  if (start?.cancel) {
    t.mock.method(client, 'cancels', async (_: number, ignore: string[]) =>
      ignore.includes('run') ? new Promise<never>(() => {}) : { cancel: ['run'] })
  } else t.mock.method(CancelWatcher.prototype, 'run', async () => {})
  const beats: number[] = []
  if (!options.stallRequests) t.mock.method(client, 'heartbeat', async () => {
    beats.push(elapsed - claimMs)
    const answer = answers.shift()
    if (typeof answer === 'number') throw new RuntimeApiError(answer, 'heartbeat refused')
    if (answer instanceof Error) throw answer
    if (answer === 'slow') elapsed += 5_000
    if (answer === 'hang') return new Promise<never>(() => {})
    return { cancel: answer === 'cancel', leaseUntil: 100_000 }
  })
  const completions: RunStatus[] = [], posts: number[] = []
  const activities: unknown[] = []
  if (start?.responseErrors) t.mock.method(client, 'activity', async (_: string, activity: unknown) => {
    activities.push(activity)
    const code = start.responseErrors!.shift()
    if (code) throw new RuntimeApiError(code, 'busy')
    return {}
  })
  let stoppedAt: number | undefined
  const errors: string[] = [], prompts: string[] = []
  if (!start?.attempts && !options.stallRequests) t.mock.method(client, 'complete', async (_: string, status: RunStatus, extra?: { error?: string }) => {
    completions.push(status)
    if (extra?.error) errors.push(extra.error)
    attempt(posts, completionErrors)
  })
  let finish!: (status: string) => void
  let started!: () => void
  const ready = new Promise<void>(resolve => { started = resolve })
  const session = t.mock.method(FlowAgentWorker.prototype, 'session', (options: SessionOptions) => ({
    resumeWith: async (_: unknown, sink: ActivitySink) => {
      if (start?.responseErrors) {
        sink({ type: 'response', at: 0, body: 'Ready.', usage: {} as never })
        await options.suspended!.clear()
      }
      return { status: 'response' }
    },
    send: (prompt: string, sink: ActivitySink) => new Promise(resolve => {
      prompts.push(prompt)
      finish = status => resolve({ status })
      for (let i = 0; i < (start?.thoughts ?? 0); i++) sink({ type: 'thought', at: 0, body: 'Working', ephemeral: false })
      if (start?.earlyDelta) sink({ type: 'text.delta', at: 0, delta: 'Ready', ephemeral: true })
      if (start?.responseErrors || start?.stalledActivity) sink({ type: 'response', at: 0, body: 'Ready.', usage: {} as never })
      if (start?.finishLoop) {
        resolve(options.guard!({ op: 'finish', phase: 'reply', text: 'report' }).then(answer =>
          answer.error ? { status: 'error', body: answer.error } : { status: 'response' }))
      } else if (start) finish('response')
      started()
    }),
    stop: () => { stoppedAt ??= elapsed - claimMs; finish('canceled') },
    close: async () => {},
  }))
  if (start?.sessionError) session.mock.mockImplementationOnce(() => { throw start.sessionError })
  let ended = false
  const running = import(`../src/queue-worker.ts?case=${encodeURIComponent(t.name)}`).then(() => { ended = true })
  await Promise.race([ready, running])
  if (start) await new Promise<void>(resolve => setImmediate(resolve))
  const step = start?.stalledActivity ? 2_000 : start ? start.payloadMs ?? 250 : 15_000
  for (let i = 0; i < (start ? 40 : options.stallRequests ? 1 : 5) && !completions.length && (stoppedAt === undefined || start?.stalledActivity); i++) {
    elapsed = claimMs + (i + 1) * step
    t.mock.timers.tick(step)
    await new Promise<void>(resolve => setImmediate(resolve))
  }
  if (!start) finish('response')
  for (let i = 0; (completionErrors || options.stallRequests) && !ended && i < 20; i++) {
    await new Promise<void>(resolve => setImmediate(resolve))
    elapsed += 250
    t.mock.timers.tick(250)
  }
  await running
  const optionsUsed = session.mock.calls[0]?.arguments[0]
  return { beats, activities, completions, posts, stoppedAt: start ? elapsed - claimMs : stoppedAt!, tokens, reads, prompts, errors, logs, sessions: session.mock.callCount(), suspended: optionsUsed?.suspended, optionsUsed }
}

const startup = (t: TestContext, start: Start) => queue(t, [], { start })
const failures = (logs: string[]) => logs.filter(line => line.includes('run ') && line.includes('failed')).map(line => line.slice(line.indexOf('run ')))

test('queue sends the claimed attempt', async t => {
  const calls: string[] = []
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    const attempt = new Headers(init.headers).get('Flow-Run-Attempt')
    calls.push(`${init.method ?? 'GET'} ${new URL(url).pathname.split('/').pop()} ${attempt}`)
    return Response.json(url.endsWith('/token') ? { token: 'test' } : {})
  })
  const details = { thread: { maxTurns: 3 }, context: { messages: [{ role: 'user', content: 'hello' }] } }
  const { suspended, optionsUsed } = await startup(t, { kind: 'thread', attempts: 2, details })
  assert.ok(suspended)
  await suspended.save('test', {})
  await suspended.load()
  await suspended.clear()
  assert.deepEqual(calls, ['POST token 2', 'POST complete 2', 'PUT state 2', 'GET state 2', 'DELETE state 2'])
  assert.equal(optionsUsed?.attempt, 2)
})

test('queue logs token failure once', async t => {
  const result = await startup(t, { kind: 'chat', tokenErrors: [503, 408, 429, new TypeError('network\noffline')] })
  assert.deepEqual(failures(result.logs), ['run token failed: network offline'])
})

test('queue logs payload failure once', async t => {
  const result = await startup(t, { kind: 'thread', tokenErrors: [503], payloadErrors: [502, new RuntimeApiError(403, 'refused')] })
  assert.deepEqual(failures(result.logs), ['run payload failed: refused'])
})

test('queue reports session startup failure without sending a prompt', async t => {
  const result = await startup(t, { kind: 'chat', details: chatDetails, sessionError: new Error('private detail') })
  assert.deepEqual(result.prompts, [])
  assert.deepEqual(result.completions, ['failed'])
  assert.match(result.errors[0], /start/i)
  assert.doesNotMatch(result.errors[0], /private detail/)
})

for (const status of [403, 409]) {
  test(`queue stops requesting a token after ${status}`, async t => {
    const result = await startup(t, { kind: 'chat', tokenErrors: [status] })
    assert.deepEqual(result.tokens, [0])
    assert.deepEqual(result.completions, status === 409 ? [] : ['failed'])
    assert.equal(result.sessions, 0)
  })
}

test('a thread activity conflict stops the session and never reports failure', async t => {
  const details = { thread: { maxTurns: 3 }, context: { messages: [{ role: 'user', content: 'hello' }] } }
  const result = await startup(t, { kind: 'thread', details, responseErrors: [409] })
  assert.equal(result.activities.length, 1)
  assert.deepEqual(result.completions, ['canceled'])
  assert.deepEqual(result.errors, [])
})

test('queue reports token failure', async t => {
  const result = await startup(t, { kind: 'loop', tokenErrors: [503, 503, 503, 503] })
  assert.deepEqual(result.completions, ['failed'])
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.tokens, [0, 250, 1250, 4250])
  assert.deepEqual(result.reads, [])
  assert.match(result.errors[0], /start/i)
  assert.deepEqual(failures(result.logs), ['run token failed'])
  assert.doesNotMatch([...result.logs, ...result.errors].join(' '), /private detail/)
})

for (const kind of ['thread', 'delegation', 'chat', 'loop']) {
  test(`queue requires ${kind} payload`, async t => {
    const result = await startup(t, { kind, payloadErrors: [503, 503, 503, 503] })
    assert.deepEqual(result.prompts, [])
    assert.equal(result.sessions, 0)
    assert.deepEqual(result.completions, ['failed'])
    assert.deepEqual(result.reads, [0, 250, 1250, 4250])
    assert.match(result.errors[0], /read|load/i)
    if (kind === 'loop') {
      assert.deepEqual(failures(result.logs), ['run payload failed'])
      assert.doesNotMatch([...result.logs, ...result.errors].join(' '), /private detail/)
    }
  })
}

test('queue repeats only the same loop finish after a lost answer and reports refusal', async t => {
  const rounds: number[] = []
  t.mock.method(FlowRuntimeClient.prototype, 'guard', async (_: string, request: { round: number }) => {
    rounds.push(request.round)
    if (rounds.length === 1) throw new TypeError('offline')
    if (rounds.length > 2) throw new RuntimeApiError(409, 'refused')
    return { enabled: true, decisionRound: -1, reply: 'saved' }
  })
  const details = { loop: { maxTurns: 3 }, context: { messages: [{ role: 'user', content: 'report' }] } }
  const { optionsUsed } = await startup(t, { kind: 'loop', details })
  const finish = () => optionsUsed!.guard!({ op: 'finish', phase: 'reply', text: 'report' })
  const answer = finish().catch(() => undefined)
  await new Promise<void>(resolve => setImmediate(resolve))
  t.mock.timers.tick(250)
  assert.equal((await answer)?.reply, 'saved')
  assert.ok((await finish()).error)
  assert.deepEqual(rounds, [1, 1, 2])
})

for (const refused of [false, true]) {
  test(`queue marks only unconfirmed loop finishes (${refused ? 'refused' : 'lost'})`, async t => {
    const rounds: number[] = []
    const completed: { status: string; unconfirmedRound?: number }[] = []
    t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
      if (url.endsWith('/token')) return Response.json({ token: 'test' })
      const body = JSON.parse(String(init.body))
      if (url.endsWith('/guard')) {
        rounds.push(body.round)
        if (refused) return new Response('', { status: 409 })
        throw new TypeError('offline')
      }
      if (url.endsWith('/complete')) completed.push(body)
      return Response.json({})
    })
    const details = { loop: { maxTurns: 3 }, context: { messages: [{ role: 'user', content: 'report' }] } }
    await startup(t, { kind: 'loop', attempts: 2, details, finishLoop: true })
    assert.deepEqual(rounds, refused ? [1] : [1, 1, 1, 1])
    assert.deepEqual(completed.map(c => c.status), ['failed'])
    assert.equal(completed[0].unconfirmedRound, refused ? undefined : 1)
  })
}

test('queue retries startup', async t => {
  const details = { thread: { maxTurns: 3 }, context: { messages: [{ role: 'user', content: 'answer this' }] } }
  const result = await startup(t, { kind: 'thread', tokenErrors: [new TypeError('offline'), 408], payloadErrors: [429, 502], details })
  assert.deepEqual(result.tokens, [0, 250, 1250])
  assert.deepEqual(result.reads, [1250, 1500, 2500])
  assert.deepEqual(result.prompts, ['answer this'])
  assert.deepEqual(result.completions, ['done'])
  assert.deepEqual(failures(result.logs), [])
})

test('queue keeps inline prompts', async t => {
  const result = await startup(t, { kind: 'chat', payload: { prompt: 'hello' }, payloadErrors: [404] })
  assert.deepEqual(result.prompts, ['hello'])
  assert.deepEqual(result.completions, ['done'])
})

test('queue rejects missing chat', async t => {
  const result = await startup(t, { kind: 'chat', payload: {}, payloadErrors: [404] })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.reads, [0])
  assert.deepEqual(result.completions, ['failed'])
})

test('queue requires context', async t => {
  const result = await startup(t, { kind: 'thread', details: { thread: { maxTurns: 3 } } })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, ['failed'])
})

test('queue bounds startup', async t => {
  const result = await startup(t, { kind: 'loop', leaseMs: 1000, claimMs: 0, payloadErrors: [503, 503] })
  assert.deepEqual(result.reads, [0, 250])
  assert.deepEqual(result.completions, ['failed'])
  assert.ok(result.stoppedAt < 1000)
})

test('queue aborts stalled reads', async t => {
  const result = await startup(t, { kind: 'thread', leaseMs: 4000, claimMs: 0, stall: true })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, ['failed'])
  assert.ok(result.stoppedAt > 0 && result.stoppedAt < 4000)
})

test('queue returns loop failure without logging it', async t => {
  const failure = 'private detail '.repeat(140)
  const result = await startup(t, { kind: 'loop', payloadErrors: [503], details: { loop: {}, failure } })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, ['failed'])
  assert.deepEqual(result.errors, [failure.slice(0, 2000)])
  assert.doesNotMatch(result.logs.join(' '), /private detail/)
  assert.deepEqual(failures(result.logs), [])
})

test('queue finishes a run when session access ends', async t => {
  const result = await startup(t, { kind: 'delegation', payloadErrors: [403] })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, ['failed'])
  assert.deepEqual(result.errors, ['The agent no longer has access to this session.'])
})

test('queue drops lost claims', async t => {
  const result = await startup(t, { kind: 'thread', payloadErrors: [409] })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.reads, [0])
  assert.deepEqual(result.completions, [])
  assert.deepEqual(failures(result.logs), [])
})

test('queue cancels startup', async t => {
  const result = await startup(t, { kind: 'loop', tokenErrors: [503], cancel: true })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.tokens, [0])
  assert.deepEqual(result.completions, ['canceled'])
  assert.deepEqual(result.errors, [])
  assert.deepEqual(failures(result.logs), [])
})

test('queue survives 30s offline', async t => {
  const result = await queue(t, [new TypeError('offline'), 503, 'ok'])
  assert.deepEqual(result.completions, ['done'])
  assert.deepEqual(result.beats, [15_000, 30_000, 45_000, 60_000, 75_000])
})

test('queue stops prolonged outages', async t => {
  const result = await queue(t, [408, 429, 502, 503, 503])
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.completions, [])
})

test('queue bounds a hung heartbeat', async t => {
  const result = await queue(t, ['hang'])
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.beats, [15_000])
  assert.deepEqual(result.completions, [])
})

test('queue stops on lease loss', async t => {
  const result = await queue(t, [409])
  assert.equal(result.stoppedAt, 15_000)
  assert.deepEqual(result.completions, [])
})

test('queue completes cancellation', async t => {
  const result = await queue(t, ['cancel'], { completionErrors: [new TypeError('offline')] })
  assert.equal(result.stoppedAt, 15_000)
  assert.deepEqual(result.completions, ['canceled', 'canceled'])
})

test('queue ignores wall clock skew', async t => {
  const result = await queue(t, ['slow', new DOMException('timeout', 'TimeoutError'), 500], { leaseMs: 45_000, wall: 3_600_000 })
  assert.equal(result.stoppedAt, 45_000)
  assert.deepEqual(result.completions, [])
})

test('queue retries the same completion', async t => {
  const result = await queue(t, [], {
    start: { kind: 'chat', payload: { prompt: 'hi' } },
    completionErrors: [503, 408, new TypeError('offline')],
  })
  assert.deepEqual(result.completions, ['done', 'done', 'done', 'done'])
  assert.deepEqual(result.posts, [0, 250, 1250, 4250])
  assert.deepEqual(result.errors, [])
  assert.equal(result.sessions, 1)
})

test('queue stops on completion conflict', async t => {
  const result = await queue(t, [], { start: { kind: 'chat', payload: { prompt: 'hi' } }, completionErrors: [409] })
  assert.deepEqual(result.completions, ['done'])
  assert.deepEqual(result.errors, [])
})

const slowStart = { kind: 'chat', payload: { prompt: 'hi' }, claimMs: 5_000, payloadMs: 41_000, leaseMs: 60_000 }

test('queue renews a slow start after a long poll', async t => {
  const result = await startup(t, slowStart)
  assert.deepEqual(result.completions, ['done'])
  assert.deepEqual(result.beats, [41_000])
  assert.deepEqual(result.prompts, ['hi'])
})

test('queue drops a slow start when renewal is refused', async t => {
  const result = await queue(t, [409], { start: slowStart })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, [])
  assert.deepEqual(result.beats, [41_000])
})

test('queue honors cancellation during startup renewal', async t => {
  const result = await queue(t, ['cancel'], { start: slowStart })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, ['canceled'])
})

test('queue keeps the startup timeout after a long poll', async t => {
  const result = await startup(t, { ...slowStart, payloadMs: 45_000 })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.beats, [])
  assert.deepEqual(result.completions, ['failed'])
})

test('queue drops a start that reaches lease expiry', async t => {
  const result = await startup(t, { ...slowStart, claimMs: 19_000 })
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.beats, [])
  assert.deepEqual(result.completions, [])
})

test('queue counts claim time', async t => {
  const result = await startup(t, { kind: 'chat', payload: { prompt: 'hi' }, claimMs: 5000, leaseMs: 4000 })
  assert.deepEqual(result.tokens, [])
  assert.equal(result.sessions, 0)
  assert.deepEqual(result.completions, [])
})

test('queue budgets the first heartbeat from claim send', async t => {
  const result = await queue(t, [503, 503, 503], { leaseMs: 50_000 })
  assert.equal(result.stoppedAt, 30_000)
  assert.deepEqual(result.beats, [15_000, 30_000])
  assert.deepEqual(result.completions, [])
})

test('queue aborts stalled heartbeat and completion before lease expiry', async t => {
  const sent: string[] = [], aborted: string[] = []
  const leaseMs = 24_000
  t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
    const operation = new URL(url).pathname.split('/').pop()!
    sent.push(operation)
    return { ok: true, text: () => new Promise<string>((resolve, reject) => {
      init.signal?.addEventListener('abort', () => {
        if (performance.now() < leaseMs) aborted.push(operation)
        reject(init.signal?.reason)
      })
      setTimeout(() => resolve('{}'), leaseMs - performance.now())
    }) }
  })
  // Five seconds claiming, then finish the session as the first heartbeat goes out.
  await queue(t, [], { leaseMs, stallRequests: true })
  assert.deepEqual(sent, ['heartbeat', 'complete'])
  assert.deepEqual(aborted, sent)
  assert.ok(performance.now() < leaseMs)
})

for (const refusals of [1, 3, 4]) {
  test(`chat retries the same response across ${refusals} refusals before completion`, async t => {
    const result = await startup(t, {
      kind: 'chat', responseErrors: Array(refusals).fill(503),
      details: { chat: { messageId: 'message' }, context: { messages: [{ role: 'user', content: 'Hi' }] } },
    })
    assert.deepEqual(result.activities, Array(Math.min(refusals + 1, 4)).fill({
      seq: 1, type: 'response', activityId: 'end', body: 'Ready.',
    }))
    assert.deepEqual(result.completions, refusals === 4 ? [] : ['done'])
  })
}

const chatDetails = { chat: { messageId: 'message' }, context: { messages: [{ role: 'user', content: 'Hi' }] } }

for (const errors of [3, 4]) {
  test(`a resumed chat clears its saved approval only after delivery (${errors} retries requested)`, async t => {
    const clear = t.mock.method(FlowRuntimeClient.prototype, 'deleteState', async () => {})
    const chat = { messageId: 'message', resume: { decisions: { c1: 'approved' } } }
    const result = await startup(t, { kind: 'chat', details: { chat }, responseErrors: Array(errors).fill(503) })
    assert.equal(result.activities.length, 4)
    assert.deepEqual(result.completions, errors === 4 ? [] : ['done'])
    assert.equal(clear.mock.callCount(), errors === 4 ? 0 : 1)
  })
}

test('a resumed chat uses the first run for tool keys', async t => {
  const chat = { messageId: 'agent_message_run_first', resume: { decisions: { c1: 'approved' } } }
  const result = await startup(t, { kind: 'chat', details: { chat } })
  assert.equal(result.optionsUsed?.runId, 'run_first')
  assert.deepEqual(result.completions, ['done'])
})

for (const legacy of [true, false]) {
  test(`a final settlement is confirmed only on older servers (legacy=${legacy})`, async t => {
    const posted: unknown[] = []
    t.mock.method(FlowRuntimeClient.prototype, 'activity', async (_: string, activity: unknown) => {
      posted.push(activity)
      return { settled: true }
    })
    const details = legacy ? chatDetails : { ...chatDetails, settled: false }
    const result = await startup(t, { kind: 'chat', details, stalledActivity: true })
    assert.deepEqual(posted, Array(legacy ? 2 : 1).fill({ seq: 1, type: 'response', activityId: 'end', body: 'Ready.' }))
    assert.deepEqual(result.completions, ['done'])
  })
}

test('chat completes after a refused delta and a saved response', async t => {
  const result = await startup(t, { kind: 'chat', details: chatDetails, earlyDelta: true, responseErrors: Array(4).fill(503) })
  assert.equal(result.activities.length, 5)
  assert.deepEqual(result.activities.at(-1), { seq: 2, type: 'response', activityId: 'end', body: 'Ready.' })
  assert.deepEqual(result.completions, ['done'])
})

for (const settled of [false, true]) {
  test(`recovered chat checks settlement before opening a session (${settled})`, async t => {
    const completions: string[] = []
    t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
      if (url.endsWith('/complete')) completions.push(JSON.parse(String(init.body)).status)
      return Response.json(url.endsWith('/token') ? { token: 'test' } : {})
    })
    const result = await startup(t, { kind: 'chat', attempts: 2, details: { ...chatDetails, settled } })
    assert.equal(result.sessions, settled ? 0 : 1)
    assert.deepEqual(completions, ['done'])
  })
}

for (const cancel of [false, true]) {
  test(`chat bounds unanswered activity requests and still reports after a cancel (cancel=${cancel})`, async t => {
    const requests: unknown[] = [], aborted: number[] = []
    t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
      assert.ok(url.endsWith('/activities'))
      requests.push(JSON.parse(String(init.body)))
      const sent = performance.now()
      if (cancel && requests.length > 1) return Response.json({})
      return { ok: true, text: () => new Promise<string>((resolve, reject) => {
        init.signal?.addEventListener('abort', () => {
          aborted.push(performance.now() - sent)
          reject(init.signal?.reason)
        })
        setTimeout(() => resolve('{}'), 12_000)
      }) }
    })
    const result = await queue(t, cancel ? ['cancel'] : [], { start: { kind: 'chat', details: chatDetails, stalledActivity: true } })
    assert.deepEqual(aborted, cancel ? [10_000] : [10_000, 10_000, 10_000, 10_000])
    assert.deepEqual(requests, Array(cancel ? 2 : 4).fill({ seq: 1, type: 'response', activityId: 'end', body: 'Ready.' }))
    // The answer was complete before the cancel and reached Flow.
    assert.deepEqual(result.completions, cancel ? ['done'] : [])
  })
}

for (const legacy of [true, false]) {
  test(`early settlement drains a queued chat answer only for a legacy server (legacy=${legacy})`, async t => {
    const posted: string[] = []
    t.mock.method(FlowRuntimeClient.prototype, 'activity', async (_: string, activity: { type: string }) => {
      posted.push(activity.type)
      return { settled: true }
    })
    const details = legacy ? chatDetails : { ...chatDetails, settled: false }
    const result = await startup(t, { kind: 'chat', details, thoughts: 1, stalledActivity: true })
    assert.deepEqual(posted, legacy ? ['thought', 'response'] : ['thought'])
    assert.deepEqual(result.completions, [legacy ? 'done' : 'canceled'])
  })
}

for (const kind of ['chat', 'loop']) {
  test(`${kind} uses one lease for the whole activity queue after ${kind === 'chat' ? 'cancel' : 'timeout'}`, async t => {
    const seqs: number[] = [], aborted: number[] = []
    t.mock.method(FlowRuntimeClient.prototype, 'activity', async (_: string, activity: { seq: number }, signal: AbortSignal) => {
      seqs.push(activity.seq)
      return new Promise((resolve, reject) => {
        const onAbort = () => {
          clearTimeout(timer)
          aborted.push(performance.now())
          reject(signal.reason)
        }
        const timer = setTimeout(() => {
          signal.removeEventListener('abort', onAbort)
          resolve({})
        }, 8_000)
        signal.addEventListener('abort', onAbort)
      })
    })
    const chat = kind === 'chat'
    const details = chat ? chatDetails : { context: chatDetails.context, loop: { maxTurns: 3, started: 0, timeoutMs: 6_000 } }
    const result = await queue(t, chat ? ['cancel', 'cancel', 'cancel'] : [], {
      start: { kind, details, leaseMs: 30_000, claimMs: 0, thoughts: 7, stalledActivity: true },
    })
    // The first heartbeat arrives on the 16s tick. Further renewals must not extend the drain.
    const deadline = (chat ? 16_000 : 6_000) + 30_000
    assert.deepEqual(result.posts, [deadline])
    assert.deepEqual(aborted, [deadline])
    assert.deepEqual(seqs, chat ? [1, 2, 3, 4, 5, 6] : [1, 2, 3, 4, 5])
    assert.deepEqual(result.completions, [chat ? 'canceled' : 'failed'])
  })
}

test('the drain deadline also ends a retry delay before another post', async t => {
  const sent: number[] = []
  t.mock.method(FlowRuntimeClient.prototype, 'activity', async () => {
    sent.push(performance.now())
    if (sent.length <= 3) {
      await new Promise(resolve => setTimeout(resolve, 8_000))
      return {}
    }
    if (sent.length === 4) await new Promise(resolve => setTimeout(resolve, 6_000))
    throw new RuntimeApiError(503, 'busy')
  })
  const details = { context: chatDetails.context, loop: { maxTurns: 3, started: 0, timeoutMs: 6_000 } }
  const result = await startup(t, { kind: 'loop', details, leaseMs: 30_000, claimMs: 0, thoughts: 3, stalledActivity: true })
  assert.deepEqual(result.posts, [36_000])
  t.mock.timers.tick(4_000)
  await new Promise<void>(resolve => setImmediate(resolve))
  assert.deepEqual(sent, [0, 8_000, 16_000, 24_000, 32_000, 34_000])
})
