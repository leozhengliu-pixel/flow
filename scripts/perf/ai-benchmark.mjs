import { once } from 'node:events'
import { createServer } from 'node:http'
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'

const relay = 'http://127.0.0.1:53518/v1'
const model = 'gpt-6.1-terra'
const callLimit = 5
const scenarios = ['agents', 'triage-intelligence', 'comment-actions', 'chat']
const maxPayloadBytes = 4 * 1024 ** 2

async function verifyRelay(key) {
  if (!key) return { ok: false, reason: 'relay-key-unavailable' }
  try {
    const response = await fetch(`${relay}/models`, {
      headers: { Authorization: `Bearer ${key}` }, redirect: 'error', signal: AbortSignal.timeout(10_000),
    })
    if (!response.ok) return { ok: false, reason: 'model-list-http-error', httpStatus: response.status }
    const verified = (await response.json()).data?.some(entry => entry.id === model)
    return verified ? { ok: true, verifiedModel: model } : { ok: false, reason: 'exact-model-id-absent' }
  } catch (error) {
    const code = ['ECONNREFUSED', 'ECONNRESET'].find(value => value === error.cause?.code)
    return { ok: false, reason: 'relay-unreachable', ...(code ? { code } : {}) }
  }
}

async function readEvents(stream, onEvent, forward = () => true) {
  const decoder = new TextDecoder()
  let pending = '', bytes = 0
  for await (const chunk of stream ?? []) {
    bytes += chunk.length
    if (bytes > maxPayloadBytes) throw new Error('response-limit')
    await forward(chunk)
    pending += decoder.decode(chunk, { stream: true })
    const lines = pending.split('\n')
    pending = lines.pop()
    for (const line of lines) {
      if (!line.startsWith('data: {')) continue
      let event
      try { event = JSON.parse(line.slice(6)) } catch { continue }
      onEvent(event)
    }
  }
}

function tokenUsage(value) {
  if (!value || !Number.isInteger(value.input_tokens) || !Number.isInteger(value.output_tokens)) return null
  return { input: value.input_tokens, output: value.output_tokens, total: value.input_tokens + value.output_tokens }
}

async function makeCallLimiter(key) {
  let phase = null
  const http = createServer(async (request, response) => {
    const current = phase
    if (request.method !== 'POST' || request.url !== '/v1/responses' || request.headers.authorization !== `Bearer ${key}`) {
      response.writeHead(404).end()
      return
    }
    if (!current || current.inFlight || current.calls.length >= callLimit || current.failed) {
      response.writeHead(429).end()
      return
    }
    current.inFlight = true
    let attempt
    const started = performance.now()
    try {
      const chunks = []
      let bytes = 0
      for await (const chunk of request) {
        bytes += chunk.length
        if (bytes > maxPayloadBytes) throw new Error('request-limit')
        chunks.push(chunk)
      }
      const body = Buffer.concat(chunks)
      const input = JSON.parse(body)
      if (input.model !== model || input.stream !== true) throw new Error('unexpected-model-or-response-mode')
      attempt = { httpStatus: null, headerMs: null, firstOutputMs: null, totalMs: null, usage: null }
      current.calls.push(attempt)
      const upstream = await fetch(`${relay}/responses`, {
        method: 'POST', body, redirect: 'error', signal: AbortSignal.timeout(55_000),
        headers: { Authorization: `Bearer ${key}`, 'Content-Type': 'application/json' },
      })
      attempt.httpStatus = upstream.status
      attempt.headerMs = Math.round(performance.now() - started)
      if (!upstream.ok || !upstream.headers.get('content-type')?.includes('text/event-stream')) {
        await upstream.body?.cancel()
        throw new Error('unexpected-upstream-response')
      }
      response.writeHead(upstream.status, { 'Content-Type': 'text/event-stream' })
      await readEvents(upstream.body, event => {
        if (event.type === 'response.output_text.delta' || event.type === 'response.function_call_arguments.delta') {
          attempt.firstOutputMs ??= Math.round(performance.now() - started)
        }
        attempt.usage ??= tokenUsage(event.response?.usage)
      }, async chunk => {
        if (!response.destroyed && !response.write(chunk)) await once(response, 'drain', { signal: AbortSignal.timeout(5000) })
      })
    } catch {
      current.failed = true
      if (!response.headersSent) response.writeHead(502)
    } finally {
      if (attempt) attempt.totalMs = Math.round(performance.now() - started)
      current.inFlight = false
      response.end()
    }
  })
  http.listen(0, '127.0.0.1')
  await once(http, 'listening')
  return {
    url: `http://127.0.0.1:${http.address().port}/v1`,
    setPhase(value) { phase = value },
    async close() {
      http.closeAllConnections()
      await new Promise(resolve => http.close(resolve))
    },
  }
}

