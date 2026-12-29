/**
 * Chat replies on the worker (src/chat-run.ts): the conversation Flow serves with a chat run, the activities the
 * worker posts for the reply, and a chat run's suspend and resume with per-call decisions. Run: npm test
 */
import assert from 'node:assert/strict'
import { createHash } from 'node:crypto'
import { mkdtempSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { setTracingDisabled, tool } from '@openai/agents'
import { ScriptedModel, assistantMessage, functionCall } from '@openai/agents/testing'
import { ChatActivityPoster, chatConversation, type ChatActivity } from '../src/chat-run.js'
import type { WorkerConfig } from '../src/config.js'
import type { FlowRunContext, TurnCall } from '../src/context.js'
import { flowMcpServer, idempotencyKey } from '../src/flow-mcp.js'
import type { GuardRequest, GuardResponse } from '../src/run-guard.js'
import { RuntimeApiError } from '../src/runtime-client.js'
import { MemorySession, type SuspendedStore } from '../src/session-store.js'
import { FlowAgentWorker } from '../src/worker.js'

setTracingDisabled(true)

function config(): WorkerConfig {
  return { protocol: 'openai-chat', model: 'scripted', apiKey: 'test', contextWindow: 200_000, flowUrl: 'http://flow.invalid', flowToken: 'unused', stateDir: mkdtempSync(join(tmpdir(), 'chat-run-')), maxTurns: 10 }
}

test('the run conversation becomes SDK items, the last user message the request', () => {
  const { history, request } = chatConversation([
    { role: 'user', content: 'List the backlog' },
    { role: 'assistant', content: 'Looking.', toolCalls: [{ id: 'c1', name: 'list_issues', arguments: '{"limit":5}' }] },
    { role: 'tool', content: '{"items":[]}', toolCallId: 'c1' },
    { role: 'tool', content: 'orphan', toolCallId: 'nope' },
    { role: 'assistant', content: 'The backlog is empty.' },
    { role: 'user', content: 'Thanks, and DEV-2?' },
  ])
  assert.equal(request, 'Thanks, and DEV-2?')
  assert.deepEqual(history.map(item => ('type' in item && item.type !== 'message' ? item.type : (item as { role: string }).role)), ['user', 'assistant', 'function_call', 'function_call_result', 'assistant'])
  assert.deepEqual(history[3], { type: 'function_call_result', callId: 'c1', name: 'list_issues', status: 'completed', output: { type: 'text', text: '{"items":[]}' } })
})

test('images sent with a message become image inputs; the last message is run as an item', () => {
  const image = { name: 'screen.png', mediaType: 'image/png', data: 'iVBORw0K' }
  const { history, request, input } = chatConversation([
    { role: 'user', content: 'Earlier screenshot', images: [image] },
    { role: 'assistant', content: 'Seen.' },
    { role: 'user', content: 'What is wrong here?\n\nAttached image screen.png (shown below).', images: [image] },
  ])
  assert.equal(request, 'What is wrong here?\n\nAttached image screen.png (shown below).')
  const parts = [{ type: 'input_text', text: 'Earlier screenshot' }, { type: 'input_image', image: 'data:image/png;base64,iVBORw0K' }]
  assert.deepEqual(history[0], { role: 'user', content: parts })
  assert.deepEqual(input, [{ role: 'user', content: [{ type: 'input_text', text: request }, { type: 'input_image', image: 'data:image/png;base64,iVBORw0K' }] }])
  assert.equal(chatConversation([{ role: 'user', content: 'Plain' }]).input, undefined)
})

test('the poster coalesces text, keeps order, and ends a stopped run as stopped', async () => {
  const posted: ChatActivity[] = []
  let settled = 0
  const poster = new ChatActivityPoster(async activity => {
    posted.push(activity)
    return { settled: activity.type === 'thought' }
  }, { intervalMs: 1_000, onSettled: () => settled++ })
  poster.push({ type: 'thought', at: 0, body: 'Working…', ephemeral: false })
  poster.push({ type: 'thought', at: 0, body: 'reasoning', ephemeral: true })
  poster.push({ type: 'text.delta', at: 0, delta: 'Let me ', ephemeral: true })
  poster.push({ type: 'text.delta', at: 0, delta: 'look.', ephemeral: true })
  poster.push({ type: 'action', at: 0, activityId: 'c1', action: 'list_issues', parameter: { limit: 5 } })
  poster.push({ type: 'action.result', at: 0, activityId: 'c1', action: 'list_issues', result: '{}', isError: false, change: { runId: 'r', seq: 1 } })
  poster.push({ type: 'connector.elicitation', at: 0, elicitation: {} as never })
  poster.push({ type: 'question.delta', at: 0, activityId: 'ask', body: 'Which', status: 'running', ephemeral: true })
  poster.push({ type: 'question.delta', at: 0, activityId: 'ask', body: 'Which team?', status: 'running', ephemeral: true })
  poster.push({ type: 'response', at: 0, body: 'Stopped.', usage: {} as never, canceled: true })
  await poster.drain()
  assert.deepEqual(posted, [
    { seq: 1, type: 'thought', body: 'Working…' },
    { seq: 2, type: 'text.delta', body: 'Let me look.' },
    { seq: 3, type: 'action', activityId: 'c1:call', callId: 'c1', content: { action: 'list_issues', parameter: { limit: 5 } } },
    { seq: 4, type: 'action.result', activityId: 'c1:result', callId: 'c1', content: { action: 'list_issues', parameter: { limit: 5 }, result: '{}' }, isError: false, change: { runId: 'r', seq: 1 } },
    { seq: 5, type: 'question.delta', callId: 'ask', body: 'Which team?' },
    { seq: 6, type: 'error', activityId: 'end', body: 'Generation stopped' },
  ])
  assert.equal(settled, 1, 'a reply settled on Flow before the run ended stops the run once')
})

test('a post that fails in transit or with a server error is sent again with its number; a refusal is not', async () => {
  const attempts: ChatActivity[] = []
  const errors: unknown[] = []
  const failures = new Map<number, unknown[]>([
    [1, [new TypeError('fetch failed'), new RuntimeApiError(503, 'unavailable')]],
    [2, [new RuntimeApiError(409, 'This worker does not hold the run')]],
  ])
  const poster = new ChatActivityPoster(async activity => {
    attempts.push(activity)
    const failure = failures.get(activity.seq!)?.shift()
    if (failure) throw failure
    return {}
  }, { retryDelaysMs: [1, 1, 1], onError: error => errors.push(error) })
  poster.push({ type: 'action', at: 0, activityId: 'c1', action: 'list_issues', parameter: {} })
  poster.push({ type: 'action.result', at: 0, activityId: 'c1', action: 'list_issues', result: '{}', isError: false })
  poster.push({ type: 'response', at: 0, body: 'Done.', usage: {} as never })
  await poster.drain()
  assert.deepEqual(attempts.map(activity => `${activity.seq}:${activity.type}`), ['1:action', '1:action', '1:action', '2:action.result', '3:response'])
  assert.equal(errors.length, 1, 'the refused post is reported, and the next one still goes out')
  assert.equal((errors[0] as RuntimeApiError).status, 409)
})

test('chat keeps the result after four unavailable receipt reads', async () => {
  const ref = { runId: 'run', seq: 1 }
  for (const receipt of [{ change: ref }, { changes: [ref] }]) {
    const attempts: ChatActivity[] = []
    const errors: unknown[] = []
    const poster = new ChatActivityPoster(async activity => {
      attempts.push(activity)
      if (activity.change || activity.changes) throw new RuntimeApiError(503, 'unavailable')
      return {}
    }, { retryDelaysMs: [1, 1, 1], onError: error => errors.push(error) })
    poster.push({ type: 'action.result', at: 0, activityId: 'c1', action: 'delete_issue', result: 'Done', isError: false, ...receipt })
    await poster.drain()
    const result = { seq: 1, type: 'action.result', activityId: 'c1:result', callId: 'c1', content: { action: 'delete_issue', result: 'Done' }, isError: false }
    assert.deepEqual(attempts, [...Array(4).fill({ ...result, ...receipt }), result])
    assert.deepEqual(errors, [])
  }
})

for (const stopRetry of [false, true]) {
  test(`a dropped model stream retries within its turn (stop at retry=${stopRetry})`, async () => {
    async function* dropped() {
      yield { type: 'output_text_delta' as const, delta: 'Partial' }
      throw new Error('ECONNRESET')
    }
    const model = new ScriptedModel([
      { type: 'stream', events: dropped() },
      [assistantMessage('Recovered.')],
      [assistantMessage('Next.')],
    ])
    const session = new FlowAgentWorker(config(), { model }).session({
      sessionId: 'drop', systemPrompt: 'test', mcpServers: [], history: new MemorySession('drop'),
    })
    let retries = 0
    const first = await session.send('First', activity => {
      if (activity.type === 'thought' && activity.body.includes('retrying')) {
        retries++
        if (stopRetry) session.stop()
      }
    })
    assert.equal(retries, 1)
    assert.equal(first.status, stopRetry ? 'canceled' : 'response')
    assert.equal(model.calls.length, stopRetry ? 1 : 2)
    if (!stopRetry) assert.equal(first.body, 'Recovered.')
    session.stop()
    const next = await session.send('Second')
    assert.equal(next.status, 'response')
    assert.equal(next.body, stopRetry ? 'Recovered.' : 'Next.')
    await session.close()
  })
}

test('Stop while saving an approval ends the turn without posting a question', async () => {
  const held = tool<any>({ name: 'external_tag', description: 'Tag', strict: false, needsApproval: true,
    parameters: { type: 'object', properties: {}, additionalProperties: true },
    execute: async () => { throw new Error('unexpected dispatch') },
  })
  const model = new ScriptedModel([[functionCall('external_tag', {}, { callId: 'first' })]])
  let cleared = false
  const session = new FlowAgentWorker(config(), { model }).session({
    sessionId: 'saving', systemPrompt: 'test', tools: [held], mcpServers: [], history: new MemorySession('saving'),
    suspended: { save: async () => session.stop(), load: async () => undefined, clear: async () => { cleared = true } },
  })
  const posts: ChatActivity[] = []
  const poster = new ChatActivityPoster(async post => { posts.push(post); return {} })
  const outcome = await session.send('Tag', activity => poster.push(activity))
  await poster.drain()
  assert.equal(outcome.status, 'canceled')
  assert.equal(cleared, true)
  assert.equal(posts.some(post => post.type === 'elicitation'), false)
  assert.equal(posts.at(-1)?.body, 'Generation stopped')
})

test('Stop while checking the turn limit keeps the reply canceled', async () => {
  const read = tool<any>({ name: 'list_issues', description: 'List', strict: false,
    parameters: { type: 'object', properties: {}, additionalProperties: true },
    execute: async () => 'Results',
  })
  const model = new ScriptedModel([[functionCall('list_issues', {}, { callId: 'read' })]])
  const session = new FlowAgentWorker(config(), { model }).session({
    sessionId: 'limit', systemPrompt: 'test', tools: [read], maxTurns: 1, mcpServers: [], history: new MemorySession('limit'),
    guard: async request => {
      if (request.op === 'finish' && request.phase === 'turnLimit') session.stop()
      return { enabled: true, codingDue: false, decisionRound: -1, reply: 'Limit reached.' }
    },
  })
  const outcome = await session.send('List issues')
  assert.equal(outcome.status, 'canceled')
})

for (const stage of ['history', 'start', 'tool']) {
  test(`Stop during ${stage} prevents the next approved call and keeps returned changes`, async () => {
    const model = new ScriptedModel([[assistantMessage('Done.')]])
    const change = { runId: 'run', seq: 1 }
    let calls = 0
    const server = Object.assign(flowMcpServer('http://flow.invalid', 'unused'), {
      connect: async () => {},
      close: async () => {},
      listTools: async () => [],
      callToolResult: async () => {
        calls++
        if (stage === 'tool') session.stop()
        return { content: [{ type: 'text', text: 'saved' }], structuredContent: { change } }
      },
    })
    const session = new FlowAgentWorker(config(), { model }).session({
      sessionId: 'stop', systemPrompt: 'test', chat: true, history: new MemorySession('stop'), mcpServers: [server],
      heldCalls: ['first', 'second'].map(id => ({ id, name: 'save_issue', approved: true, arguments: '{}' })),
      guard: async request => {
        if (stage === 'start' && request.op === 'start') session.stop()
        return { enabled: false, codingDue: false, decisionRound: -1 }
      },
    })
    const posts: ChatActivity[] = []
    const poster = new ChatActivityPoster(async post => { posts.push(post); return {} })
    const pending = session.send('Approved', activity => poster.push(activity))
    if (stage === 'history') session.stop()
    const outcome = await pending
    await poster.drain()
    assert.equal(calls, stage === 'tool' ? 1 : 0)
    assert.equal(model.calls.length, 0)
    assert.equal(outcome.status, 'canceled')
    assert.deepEqual(posts.filter(p => p.type === 'action.result').map(p => p.change), stage === 'tool' ? [change] : [])
    assert.equal(posts.at(-1)?.body, 'Generation stopped')
  })
}

test('chat posts one result with every change for live and replayed batches', async () => {
  const name = 'delete_issue'
  const refs = [1, 2, 3, 4, 5].map(seq => ({ runId: 'r', seq }))
  const receipts = [{ changes: refs.slice(0, 2) }, { changes: refs.slice(2, 4) }, { change: refs[4] }]
  let calls = 0
  const server = Object.assign(flowMcpServer('http://flow.invalid', 'unused'), {
    connect: async () => {},
    close: async () => {},
    listTools: async () => [{ name, inputSchema: { type: 'object', properties: { ids: { type: 'array', items: { type: 'string' } } } } }],
    callToolResult: async () => ({ content: [{ type: 'text', text: 'done' }], structuredContent: receipts[calls++] }),
  })
  const model = new ScriptedModel([
    [functionCall(name, { ids: ['c', 'd'] }, { callId: 'live' })],
    [functionCall(name, { ids: ['e'] }, { callId: 'one' })],
    [assistantMessage('Done.')],
  ])
  const heldCalls = [{ id: 'held', name, approved: true, arguments: '{"ids":["a","b"]}' }]
  const session = new FlowAgentWorker(config(), { model }).session({
    sessionId: 'batch', systemPrompt: 'test', history: new MemorySession('batch'), mcpServers: [server], allTools: true, heldCalls,
  })
  const posts: ChatActivity[] = []
  const poster = new ChatActivityPoster(async post => { posts.push(post); return {} })
  const outcome = await session.send('Delete the issues', activity => poster.push(activity))
  await poster.drain()
  assert.equal(outcome.status, 'response')
  assert.equal(calls, 3)
  const results = posts.filter(post => post.type === 'action.result')
  assert.deepEqual(results.map(post => post.callId), ['held', 'live', 'one'])
  assert.deepEqual(results.map(post => Object.fromEntries(Object.entries(post).filter(([key]) => key === 'change' || key === 'changes'))), receipts)
})

test('a chat run starts from the conversation, suspends held calls in Flow and resumes with per-call decisions', async () => {
  const ran: string[] = []
  const held = (name: string) => tool<any>({ name, description: name, strict: false, needsApproval: true, parameters: { type: 'object', properties: {}, additionalProperties: true }, execute: async () => {
    ran.push(name)
    return `${name} done`
  } })
  const model = new ScriptedModel([
    [functionCall('external_deploy', {}, { callId: 'd' }), functionCall('external_tag', {}, { callId: 't' })],
    [assistantMessage('Deployed; the tag was skipped.')],
  ])
  const worker = new FlowAgentWorker(config(), { model })
  let saved: { state: string } & Record<string, unknown> | undefined
  const suspended: SuspendedStore = {
    save: async (state, meta) => { saved = { ...meta, state } },
    load: async () => saved,
    clear: async () => { saved = undefined },
  }
  const { history, request } = chatConversation([{ role: 'user', content: 'Earlier question' }, { role: 'assistant', content: 'Earlier answer.' }, { role: 'user', content: 'Deploy and tag' }])
  const options = { sessionId: 'chat-1', systemPrompt: 'You are Flow Agent.', tools: [held('external_deploy'), held('external_tag')], mcpServers: [], suspended }
  const first = await worker.session({ ...options, history: new MemorySession('chat-1', history) }).send(request)
  assert.equal(first.status, 'awaiting')
  assert.equal(first.elicitation?.kind, 'approval')
  assert.deepEqual(first.elicitation?.kind === 'approval' ? first.elicitation.calls?.map(call => call.callId) : [], ['d', 't'])
  assert.ok(saved?.state, 'the suspended run is kept in the given store')
  const input = JSON.stringify(model.calls[0]!.request.input)
  assert.ok(input.includes('Earlier answer.') && input.includes('Deploy and tag'), 'the model reads the conversation Flow rendered')
  assert.deepEqual(ran, [])

  // Another session object (another worker) resumes it with the person's decisions.
  const second = await worker.session({ ...options, history: new MemorySession('chat-1') }).resumeWith({ d: 'approved', t: 'rejected' })
  assert.equal(second.status, 'response')
  assert.equal(second.body, 'Deployed; the tag was skipped.')
  assert.deepEqual(ran, ['external_deploy'], 'only the approved call ran')
  assert.equal(saved, undefined, 'the resumed state is cleared')
})

test('a retry resumes the same approval after worker loss', async () => {
  const ran: string[] = []
  const held = tool<any>({ name: 'external_tag', description: 'Tag', strict: false, needsApproval: true,
    parameters: { type: 'object', properties: {}, additionalProperties: true },
    execute: async () => { ran.push('tag'); return 'Tagged.' },
  })
  const model = new ScriptedModel([
    [functionCall('external_tag', {}, { callId: 'first' })],
    [functionCall('external_tag', {}, { callId: 'next' })],
    [assistantMessage('Tagged once.')],
  ])
  const worker = new FlowAgentWorker(config(), { model })
  const sessionId = 'retry'
  const session = () => worker.session({ sessionId, systemPrompt: 'test', tools: [held], mcpServers: [], history: new MemorySession(sessionId) })
  const saved = () => worker.store.loadSuspended(sessionId)?.state
  assert.equal((await session().send('Tag it')).status, 'awaiting')
  const original = saved()
  assert.ok(original)
  const decisions = { first: 'rejected' }
  // The worker stops at the first activity, before a tool or model call.
  await assert.rejects(session().resumeWith(decisions, () => { throw new Error('worker lost') }), /worker lost/)
  assert.equal(saved(), original)
  assert.equal((await session().resumeWith(decisions)).status, 'awaiting')
  assert.ok(saved() && saved() !== original)
  assert.deepEqual(ran, [])
  assert.equal((await session().resumeWith({ next: 'approved' })).status, 'response')
  assert.deepEqual(ran, ['tag'])
  assert.equal(saved(), undefined)
})

test('a spent tool budget withholds every tool from the last turn', async () => {
  const requests: GuardRequest[] = []
  const api = async (request: GuardRequest): Promise<GuardResponse> => {
    requests.push(request)
    const view = { enabled: true, codingDue: false, decisionRound: -1 }
    if (request.op === 'turn' && request.round >= 1) return { ...view, withhold: true, nudge: '\n\n[Flow] stop now' }
    if (request.op === 'finish') return { ...view, reply: request.text }
    return view
  }
  const lookup = tool<any>({ name: 'get_issue', description: 'Get an issue', strict: false, parameters: { type: 'object', properties: {}, additionalProperties: true }, execute: async () => '{"identifier":"DEV-1"}' })
  const model = new ScriptedModel([[functionCall('get_issue', {}, { callId: 'g' })], [assistantMessage('DEV-1 is open.')]])
  const worker = new FlowAgentWorker(config(), { model })
  const outcome = await worker.session({ sessionId: 'chat-budget', systemPrompt: 'test', guard: api, tools: [lookup], mcpServers: [], history: new MemorySession('chat-budget') }).send('Look at DEV-1')
  assert.equal(outcome.body, 'DEV-1 is open.')
  assert.ok((model.calls[0]!.request.tools ?? []).length > 0, 'the first turn has tools')
  assert.deepEqual(model.calls[1]!.request.tools ?? [], [], 'the last turn has none')
  assert.ok(JSON.stringify(model.calls[1]!.request.input).includes('[Flow] stop now'), 'the last turn reads the nudge')
})

test('a message with images runs as an image input', async () => {
  const model = new ScriptedModel([[assistantMessage('The header overlaps.')]])
  const worker = new FlowAgentWorker(config(), { model })
  const { history, request, input } = chatConversation([{ role: 'user', content: 'What is wrong here?', images: [{ name: 's.png', mediaType: 'image/png', data: 'iVBORw0K' }] }])
  const outcome = await worker.session({ sessionId: 'chat-image', systemPrompt: 'test', mcpServers: [], history: new MemorySession('chat-image', history) }).send(request, () => {}, input)
  assert.equal(outcome.body, 'The header overlaps.')
  const sent = JSON.stringify(model.calls[0]!.request.input)
  assert.ok(sent.includes('input_image') && sent.includes('data:image/png;base64,iVBORw0K') && sent.includes('What is wrong here?'), sent)
})

test('reads with a reused provider ID keep both result cards and their argument-specific keys', async () => {
  const name = 'get_issue'
  const keys: unknown[] = []
  const server = Object.assign(flowMcpServer('http://flow.invalid', 'unused', { name: 'chat-reads', runId: 'run' }), {
    connect: async () => {}, close: async () => {},
    listTools: async () => [{ name, inputSchema: { type: 'object', properties: { id: { type: 'string' } } } }],
    callToolResult: async (_name: string, args: unknown, meta?: Record<string, unknown>) => {
      keys.push(meta?.['flow/idempotency-key'])
      return { content: [{ type: 'text', text: JSON.stringify(args) }] }
    },
  })
  const inputs = [{ id: 'first' }, { id: 'second' }]
  const model = new ScriptedModel([...inputs.map(args => [functionCall(name, args, { callId: 'same' })]), [assistantMessage('Done.')]])
  const session = new FlowAgentWorker(config(), { model }).session({
    sessionId: 'reads', chat: true, runId: 'run', systemPrompt: 'test', allTools: true,
    history: new MemorySession('reads'), mcpServers: [server],
  })
  const posts: ChatActivity[] = []
  const poster = new ChatActivityPoster(async post => { posts.push(post); return {} })
  const outcome = await session.send('Read both issues', activity => poster.push(activity))
  await poster.drain()
  assert.equal(outcome.status, 'response', outcome.body)
  const results = posts.filter(post => post.type === 'action.result')
  assert.equal(results.length, 2)
  assert.equal(results[0]!.callId, 'same')
  assert.notEqual(results[1]!.callId, 'same')
  assert.deepEqual(results.map(post => post.content?.parameter), inputs)
  assert.deepEqual(keys, inputs.map(args => idempotencyKey('run', 'same', name, args)))
})

test('a new call after approval reaches the tool once per replay with the same new key', async () => {
  const name = 'save_comment'
  const comment = () => functionCall(name, {}, { callId: 'call_0' })
  const held = tool<any>({ name: 'external_ask', description: 'Ask', strict: false, needsApproval: true,
    parameters: { type: 'object', properties: {} }, execute: async () => 'Done',
  })
  let saved: { state: string } | undefined
  const suspended: SuspendedStore = {
    save: async (state, meta) => { saved = { ...meta, state } },
    load: async () => saved,
    clear: async () => {}, // Replay the saved approval after a lost completion.
  }
  const keys: unknown[] = []
  const session = (model: ScriptedModel) => {
    const server = Object.assign(flowMcpServer('http://flow.invalid', 'unused', { name: 'chat-occurrences', runId: 'run_first' }), {
      connect: async () => {}, close: async () => {},
      listTools: async () => [{ name, inputSchema: { type: 'object', properties: {} } }],
      callToolResult: async (_name: string, _args: unknown, meta?: Record<string, unknown>) => {
        keys.push(meta?.['flow/idempotency-key'])
        return { content: [{ type: 'text', text: 'Done' }] }
      },
    })
    return new FlowAgentWorker(config(), { model }).session({
      sessionId: 'chat', chat: true, runId: 'run_first', systemPrompt: 'test', tools: [held], allTools: true,
      history: new MemorySession('chat'), mcpServers: [server], suspended,
    })
  }
  const first = session(new ScriptedModel([[comment()], [functionCall('external_ask', {}, { callId: 'ask' })]]))
  assert.equal((await first.send('Go')).status, 'awaiting')
  for (let i = 0; i < 2; i++) {
    const resumed = session(new ScriptedModel([[comment()], [assistantMessage('Done.')]]))
    assert.equal((await resumed.resumeWith({ ask: 'approved' })).status, 'response')
  }
  assert.match(String(keys[0]), /^run_first:call_0:[0-9a-f]{16}$/)
  assert.deepEqual(keys, [keys[0], keys[0] + ':1', keys[0] + ':1'])
})

// Resolver used by c8b45854a.
function canonicalJson(value: unknown): string {
  if (Array.isArray(value)) return `[${value.map(canonicalJson).join(',')}]`
  if (value && typeof value === 'object') {
    return `{${Object.keys(value).sort().map(key => `${JSON.stringify(key)}:${canonicalJson((value as Record<string, unknown>)[key])}`).join(',')}}`
  }
  return JSON.stringify(value) ?? 'null'
}

function parsedArguments(raw: string) {
  try {
    return JSON.parse(raw || '{}')
  } catch {
    return raw
  }
}

const claimedCalls = new WeakMap<FlowRunContext, Set<TurnCall>>()
function turnCall(context: FlowRunContext, tool: string, args: unknown): TurnCall | undefined {
  const wanted = canonicalJson(args ?? {})
  let claimed = claimedCalls.get(context)
  if (!claimed) claimedCalls.set(context, (claimed = new Set()))
  for (const turn of [...(context.turns ?? [])].reverse()) {
    const call = turn.find(call => call.name === tool && !claimed.has(call) && canonicalJson(parsedArguments(call.arguments)) === wanted)
    if (call) {
      claimed.add(call)
      return call
    }
  }
  return undefined
}

test('an approved repeat keeps its key across worker versions', async () => {
  const name = 'external_deploy'
  const repeat = () => functionCall(name, {}, { callId: 'call_0' })
  let numberedNextId = ''
  let saved: { state: string } | undefined
  const suspended: SuspendedStore = {
    save: async (state, meta) => { saved = { ...meta, state } },
    load: async () => saved,
    clear: async () => {},
  }
  const keys: unknown[] = []
  const session = (model: ScriptedModel, version: 'current' | 'numbered' | 'original' = 'current') => {
    const server = Object.assign(flowMcpServer('http://flow.invalid', 'unused', { name: 'repeat', runId: 'run' }), {
      connect: async () => {}, close: async () => {},
      listTools: async () => [{ name, inputSchema: { type: 'object', properties: {} }, _meta: { 'flow/approval': 'always' } }],
      callToolResult: async (_name: string, _args: unknown, meta?: Record<string, unknown>) => {
        keys.push(meta?.['flow/idempotency-key'])
        return { content: [{ type: 'text', text: 'Done' }] }
      },
    })
    if (version !== 'current') server.toolMetaResolver = ({ runContext, toolName, arguments: args }) => {
      const context = runContext.context as FlowRunContext
      const call = turnCall(context, toolName, args)
      if (!call) return undefined
      const earlier = context.turns.flat()
      if (version === 'numbered') {
        // The numbered worker counts saved IDs only, then rewrites the next call for the SDK.
        const occurrence = earlier.filter(item => item.callId === 'call_0' && item.name === name && item.arguments === '{}').length
        const next = idempotencyKey('', 'call_0', name, {}, occurrence)
        numberedNextId = 'call_' + createHash('sha256').update(next).digest('hex').slice(0, 32)
      }
      const count = earlier.slice(0, earlier.indexOf(call)).filter(item => item.callId === call.callId && item.name === call.name && item.arguments === call.arguments).length
      const key = version === 'numbered' ? idempotencyKey('run', call.callId, toolName, args, count) : idempotencyKey('run', call.callId, toolName, args)
      return { 'flow/approved': true, 'flow/idempotency-key': key }
    }
    return new FlowAgentWorker(config(), { model }).session({
      sessionId: 'chat', chat: version !== 'original', runId: 'run', systemPrompt: 'test', allTools: true,
      history: new MemorySession('chat'), mcpServers: [server], suspended,
    })
  }
  const first = await session(new ScriptedModel([[repeat()]]), 'original').send('Deploy three times')
  assert.equal(first.status, 'awaiting')
  const second = await session(new ScriptedModel([[repeat()]])).resumeWith({ call_0: 'approved' })
  assert.equal(second.status, 'awaiting')
  assert.ok(second.elicitation?.kind === 'approval')
  const id = second.elicitation.callIds[0]!
  assert.notEqual(id, 'call_0')
  const resume = async (version: 'current' | 'numbered' | 'original', callId = id) => {
    const run = session(new ScriptedModel([[assistantMessage('Done.')]]), version)
    assert.equal((await run.resumeWith({ [callId]: 'approved' })).status, 'response')
  }
  await resume('original')
  await resume('numbered')
  await resume('current')
  assert.equal(keys[0], idempotencyKey('run', 'call_0', name, {}))
  assert.deepEqual(keys.slice(1), Array(3).fill(idempotencyKey('run', id, name, {})))

  assert.ok(saved)
  const secondApproval = saved
  assert.ok(numberedNextId)
  const oldId = numberedNextId
  const next = functionCall(name, {}, { callId: oldId })
  const third = await session(new ScriptedModel([[next], [assistantMessage('Done.')]]), 'numbered').resumeWith({ [id]: 'approved' })
  assert.equal(third.status, 'awaiting')
  assert.ok(third.elicitation?.kind === 'approval')
  assert.deepEqual(third.elicitation.callIds, [oldId])
  assert.notEqual(oldId, id)
  assert.equal(keys[4], keys[1])

  // The previous numbered worker saved provider IDs in turns and the SDK ID in the interruption.
  saved = secondApproval
  saved.state = JSON.stringify(JSON.parse(saved.state.replaceAll(id, oldId)), (key, value) => key === 'turns'
    ? value.map((turn: TurnCall[]) => turn.map(() => ({ name, callId: 'call_0', arguments: '{}' }))) : value)
  await resume('numbered', oldId)
  await resume('current', oldId)
  assert.deepEqual(keys.slice(5), [keys[0] + ':1', keys[0] + ':1'])
})
