import { registerSessionEditor } from './session-cache-registry'
import { Awareness, applyAwarenessUpdate, encodeAwarenessUpdate, removeAwarenessStates } from 'y-protocols/awareness'
import { applyUpdate, decodeStateVector, encodeStateAsUpdate, encodeStateVector, encodeStateVectorFromUpdate, parseUpdateMeta, Doc } from 'yjs'
import { ApiError, currentWriteSession, realtimeClientId, request } from '@/lib/api-client'
import type { FlowDocument, User } from '@/types/flow'
import { clearDocumentRecovery, sealDocumentRecovery, stageDocumentRecovery } from '@/components/issue/editor/document-recovery'
import { base64ToBytes, bytesToBase64 } from '@/components/issue/editor/editor-content'
import { activeBrowserTelemetry } from './browser-telemetry'
import { pagedIssuesEnabled } from './paged-issues'

export { base64ToBytes } from '@/components/issue/editor/editor-content'

/** How long a tab may stay hidden before its collaboration socket is released. */
const hiddenSuspendMs = 20_000
const updateFrame = 1
const awarenessFrame = 2
const maxJoinErrorRetries = 5
const documentFlushDelayMs = 400
const documentAckTimeoutMs = 5_000
/** The server closes a socket that sends a larger frame (maxCollaborationFrameSize). */
export const MAX_COLLABORATION_FRAME_BYTES = 2 << 20

/**
 * `oversized`: a local edit is too large to sync; it stays local until it is undone or made smaller.
 * `revoked`: the viewer lost access to the document (or the issue); the provider stops for good.
 */
type Status = 'connecting' | 'connected' | 'disconnected' | 'conflict' | 'oversized' | 'revoked'
type Listener = (event: { status: Status }) => void
/** `readOnly`: the server refuses this viewer's edits (a viewer or commenter); remote edits and cursors still arrive. */
type AccessListener = (event: { readOnly: boolean }) => void
type OutboxListener = (event: { pending: boolean; failed: boolean; backupFailed: boolean }) => void

interface SyncMessage {
  type: 'document.sync'
  documentId: string
  contentState?: string
  updates: Array<{ id: string; data: string }>
  more?: boolean
  reusedBase?: boolean
  checkpoints?: boolean
  bodyDeltas?: boolean
  /** Viewers and commenters join read-only. */
  readOnly?: boolean
}

export class IssueCollaborationProvider {
  readonly awareness: Awareness
  readonly document: Doc
  private readonly workspaceKey: string
  private readonly issueId?: string
  private readonly documentId: string
  private readonly seededWithoutServerState: boolean
  private readonly localUser: { id: string; name: string; color: string }
  private readonly appliedUpdateIds = new Set<string>()
  private readonly pendingUpdates = new Map<string, Uint8Array>()
  private readonly compactedIds = new Map<string, string>()
  private readonly sentUpdates = new Set<string>()
  private readonly serverClocks = new Map<number, number>()
  private pendingBytes = 0
  private deferredUpdate = false
  private oversized = false
  private receivedServerState = false
  private seedQueued = false
  private readonly listeners = new Set<Listener>()
  private readonly accessListeners = new Set<AccessListener>()
  private readonly outboxListeners = new Set<OutboxListener>()
  private readonly session = currentWriteSession()
  private unregister?: () => void
  private readonly outboxScope?: string
  private readonly bodySeed?: Uint8Array
  private readonly documentDrafts = new Map<string, { update: Uint8Array; backedUp: Promise<boolean> }>()
  private outboxReady = false
  private outboxLoading?: Promise<void>
  private outboxFailed = false
  private outboxBackupFailed = false
  private bodyDeltas = false
  private flushTimer?: number
  private ackTimer?: number
  /** The server refuses this viewer's edits; unsent local edits wait until it may edit again. */
  private readOnly = false
  private socket?: WebSocket
  private reconnectTimer?: number
  private heartbeatTimer?: number
  private retry = 0
  private joinErrors = 0
  private destroyed = false
  private started = false
  private synced = false
  private checkpoints = false
  private knownContentVersion?: number
  private conflicted = false
  private revoked = false
  // A hidden tab drops its socket after a grace period and reconnects when it
  // is shown again, so background tabs do not hold connections open.
  private suspended = false
  private hiddenTimer?: number

