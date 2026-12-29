/**
 * The worker process loop on Flow's run queue (design doc §8.1, §10): claim runs for free slots (long poll),
 * mint a run token, run the session, watch for stops (one long poll per worker; a stop arrives within ~50 ms),
 * heartbeat every 15 s (its `cancel` answer is the fallback), finish the run.
 * A crashed worker simply stops heartbeating; Flow's reconciler requeues the run (nothing written) or marks it
 * interrupted (something written), and another worker picks it up.
 *
 *   FLOW_WORKER_SECRET_FILE=… FLOW_WORKER_ID=w1 FLOW_WORKER_SLOTS=8 npx tsx src/queue-worker.ts
 *
 * A chat run (payload `chat`, queued by Flow for a chat message when FLOW_AGENT_RUNTIME=worker) runs from the
 * conversation Flow serves with the run and writes its reply on Flow (chat-run.ts); a run suspended on held calls
 * keeps its state in Flow and is continued by a resume run. Other runs (spike payload { prompt, systemPrompt? })
 * keep their history in the worker's session store, keyed by the run's session id.
 */
import { formatActivity, type FlowActivity } from './activities.js'
import { ChatActivityPoster, chatConversation, chatPostRetryDelaysMs, retryablePostError } from './chat-run.js'
import { ThreadActivityPoster } from './thread-run.js'
import { toolGroups } from './tool-groups.js'
import { loadConfig, secret } from './config.js'
import { flowSystemPrompt } from './prompt.js'
import { CancelWatcher, FlowRuntimeClient, RuntimeApiError, type AgentRun, type RunStatus } from './runtime-client.js'
import { MemorySession, type SuspendedStore } from './session-store.js'
import { FlowAgentWorker, type FlowAgentSession, type TurnStatus } from './worker.js'

const config = loadConfig({ flowToken: 'unused: each run mints its own token' })
const slots = Number(process.env.FLOW_WORKER_SLOTS ?? 8)
const workerId = process.env.FLOW_WORKER_ID ?? `worker-${process.pid}`
const workerSecret = secret('FLOW_WORKER_SECRET')
const clientFor = (attempt?: number) => new FlowRuntimeClient(config.flowUrl, workerSecret, workerId, config.protocol, attempt)
const client = clientFor()
const worker = new FlowAgentWorker(config)
const active = new Map<string, Promise<void>>()
const sessions = new Map<string, Pick<FlowAgentSession, 'stop'>>()
const log = (line: string) => console.log(`${new Date().toISOString()} [${workerId}] ${line}`)
const cancels = new CancelWatcher(client, () => sessions.keys(), runId => {
  log(`${runId} cancel requested`)
  sessions.get(runId)?.stop()
})
let stopping = false

const statusOf: Record<TurnStatus, RunStatus> = { response: 'done', awaiting: 'awaiting', canceled: 'canceled', error: 'failed' }

/** A chat run's suspended RunState lives in Flow (agent_session_states), so any worker resumes it. */
function flowSuspendedStore(client: FlowRuntimeClient, runId: string): SuspendedStore {
  return {
    save: async (state, meta) => client.putState(runId, JSON.stringify({ ...meta, savedAt: Date.now(), state })),
    load: async () => {
      const raw = await client.getState(runId)
      return raw ? JSON.parse(raw) : undefined
    },
    clear: async () => client.deleteState(runId).catch(() => {}),
  }
}

