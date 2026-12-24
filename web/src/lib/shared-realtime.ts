/**
 * One workspace event stream shared by every tab of the same origin, workspace,
 * user and cursor schema.
 *
 * Browsers cap HTTP/1.1 connections per origin (6 in Chrome). A long-lived
 * EventSource per tab starves ordinary API requests once a handful of tabs are
 * open, so exactly one tab (the leader) holds the stream and rebroadcasts the
 * raw messages to the others over a BroadcastChannel. Followers hold no
 * connection at all.
 *
 * Election uses the Web Locks API (the browser releases the lock the instant a
 * tab closes or crashes, so failover is immediate). Where locks are missing
 * (insecure origins, older Safari) a BroadcastChannel heartbeat election is
 * used. Without BroadcastChannel the tab simply keeps its own stream, exactly
 * as before.
 *
 * With applied cursors each tab resumes only from its own completed delivery
 * frontier. A promoted follower never borrows another tab's checkpoint.
 */

import { APPLIED_CURSOR_SCHEMA } from '@/lib/realtime-cache-limits'
import { QUERY_WINDOW_STREAM_SCHEMA, SYNC_V2_STREAM_SCHEMA } from '@/lib/sync-wire'
import { activeBrowserTelemetry } from './browser-telemetry'
import { electLocalWriter, holdRealtimeLock } from './realtime-election'
import { storageChannel } from './realtime-storage'

export interface RealtimeMessage {
  data: string
  lastEventId: string
  /** Locally generated for a new follower joining the existing stream. */
  followerBaseline?: true
}

export type RealtimeAcknowledge = ((recoveredCursor?: string) => void) & { pending?: () => boolean; cursor?: string }

export interface StreamLike {
  onopen: ((event: unknown) => void) | null
  onerror: ((event: unknown) => void) | null
  onmessage: ((event: { data: string; lastEventId: string }) => void) | null
  /** Named events; only `keepalive` is listened to. */
  addEventListener?(type: 'keepalive', listener: () => void): void
  close(): void
}

export interface ChannelLike {
  onmessage: ((event: { data: unknown }) => void) | null
  postMessage(message: unknown): void
  close(): void
}

export interface LocksLike {
  request(
    name: string,
    options: { signal?: AbortSignal; ifAvailable?: boolean },
    callback: (lock: Lock | null) => Promise<void> | void,
  ): Promise<unknown>
}

export interface SharedRealtimeEnv {
  locks?: LocksLike
  createChannel(name: string): ChannelLike | undefined
  createStream(url: string): StreamLike
}

export interface SharedRealtimeOptions {
  workspaceKey: string
  workspaceId?: string
  /** Session owner. Tabs of different users never share a stream. */
  userId?: string
  schema?: number
  authzEpoch?: string
  /** Builds the stream URL for an optional resume cursor. */
  url(cursor?: string): string
  /** Caller-owned baseline for the subscribed workspace. */
  cursor?(): string | undefined
  onMessage(message: RealtimeMessage, acknowledge: RealtimeAcknowledge): void
  onAppliedCursor?(cursor: string): void
  onStatus(connected: boolean): void
  /** Local writer role for retained tabs, stream role otherwise. */
  onRole?(role: 'leader' | 'follower'): void
  localStore?: { name: string; issueView: boolean; onDisconnect(): void }
  env?: Partial<SharedRealtimeEnv>
}

type Wire =
  | { k: 'hello'; from: string }
  | { k: 'msg'; from: string; to?: string; data: string; lastEventId: string }
  | { k: 'status'; from: string; to?: string; connected: boolean }
  | { k: 'beat'; from: string }
  | { k: 'claim'; from: string }
  | { k: 'resign'; from: string }

/** How long rebroadcast messages stay available for a late-joining tab. */
export const SHARED_REPLAY_WINDOW_MS = 30_000
const replayMaxEvents = 256
const replayMaxBytes = 2 * 1024 * 1024
const joinWaitMs = 300
const claimWaitMs = 200
const beatIntervalMs = 700
const leaderTimeoutMs = 1_800
const reconnectBaseMs = 1_000
const reconnectMaxMs = 15_000
const restoreRetryMaxMs = 5 * 60_000
/**
 * The server sends a `keepalive` event every 15 seconds. A stream that has sent
 * them and then goes quiet this long is dead without an error (a proxy that
 * kept the connection after the API restarted, a dropped NAT mapping, a laptop
 * that slept): it is reconnected like a failed one.
 */
