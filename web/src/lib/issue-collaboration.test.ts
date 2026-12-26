import { clearSessionCaches, flushBeforeSessionEnd } from './session-cache-registry'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { applyUpdate, Doc, encodeStateAsUpdate } from 'yjs'
import { viewer } from '@/test/fixtures'

const { loadDocument, recovery } = vi.hoisted(() => ({
  loadDocument: vi.fn(),
  recovery: { append: vi.fn(), seal: vi.fn(), clear: vi.fn() },
}))
vi.mock('@/lib/api-client', async importOriginal => ({
  ...await importOriginal<typeof import('@/lib/api-client')>(),
  realtimeClientId: () => 'client-1',
  request: loadDocument,
}))
vi.mock('@/components/issue/editor/document-recovery', () => ({
  stageDocumentRecovery: recovery.append,
  sealDocumentRecovery: recovery.seal,
  clearDocumentRecovery: recovery.clear,
}))

class MockWebSocket {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3
  static instances: MockWebSocket[] = []
  readonly url: string
  readyState = MockWebSocket.CONNECTING
  binaryType = ''
  sent: unknown[] = []
  onopen: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null

  constructor(url: string | URL) {
    this.url = String(url)
    MockWebSocket.instances.push(this)
  }

  send(value: unknown) { this.sent.push(value) }
  open() { this.readyState = MockWebSocket.OPEN; this.onopen?.(new Event('open')) }
  message(data: unknown) { this.onmessage?.({ data } as MessageEvent) }
  close(code = 1000) {
    if (this.readyState === MockWebSocket.CLOSED) return
    this.readyState = MockWebSocket.CLOSED
    this.onclose?.(new CloseEvent('close', { code }))
  }
}