  constructor({ document, workspaceKey, issueId, documentId, viewer, seededWithoutServerState, knownContentVersion, outboxScope }: {
    document: Doc
    workspaceKey: string
    issueId?: string
    documentId: string
    viewer: User
    seededWithoutServerState: boolean
    knownContentVersion?: number
    outboxScope?: string
  }) {
    this.document = document
    this.workspaceKey = workspaceKey
    this.issueId = issueId
    this.documentId = documentId
    this.seededWithoutServerState = seededWithoutServerState
    this.knownContentVersion = knownContentVersion
    this.outboxScope = outboxScope
    if (outboxScope && seededWithoutServerState) {
      const seed = encodeStateAsUpdate(document)
      if (seed.byteLength <= 1 << 20) this.bodySeed = seed
    }
    if (knownContentVersion !== undefined) this.recordBaseClocks(encodeStateVector(document))
    this.awareness = new Awareness(document)
    this.localUser = {
      id: viewer.id,
      name: viewer.displayName,
      color: collaborationColor(viewer.id),
    }
    this.awareness.setLocalStateField('user', this.localUser)
    this.document.on('update', this.onDocumentUpdate)
    this.awareness.on('update', this.onAwarenessUpdate)
  }

  start() {
    if (this.session.aborted || this.destroyed || this.started || this.conflicted || this.revoked) return
    this.unregister = registerSessionEditor(async () => {
      if (this.pendingDocument) await this.flushDocumentOutbox()
    }, () => this.stop(), () => this.pendingDocument, () => this.pendingDocument)
    this.started = true
    if (!this.awareness.getLocalState()) this.awareness.setLocalStateField('user', this.localUser)
    document.addEventListener('visibilitychange', this.onVisibilityChange)
    window.addEventListener('online', this.onOnline)
    if (this.outboxScope) {
      window.addEventListener('pagehide', this.flushDocumentUpdates)
      void this.prepareOutbox(this.outboxScope)
    }
    if (document.visibilityState === 'hidden') {
      // Opened in a background tab: connect when it is first shown.
      this.suspended = true
      return
    }
    this.connect()
  }

  stop() {
    if (!this.started) return
    this.unregister?.()
    this.started = false
    this.suspended = false
    document.removeEventListener('visibilitychange', this.onVisibilityChange)
    window.removeEventListener('pagehide', this.flushDocumentUpdates)
    window.removeEventListener('online', this.onOnline)
    window.clearTimeout(this.flushTimer)
    this.flushTimer = undefined
    window.clearTimeout(this.ackTimer)
    this.ackTimer = undefined
    window.clearTimeout(this.hiddenTimer)
    this.synced = false
    this.sentUpdates.clear()
    this.receivedServerState = false
    window.clearTimeout(this.reconnectTimer)
    window.clearInterval(this.heartbeatTimer)
    if (this.socket?.readyState === WebSocket.OPEN) {
      removeAwarenessStates(this.awareness, [this.document.clientID], this)
      const update = encodeAwarenessUpdate(this.awareness, [this.document.clientID])
      this.socket.send(encodeFrame(awarenessFrame, this.documentId, '', update))
    }
    this.socket?.close(1000, 'editor suspended')
    this.socket = undefined
    this.emit('disconnected')
  }

  on(event: 'status', listener: Listener): void
  on(event: 'access', listener: AccessListener): void
  on(event: 'outbox', listener: OutboxListener): void
  on(event: 'status' | 'access' | 'outbox', listener: Listener | AccessListener | OutboxListener) {
    if (event === 'status') this.listeners.add(listener as Listener)
    if (event === 'access') this.accessListeners.add(listener as AccessListener)
    if (event === 'outbox') this.outboxListeners.add(listener as OutboxListener)
  }

  off(event: 'status', listener: Listener): void
  off(event: 'access', listener: AccessListener): void
  off(event: 'outbox', listener: OutboxListener): void
  off(event: 'status' | 'access' | 'outbox', listener: Listener | AccessListener | OutboxListener) {
    if (event === 'status') this.listeners.delete(listener as Listener)
    if (event === 'access') this.accessListeners.delete(listener as AccessListener)
    if (event === 'outbox') this.outboxListeners.delete(listener as OutboxListener)
  }