async function execute(run: AgentRun, lastBeat: number, leaseMs = 60_000) {
  const client = clientFor(run.attempts)
  const payload = (run.payload ?? {}) as { prompt?: string; systemPrompt?: string; chat?: unknown; thread?: unknown; loop?: unknown }
  const isLoop = run.kind === 'loop'
  const errorDetail = (error: unknown) => isLoop ? '' : `: ${(error as Error).message}`
  // Budget startup from the claim reply, but cap it at the earliest possible lease expiry.
  const deadline = Math.min(lastBeat + leaseMs, performance.now() + leaseMs - Math.min(15_000, leaseMs / 2))
  const abort = new AbortController()
  const timer = setTimeout(() => abort.abort(), deadline - performance.now())
  let canceled = run.cancelRequested
  sessions.set(run.id, { stop: () => { canceled = true; abort.abort() } })
  cancels.started()
  let refusal: number | undefined
  let requestError: unknown
  let lost = false, activityUnavailable = false
  async function retry<T>(request: () => Promise<T>, completing = false) {
    const remaining = () => {
      if (lost || (!completing && (canceled || abort.signal.aborted))) return 0
      return (completing ? lastBeat + leaseMs : deadline) - performance.now()
    }
    for (let i = 0; remaining() > 0; i++) {
      requestError = undefined
      try { return await request() } catch (error) {
        requestError = error
        const status = error instanceof RuntimeApiError ? error.status : undefined
        const delay = chatPostRetryDelaysMs[i]
        if (status !== 408 && !retryablePostError(error)) { refusal = status; return }
        if (!delay || delay >= remaining()) return
        await new Promise(resolve => setTimeout(resolve, delay))
      }
    }
  }
  // Leave time for another attempt, even on a short lease.
  async function withinLease<T>(send: (signal: AbortSignal) => Promise<T>) {
    const controller = new AbortController()
    const budget = Math.min(10_000, (lastBeat + leaseMs - performance.now()) / 2)
    const timer = setTimeout(() => controller.abort(), budget)
    try { return await send(controller.signal) } finally { clearTimeout(timer) }
  }
  async function complete(status: RunStatus, extra?: Parameters<FlowRuntimeClient['complete']>[2]) {
    if (activityUnavailable) return // Leave the chat to lease recovery.
    requestError = undefined
    await retry(() => withinLease(signal => client.complete(run.id, status, extra, signal)), true)
    if (requestError) log(`${run.id} completion failed${errorDetail(requestError)}`)
  }
  const token = (await retry(() => client.token(run.id, abort.signal)))?.token
  const details = token ? await retry(() => client.payload(run.id, abort.signal)) : undefined
  clearTimeout(timer)
  sessions.delete(run.id)
  cancels.finished(run.id)
  if (refusal === 409 || performance.now() - lastBeat >= leaseMs) return
  if (canceled || details?.run?.cancelRequested) {
    await complete('canceled')
    return
  }
  if (run.kind === 'chat' && run.attempts > 1 && details?.settled) return complete('done')
  for (const notice of details?.notices ?? []) log(`${run.id} notice${isLoop ? '' : `: ${notice}`}`)
  // A chat reply (chat-run.ts): its conversation comes from Flow, and its activities write the reply on Flow.
  const chat = run.kind === 'chat' ? details?.chat : undefined
  // A built-in session run (thread-run.ts): Flow renders the thread and queued the run when it delivered the session.
  const thread = run.kind === 'thread' || run.kind === 'delegation' ? details?.thread : undefined
  // A loop run (api/cmd/server/agent_worker_loop.go): Flow lists the loop's tools, runs each call through its gates
  // and records the run; the worker runs the model loop.
  const loop = isLoop ? details?.loop : undefined
  const flowRun = chat ?? thread ?? loop
  // Older servers put the prompt directly in the claim, without a run descriptor.
  const inline = !payload.chat && !payload.thread && !payload.loop && typeof payload.prompt === 'string' && payload.prompt.trim()
  const ready = flowRun ? flowRun.resume || details?.context?.messages?.length : inline && (details || refusal === 404)
  const startError = 'The agent could not start the run. Please try again.'
  if (details?.failure || !token || !ready || performance.now() >= deadline) {
    if (requestError) log(`${run.id} ${token ? 'payload' : 'token'} failed${errorDetail(requestError).replace(/[\r\n]+/g, ' ')}`)
    const fallback = token ? 'The agent could not read the run instructions. Please try again.' : startError
    const error = token && refusal === 403
      ? 'The agent no longer has access to this session.'
      : details?.failure?.slice(0, 2000) || fallback
    await complete('failed', { error })
    return
  }
  const overdue = () => performance.now() - lastBeat >= leaseMs - 15_000
  if (overdue()) {
    const sent = performance.now()
    const beat = await retry(() => withinLease(signal => client.heartbeat(run.id, signal)), true)
    if (!beat || performance.now() - sent >= leaseMs) return
    lastBeat = sent
    if (beat.cancel) return complete('canceled')
  }
  const conversation = flowRun ? chatConversation(details?.context?.messages ?? []) : undefined
  let session: FlowAgentSession | undefined
  // A canceled or timed out run still reports what it already did. Without its lease or its reply nothing may be posted.
  let drainTimer: ReturnType<typeof setTimeout> | undefined
  const stop = () => {
    // Numbered activities must stay in order. Renewals cannot extend this last lease of posting time.
    if (!abort.signal.aborted) drainTimer ??= setTimeout(() => abort.abort(), leaseMs)
    session?.stop()
  }
  const abandon = () => { abort.abort(); stop() }
  const post = async (activity: unknown) => {
    if (abort.signal.aborted) return
    try { return await withinLease(signal => client.activity(run.id, activity, AbortSignal.any([signal, abort.signal]))) }
    catch (error) { if (!abort.signal.aborted) throw error }
  }
  const onError = (error: unknown) => log(`${run.id} activity failed${errorDetail(error)}`)
  const poster: { push(activity: FlowActivity): void; drain(): Promise<void> } | undefined = chat
    ? new ChatActivityPoster(post, {
      legacySettlement: details?.settled === undefined,
      onError(error, activity) {
        if (activity.type === 'response' && retryablePostError(error)) activityUnavailable = true
        onError(error)
      },
      // Older servers omit settlement from the payload. Stop generation but drain queued posts there.
      onSettled: details?.settled === false ? abandon : stop,
    })
    : thread
      ? new ThreadActivityPoster(post, {
        attempt: run.attempts,
        onError,
        // The session no longer takes the run's activities (stopped, or waiting for the person): the run stops too.
        onRejected: abandon,
      })
      : loop ? new ChatActivityPoster(post, { onError }) : undefined
  // A retry may be between requests when the deadline expires.
  const abandoned = new Promise<void>(resolve => abort.signal.addEventListener('abort', () => resolve(), { once: true }))
  const drain = () => Promise.race([poster?.drain(), abandoned])
  const suspended = flowSuspendedStore(client, run.id)
  const clear = suspended.clear
  if (chat?.resume) suspended.clear = async () => {
    await drain()
    if (!lost && !activityUnavailable) await clear()
  }
  let finishRound = 0
  let unconfirmedRound: number | undefined
  const startSession = () => worker.session({
    sessionId: run.sessionId,
    flowToken: token,
    chat: Boolean(chat),
    // The reply keeps its first run's tool keys through every approval.
    runId: chat?.resume && chat.messageId.startsWith('agent_message_run_') ? chat.messageId.slice('agent_message_'.length) : run.id,
    attempt: run.attempts,
    heldCalls: chat?.heldCalls ?? thread?.heldCalls,
    guard: async request => {
      if (loop && request.op === 'finish') {
        const finish = { ...request, round: ++finishRound }
        const saved = await retry(() => withinLease(signal => client.guard(run.id, finish, signal)), true)
        unconfirmedRound = !saved && refusal === undefined ? finish.round : undefined
        return saved ?? { enabled: true, codingDue: false, decisionRound: -1, error: 'The loop result could not be confirmed.' }
      }
      if (loop && request.op === 'model') await drain()
      return client.guard(run.id, request)
    },
    // Flow shows a chat run's connector questions itself.
    elicitations: chat ? undefined : (after, waitMs, signal) => client.elicitations(run.id, after, waitMs, signal),
    systemPrompt: details?.context?.system ?? payload.systemPrompt ?? flowSystemPrompt({ workspace: run.workspaceKey, userName: 'the requester', today: new Date().toISOString().slice(0, 10) }),
    ...(flowRun ? {
      // The run's tool turns, plus the turn that gives its last word once the budget is spent.
      maxTurns: Math.max(flowRun.maxTurns, 1) + 2,
      // A built-in session run is offered every Flow tool, as executeBuiltinApplication offers them (no chat subset).
      groups: chat ? chat.groups : toolGroups.map(group => group.name),
      history: new MemorySession(run.sessionId, conversation?.history ?? []),
      suspended,
    } : {}),
    // A loop run's calls run one at a time, as in-process, and finish_run ends it.
    ...(loop ? { allTools: true, serialCalls: true, stopAtTools: ['finish_run'], elicitations: undefined, inspectLoopAttachments: true } : {}),
    hostedWebSearch: Boolean(chat?.hostedWebSearch ?? thread?.hostedWebSearch),
  })
  try {
    session = startSession()
  } catch {
    return complete('failed', { error: startError })
  }
  sessions.set(run.id, { stop })
  cancels.started()
  const loseLease = () => { lost = true; abandon() }
  let pending = false
  const heartbeat = setInterval(async () => {
    if (pending) {
      if (overdue()) loseLease()
      return
    }
    const sent = performance.now()
    if (sent - lastBeat >= leaseMs) return loseLease()
    pending = true
    try {
      const beat = await withinLease(signal => client.heartbeat(run.id, signal))
      lastBeat = sent
      if (beat.cancel) { log(`${run.id} cancel requested (heartbeat)`); stop() }
    } catch (error) {
      log(`${run.id} heartbeat failed${errorDetail(error)}`)
      const status = error instanceof RuntimeApiError ? error.status : 0
      if (overdue() || (status >= 400 && status < 500 && status !== 408 && status !== 429)) loseLease()
    } finally {
      pending = false
    }
  }, 15_000)
  const t0 = Date.now()
  // A loop run has its wall-clock limit (FLOW_LOOP_RUN_TIMEOUT).
  let timedOut = false
  const timeout = loop?.timeoutMs ? setTimeout(() => { timedOut = true; log(`${run.id} timed out`); stop() }, Math.max(loop.timeoutMs - (Date.now() - loop.started), 0)) : undefined
  try {
    log(`${run.id} start (attempt ${run.attempts}, session ${run.sessionId}${chat ? `, chat reply ${chat.messageId}` : thread || loop ? `, ${run.kind}` : ''}${flowRun?.resume ? ' resumed' : ''})`)
    const sink = (activity: FlowActivity) => {
      poster?.push(activity)
      if (activity.type !== 'text.delta' && !(activity.type === 'thought' && activity.ephemeral)) {
        // A Loop's tool results and final report can quote private attachments.
        log(`${run.id} ${isLoop ? activity.type : formatActivity(activity, t0).trim()}`)
      }
    }
    const outcome = flowRun?.resume ? await session.resumeWith(flowRun.resume.decisions, sink) : await session.send(conversation ? conversation.request : payload.prompt ?? '', sink, conversation?.input)
    await drain()
    if (lost) return
    let status: RunStatus = abort.signal.aborted ? 'canceled' : statusOf[outcome.status]
    if (timedOut && status === 'canceled') status = 'failed'
    if (flowRun && status === 'awaiting' && outcome.status === 'awaiting' && outcome.elicitation?.kind === 'select') {
      // ask_user ends a chat reply (or a thread run) with its question; the answer is the person's next message (a new
      // run).
      await flowSuspendedStore(client, run.id).clear()
      status = 'done'
    }
    await complete(status, { usage: outcome.usage, ...(outcome.status === 'error' ? { error: outcome.body.slice(0, 2000), unconfirmedRound } : {}) })
    log(`${run.id} ${outcome.status} in ${Date.now() - t0} ms`)
  } catch (error) {
    log(`${run.id} failed${errorDetail(error)}`)
    await drain()
    await complete('failed', { error: String(error).slice(0, 2000) })
  } finally {
    clearInterval(heartbeat)
    clearTimeout(drainTimer)
    if (timeout) clearTimeout(timeout)
    sessions.delete(run.id)
    cancels.finished(run.id)
    await session.close()
  }
}

async function loop() {
  while (!stopping) {
    const free = slots - active.size
    if (free <= 0) {
      await Promise.race(active.values())
      continue
    }
    let runs: AgentRun[] = []
    let leaseMs: number | undefined
    const claimSent = performance.now()
    try {
      ({ runs, leaseMs } = await client.claim({ chat: free, thread: free, loop: free }, 5_000, free))
    } catch (error) {
      log(`claim failed: ${(error as Error).message}`)
      await new Promise(resolve => setTimeout(resolve, 1_000))
    }
    for (const run of runs) {
      const task = execute(run, claimSent, leaseMs).finally(() => active.delete(run.id))
      active.set(run.id, task)
    }
  }
  await Promise.all(active.values())
  cancels.close()
}

for (const signal of ['SIGINT', 'SIGTERM'] as const) process.on(signal, () => { stopping = true; log(`${signal}: draining ${active.size} run(s)`) })
log(`claiming up to ${slots} runs from ${config.flowUrl} (${config.protocol} ${config.model})`)
void cancels.run()
await loop()