describe('issue collaboration provider', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    MockWebSocket.instances = []
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.spyOn(crypto, 'randomUUID').mockReturnValue('00000000-0000-4000-8000-000000000002')
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('flushes a pending document batch once before logout', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    recovery.append.mockResolvedValue(undefined)
    recovery.seal.mockResolvedValueOnce([]).mockImplementationOnce(async () => [{ id: 'collab_last', update: encodeStateAsUpdate(document) }])
    recovery.clear.mockResolvedValue(undefined)
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, outboxScope: 'last' })
    onTestFinished(() => { provider.destroy(); document.destroy() })
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true }))
    await vi.advanceTimersByTimeAsync(0)
    const frames = () => socket.sent.filter((v): v is Uint8Array => v instanceof Uint8Array && v[0] === 1)
    document.getText('body').insert(0, 'last')
    expect(frames()).toHaveLength(0)
    const flushing = flushBeforeSessionEnd()
    await vi.advanceTimersByTimeAsync(0)
    expect(frames()).toHaveLength(1)
    socket.message(frames()[0].buffer)
    await flushing
    await vi.advanceTimersByTimeAsync(400)
    expect(frames()).toHaveLength(1)
  })

  it('stops a pending collaboration reconnect when the session ends', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false })
    onTestFinished(() => { provider.destroy(); document.destroy() })
    provider.start()
    MockWebSocket.instances[0].close()
    clearSessionCaches()
    await vi.advanceTimersByTimeAsync(1000)
    expect(MockWebSocket.instances).toHaveLength(1)
  })

  it('joins, syncs, sends updates, acknowledges echoes, and reconnects', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const statuses: string[] = []
    provider.on('status', event => statuses.push(event.status))
    provider.start()
    expect(MockWebSocket.instances).toHaveLength(1)
    const socket = MockWebSocket.instances[0]
    expect(socket.url).toContain('workspace=workspace')
    socket.open()
    expect(JSON.parse(String(socket.sent[0]))).toEqual({ type: 'document.join', issueId: 'issue-1', documentId: 'document-1' })
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
    socket.sent = []

    document.getText('content').insert(0, 'hello')
    const updateFrame = socket.sent.find(value => value instanceof Uint8Array && value[0] === 1) as Uint8Array
    expect(updateFrame).toBeInstanceOf(Uint8Array)
    socket.message(updateFrame.buffer)
    expect(provider.updateIds()).toHaveLength(1)
    provider.acknowledgeSnapshot(provider.updateIds())
    expect(provider.updateIds()).toEqual([])

    const random = vi.spyOn(Math, 'random').mockReturnValue(0.5)
    socket.close()
    random.mockRestore()
    expect(statuses).toContain('disconnected')
    vi.advanceTimersByTime(400)
    expect(MockWebSocket.instances).toHaveLength(2)
    provider.stop()
    provider.destroy()
  })

  it('rejoins after an error before sync and sends the pending body batch once', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const scope = 'join-retry'
    const id = 'collab_join_retry'
    recovery.append.mockResolvedValue(undefined)
    recovery.seal.mockResolvedValueOnce([]).mockImplementationOnce(async () => [{ id, update: encodeStateAsUpdate(document) }])
    recovery.clear.mockResolvedValue(undefined)
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, outboxScope: scope })
    const frames = () => MockWebSocket.instances.flatMap(socket => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1))
    onTestFinished(() => {
      provider.destroy()
      document.destroy()
    })
    provider.start()
    const first = MockWebSocket.instances[0]
    first.open()
    await vi.advanceTimersByTimeAsync(0)
    document.getText('body').insert(0, 'local text')
    await vi.advanceTimersByTimeAsync(400)
    first.message(JSON.stringify({ type: 'error' }))
    expect(first.readyState).toBe(MockWebSocket.CLOSED)
    await vi.advanceTimersByTimeAsync(800)
    expect(MockWebSocket.instances).toHaveLength(2)
    const second = MockWebSocket.instances[1]
    second.open()
    expect(JSON.parse(String(second.sent[0]))).toMatchObject({ type: 'document.join', documentId: 'document-1' })
    const sync = { type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true }
    second.message(JSON.stringify({ ...sync, more: true }))
    expect(frames()).toHaveLength(0)
    second.message(JSON.stringify(sync))
    expect(frames()).toHaveLength(1)
    second.message(JSON.stringify({ type: 'error' }))
    expect(second.readyState).toBe(MockWebSocket.OPEN)
    second.message(frames()[0].buffer)
    expect(recovery.clear).toHaveBeenCalledWith(scope, [id, 'join_retry'])
    await vi.advanceTimersByTimeAsync(15_000)
    expect(frames()).toHaveLength(1)
    expect(document.getText('body').toString()).toBe('local text')
    expect(provider.isSynced()).toBe(true)
  })

  it('stops automatic retries after repeated unclassified join refusals', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false })
    onTestFinished(() => {
      provider.destroy()
      document.destroy()
    })
    provider.start()
    for (let attempt = 0; attempt < 6; attempt++) {
      const socket = MockWebSocket.instances[attempt]
      socket.open()
      socket.message(JSON.stringify({ type: 'error' }))
      expect(socket.readyState).toBe(MockWebSocket.CLOSED)
      vi.advanceTimersByTime(30_000)
    }
    expect(MockWebSocket.instances).toHaveLength(6)
    provider.retryDocumentUpdates()
    expect(MockWebSocket.instances).toHaveLength(7)
  })

  it('spreads the first reconnect and later attempts even at the backoff cap', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const random = vi.spyOn(Math, 'random')
    const timers = vi.spyOn(window, 'setTimeout')
    onTestFinished(() => {
      random.mockRestore()
      timers.mockRestore()
      provider.destroy()
      document.destroy()
    })
    provider.start()
    const samples = Array.from({ length: 7 }, () => [] as number[])
    for (let i = 0; i < 20; i++) {
      const socket = MockWebSocket.instances.at(-1)!
      socket.open()
      socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
      for (const delays of samples) {
        random.mockReturnValue((i + 0.5) / 20)
        const count = MockWebSocket.instances.length
        MockWebSocket.instances.at(-1)!.close()
        const delay = Number(timers.mock.calls.at(-1)![1])
        expect(delay).toBeGreaterThan(0)
        expect(delay).toBeLessThanOrEqual(10_000)
        delays.push(delay)
        vi.advanceTimersByTime(delay)
        expect(MockWebSocket.instances).toHaveLength(count + 1)
      }
    }
    expect(Math.max(...samples[0])).toBeLessThanOrEqual(800)
    expect(samples[0].reduce((sum, delay) => sum + delay, 0) / 20).toBeLessThanOrEqual(500)
    for (const delays of samples) expect(new Set(delays).size).toBeGreaterThanOrEqual(10)
  })

  it('applies edits instantly, seals one body batch after idle, and replays the same frame when an ack is lost', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const { mergeUpdates } = await import('yjs')
    const staged: Uint8Array[] = []
    const scope = 'document-recovery-test'
    const batchId = 'collab_sealed_for_replay'
    let sealed: Uint8Array | undefined
    recovery.append.mockImplementation(async (_scope, _id, update: Uint8Array) => { staged.push(update) })
    recovery.seal.mockImplementation(async () => {
      if (staged.length) sealed = mergeUpdates(staged.splice(0))
      return sealed ? [{ id: batchId, update: sealed }] : []
    })
    recovery.clear.mockResolvedValue(undefined)
    vi.mocked(crypto.randomUUID).mockReturnValueOnce('00000000-0000-4000-8000-000000000001')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, outboxScope: scope })
    const sync = () => {
      const socket = MockWebSocket.instances.at(-1)!
      socket.open()
      expect(JSON.parse(String(socket.sent[0]))).toMatchObject({ type: 'document.join', bodyDeltas: true })
      socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true }))
      return socket
    }
    const frames = (socket: MockWebSocket) => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1)
    provider.start()
    const first = sync()
    await vi.advanceTimersByTimeAsync(0)
    document.getText('body').insert(0, 'hello')
    document.getText('body').insert(5, ' world')
    expect(document.getText('body').toString()).toBe('hello world')
    await vi.advanceTimersByTimeAsync(399)
    expect(frames(first)).toHaveLength(0)
    expect(recovery.append).toHaveBeenCalledTimes(2)
    await vi.advanceTimersByTimeAsync(1)
    expect(frames(first)).toHaveLength(1)

    // An unversioned document can rejoin with a pending batch in place.
    const failed: boolean[] = []
    provider.on('outbox', state => failed.push(state.failed))
    first.message(JSON.stringify({ type: 'document.rejoin', documentId: 'document-1' }))
    expect(JSON.parse(String(first.sent.at(-1)))).toMatchObject({ type: 'document.join', bodyDeltas: true })
    first.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true }))
    expect(failed).toEqual([false])
    expect(frames(first)).toHaveLength(1)

    const random = vi.spyOn(Math, 'random').mockReturnValue(0.5)
    first.close()
    random.mockRestore()
    await vi.advanceTimersByTimeAsync(400)
    const second = sync()
    expect(frames(second)).toEqual(frames(first))
    second.message(frames(second)[0].buffer)
    expect(recovery.clear).toHaveBeenCalledWith(scope, [batchId, 'sealed_for_replay'])
    expect(document.getText('body').toString()).toBe('hello world')
    provider.destroy()
    document.destroy()
  })

  it('ignores malformed and unrelated sync messages and prevents duplicate starts', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const provider = new IssueCollaborationProvider({ document: new Doc(), workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: true })
    provider.start()
    provider.start()
    expect(MockWebSocket.instances).toHaveLength(1)
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message('not-json')
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'other', updates: [] }))
    socket.message(new Uint8Array([1, 0, 0]).buffer)
    expect(provider.updateIds()).toEqual([])
    provider.destroy()
    provider.destroy()
  })

  it('rejoins when an editor refresh installed the same base while the socket refresh was pending', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const remote = new Doc()
    remote.getText('content').insert(0, 'new base')
    const state = encodeStateAsUpdate(remote)
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, knownContentVersion: 1 })
    const statuses: string[] = []
    provider.on('status', event => statuses.push(event.status))
    let complete!: (body: object) => void
    loadDocument.mockReturnValueOnce(new Promise(resolve => { complete = resolve }))
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message(JSON.stringify({ type: 'document.refresh', documentId: 'document-1', recordId: 'document-1' }))
    applyUpdate(document, state, provider)
    provider.setKnownContentVersion(2, state)
    try {
      complete({ id: 'document-1', contentVersion: 2, contentState: btoa(String.fromCharCode(...state)) })
      await Promise.resolve()
      expect(statuses).not.toContain('conflict')
      expect(JSON.parse(String(socket.sent.at(-1)))).toMatchObject({ type: 'document.join', knownContentVersion: 2 })
    } finally {
      provider.destroy()
      document.destroy()
      remote.destroy()
    }
  })

  it('preserves the existing refresh behavior for an unconfirmed batch and a new edit', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const remote = new Doc()
    const scope = 'refresh-pending'
    const batches: { id: string, update: Uint8Array }[] = []
    recovery.append.mockImplementation(async (_scope, _id, update: Uint8Array) => {
      batches.push({ id: `collab_batch_${batches.length}`, update })
    })
    recovery.seal.mockImplementation(async () => [...batches])
    recovery.clear.mockResolvedValue(undefined)
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, knownContentVersion: 1, outboxScope: scope })
    onTestFinished(() => { provider.destroy(); document.destroy(); remote.destroy() })
    provider.start()
    const socket = MockWebSocket.instances[0]
    const sync = JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true })
    const frames = () => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1)
    socket.open()
    socket.message(sync)
    await vi.advanceTimersByTimeAsync(0)
    document.getText('body').insert(0, 'one')
    await vi.advanceTimersByTimeAsync(400)
    expect(frames()).toHaveLength(1)

    applyUpdate(remote, batches[0].update)
    remote.getText('peer').insert(0, 'remote')
    loadDocument.mockResolvedValueOnce({ id: 'document-1', contentVersion: 2, contentState: btoa(String.fromCharCode(...encodeStateAsUpdate(remote))) })
    socket.message(JSON.stringify({ type: 'document.refresh', documentId: 'document-1', recordId: 'document-1' }))
    document.getText('body').insert(3, ' two')
    await vi.advanceTimersByTimeAsync(400)
    expect(frames()).toHaveLength(1)
    expect(JSON.parse(String(socket.sent.at(-1)))).toMatchObject({ type: 'document.join', knownContentVersion: 2 })
    socket.message(JSON.stringify({
      type: 'document.sync', documentId: 'document-1', bodyDeltas: true,
      updates: [{ id: batches[0].id, data: btoa(String.fromCharCode(...batches[0].update)) }],
    }))
    expect(frames()).toHaveLength(2)
    expect(recovery.clear).toHaveBeenCalledWith(scope, ['collab_batch_0', 'batch_0'])
    socket.message(frames()[1].buffer)
    expect(recovery.clear).toHaveBeenCalledWith(scope, ['collab_batch_1', 'batch_1'])
    expect(document.getText('body').toString()).toBe('one two')
    expect(document.getText('peer').toString()).toBe('remote')
  })

  it.each([true, false])('preserves existing issue replay by retrying only missing edits after a socket close (replayed=%s)', async replayed => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const frames = (socket: MockWebSocket) => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1)
    const sync = { type: 'document.sync', documentId: 'document-1', updates: [] }
    provider.start()
    const first = MockWebSocket.instances[0]
    first.open()
    first.message(JSON.stringify(sync))
    const uuid = '00000000-0000-4000-8000-000000000001'
    vi.mocked(crypto.randomUUID).mockReturnValueOnce(uuid)
    document.getText('body').insert(0, 'one')
    const update = { id: `collab_${uuid}`, data: btoa(String.fromCharCode(...encodeStateAsUpdate(document))) }
    expect(frames(first)).toHaveLength(1)
    first.close(1013)
    document.getText('body').insert(3, ' two')
    vi.advanceTimersByTime(600)
    const second = MockWebSocket.instances[1]
    second.open()
    second.message(JSON.stringify({ ...sync, updates: replayed ? [update] : [], more: true }))
    expect(frames(second)).toHaveLength(0)
    second.message(JSON.stringify(sync))
    expect(frames(second)).toHaveLength(replayed ? 1 : 2)
    if (!replayed) expect(frames(second)[0]).toEqual(frames(first)[0])
    for (const frame of frames(second)) second.message(frame.buffer)
    expect(provider.updateIds()).toHaveLength(2)
    expect(document.getText('body').toString()).toBe('one two')
    provider.destroy()
    document.destroy()
  })

  it('retains local edits and stops reconnecting when the server replaces the document generation', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const statuses: string[] = []
    provider.on('status', event => statuses.push(event.status))
    provider.start()
    const socket = MockWebSocket.instances[0]
    document.getText('content').insert(0, 'Unsaved offline edits')
    socket.open()
    socket.message(JSON.stringify({ type: 'document.conflict', documentId: 'document-1' }))
    expect(statuses.at(-1)).toBe('conflict')
    expect(provider.isSynced()).toBe(false)
    vi.advanceTimersByTime(30_000)
    provider.start()
    expect(MockWebSocket.instances).toHaveLength(1)
    expect(document.getText('content').toString()).toBe('Unsaved offline edits')
    provider.destroy()
    document.destroy()
  })

  it('stops syncing for good when the server removes the viewer from the document', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const statuses: string[] = []
    provider.on('status', event => statuses.push(event.status))
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
    // A notice for another document changes nothing.
    socket.message(JSON.stringify({ type: 'document.revoked', documentId: 'document-2' }))
    expect(provider.isRevoked()).toBe(false)
    socket.message(JSON.stringify({ type: 'document.revoked', documentId: 'document-1', issueId: 'issue-1' }))
    expect(statuses.at(-1)).toBe('revoked')
    expect(provider.isRevoked()).toBe(true)
    expect(provider.isSynced()).toBe(false)
    expect(socket.readyState).toBe(MockWebSocket.CLOSED)
    // Local edits are kept but never sent, and nothing reconnects.
    document.getText('content').insert(0, 'Unsent edit')
    vi.advanceTimersByTime(30_000)
    provider.start()
    expect(MockWebSocket.instances).toHaveLength(1)
    expect(document.getText('content').toString()).toBe('Unsent edit')
    provider.destroy()
    document.destroy()
  })

  it('follows the server\'s edit access: sends nothing while read-only, still receives edits, and resends refused edits once it may edit', async () => {
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const access: boolean[] = []
    provider.on('access', event => access.push(event.readOnly))
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], readOnly: true }))
    expect(provider.isReadOnly()).toBe(true)
    expect(access).toEqual([true])
    const updateFrames = () => socket.sent.filter(value => value instanceof Uint8Array && value[0] === 1)

    // Remote edits still apply.
    const remote = new Doc()
    remote.getText('content').insert(0, 'Remote ')
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [{ id: 'collab_remote', data: btoa(String.fromCharCode(...encodeStateAsUpdate(remote))) }], readOnly: true }))
    expect(document.getText('content').toString()).toBe('Remote ')
    expect(access).toEqual([true])

    // A local edit is kept, not sent.
    document.getText('content').insert(7, 'local')
    expect(updateFrames()).toHaveLength(0)
    // A notice for another document changes nothing.
    socket.message(JSON.stringify({ type: 'document.access', documentId: 'document-2', readOnly: false }))
    expect(provider.isReadOnly()).toBe(true)

    socket.message(JSON.stringify({ type: 'document.access', documentId: 'document-1', readOnly: false }))
    expect(access).toEqual([true, false])
    expect(updateFrames()).toHaveLength(1)

    // A refused edit (sent before a downgrade reached this tab) is sent again after the next upgrade.
    socket.message(JSON.stringify({ type: 'document.readonly', documentId: 'document-1' }))
    expect(provider.isReadOnly()).toBe(true)
    socket.message(JSON.stringify({ type: 'document.access', documentId: 'document-1', readOnly: false }))
    expect(updateFrames()).toHaveLength(2)
    expect(MockWebSocket.instances).toHaveLength(1)
    provider.destroy()
    document.destroy()
  })

  it('recovers an oversized document after reload and saves the remaining text and later edits', async ({ onTestFinished }) => {
    const { IssueCollaborationProvider, MAX_COLLABORATION_FRAME_BYTES } = await import('./issue-collaboration')
    const scope = 'large-document'
    const batches = new Map<string, Uint8Array>()
    let sequence = 0
    recovery.append.mockImplementation(async (_scope, _id, update: Uint8Array) => {
      batches.set(`collab_batch_${sequence++}`, update)
    })
    recovery.seal.mockImplementation(async () => Array.from(batches, ([id, update]) => ({ id, update })))
    recovery.clear.mockImplementation(async (_scope, ids: string[]) => { ids.forEach(id => batches.delete(id)) })
    const open = async () => {
      const document = new Doc()
      const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, outboxScope: scope })
      onTestFinished(() => { provider.destroy(); document.destroy() })
      provider.start()
      const socket = MockWebSocket.instances.at(-1)!
      socket.open()
      socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: true }))
      await vi.advanceTimersByTimeAsync(0)
      const frames = () => socket.sent.filter((v): v is Uint8Array => v instanceof Uint8Array && v[0] === 1)
      return { provider, socket, frames, body: document.getText('body') }
    }
    const first = await open()
    first.body.insert(0, 'keep' + 'x'.repeat(MAX_COLLABORATION_FRAME_BYTES))
    await vi.advanceTimersByTimeAsync(400)
    expect(first.provider.isOversized()).toBe(true)
    expect(first.frames().length).toBe(0)
    first.provider.destroy()
    const { provider, socket, frames, body } = await open()
    expect(body.length).toBe(MAX_COLLABORATION_FRAME_BYTES + 4)
    expect(provider.isOversized()).toBe(true)
    body.delete(4, MAX_COLLABORATION_FRAME_BYTES)
    await vi.advanceTimersByTimeAsync(400)
    expect(provider.isOversized()).toBe(false)
    expect(batches.has('collab_batch_0')).toBe(true)
    const remote = new Doc()
    onTestFinished(() => remote.destroy())
    const deliver = (frame: Uint8Array) => {
      expect(frame.byteLength).toBeLessThanOrEqual(MAX_COLLABORATION_FRAME_BYTES)
      const view = new DataView(frame.buffer, frame.byteOffset, frame.byteLength)
      const offset = 3 + view.getUint16(1)
      applyUpdate(remote, frame.subarray(offset + 2 + view.getUint16(offset)))
      socket.message(frame.buffer)
    }
    const sent = frames()
    provider.retryDocumentUpdates()
    expect(frames().slice(sent.length)).toEqual(sent)
    sent.forEach(deliver)
    expect(remote.getText('body').toString()).toBe('keep')
    expect(batches.size).toBe(0)
    body.insert(4, ' going')
    await vi.advanceTimersByTimeAsync(400)
    deliver(frames().at(-1)!)
    expect(remote.getText('body').toString()).toBe('keep going')
    expect(batches.size).toBe(0)
  })

  it('keeps an edit too large for the server local instead of reconnecting forever, and syncs once it fits', async () => {
    const { IssueCollaborationProvider, MAX_COLLABORATION_FRAME_BYTES } = await import('./issue-collaboration')
    const document = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const statuses: string[] = []
    provider.on('status', event => statuses.push(event.status))
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
    const updateFrames = () => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1)
    const content = document.getText('content')
    content.insert(0, 'x'.repeat(MAX_COLLABORATION_FRAME_BYTES + 10))
    expect(updateFrames()).toHaveLength(0)
    expect(statuses.at(-1)).toBe('oversized')
    expect(provider.isOversized()).toBe(true)
    expect(provider.isSynced()).toBe(false)
    content.insert(0, 'more ')
    expect(updateFrames()).toHaveLength(0)
    expect(statuses.filter(status => status === 'oversized')).toHaveLength(1)
    // Nothing closed the socket, so nothing reconnects.
    vi.advanceTimersByTime(30_000)
    expect(MockWebSocket.instances).toHaveLength(1)
    // Deleted (and garbage collected) content no longer has to be sent: the edit syncs.
    content.delete(5, content.length - 5)
    expect(statuses.at(-1)).toBe('connected')
    expect(provider.isSynced()).toBe(true)
    const frames = updateFrames()
    expect(frames).toHaveLength(1)
    expect(frames[0].byteLength).toBeLessThan(1024)
    const remote = new Doc()
    const view = new DataView(frames[0].buffer, frames[0].byteOffset, frames[0].byteLength)
    const updateOffset = 3 + view.getUint16(1)
    applyUpdate(remote, frames[0].subarray(updateOffset + 2 + view.getUint16(updateOffset)))
    expect(remote.getText('content').toString()).toBe('more ')
    provider.destroy()
    document.destroy()
    remote.destroy()
  })

  it('coalesces a long offline edit backlog without losing edits or remote changes', async () => {
    let sequence = 0
    vi.spyOn(crypto, 'randomUUID').mockImplementation(() => `00000000-0000-4000-8000-${String(++sequence).padStart(12, '0')}`)
    const { IssueCollaborationProvider } = await import('./issue-collaboration')
    const document = new Doc()
    const remote = new Doc()
    const provider = new IssueCollaborationProvider({ document, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false })
    const content = document.getText('content')
    for (let i = 0; i < 1000; i++) {
      content.insert(content.length, 'xy')
      content.delete(content.length - 1, 1)
    }
    remote.getMap('properties').set('title', 'Changed remotely')
    provider.start()
    const socket = MockWebSocket.instances[0]
    socket.open()
    const state = encodeStateAsUpdate(remote)
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', contentState: btoa(String.fromCharCode(...state)), updates: [], more: true }))
    expect(socket.sent.filter(value => value instanceof Uint8Array && value[0] === 1)).toHaveLength(0)
    socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
    let sentUpdates = 0
    for (let i = 0; i < socket.sent.length; i++) {
      const value = socket.sent[i]
      if (!(value instanceof Uint8Array) || value[0] !== 1) continue
      const view = new DataView(value.buffer, value.byteOffset, value.byteLength)
      const documentLength = view.getUint16(1)
      const updateOffset = 3 + documentLength
      const updateLength = view.getUint16(updateOffset)
      applyUpdate(remote, value.subarray(updateOffset + 2 + updateLength))
      socket.message(value.buffer)
      sentUpdates++
    }
    expect(sentUpdates).toBeLessThanOrEqual(129)
    expect(remote.getText('content').toString()).toBe('x'.repeat(1000))
    expect(document.getMap('properties').get('title')).toBe('Changed remotely')
    expect(encodeStateAsUpdate(remote)).toEqual(encodeStateAsUpdate(document))
    provider.destroy()
    document.destroy()
    remote.destroy()
  })

  describe('hidden tabs', () => {
    let visibility = 'visible'
    const setVisibility = (value: string) => {
      visibility = value
      document.dispatchEvent(new Event('visibilitychange'))
    }
    beforeEach(() => {
      visibility = 'visible'
      Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
    })
    afterEach(() => { Reflect.deleteProperty(document, 'visibilityState') })

    async function syncedProvider() {
      const { IssueCollaborationProvider } = await import('./issue-collaboration')
      const doc = new Doc()
      const provider = new IssueCollaborationProvider({ document: doc, workspaceKey: 'workspace', issueId: 'issue-1', documentId: 'document-1', viewer, seededWithoutServerState: false })
      return { provider, doc }
    }

    it.each(['visible', 'resumed', 'online', 'online with outbox'])('starts a fresh retry series when %s and survives ten busy joins', async (wake) => {
      const { IssueCollaborationProvider } = await import('./issue-collaboration')
      const doc = new Doc()
      const outboxScope = wake === 'online with outbox' ? 'busy-join' : undefined
      if (outboxScope) {
        recovery.append.mockResolvedValue(undefined)
        recovery.seal.mockResolvedValueOnce([]).mockImplementationOnce(async () => [{ id: 'collab_busy', update: encodeStateAsUpdate(doc) }])
        recovery.clear.mockResolvedValue(undefined)
      }
      const provider = new IssueCollaborationProvider({ document: doc, workspaceKey: 'workspace', documentId: 'document-1', viewer, seededWithoutServerState: false, outboxScope })
      const refuse = () => {
        const socket = MockWebSocket.instances.at(-1)!
        socket.open()
        socket.message(JSON.stringify({ type: 'error' }))
      }
      try {
        provider.start()
        for (let i = 0; i < 6; i++) {
          refuse()
          await vi.advanceTimersByTimeAsync(10_000)
        }
        expect(MockWebSocket.instances).toHaveLength(6)
        if (wake.startsWith('online')) window.dispatchEvent(new Event('online'))
        else {
          setVisibility('hidden')
          if (wake === 'resumed') vi.advanceTimersByTime(20_001)
          setVisibility('visible')
        }
        expect(MockWebSocket.instances).toHaveLength(7)
        refuse()
        vi.advanceTimersByTime(600)
        expect(MockWebSocket.instances).toHaveLength(8)

        doc.getText('content').insert(0, 'pending')
        const frames = () => MockWebSocket.instances.flatMap(socket => socket.sent.filter((value): value is Uint8Array => value instanceof Uint8Array && value[0] === 1))
        for (let i = 0; i < 10; i++) {
          const socket = MockWebSocket.instances.at(-1)!
          socket.open()
          socket.close(1013)
          await vi.advanceTimersByTimeAsync(10_000)
          expect(MockWebSocket.instances.at(-1)).not.toBe(socket)
        }
        expect(frames()).toHaveLength(0)
        const live = MockWebSocket.instances.at(-1)!
        live.open()
        live.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [], bodyDeltas: Boolean(outboxScope) }))
        expect(frames()).toHaveLength(1)
        const update = encodeStateAsUpdate(doc)
        expect(frames()[0].slice(-update.length)).toEqual(update)
        live.message(frames()[0].buffer)
        vi.advanceTimersByTime(15_000)
        expect(frames()).toHaveLength(1)
        expect(doc.getText('content').toString()).toBe('pending')
        expect(provider.isSynced()).toBe(true)
      } finally {
        provider.destroy()
        doc.destroy()
      }
    })

    it('releases the socket after a grace period in a hidden tab and reconnects when shown', async () => {
      const { provider, doc } = await syncedProvider()
      provider.start()
      const socket = MockWebSocket.instances[0]
      socket.open()
      socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
      setVisibility('hidden')
      vi.advanceTimersByTime(19_000)
      expect(socket.readyState).toBe(MockWebSocket.OPEN)
      setVisibility('visible')
      vi.advanceTimersByTime(60_000)
      expect(socket.readyState).toBe(MockWebSocket.OPEN)
      expect(MockWebSocket.instances).toHaveLength(1)

      setVisibility('hidden')
      vi.advanceTimersByTime(20_001)
      expect(socket.readyState).toBe(MockWebSocket.CLOSED)
      // No reconnect loop while hidden.
      vi.advanceTimersByTime(60_000)
      expect(MockWebSocket.instances).toHaveLength(1)
      setVisibility('visible')
      expect(MockWebSocket.instances).toHaveLength(2)
      MockWebSocket.instances[1].open()
      expect(JSON.parse(String(MockWebSocket.instances[1].sent[0]))).toMatchObject({ type: 'document.join', documentId: 'document-1' })
      provider.destroy()
      doc.destroy()
    })

    it('keeps the socket while local edits are unsent, then releases it', async () => {
      const { provider, doc } = await syncedProvider()
      provider.start()
      const socket = MockWebSocket.instances[0]
      socket.open()
      // Not synced yet, so the edit stays pending.
      doc.getText('content').insert(0, 'draft')
      setVisibility('hidden')
      vi.advanceTimersByTime(21_000)
      expect(socket.readyState).toBe(MockWebSocket.OPEN)
      socket.message(JSON.stringify({ type: 'document.sync', documentId: 'document-1', updates: [] }))
      const frame = socket.sent.find(value => value instanceof Uint8Array && value[0] === 1) as Uint8Array
      socket.message(frame.buffer)
      vi.advanceTimersByTime(5_001)
      expect(socket.readyState).toBe(MockWebSocket.CLOSED)
      provider.destroy()
      doc.destroy()
    })

    it('does not connect at all while opened in a background tab, and stops cleanly on close', async () => {
      visibility = 'hidden'
      const { provider, doc } = await syncedProvider()
      provider.start()
      expect(MockWebSocket.instances).toHaveLength(0)
      setVisibility('visible')
      expect(MockWebSocket.instances).toHaveLength(1)
      provider.stop()
      expect(MockWebSocket.instances[0].readyState).toBe(MockWebSocket.CLOSED)
      setVisibility('hidden')
      setVisibility('visible')
      expect(MockWebSocket.instances).toHaveLength(1)
      provider.destroy()
      doc.destroy()
    })
  })
})