  private prepareOutbox(scope: string) {
    if (this.outboxLoading) return this.outboxLoading
    const drafts = [...this.documentDrafts]
    this.outboxLoading = (async () => {
      const backedUp = await Promise.all(drafts.map(([, draft]) => draft.backedUp))
      const idBytes = new TextEncoder().encode(this.documentId).byteLength
      let sealed = false
      try {
        const updates = await sealDocumentRecovery(scope, MAX_COLLABORATION_FRAME_BYTES - idBytes - 48)
        if (this.destroyed) return
        this.document.transact(() => {
          for (const entry of updates) {
            const id = entry.id.startsWith('collab_') ? entry.id : `collab_${entry.id}`
            if (this.pendingUpdates.has(id)) continue
            if (this.appliedUpdateIds.has(id)) {
              void clearDocumentRecovery(scope, [entry.id]).catch(() => undefined)
              continue
            }
            applyUpdate(this.document, entry.update, this)
            this.pendingUpdates.set(id, entry.update)
          }
        }, this)
        sealed = true
      } catch {
        this.outboxFailed = true
      }
      for (const [index, [id, draft]] of drafts.entries()) {
        if (!backedUp[index]) this.pendingUpdates.set(id, draft.update)
        if (sealed || !backedUp[index]) this.documentDrafts.delete(id)
      }
    })().finally(() => {
      this.outboxLoading = undefined
      this.outboxReady = true
      this.flushPendingUpdates()
      this.notifyOutbox()
    })
    return this.outboxLoading
  }

  private get pendingDocument() {
    return !!this.outboxScope && (this.pendingUpdates.size > 0 || this.documentDrafts.size > 0)
  }

  private notifyOutbox() {
    if (!this.outboxScope) return
    const pending = this.pendingDocument
    this.outboxListeners.forEach(listener => listener({
      pending,
      failed: pending && (this.outboxFailed || this.readOnly || !this.synced && navigator.onLine === false),
      backupFailed: pending && this.outboxBackupFailed,
    }))
  }

  private flushDocumentUpdates = () => {
    window.clearTimeout(this.flushTimer)
    this.flushTimer = undefined
    if (this.outboxScope && (!this.outboxReady || this.documentDrafts.size)) {
      const preparing = this.outboxLoading
      if (preparing) {
        void preparing.then(() => {
          if (!this.destroyed && this.flushTimer === undefined && this.documentDrafts.size) this.flushDocumentUpdates()
        })
      } else {
        void this.prepareOutbox(this.outboxScope)
      }
      return
    }
    this.flushPendingUpdates()
  }

  private onOnline = () => {
    if (this.outboxScope || this.joinErrors > maxJoinErrorRetries) this.retryDocumentUpdates()
  }

  retryDocumentUpdates = () => {
    if (!this.started || this.destroyed || this.revoked || this.conflicted) return
    this.outboxFailed = false
    this.joinErrors = 0
    this.retry = 0
    if (!this.socket && !this.suspended) {
      window.clearTimeout(this.reconnectTimer)
      this.connect()
    }
    this.sentUpdates.clear()
    this.flushDocumentUpdates()
    this.notifyOutbox()
  }

  async flushDocumentOutbox() {
    if (!this.outboxScope) return
    this.flushDocumentUpdates()
    if (this.pendingUpdates.size === 0 && this.documentDrafts.size === 0 && this.outboxReady) return
    let timer: number
    let listener: OutboxListener
    try {
      await new Promise<void>((resolve, reject) => {
        listener = ({ pending }) => { if (!pending) resolve() }
        this.outboxListeners.add(listener)
        timer = window.setTimeout(() => reject(new Error('Document changes are still pending')), documentAckTimeoutMs)
      })
    } finally {
      window.clearTimeout(timer!)
      this.outboxListeners.delete(listener!)
    }
  }

  /** The server refuses this viewer's edits (see the `access` event). */
  isReadOnly() {
    return this.readOnly
  }