export const STALE_STREAM_MS = 45_000
const staleCheckMs = 5_000
// The server marshals `id` then `type` first; only these two carry the roster.
const presenceMessage = /^\{"id":"[^"]*","type":"(?:connected|presence\.updated)"/

function defaultEnv(): SharedRealtimeEnv {
  return {
    locks: typeof navigator !== 'undefined' ? ((navigator as Navigator & { locks?: LocksLike }).locks ?? undefined) : undefined,
    createChannel: name => {
      if (typeof BroadcastChannel === 'undefined') return undefined
      try { return new BroadcastChannel(name) as unknown as ChannelLike }
      catch { return undefined }
    },
    createStream: url => new EventSource(url) as unknown as StreamLike,
  }
}

function newTabId() {
  const random = typeof crypto !== 'undefined' && 'randomUUID' in crypto ? crypto.randomUUID() : Math.random().toString(36).slice(2)
  // Sortable: the heartbeat fallback lets the lowest id win a contested election.
  return `${Date.now().toString(36).padStart(9, '0')}-${random}`
}

export function realtimeChannelName(workspaceKey: string, userId?: string, schema?: number, workspaceId?: string) {
  return `flow:realtime:${encodeURIComponent(workspaceKey)}:${encodeURIComponent(userId || 'anonymous')}${schema === undefined ? '' : `:applied:${schema}`}${workspaceId ? `:${encodeURIComponent(workspaceId)}` : ''}`
}

function appliedMessagePosition(message: RealtimeMessage, schema?: number): { cursor?: string; type?: string; head?: string } {
  const fallback = message.lastEventId && !message.lastEventId.startsWith('connected_') ? message.lastEventId : undefined
  try {
    const event = JSON.parse(message.data)
    if (!event || typeof event !== 'object') return { cursor: fallback }
    const type = typeof event.type === 'string' ? event.type : undefined
    if (type === 'connected' || type === 'workspace.resync_required') {
      const head = event.payload?.cursor
      const syncV2 = schema === SYNC_V2_STREAM_SCHEMA || schema === QUERY_WINDOW_STREAM_SCHEMA
      if (syncV2 !== (event.payload?.schema === 2)) return { type }
      if (typeof head === 'string' && /^\d+$/.test(head) || Number.isSafeInteger(head) && head >= 0) return { type, head: String(head) }
      return { type }
    }
    if (/^(presence\.updated$|resync$|coding_session\.|loop_run\.|notification\.created$)/.test(type ?? '') || type?.startsWith('agent_task.') && type !== 'agent_task.replied') return { type }
    if (typeof event.seq === 'string' && /^[1-9]\d*$/.test(event.seq)) return { type, cursor: event.seq }
    if (typeof event.seq === 'number' && Number.isSafeInteger(event.seq) && event.seq > 0) return { type, cursor: String(event.seq) }
    return { type, cursor: fallback }
  } catch { return { cursor: fallback } }
}

type PendingReset = { head: string; restoreFrom?: string }
type PendingDelivery = { fresh?: boolean; cursor?: string; recoveredCursor?: string; reset?: PendingReset; done: boolean }

class SharedRealtime {
  private readonly env: SharedRealtimeEnv
  private readonly name: string
  private readonly tabId = newTabId()
  private channel?: ChannelLike
  private role: 'follower' | 'leader' = 'follower'
  private disposed = false
  private stream?: StreamLike
  private releaseLock?: () => void
  private releaseWriter?: () => void
  private reconnectTimer?: ReturnType<typeof setTimeout>
  private staleTimer?: ReturnType<typeof setInterval>
  private retry = 0
  private restoring = false
  /** The server sends keepalive events (see STALE_STREAM_MS). */
  private keepalives = false
  private cursor?: string
  private startCursor?: string
  private generation = 0
  private baselineStarted = false
  private pending: PendingDelivery[] = []
  private greetingHead?: string
  private connectedNow = false
  private presence?: RealtimeMessage
  private replay: Array<{ at: number; bytes: number; message: RealtimeMessage }> = []
  private replayBytes = 0
  // Heartbeat election (only when Web Locks is unavailable).
  private heartbeat = false
  private lastBeat = 0
  private beatTimer?: ReturnType<typeof setInterval>
  private joinTimer?: ReturnType<typeof setTimeout>
  private claimTimer?: ReturnType<typeof setTimeout>