async function appScenarios(base, limiter, phases) {
  const workspace = 'perf-ai'
  async function api(path, data, method = data ? 'POST' : 'GET', timeout = 65_000) {
    const response = await fetch(`${base}${path}`, {
      method, body: data === undefined ? undefined : JSON.stringify(data), redirect: 'error', signal: AbortSignal.timeout(timeout),
      headers: { 'Content-Type': 'application/json', 'X-Workspace-Key': workspace },
    })
    if (!response.ok) {
      await response.body?.cancel()
      throw new Error(`${method} ${path.replace(/\/[^/]+(?=\/(?:suggestions|comments|comment-actions|settings)$)/, '/{id}')} HTTP ${response.status}`)
    }
    return response
  }
  const json = async (...args) => (await api(...args)).json()
  await json('/api/workspaces', { name: 'AI Performance Fixture', urlKey: workspace, region: 'us', tutorial: false })
  const boot = await json('/api/bootstrap')
  const team = boot.teams[0]
  const backlog = boot.states.find(state => state.type === 'backlog')
  const unstarted = boot.states.find(state => state.type === 'unstarted')
  if (!team || !backlog || !unstarted) throw new Error('fixture unavailable')
  const preferences = await json('/api/workspace/preferences')
  await json('/api/workspace/preferences', { featureFlags: { ...preferences.featureFlags, 'ai-agent': true, 'triage-intelligence': true } }, 'PATCH')
  await json(`/api/teams/${team.id}/settings`, { triageEnabled: true }, 'PATCH')
  await json('/api/account/settings', { agentEnabled: true, suggestedActionsOnComments: true }, 'PATCH')
  const createIssue = (title, state) => json('/api/issues', { teamId: team.id, stateId: state.id, title, description: 'Synthetic fixture for a file import.' })
  await createIssue('File import progress stalls', unstarted)
  const prompt = 'Reply with only the word ready. Do not use any tools.'
  for (const scenario of scenarios) {
    const phase = { name: scenario, calls: [], samples: [], inFlight: false, failed: false }
    phases.push(phase)
    limiter.setPhase(phase)
    for (let rep = 1; rep <= callLimit && phase.calls.length < callLimit && !phase.failed; rep += 1) {
      let completed = false, firstOutputMs = null
      const callStart = phase.calls.length
      const started = performance.now()
      try {
        if (scenario === 'agents') {
          const session = await json('/api/agent/sessions', { message: prompt, location: 'toolbar' })
          completed = session.messages?.some(message => message.role === 'assistant' && message.content?.trim().toLowerCase() === 'ready') ?? false
        } else if (scenario === 'chat') {
          const response = await api('/api/agent/sessions/stream', { message: prompt, location: 'page' })
          let streamedText = '', failed = false
          await readEvents(response.body, event => {
            if (event.delta) {
              firstOutputMs ??= Math.round(performance.now() - started)
              streamedText += event.delta
            }
            if (event.type === 'error') failed = true
          })
          completed = !failed && streamedText.toLowerCase().includes('ready')
        } else {
          const triage = scenario === 'triage-intelligence'
          const issue = await createIssue(`File import freezes ${rep}`, triage ? backlog : unstarted)
          if (!triage) await json(`/api/issues/${issue.id}/comments`, { body: 'Please set this issue priority to urgent.' })
          const deadline = Date.now() + 60_000
          while (Date.now() < deadline && !phase.failed) {
            const value = await json(`/api/issues/${issue.id}/${triage ? 'suggestions' : 'comment-actions'}`, undefined, 'GET', 5000)
            completed = triage ? value.source === 'ai' && !value.pending : (value.actions ?? value).some?.(entry => entry.status === 'pending') === true
            if (completed || triage && value.source && !value.pending) break
            await sleep(500)
          }
        }
      } catch {
        // Provider replies and error bodies must never appear in artifacts.
      }
      const newCalls = phase.calls.length - callStart
      phase.samples.push({ rep, completed, firstOutputMs, totalMs: Math.round(performance.now() - started), calls: newCalls })
      if (!completed || phase.inFlight || newCalls === 0) break
    }
    limiter.setPhase(null)
    // Allow an outstanding background call to settle before enabling the next scenario.
    for (let n = 0; phase.inFlight && n < 120; n += 1) await sleep(500)
    if (phase.inFlight) break
  }
}