  destroy() {
    if (this.destroyed) return
    this.stop()
    this.destroyed = true
    removeAwarenessStates(this.awareness, [this.document.clientID], this)
    this.document.off('update', this.onDocumentUpdate)
    this.awareness.off('update', this.onAwarenessUpdate)
    this.awareness.destroy()
    this.socket?.close(1000, 'editor closed')
    this.pendingUpdates.clear()
    this.documentDrafts.clear()
    this.pendingBytes = 0
    this.deferredUpdate = false
    this.serverClocks.clear()
    this.sentUpdates.clear()
    this.appliedUpdateIds.clear()
    this.emit('disconnected')
  }

  updateIds() {
    return [...this.appliedUpdateIds]
  }

  isSynced() {
    return this.synced && !this.conflicted && !this.oversized && !this.revoked
  }

  canCheckpoint() {
    return this.isSynced() && this.checkpoints
  }

  setKnownContentVersion(version: number | undefined, state: Uint8Array) {
    if (!this.issueId && (version === undefined || this.knownContentVersion === undefined || version >= this.knownContentVersion)) {
      this.knownContentVersion = version
    }
    this.recordBaseClocks(encodeStateVectorFromUpdate(state))
  }

  private recordBaseClocks(vector: Uint8Array) {
    for (const [client, clock] of decodeStateVector(vector)) {
      this.serverClocks.set(client, Math.max(clock, this.serverClocks.get(client) ?? 0))
    }
  }

  /** The server removed the viewer from the document (see the `revoked` status). */
  isRevoked() {
    return this.revoked
  }

  /** A local edit is too large for the server to accept (see MAX_COLLABORATION_FRAME_BYTES). */
  isOversized() {
    return this.oversized
  }

  acknowledgeSnapshot(updateIds: string[]) {
    updateIds.forEach(id => this.appliedUpdateIds.delete(id))
  }

  private connect = () => {
    if (this.destroyed || !this.started || this.socket) return
    this.emit('connecting')
    const url = new URL('/api/realtime/socket', window.location.origin)
    url.protocol = url.protocol === 'https:' ? 'wss:' : 'ws:'
    url.searchParams.set('workspace', this.workspaceKey)
    url.searchParams.set('clientId', realtimeClientId())
    if (pagedIssuesEnabled()) url.searchParams.set('issues', 'paged')
    const socket = new WebSocket(url)
    socket.binaryType = 'arraybuffer'
    this.socket = socket
    socket.onopen = () => {
      if (this.socket !== socket) return
      this.sendJoin(socket)
    }
    socket.onmessage = event => {
      if (this.socket !== socket) return
      if (typeof event.data === 'string') this.handleTextMessage(event.data)
      else if (event.data instanceof ArrayBuffer) this.handleBinaryMessage(new Uint8Array(event.data))
    }
    socket.onerror = () => socket.close()
    socket.onclose = () => {
      // A superseded socket (suspend/resume, restart) must not reset the live one.
      if (this.socket && this.socket !== socket) return
      if (this.socket === socket) this.socket = undefined
      this.synced = false
      window.clearTimeout(this.ackTimer)
      this.ackTimer = undefined
      this.sentUpdates.clear()
      this.receivedServerState = false
      removeAwarenessStates(this.awareness, [...this.awareness.getStates().keys()].filter(id => id !== this.document.clientID), this)
      this.emit('disconnected')
      this.outboxFailed = true
      this.notifyOutbox()
      if (!this.destroyed && this.started && !this.suspended && this.joinErrors <= maxJoinErrorRetries) {
        activeBrowserTelemetry()?.record({ kind: 'reconnect', status: 'collaboration' })
        // Keep the first retry at 200–600 ms and vary even capped retries.
        const ceiling = Math.min(10_000, 600 * 2 ** this.retry++)
        const delay = ceiling * (1 + 2 * Math.random()) / 3
        this.reconnectTimer = window.setTimeout(this.connect, delay)
      }
    }
    window.clearInterval(this.heartbeatTimer)
    this.heartbeatTimer = window.setInterval(() => {
      if (socket.readyState !== WebSocket.OPEN) return
      this.awareness.setLocalStateField('heartbeat', Date.now())
      this.flushPendingUpdates()
    }, 15_000)
  }