  private readonly options: SharedRealtimeOptions

  constructor(options: SharedRealtimeOptions) {
    this.options = options
    this.env = { ...defaultEnv(), ...options.env }
    this.name = realtimeChannelName(options.workspaceKey, options.userId, options.schema ?? APPLIED_CURSOR_SCHEMA, options.workspaceId)
      + (options.authzEpoch ? ':epoch:' + encodeURIComponent(options.authzEpoch) : '')
    // Capture a caller-owned baseline once; a follower must not read a newer
    // localStorage checkpoint belonging to a faster tab when it is promoted.
    this.startCursor = options.cursor?.()
  }

  start() {
    const { localStore, onRole } = this.options
    if (localStore && onRole) {
      this.releaseWriter = electLocalWriter(this.env, localStore.name, this.tabId, localStore.issueView, onRole)
    }
    this.channel = this.env.createChannel(this.name) ?? (this.options.localStore && storageChannel(this.name))
    if (!this.channel) {
      // No way to coordinate: keep a private stream like a lone tab.
      this.becomeLeader()
      return
    }
    this.channel.onmessage = event => this.onWire(event.data)
    if (this.env.locks) {
      this.releaseLock = holdRealtimeLock(this.env.locks, this.name, owned => {
        if (owned) this.becomeLeader()
        else this.stepDown()
      }, () => this.electWithHeartbeat())
    } else this.electWithHeartbeat()
    this.post({ k: 'hello', from: this.tabId })
  }

  dispose() {
    if (this.disposed) return
    this.disposed = true
    this.pending = []
    this.generation++
    if (this.role === 'leader' && this.heartbeat) this.post({ k: 'resign', from: this.tabId })
    clearTimeout(this.reconnectTimer)
    clearTimeout(this.joinTimer)
    clearTimeout(this.claimTimer)
    clearInterval(this.beatTimer)
    this.closeStream()
    if (this.role === 'leader') {
      this.role = 'follower'
      if (!this.options.localStore) this.options.onRole?.('follower')
    }
    this.releaseLock?.()
    this.releaseWriter?.()
    if (this.channel) this.channel.onmessage = null
    this.channel?.close()
    this.channel = undefined
    this.replay = []
    this.replayBytes = 0
    this.presence = undefined
  }

  // ---- election --------------------------------------------------------

  private electWithHeartbeat() {
    this.heartbeat = true
    this.lastBeat = 0
    // Give an existing leader a moment to answer our hello before claiming.
    this.joinTimer = setTimeout(() => { if (this.lastBeat === 0) this.claim() }, joinWaitMs)
    this.beatTimer = setInterval(() => {
      if (this.role === 'leader') this.post({ k: 'beat', from: this.tabId })
      else if (this.lastBeat && Date.now() - this.lastBeat > leaderTimeoutMs) this.claim()
    }, beatIntervalMs)
  }

  private claim() {
    if (this.disposed || this.role === 'leader' || this.claimTimer) return
    this.post({ k: 'claim', from: this.tabId })
    this.claimTimer = setTimeout(() => {
      this.claimTimer = undefined
      if (!this.disposed && this.role !== 'leader') this.becomeLeader()
    }, claimWaitMs)
  }

  private cancelClaim() {
    clearTimeout(this.claimTimer)
    this.claimTimer = undefined
  }

  private becomeLeader() {
    if (this.disposed || this.role === 'leader') return
    this.role = 'leader'
    this.cancelClaim()
    if (!this.options.localStore) this.options.onRole?.('leader')
    this.options.onStatus(false)
    this.post({ k: 'status', from: this.tabId, connected: false })
    this.retry = 0
    this.restoring = false
    if (this.heartbeat) this.post({ k: 'beat', from: this.tabId })
    this.connect()
  }

  private stepDown() {
    if (this.role !== 'leader') return
    this.role = 'follower'
    clearTimeout(this.reconnectTimer)
    this.closeStream()
    if (!this.options.localStore) this.options.onRole?.('follower')
    this.options.onStatus(false)
    this.post({ k: 'hello', from: this.tabId })
  }

  // ---- leader stream ---------------------------------------------------

  private scheduleReconnect(longest: number) {
    // Spread reconnects over the second half of the wait.
    clearTimeout(this.reconnectTimer)
    this.reconnectTimer = setTimeout(() => this.connect(), longest * (1 + Math.random()) / 2)
  }