export async function runAIBenchmark({ getServer, scratch, runServer }) {
  const checkedAt = new Date().toISOString()
  const key = process.env.FLOW_AGENT_UPSTREAM_KEY
  const verification = await verifyRelay(key)
  const result = { checkedAt, relay, requestedModel: model, verification, callLimit, scenarios: [] }
  if (!verification.ok) {
    return { ...result, calls: 0, tokens: { input: 0, output: 0, total: 0, callsWithUsage: 0 }, scenarios: scenarios.map(name => ({ name, status: 'blocked', calls: [] })) }
  }
  const sandbox = mkdtempSync(join(scratch, 'ai-'))
  const limiter = await makeCallLimiter(key)
  const config = join(sandbox, 'config.yaml')
  const phases = []
  writeFileSync(config, 'server:\n  database:\n    driver: sqlite\n')
  try {
    const server = await getServer()
    await runServer(server, sandbox, {
      PATH: process.env.PATH,
      FLOW_DATABASE_DRIVER: 'sqlite', FLOW_DATABASE_PATH: join(sandbox, 'flow.db'),
      FLOW_CONFIG_FILE: config, FLOW_STORAGE_LOCAL_PATH: join(sandbox, 'uploads'),
      FLOW_AUTH_DISABLED: 'true', FLOW_LOG_LEVEL: 'warn', GOMAXPROCS: '2', GOFLAGS: '-p=1',
      FLOW_AGENT_ENABLED: 'true', FLOW_AGENT_PROTOCOL: 'openai-responses', FLOW_AGENT_BASE_URL: limiter.url,
      FLOW_AGENT_API_KEY: key, FLOW_AGENT_MODEL: model, FLOW_AGENT_TOOLS_ENABLED: 'false', FLOW_AGENT_WRITE_TOOLS: 'false',
      FLOW_AGENT_MAX_OUTPUT_TOKENS: '1024',
    }, base => appScenarios(base, limiter, phases))
  } catch {
    result.failure = 'isolated-server-or-fixture-failed'
  } finally {
    limiter.setPhase(null)
    await limiter.close()
    rmSync(sandbox, { recursive: true, force: true })
  }
  result.scenarios = scenarios.map(name => {
    const phase = phases.find(row => row.name === name)
    if (!phase) return { name, status: 'unavailable', calls: [] }
    const { calls, samples, failed } = phase
    const complete = calls.length === callLimit && !failed && samples.every(item => item.completed)
    return { name, calls, samples, status: complete ? 'ok' : 'partial' }
  })
  const calls = result.scenarios.flatMap(item => item.calls)
  const counted = calls.map(call => call.usage).filter(Boolean)
  result.calls = calls.length
  result.tokens = { callsWithUsage: counted.length, ...Object.fromEntries(['input', 'output', 'total'].map(name => [name, counted.reduce((sum, usage) => sum + usage[name], 0)])) }
  return result
}