  private onVisibilityChange = () => {
    if (this.destroyed || !this.started) return
    window.clearTimeout(this.hiddenTimer)
    if (document.visibilityState === 'hidden') {
      this.hiddenTimer = window.setTimeout(this.suspendWhenHidden, hiddenSuspendMs)
      return
    }
    if (!this.suspended && this.joinErrors <= maxJoinErrorRetries) return
    this.suspended = false
    this.joinErrors = 0
    this.retry = 0
    this.connect()
  }

  private suspendWhenHidden = () => {
    if (this.destroyed || !this.started || this.suspended || document.visibilityState !== 'hidden') return
    // Unsent edits keep the socket until they are flushed (a read-only viewer's cannot be).
    if (!this.readOnly && (this.pendingUpdates.size > 0 || this.documentDrafts.size > 0 || this.deferredUpdate)) {
      this.hiddenTimer = window.setTimeout(this.suspendWhenHidden, 5_000)
      return
    }
    this.suspended = true
    window.clearTimeout(this.reconnectTimer)
    window.clearInterval(this.heartbeatTimer)
    window.clearTimeout(this.ackTimer)
    this.ackTimer = undefined
    this.synced = false
    this.sentUpdates.clear()
    this.receivedServerState = false
    const socket = this.socket
    this.socket = undefined
    if (socket?.readyState === WebSocket.OPEN) {
      removeAwarenessStates(this.awareness, [this.document.clientID], this)
      socket.send(encodeFrame(awarenessFrame, this.documentId, '', encodeAwarenessUpdate(this.awareness, [this.document.clientID])))
    }
    socket?.close(1000, 'tab hidden')
    this.emit('disconnected')
  }

  private handleTextMessage(raw: string) {
    let message: SyncMessage | { type?: string }
    try { message = JSON.parse(raw) as SyncMessage }
    catch { return }
    if (message.type === 'document.refresh' && 'documentId' in message && message.documentId === this.documentId &&
        'recordId' in message && typeof message.recordId === 'string' && !this.issueId) {
      void this.refreshBase(message.recordId)
      return
    }
    if (message.type === 'document.rejoin' && 'documentId' in message && message.documentId === this.documentId && this.socket?.readyState === WebSocket.OPEN) {
      this.synced = false
      this.sendJoin(this.socket)
      return
    }
    if (message.type === 'document.conflict' && 'documentId' in message && message.documentId === this.documentId) {
      this.conflicted = true
      this.stop()
      this.emit('conflict')
      return
    }
    if (message.type === 'document.revoked' && 'documentId' in message && message.documentId === this.documentId) {
      // Access was removed: nothing more is sent or received. Local edits stay in the document for download; the
      // server would refuse them, so no reconnect resends them.
      this.revoked = true
      this.pendingUpdates.clear()
      this.pendingBytes = 0
      this.deferredUpdate = false
      this.stop()
      removeAwarenessStates(this.awareness, [...this.awareness.getStates().keys()].filter(id => id !== this.document.clientID), this)
      this.emit('revoked')
      return
    }
    if (message.type === 'error' && !this.synced) {
      // A failed join can leave the socket open. Bound retries because older
      // servers also use this reply for permanent refusals.
      if (this.socket?.readyState === WebSocket.OPEN) {
        this.joinErrors++
        this.socket.close()
      }
      return
    }
    if (message.type === 'error' && this.outboxScope && this.pendingUpdates.size > 0) {
      this.outboxFailed = true
      this.notifyOutbox()
      return
    }
    if ((message.type === 'document.access' || message.type === 'document.readonly') && 'documentId' in message && message.documentId === this.documentId) {
      // The viewer's role changed while the document is open (document.access), or the server refused an edit
      // (document.readonly). Refused edits stay in the document and pending, and are sent if editing is allowed again.
      this.setReadOnly(message.type === 'document.readonly' || (message as { readOnly?: boolean }).readOnly === true)
      return
    }
    if (message.type !== 'document.sync' || !('documentId' in message) || message.documentId !== this.documentId) return
    const sync = message as SyncMessage
    // Every join answers with the viewer's current access.
    this.setReadOnly(sync.readOnly === true)
    this.receivedServerState ||= sync.reusedBase === true || Boolean(sync.contentState) || sync.updates.length > 0
    this.checkpoints = sync.checkpoints === true
    this.bodyDeltas = sync.bodyDeltas === true
    if (sync.contentState) this.applyServerUpdate(base64ToBytes(sync.contentState))
    sync.updates.forEach(update => {
      this.applyServerUpdate(base64ToBytes(update.data))
      this.acknowledgeUpdate(update.id)
      this.sentUpdates.delete(update.id)
      this.recordAppliedUpdate(update.id)
    })
    if (sync.more) return
    this.synced = true
    this.joinErrors = 0
    this.retry = 0
    this.outboxFailed = Boolean(this.outboxScope && !this.bodyDeltas)
    this.flushPendingUpdates()
    this.notifyOutbox()
    this.sendAwarenessUpdate([this.document.clientID])
    this.emit('connected')
  }