  private resetRetry() {
    // A snapshot may finish after the server has already closed the stream.
    if (this.restoring && this.retry > 1 && this.role === 'leader' && this.reconnectTimer !== undefined) {
      this.scheduleReconnect(reconnectBaseMs)
    }
    this.restoring = false
    this.retry = 0
  }

  private captureStart() {
    this.advance()
    // Hold the last applied position until this tab covers the reset.
    // Retry at that head until a fresh delivery hands the position back
    // to this tab's journal, including after a restore or promotion.
    if (this.options.localStore?.issueView && !this.pending.some(item => item.reset)) {
      this.startCursor = this.cursor ?? this.options.cursor?.()
    }
  }

  private connect() {
    if (this.disposed || this.role !== 'leader') return
    this.reconnectTimer = undefined
    this.greetingHead = undefined
    this.captureStart()
    const stream = this.env.createStream(this.options.url(this.cursor ?? this.startCursor))
    this.stream = stream
    // Stale-stream watchdog, armed by the first keepalive any stream of this
    // tab received (a server without them is never timed out). A reconnected
    // stream is watched from the start: one that dies before its first
    // keepalive (a proxy kept it open while the API went away) is no better.
    let lastSeen = Date.now()
    stream.onopen = () => {
      if (this.stream !== stream) return
      lastSeen = Date.now()
      this.options.onStatus(true)
      this.post({ k: 'status', from: this.tabId, connected: true })
      // Subscribe first, then recover the baseline. A disk cursor alone is
      // never evidence that this tab holds the entities through that cursor.
      if (!this.cursor && !this.startCursor) this.accept(this.resyncMessage(), this.baselineStarted)
    }
    const fail = () => {
      if (this.stream !== stream) return
      activeBrowserTelemetry()?.record({ kind: 'reconnect', status: 'events' })
      // Reconnect ourselves instead of relying on EventSource's automatic
      // retry: it resends a `connected_*` marker as Last-Event-ID (no replay)
      // and gives up for good on a non-2xx response.
      this.closeStream()
      this.advance()
      this.options.onStatus(false)
      this.post({ k: 'status', from: this.tabId, connected: false })
      this.options.localStore?.onDisconnect()
      const ceiling = this.restoring ? restoreRetryMaxMs : reconnectMaxMs
      this.scheduleReconnect(Math.min(ceiling, reconnectBaseMs * 2 ** this.retry++))
    }
    stream.onerror = fail
    stream.onmessage = event => {
      if (this.stream !== stream) return
      lastSeen = Date.now()
      this.accept({ data: event.data, lastEventId: event.lastEventId }, true)
    }
    stream.addEventListener?.('keepalive', () => {
      if (this.stream !== stream) return
      this.resetRetry()
      this.keepalives = true
      lastSeen = Date.now()
    })
    clearInterval(this.staleTimer)
    this.staleTimer = setInterval(() => {
      if (this.keepalives && Date.now() - lastSeen > STALE_STREAM_MS) fail()
    }, staleCheckMs)
  }

  private closeStream() {
    this.greetingHead = undefined
    clearInterval(this.staleTimer)
    this.staleTimer = undefined
    const stream = this.stream
    this.stream = undefined
    if (!stream) return
    stream.onopen = stream.onerror = stream.onmessage = null
    stream.close()
  }

  // ---- delivery --------------------------------------------------------