  private sendJoin(socket: WebSocket) {
    socket.send(JSON.stringify({
      type: 'document.join', issueId: this.issueId, documentId: this.documentId, knownContentVersion: this.knownContentVersion,
      bodyDeltas: this.outboxScope ? true : undefined,
      bodySeed: this.bodySeed && !this.receivedServerState ? bytesToBase64(this.bodySeed) : undefined,
    }))
  }

  private async refreshBase(recordId: string) {
    const socket = this.socket
    if (!socket) return
    this.synced = false
    try {
      const doc = await request<FlowDocument>(`/api/documents/${encodeURIComponent(recordId)}?history=summary&checkpoint=latest`, {
        headers: { 'X-Workspace-Key': this.workspaceKey }, quiet: true,
      })
      if (this.socket !== socket || socket.readyState !== WebSocket.OPEN) return
      if ((doc.collaborationId || doc.id) !== this.documentId || doc.deletedAt || !doc.contentState ||
          doc.contentVersion === undefined) {
        this.conflicted = true
        this.stop()
        this.emit('conflict')
        return
      }
      const state = base64ToBytes(doc.contentState)
      applyUpdate(this.document, state, this)
      this.setKnownContentVersion(doc.contentVersion, state)
      this.sendJoin(socket)
    } catch (error) {
      if (this.socket !== socket) return
      if (error instanceof ApiError && (error.status === 403 || error.status === 404)) {
        this.revoked = true
        this.stop()
        this.emit('revoked')
      } else {
        socket.close()
      }
    }
  }

  private handleBinaryMessage(raw: Uint8Array) {
    const frame = decodeFrame(raw)
    if (!frame || frame.documentId !== this.documentId) return
    if (frame.kind === updateFrame) {
      this.applyServerUpdate(frame.payload)
      if (frame.updateId) {
        this.acknowledgeUpdate(frame.updateId)
        this.sentUpdates.delete(frame.updateId)
        this.recordAppliedUpdate(frame.updateId)
      }
      this.flushPendingUpdates()
      return
    }
    if (frame.kind === awarenessFrame) applyAwarenessUpdate(this.awareness, frame.payload, this)
  }

  private onDocumentUpdate = (update: Uint8Array, origin: unknown) => {
    if (origin === this) return
    // The initial Markdown seed is read-only until a user edits it. The first
    // local update must include that seed because subsequent structs refer to it.
    const includeSeed = !this.bodySeed && this.seededWithoutServerState && !this.receivedServerState && !this.seedQueued
    this.seedQueued ||= includeSeed
    this.queueDocumentUpdate(includeSeed ? encodeStateAsUpdate(this.document) : update)
  }

  private onAwarenessUpdate = ({ added, updated, removed }: { added: number[]; updated: number[]; removed: number[] }, origin: unknown) => {
    if (origin === this) return
    this.sendAwarenessUpdate([...added, ...updated, ...removed])
  }

  private queueDocumentUpdate(update: Uint8Array) {
    if (this.outboxScope) {
      const id = `collab_${crypto.randomUUID()}`
      const backedUp = stageDocumentRecovery(this.outboxScope, id, update).then(() => true, () => {
        this.outboxBackupFailed = true
        this.notifyOutbox()
        return false
      })
      this.documentDrafts.set(id, { update, backedUp })
      window.clearTimeout(this.flushTimer)
      this.flushTimer = window.setTimeout(this.flushDocumentUpdates, documentFlushDelayMs)
      this.notifyOutbox()
      return
    }
    if (this.deferredUpdate || this.pendingUpdates.size >= 128 || this.pendingBytes + update.byteLength > 1024 * 1024) {
      // Y.Doc already owns every edit. Retain a dirty marker while offline or
      // backpressured, then derive a delta against acknowledged server clocks.
      // Do not keep an additional unbounded copy of the document's edit log.
      this.deferredUpdate = true
      this.flushPendingUpdates()
      return
    }
    const updateId = `collab_${crypto.randomUUID()}`
    this.pendingUpdates.set(updateId, update.slice())
    this.pendingBytes += update.byteLength
    this.flushPendingUpdates()
  }

  private acknowledgeUpdate(id: string) {
    for (const [original, sent] of this.compactedIds) {
      if (sent !== id) continue
      this.compactedIds.delete(original)
      this.sentUpdates.delete(original)
      this.recordAppliedUpdate(original)
      id = original
      break
    }
    const update = this.pendingUpdates.get(id)
    if (!update) return
    this.pendingUpdates.delete(id)
    if (this.outboxScope) {
      void clearDocumentRecovery(this.outboxScope, [id, id.replace(/^collab_/, '')]).catch(() => undefined)
      this.outboxFailed = !this.bodyDeltas
      if (!this.pendingUpdates.size) {
        window.clearTimeout(this.ackTimer)
        this.ackTimer = undefined
        if (!this.documentDrafts.size) this.outboxBackupFailed = false
      }
      this.notifyOutbox()
    } else {
      this.pendingBytes -= update.byteLength
    }
  }

  private recordAppliedUpdate(id: string) {
    this.appliedUpdateIds.add(id)
    // Read-only observers do not persist snapshots. Bound their bookkeeping
    // without deleting unacknowledged updates from the server's durable log.
    if (this.appliedUpdateIds.size > 10_000) this.appliedUpdateIds.delete(this.appliedUpdateIds.values().next().value!)
  }

  private applyServerUpdate(update: Uint8Array) {
    applyUpdate(this.document, update, this)
    const { from, to } = parseUpdateMeta(update)
    for (const [client, clock] of to) {
      const known = this.serverClocks.get(client) ?? 0
      // Out-of-order gaps stay conservative: resending a Yjs update is safe,
      // advancing past an unacknowledged gap could lose an offline edit.
      if ((from.get(client) ?? 0) <= known) this.serverClocks.set(client, Math.max(known, clock))
    }
  }

  private setReadOnly(readOnly: boolean) {
    if (this.readOnly === readOnly) return
    this.readOnly = readOnly
    // Edits the server refused were never acknowledged: send them again once editing is allowed.
    if (!readOnly) this.sentUpdates.clear()
    this.accessListeners.forEach(listener => listener({ readOnly }))
    this.notifyOutbox()
    if (!readOnly) this.flushPendingUpdates()
  }