  private accept(message: RealtimeMessage, broadcast: boolean, historical = false) {
    const position = appliedMessagePosition(message, this.options.schema)
    const resync = position.type === 'resync' || position.type === 'workspace.resync_required'
    // Opening and receiving a greeting can still end in an immediate resync.
    if (broadcast && position.type !== 'connected' && !resync) this.resetRetry()
    if (!this.baselineStarted) {
      this.baselineStarted = true
      // A live broadcast can precede the leader's hello replay. Recover once
      // before acknowledging either, so that a late replay cannot fall behind
      // an already acknowledged live cursor during a subsequent failover.
      const ownedLeaderBaseline = this.role === 'leader' && (this.cursor || this.startCursor)
      if (!ownedLeaderBaseline && !resync) this.accept(this.resyncMessage(this.role === 'follower'), false)
    }
    if (presenceMessage.test(message.data)) this.presence = message
    else if (!resync) this.remember(message)
    if (broadcast) this.post({ k: 'msg', from: this.tabId, data: message.data, lastEventId: message.lastEventId })
    const cursor = position?.cursor
    // Sparse numeric sequences are valid: continuity refers to deliveries,
    // including ignored messages, rather than every integer in the journal.
    // A restored workspace can send live rows below the old position
    // while the reset is still being applied.
    if (!historical && !broadcast && position.type === 'connected') this.captureStart()
    const held = this.cursor ?? this.startCursor
    // Replay can pass the opening head. Its reset carries the actual limit.
    // Older streams supply only a greeting, usable until delivery reaches it.
    const limit = position.type === 'workspace.resync_required' ? position.head ?? this.greetingHead : undefined
    if (!historical) {
      if (position.type === 'connected') this.greetingHead = position.head
      else if (resync || this.greetingHead && cursor && (!/^\d+$/.test(cursor) || BigInt(cursor) >= BigInt(this.greetingHead))) this.greetingHead = undefined
    }
    if (cursor && held && /^\d+$/.test(cursor) && /^\d+$/.test(held) && BigInt(cursor) <= BigInt(held)) {
      const reset = this.pending.findLast(item => item.reset)?.reset
      if (!reset || BigInt(cursor) <= BigInt(reset.head)) return
    }
    if (limit && this.options.localStore?.issueView) {
      // An earlier, higher head no longer exists after a restore.
      for (const item of this.pending) {
        if (item.reset && BigInt(item.reset.head) > BigInt(limit)) item.reset = undefined
      }
    }
    // Compare with the position at receipt. An earlier reset may finish
    // while this one waits and move the journal past both heads.
    const restoreFrom = limit && held && /^\d+$/.test(held) && BigInt(held) > BigInt(limit) ? held : undefined
    if (broadcast && restoreFrom) this.restoring = true
    let reset: PendingReset | undefined = limit ? { head: limit, restoreFrom } : undefined
    let delivery = message
    if (this.pending.length >= replayMaxEvents) {
      // The replacement snapshot inherits the last outstanding reset,
      // even when the frame that fills the queue has no cursor.
      reset ??= this.pending.findLast(item => item.reset)?.reset
      this.generation++
      this.pending = []
      delivery = this.resyncMessage()
    }
    const generation = this.generation
    const item: PendingDelivery = { fresh: !historical && (position.type === 'connected' || !!cursor), cursor: reset ? undefined : cursor, reset, done: false }
    this.pending.push(item)
    const acknowledge: RealtimeAcknowledge = recoveredCursor => {
      if (this.disposed || generation !== this.generation || item.done) return
      if (!this.options.localStore?.issueView && item.reset && recoveredCursor && /^\d+$/.test(recoveredCursor)) {
        item.recoveredCursor = BigInt(item.reset.head) < BigInt(recoveredCursor) ? item.reset.head : recoveredCursor
      }
      item.done = true
      this.advance()
    }
    if (delivery === message) acknowledge.cursor = cursor
    acknowledge.pending = () => !this.disposed && generation === this.generation && !item.done
    try { this.options.onMessage(delivery, acknowledge) }
    catch { /* An unacknowledged delivery is replayed or recovered, never skipped. */ }
  }

  private advance() {
    let advanced = false
    while (this.pending[0]?.done) {
      const completed = this.pending[0]
      const reset = completed.reset
      if (reset && this.options.localStore?.issueView) {
        // Empty journal pages also move the event checkpoint. Until this
        // tab has applied it, later acknowledgements stay behind the reset.
        const applied = this.options.cursor?.()
        if (!applied || !/^\d+$/.test(applied) || BigInt(applied) < BigInt(reset.head)) break
        // A pre-restore checkpoint cannot confirm a smaller head.
        if (reset.restoreFrom && BigInt(applied) >= BigInt(reset.restoreFrom)) break
        completed.recoveredCursor = reset.head
      }
      this.pending.shift()
      // A replacement snapshot can be behind a previous server's position.
      if (completed.recoveredCursor) {
        if (completed.recoveredCursor !== (this.cursor ?? this.startCursor)) this.resetRetry()
        this.cursor = completed.recoveredCursor
        advanced = true
      } else if (this.options.localStore?.issueView) {
        if (completed.fresh && this.cursor) {
          this.startCursor = this.options.cursor?.() ?? this.cursor
          this.cursor = undefined
        }
      } else if (completed.cursor && (!this.cursor || !/^\d+$/.test(this.cursor) || !/^\d+$/.test(completed.cursor) || BigInt(completed.cursor) > BigInt(this.cursor))) {
        this.cursor = completed.cursor
        advanced = true
      }
    }
    if (advanced && this.cursor) this.options.onAppliedCursor?.(this.cursor)
  }