  private flushPendingUpdates() {
    if (!this.synced || this.readOnly || this.socket?.readyState !== WebSocket.OPEN) return
    if (this.outboxScope && (!this.outboxReady || !this.bodyDeltas || this.flushTimer !== undefined)) return
    if ((this.socket.bufferedAmount ?? 0) > 2 * 1024 * 1024) return
    if (this.deferredUpdate && this.pendingUpdates.size === 0) {
      const update = encodeStateAsUpdate(this.document, encodeStateVector(this.serverClocks))
      this.pendingUpdates.set(`collab_${crypto.randomUUID()}`, update)
      this.pendingBytes = update.byteLength
      this.deferredUpdate = false
    }
    for (const [updateId, update] of this.pendingUpdates) {
      if (this.sentUpdates.has(updateId)) continue
      if ((this.socket.bufferedAmount ?? 0) > 2 * 1024 * 1024) return
      let frame = encodeFrame(updateFrame, this.documentId, this.compactedIds.get(updateId) ?? updateId, update)
      if (this.outboxScope && frame.byteLength > MAX_COLLABORATION_FRAME_BYTES) {
        // Collect deleted text in a copy so the editor keeps its undo history.
        const copy = new Doc()
        applyUpdate(copy, encodeStateAsUpdate(this.document))
        const compact = encodeStateAsUpdate(copy, encodeStateVector(this.serverClocks))
        copy.destroy()
        const id = `collab_${crypto.randomUUID()}`
        frame = encodeFrame(updateFrame, this.documentId, id, compact)
        if (frame.byteLength <= MAX_COLLABORATION_FRAME_BYTES) {
          // Retry identical bytes under a fresh ID. Keep the original backup until acknowledgment.
          this.compactedIds.set(updateId, id)
          this.pendingUpdates.set(updateId, compact)
          this.outboxFailed = false
        }
      }
      if (frame.byteLength > MAX_COLLABORATION_FRAME_BYTES) {
        if (this.outboxScope) {
          this.outboxFailed = true
          this.oversized = true
          this.emit('oversized')
          this.notifyOutbox()
          return
        }
        // Sending it would only get the socket closed, reconnect and send it again, forever. Keep the edit in the
        // document and derive the delta again on the next local edit, in case it fits by then (deleted content
        // stays in it while the undo history holds it). Resending already sent updates in that delta is safe.
        this.pendingUpdates.clear()
        this.pendingBytes = 0
        this.sentUpdates.clear()
        this.deferredUpdate = true
        if (!this.oversized) {
          this.oversized = true
          this.emit('oversized')
        }
        return
      }
      this.socket.send(frame)
      this.sentUpdates.add(updateId)
      if (this.outboxScope && this.ackTimer === undefined) {
        this.ackTimer = window.setTimeout(() => {
          this.ackTimer = undefined
          if (this.pendingUpdates.size === 0) return
          this.outboxFailed = true
          this.notifyOutbox()
          this.socket?.close()
        }, documentAckTimeoutMs)
      }
    }
    if (this.oversized) {
      this.oversized = false
      this.emit('connected')
    }
  }

  private sendAwarenessUpdate(clients: number[]) {
    if (!clients.length || this.socket?.readyState !== WebSocket.OPEN) return
    this.socket.send(encodeFrame(awarenessFrame, this.documentId, '', encodeAwarenessUpdate(this.awareness, clients)))
  }

  private emit(status: Status) {
    this.listeners.forEach(listener => listener({ status }))
  }
}

function encodeFrame(kind: number, documentId: string, updateId: string, payload: Uint8Array) {
  const document = new TextEncoder().encode(documentId)
  const update = new TextEncoder().encode(updateId)
  const updateHeader = kind === updateFrame ? 2 + update.length : 0
  const frame = new Uint8Array(3 + document.length + updateHeader + payload.length)
  const view = new DataView(frame.buffer)
  frame[0] = kind
  view.setUint16(1, document.length)
  frame.set(document, 3)
  let offset = 3 + document.length
  if (kind === updateFrame) {
    view.setUint16(offset, update.length)
    offset += 2
    frame.set(update, offset)
    offset += update.length
  }
  frame.set(payload, offset)
  return frame
}

function decodeFrame(frame: Uint8Array) {
  if (frame.length < 4) return null
  const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength)
  const kind = frame[0]
  const documentLength = view.getUint16(1)
  if (!documentLength || frame.length < 3 + documentLength + 1) return null
  const decoder = new TextDecoder()
  const documentId = decoder.decode(frame.slice(3, 3 + documentLength))
  let offset = 3 + documentLength
  let updateId = ''
  if (kind === updateFrame) {
    if (frame.length < offset + 2) return null
    const updateLength = view.getUint16(offset)
    offset += 2
    if (frame.length < offset + updateLength + 1) return null
    updateId = decoder.decode(frame.slice(offset, offset + updateLength))
    offset += updateLength
  }
  if (kind !== updateFrame && kind !== awarenessFrame) return null
  return { kind, documentId, updateId, payload: frame.slice(offset) }
}

function collaborationColor(value: string) {
  const colors = ['#5e6ad2', '#d15f64', '#2f9e76', '#d78b35', '#8b5fbf', '#3388aa']
  let hash = 0
  for (let index = 0; index < value.length; index++) hash = (hash * 31 + value.charCodeAt(index)) >>> 0
  return colors[hash % colors.length]
}