  private resyncMessage(followerBaseline = false): RealtimeMessage {
    return { data: JSON.stringify({ id: `resync_${Date.now()}`, type: 'resync', createdAt: new Date().toISOString() }), lastEventId: '', ...(followerBaseline ? { followerBaseline: true } : {}) }
  }

  private remember(message: RealtimeMessage) {
    const now = Date.now()
    const bytes = message.data.length * 2
    this.replay.push({ at: now, bytes, message })
    this.replayBytes += bytes
    while (this.replay.length && (this.replay.length > replayMaxEvents || this.replayBytes > replayMaxBytes || now - this.replay[0].at > SHARED_REPLAY_WINDOW_MS)) {
      this.replayBytes -= this.replay.shift()!.bytes
    }
  }

  private answerHello(to: string) {
    this.post({ k: 'status', from: this.tabId, to, connected: this.stream !== undefined && this.connectedNow })
    if (this.presence) this.post({ k: 'msg', from: this.tabId, to, ...this.presence })
    const cutoff = Date.now() - SHARED_REPLAY_WINDOW_MS
    for (const item of this.replay) if (item.at >= cutoff) this.post({ k: 'msg', from: this.tabId, to, ...item.message })
  }

  // ---- wire ------------------------------------------------------------

  private post(message: Wire) {
    if (message.k === 'status' && message.from === this.tabId) this.connectedNow = message.connected
    try { this.channel?.postMessage(message) }
    catch { /* a closed channel must not break the stream */ }
  }

  private onWire(raw: unknown) {
    if (this.disposed || !raw || typeof raw !== 'object') return
    const wire = raw as Wire
    if (wire.from === this.tabId) return
    if ('to' in wire && wire.to && wire.to !== this.tabId) return
    switch (wire.k) {
      case 'hello':
        if (this.role === 'leader') {
          this.answerHello(wire.from)
          if (this.heartbeat) this.post({ k: 'beat', from: this.tabId })
        }
        return
      case 'msg':
        if (this.role === 'leader' && !wire.to) return
        this.accept({ data: wire.data, lastEventId: wire.lastEventId }, false, !!wire.to)
        return
      case 'status':
        if (this.role !== 'leader') {
          this.greetingHead = undefined
          this.options.onStatus(wire.connected)
          if (wire.connected && !this.baselineStarted) this.accept(this.resyncMessage(true), false)
        }
        return
      case 'beat':
        if (this.role === 'leader') {
          // Two leaders (partition healed): the lowest id keeps the stream.
          if (wire.from < this.tabId) this.stepDown()
          else this.post({ k: 'beat', from: this.tabId })
        }
        this.lastBeat = Date.now()
        this.cancelClaim()
        return
      case 'claim':
        if (this.role === 'leader') this.post({ k: 'beat', from: this.tabId })
        else if (wire.from < this.tabId) {
          this.lastBeat = Date.now()
          this.cancelClaim()
        }
        return
      case 'resign':
        // The leader left on purpose; do not wait for the heartbeat timeout.
        if (this.role !== 'leader') this.joinTimer = setTimeout(() => this.claim(), Math.floor(Math.random() * 100))
        return
    }
  }
}

/** Joins (or starts) the shared stream. Returns a disposer. */
export function connectSharedRealtime(options: SharedRealtimeOptions): () => void {
  let shared: SharedRealtime | undefined
  let cursor = options.cursor?.()
  const start = () => {
    if (shared) return
    shared = new SharedRealtime({
      ...options,
      cursor: options.localStore?.issueView ? options.cursor : () => cursor,
      onAppliedCursor(value) {
        cursor = value
        options.onAppliedCursor?.(value)
      },
    })
    shared.start()
  }
  const pause = () => {
    if (!shared) return
    shared.dispose()
    shared = undefined
    options.onStatus(false)
  }
  const lifecycle = new AbortController()
  const { signal } = lifecycle
  document.addEventListener('freeze', pause, { signal })
  document.addEventListener('resume', start, { signal })
  window.addEventListener('pagehide', pause, { signal })
  window.addEventListener('pageshow', start, { signal })
  start()
  return () => { lifecycle.abort(); shared?.dispose() }
}
