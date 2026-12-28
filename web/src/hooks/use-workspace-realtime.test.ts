import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useWorkspaceRealtime } from './use-workspace-realtime'
import { AGENT_TASK_ACTIVITY_EVENT } from '@/lib/application-agents'
import { CODING_SESSION_EVENT } from '@/components/coding-sessions/coding-session-events'
import { PROJECT_PROGRESS_CHANGED, useProjectProgressHistory } from '@/components/project-detail/use-project-progress-history'
import { loadRealtimeCursor } from '@/lib/realtime-cache'
import type { BootstrapData } from '@/types/flow'
import { useDocumentAccess } from '@/components/documents/use-document-access'
import { documentViewerRole } from '@/components/documents/document-role'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { updatePresence } from '@/lib/api'

vi.mock('@/lib/api', async importOriginal => ({
  fetchProjectProgressHistory: (await importOriginal<typeof import('@/lib/api')>()).fetchProjectProgressHistory,
  realtimeClientId: () => 'tab-self',
  updatePresence: vi.fn(async () => []),
}))

class FakeEventSource {
  static all: FakeEventSource[] = []
  onopen: (() => void) | null = null
  onerror: (() => void) | null = null
  onmessage: ((event: { data: string; lastEventId: string }) => void) | null = null
  closed = false
  readonly url: string
  constructor(url: string) { this.url = url; FakeEventSource.all.push(this) }
  close() { this.closed = true }
  emit(id: string, event: Record<string, unknown>) {
    this.onmessage?.({ data: JSON.stringify({ id, ...event, createdAt: '2026-01-01T00:00:00Z' }), lastEventId: id })
  }
}

describe('useWorkspaceRealtime', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.mocked(updatePresence).mockClear()
    localStorage.clear()
    FakeEventSource.all = []
    vi.stubGlobal('EventSource', FakeEventSource)
    // Plain test environment: no cross-tab coordination, so the tab keeps its own stream.
    vi.stubGlobal('BroadcastChannel', undefined)
    Object.defineProperty(navigator, 'sendBeacon', { value: vi.fn(() => true), configurable: true })
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
  })

  it('publishes every heartbeat without rendering for another empty roster', async () => {
    const draws = vi.fn()
    const { result, unmount } = renderHook(() => {
      draws()
      return useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: viewer.id, route: '/acme', onRemoteSync: vi.fn() })
    })
    const beat = () => act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
    await act(async () => { FakeEventSource.all[0].onopen?.() })
    const empty = result.current.presence
    draws.mockClear()
    await beat()
    expect(updatePresence).toHaveBeenCalledTimes(2)
    expect.soft(draws.mock.calls.length).toBe(0)
    expect.soft(result.current.presence).toBe(empty)
    const joined = [{ clientId: 'other', user: teammate, lastSeenAt: new Date().toISOString() }]
    vi.mocked(updatePresence).mockResolvedValueOnce(joined)
    await beat()
    expect(result.current.presence).toEqual(joined)
    await beat()
    expect(result.current.presence).toEqual([])
    draws.mockClear()
    await beat()
    expect(draws.mock.calls.length).toBe(0)
    unmount()
  })

  it('applies own and remote events in order, skips presence echoes, and closes on unmount', async () => {
    const onRemoteSync = vi.fn(async () => undefined)
    const onJournalActivity = vi.fn()
    const { result, unmount } = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_0', onJournalActivity, onRemoteSync }))
    expect(FakeEventSource.all).toHaveLength(1)
    expect(FakeEventSource.all[0].url).toBe('/api/realtime/events?workspace=acme&issues=paged&since=evt_0')
    const stream = FakeEventSource.all[0]
    act(() => { stream.onopen?.() })
    expect(result.current.connected).toBe(true)
    act(() => {
      stream.emit('connected_1', { type: 'connected', payload: { presence: [{ clientId: 'other' }] } })
      stream.emit('evt_1', { type: 'issue.updated', aggregateId: 'i1', clientId: 'tab-self' })
      stream.emit('presence_1', { type: 'presence.updated', payload: { presence: [{ clientId: 'other' }, { clientId: 'x' }] } })
      stream.emit('evt_2', { type: 'comment.created', aggregateId: 'i1', clientId: 'someone-else' })
    })
    expect(result.current.presence).toEqual([{ clientId: 'other' }, { clientId: 'x' }])
    expect(onJournalActivity.mock.calls).toEqual([['u1', 'acme'], ['u1', 'acme']])
    await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    expect(onRemoteSync.mock.calls).toEqual([
      [{ id: 'evt_1', type: 'issue.updated', aggregateId: 'i1', clientId: 'tab-self', createdAt: '2026-01-01T00:00:00Z' }],
      [{ id: 'evt_2', type: 'comment.created', aggregateId: 'i1', clientId: 'someone-else', createdAt: '2026-01-01T00:00:00Z' }],
    ])
    // The resume cursor ignores the per-connection handshake id.
    expect(JSON.parse(localStorage.getItem('flow:realtime:applied:2:u1:acme') ?? '{}').cursor).toBe('evt_2')
    unmount()
    expect(stream.closed).toBe(true)
    expect(navigator.sendBeacon).toHaveBeenCalledWith('/api/realtime/presence?workspace=acme&issues=paged', expect.any(Blob))
  })

  it('checks access and refreshes for an anonymous erasure after reconnect', async () => {
    const onRemoteSync = vi.fn()
    const onJournalActivity = vi.fn()
    const { unmount } = renderHook(() => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: '10', onJournalActivity, onRemoteSync,
    }))
    act(() => FakeEventSource.all[0].onerror?.())
    await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    act(() => FakeEventSource.all[1].emit('11', { type: 'workspace_member.erased', seq: 11 }))
    expect(onJournalActivity).toHaveBeenCalledWith('u1', 'acme', true)
    await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    expect(onRemoteSync).toHaveBeenCalledWith(expect.objectContaining({ type: 'workspace_member.erased' }))
    unmount()
  })

  it('asks the journal to check access immediately on unshare', () => {
    const onJournalActivity = vi.fn()
    const { unmount } = renderHook(() => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: '10', onJournalActivity, onRemoteSync: vi.fn(),
    }))
    try {
      act(() => FakeEventSource.all[0].emit('11', { type: 'issue.unshared', aggregateId: 'i1' }))
      expect(onJournalActivity).toHaveBeenCalledWith('u1', 'acme', true)
    } finally { unmount() }
  })

  it('reconnects with the loaded ID and keeps the cursor with that workspace', async () => {
    const { rerender, unmount } = renderHook(({ id }) => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: '7',
      snapshot: { workspace: { id, urlKey: 'acme' } } as BootstrapData, onRemoteSync: vi.fn(),
    }), { initialProps: { id: 'first' } })
    const stream = FakeEventSource.all[0]
    expect(stream.url).toContain('workspaceId=first')
    act(() => stream.emit('8', { type: 'issue.updated', seq: 8 }))
    await act(async () => { await vi.advanceTimersByTimeAsync(400) })
    act(() => stream.onerror?.())
    await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    const resumed = FakeEventSource.all[1]
    expect(resumed.url).toContain('workspaceId=first')
    expect(resumed.url).toContain('since=8')
    rerender({ id: 'second' })
    expect(resumed.closed).toBe(true)
    expect(FakeEventSource.all[2].url).toContain('workspaceId=second')
    expect(loadRealtimeCursor('acme', 'u1', 2, 'first')).toBe('8')
    expect(loadRealtimeCursor('acme', 'u1', 2, 'second')).toBeUndefined()
    unmount()
  })

  it('ignores the stored cursor and reopens for another workspace on switch', async () => {
    localStorage.setItem('flow:realtime:acme', JSON.stringify({ workspaceKey: 'acme', cursor: 'evt_9', updatedAt: 'x' }))
    const onRemoteSync = vi.fn(async () => undefined)
    const { rerender, unmount } = renderHook(({ workspaceKey }) => useWorkspaceRealtime({ workspaceKey, viewerId: 'u1', route: '/', onRemoteSync }), { initialProps: { workspaceKey: 'acme' } })
    expect(FakeEventSource.all[0].url).toBe('/api/realtime/events?workspace=acme&issues=paged')
    rerender({ workspaceKey: 'globex' })
    expect(FakeEventSource.all[0].closed).toBe(true)
    expect(FakeEventSource.all).toHaveLength(2)
    expect(FakeEventSource.all[1].url).toBe('/api/realtime/events?workspace=globex&issues=paged')
    unmount()
    expect(FakeEventSource.all[1].closed).toBe(true)
  })

  it('combines live issue routes without leaving and publishes the final route on return', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    const { rerender, unmount } = renderHook(({ slug, remote, id }) => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: 'u1', route: '/acme/issue/' + id + '/' + slug, issueId: id,
      remoteRoute: remote, baselineCursor: 'evt_0', onRemoteSync: vi.fn(),
    }), { initialProps: { slug: 'initial', remote: false, id: 'i1' } })
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const reads = vi.mocked(updatePresence)
    reads.mockClear()
    for (let i = 0; i < 20; i++) {
      rerender({ slug: String(i), remote: true, id: 'i1' })
      await advance(500)
      if (i === 7) expect(reads.mock.calls.length).toBeGreaterThan(1)
    }
    await advance(2500)
    expect(navigator.sendBeacon).not.toHaveBeenCalled()
    expect(reads.mock.calls.length).toBeLessThanOrEqual(6)
    expect(reads).toHaveBeenLastCalledWith('tab-self', 'i1', '/acme/issue/i1/19')
    reads.mockClear()
    visibility.mockReturnValue('hidden')
    rerender({ slug: 'hidden', remote: true, id: 'i1' })
    await advance(3500)
    expect(reads).not.toHaveBeenCalled()
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await advance(50)
    expect(reads).toHaveBeenLastCalledWith('tab-self', 'i1', '/acme/issue/i1/hidden')
    rerender({ slug: 'pending', remote: true, id: 'i1' })
    rerender({ slug: 'mine', remote: false, id: 'i1' })
    expect(reads).toHaveBeenLastCalledWith('tab-self', 'i1', '/acme/issue/i1/mine')
    rerender({ slug: 'new', remote: false, id: 'i2' })
    await advance(3000)
    expect(reads).toHaveBeenCalledTimes(3)
    expect(navigator.sendBeacon).toHaveBeenCalledOnce()
    unmount()
  })

  it.each(['departure', 'disconnect'])('keeps a %s during queued renames when an earlier heartbeat finishes', async change => {
    const { result, rerender, unmount } = renderHook((route: string) => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: viewer.id, issueId: 'one', route, remoteRoute: true, baselineCursor: '10', onRemoteSync: vi.fn(),
    }), { initialProps: '/acme/issue/one' })
    const stream = FakeEventSource.all[0]
    const rows = [{ clientId: 'other', user: teammate, issueId: 'one', lastSeenAt: new Date().toISOString() }]
    await act(async () => { stream.onopen?.() })
    act(() => stream.emit('connected_1', { type: 'connected', payload: { presence: rows } }))
    expect(result.current.presence).toEqual(rows)
    let finish!: () => void
    vi.mocked(updatePresence).mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(rows) }))
    rerender('/acme/issue/first')
    rerender('/acme/issue/second')
    act(() => {
      if (change === 'disconnect') stream.onerror?.()
      else stream.emit('presence_2', { type: 'presence.updated', payload: { presence: [] } })
    })
    expect.soft(result.current.presence).toEqual([])
    await act(async () => finish())
    expect(result.current.presence).toEqual([])
    unmount()
  })

  it('cancels a hidden route across sleep, workspace changes and sign-out', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    const { rerender, unmount } = renderHook(({ workspaceKey, route }) => useWorkspaceRealtime({
      workspaceKey, route, issueId: 'one', remoteRoute: true, viewerId: workspaceKey && viewer.id, onRemoteSync: vi.fn(),
    }), { initialProps: { workspaceKey: 'acme' as string | undefined, route: '/acme/issue/one' }, reactStrictMode: true })
    const reads = vi.mocked(updatePresence).mockClear()
    visibility.mockReturnValue('hidden')
    rerender({ workspaceKey: 'acme', route: '/acme/issue/renamed' })
    vi.setSystemTime(Date.now() + 60_000)
    rerender({ workspaceKey: 'other', route: '/other/issue/one' })
    rerender({ workspaceKey: 'other', route: '/other/issue/renamed' })
    rerender({ workspaceKey: undefined, route: '/login' })
    visibility.mockReturnValue('visible')
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(21_000)
    })
    expect(reads.mock.calls).toEqual([['tab-self', 'one', '/other/issue/one']])
    unmount()
  })

  it('uses the latest address for a heartbeat and departure during queued renames', async () => {
    const { rerender, unmount } = renderHook(({ route, issueId }) => useWorkspaceRealtime({
      workspaceKey: 'acme', viewerId: 'u1', route, issueId, remoteRoute: true, onRemoteSync: vi.fn(),
    }), { initialProps: { route: '/acme/issue/initial', issueId: 'i1' } })
    await act(async () => { await vi.advanceTimersByTimeAsync(19_900) })
    rerender({ route: '/acme/issue/first', issueId: 'i1' })
    rerender({ route: '/acme/issue/next', issueId: 'i1' })
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    expect.soft(updatePresence).toHaveBeenLastCalledWith('tab-self', 'i1', '/acme/issue/next')
    rerender({ route: '/acme/issue/last', issueId: 'i1' })
    rerender({ route: '/acme/issue/other', issueId: 'i2' })
    await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
    expect(updatePresence).toHaveBeenLastCalledWith('tab-self', 'i2', '/acme/issue/other')
    const [[, body]] = vi.mocked(navigator.sendBeacon).mock.calls
    unmount()
    vi.useRealTimers()
    const text = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = () => reject(reader.error)
      reader.readAsText(body as Blob)
    })
    expect(JSON.parse(text)).toEqual({ clientId: 'tab-self', issueId: 'i1', route: '/acme/issue/last', active: false })
  })

  it('refreshes issue presence and sends the inactive presence to the paged endpoint on leave', async () => {
    const route = '/acme/issue/ACME-1'
    const { unmount } = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route, issueId: 'i1', onRemoteSync: vi.fn() }))
    await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
    expect(vi.mocked(updatePresence).mock.calls).toEqual([['tab-self', 'i1', route], ['tab-self', 'i1', route]])
    unmount()
    const calls = vi.mocked(navigator.sendBeacon).mock.calls
    expect(calls).toEqual([['/api/realtime/presence?workspace=acme&issues=paged', expect.any(Blob)]])
    const body = calls[0][1] as Blob
    expect(body.type).toBe('application/json')
    vi.useRealTimers()
    const text = await new Promise<string>((resolve, reject) => {
      const reader = new FileReader()
      reader.onload = () => resolve(String(reader.result))
      reader.onerror = () => reject(reader.error)
      reader.readAsText(body)
    })
    expect(JSON.parse(text)).toEqual({ clientId: 'tab-self', issueId: 'i1', route, active: false })
  })

  it('refreshes agent task panels and coding session views on a resync, not only the workspace', async () => {
    const onRemoteSync = vi.fn(async () => undefined)
    const tasks: unknown[] = []
    const sessions: unknown[] = []
    const onTask = (event: Event) => tasks.push((event as CustomEvent).detail)
    const onSession = (event: Event) => sessions.push((event as CustomEvent).detail)
    window.addEventListener(AGENT_TASK_ACTIVITY_EVENT, onTask)
    window.addEventListener(CODING_SESSION_EVENT, onSession)
    try {
      const { unmount } = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_0', onRemoteSync }))
      const stream = FakeEventSource.all[0]
      act(() => {
        stream.emit('agent_t1_3', { type: 'agent_task.updated', aggregateId: 'i1', payload: { taskId: 't1' } })
        stream.emit('coding_s1_2_1', { type: 'coding_session.updated', aggregateId: 's1', payload: { agentSessionId: 't1', issueId: 'i1' } })
      })
      expect(tasks).toEqual(['i1'])
      expect(sessions).toEqual([{ sessionId: 's1', agentSessionId: 't1', issueId: 'i1' }])
      // Pushes missed while disconnected: the server cannot replay them.
      act(() => { stream.emit('resync_1', { type: 'workspace.resync_required' }) })
      expect(tasks).toEqual(['i1', ''])
      expect(sessions).toEqual([{ sessionId: 's1', agentSessionId: 't1', issueId: 'i1' }, { sessionId: '' }])
      await act(async () => { await vi.advanceTimersByTimeAsync(400) })
      expect(onRemoteSync).toHaveBeenCalledWith(expect.objectContaining({ type: 'workspace.resync_required' }))
      unmount()
    } finally {
      window.removeEventListener(AGENT_TASK_ACTIVITY_EVENT, onTask)
      window.removeEventListener(CODING_SESSION_EVENT, onSession)
    }
  })

  it('keeps confirmed access through a resync until a new answer arrives', async () => {
    const confirmed = { documentId: 'doc', viewerRole: 'viewer', canManage: false, level: 'restricted' }
    let finish!: (response: Response) => void
    const fetch = vi.fn()
      .mockResolvedValueOnce(Response.json(confirmed))
      .mockReturnValueOnce(new Promise<Response>(resolve => { finish = resolve }))
      .mockResolvedValueOnce(Response.json({ documentId: 'doc', viewerRole: 'commenter' }))
    vi.stubGlobal('fetch', fetch)
    const data = makeBootstrap({ viewerRole: 'member' })
    const { result } = renderHook(() => {
      useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: viewer.id, route: '/acme/document/doc', baselineCursor: 'evt_0', onRemoteSync: async () => undefined })
      return useDocumentAccess('doc', true).state
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    expect(result.current.access?.viewerRole).toBe('viewer')
    const resync = async (id: string, type: string) => act(async () => {
      FakeEventSource.all[0].emit(id, { type })
      await vi.advanceTimersByTimeAsync(100)
    })
    await resync('resync_1', 'workspace.resync_required')
    expect(result.current.access).toEqual(confirmed)
    await act(async () => { finish(Response.json({}, { status: 503 })) })
    expect(result.current.status).toBe('error')
    expect(result.current.access).toEqual(confirmed)
    const grant = { id: 'grant', documentId: 'doc', subjectType: 'user', subjectId: viewer.id, role: 'editor', createdAt: '', updatedAt: '' } as const
    const replacement = { creator: teammate, permissions: [grant], teamIds: [] }
    expect(documentViewerRole(data, replacement)).toBe('editor')
    expect(documentViewerRole(data, replacement, result.current.access?.viewerRole)).toBe('viewer')
    await resync('resync_2', 'resync')
    expect(result.current.access?.viewerRole).toBe('commenter')
    expect(fetch.mock.calls.map(([url]) => url)).toEqual(Array(3).fill('/api/documents/doc/access'))
  })

  it('announces an updated project progress history on arrival, although a later project event replaces the queued one', async () => {
    const changes: unknown[] = []
    const listen = (event: Event) => { changes.push((event as CustomEvent).detail) }
    window.addEventListener(PROJECT_PROGRESS_CHANGED, listen)
    try {
      renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_0', onRemoteSync: vi.fn(async () => undefined) }))
      const entity = { id: 'p1', name: 'Delivery' }
      act(() => {
        FakeEventSource.all[0].emit('evt_1', { type: 'project.updated', aggregateId: 'p1', payload: { progressHistory: true, entity } })
        FakeEventSource.all[0].emit('evt_2', { type: 'project.updated', aggregateId: 'p1', payload: { entity } })
      })
      expect(changes).toEqual([{ workspaceKey: 'acme', projectId: 'p1' }])
    } finally {
      window.removeEventListener(PROJECT_PROGRESS_CHANGED, listen)
    }
  })

  it('expires only the updated project history when no chart is mounted', async () => {
    let completed = 0
    const fetch = vi.fn(async () => Response.json({
      issueCountHistory: [], scopeHistory: [], inProgressScopeHistory: [], progressHistory: [],
      completedScopeHistory: [{ date: '2026-11-01', value: completed }],
    }))
    vi.stubGlobal('fetch', fetch)
    renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_0', onRemoteSync: async () => undefined }))
    const read = async (workspace: string, project: string) => {
      const chart = renderHook(() => useProjectProgressHistory(workspace, 'u1', project, '2026-11-01', 'same-revision'))
      await act(async () => { await vi.advanceTimersByTimeAsync(0) })
      const value = chart.result.current.history?.completedScopeHistory[0].value
      chart.unmount()
      return value
    }
    expect(await read('acme', 'p1')).toBe(0)
    expect(await read('acme', 'p2')).toBe(0)
    expect(await read('other', 'p1')).toBe(0)
    completed = 1
    act(() => { FakeEventSource.all[0].emit('evt_1', { type: 'project.updated', aggregateId: 'p1', payload: { progressHistory: true } }) })
    expect(await read('acme', 'p1')).toBe(1)
    expect(await read('acme', 'p2')).toBe(0)
    expect(await read('other', 'p1')).toBe(0)
    expect(fetch).toHaveBeenCalledTimes(4)
    // A delta and a resync do not name the updated projects.
    completed = 2
    act(() => { FakeEventSource.all[0].emit('evt_2', { type: 'sync.delta' }) })
    expect(await read('acme', 'p1')).toBe(2)
    completed = 3
    act(() => { FakeEventSource.all[0].emit('evt_3', { type: 'resync' }) })
    expect(await read('acme', 'p1')).toBe(3)
    expect(await read('other', 'p1')).toBe(0)
  })

  it('resumes a dropped stream from the instance-tagged id and hands the server resync to the workspace sync', async () => {
    const onRemoteSync = vi.fn(async () => undefined)
    const { unmount } = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_40~3f2a9c01d4e5', onRemoteSync }))
    const first = FakeEventSource.all[0]
    act(() => {
      first.onopen?.()
      // With several API instances the server tags stream ids with its instance.
      first.emit('connected_1', { type: 'connected', payload: { presence: [], cursor: 41 } })
      first.emit('evt_41~3f2a9c01d4e5', { type: 'issue.updated', aggregateId: 'i1', clientId: 'other' })
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    expect(onRemoteSync).toHaveBeenLastCalledWith(expect.objectContaining({ type: 'issue.updated', aggregateId: 'i1' }))
    // The connection drops; more than the server's replay window changes meanwhile.
    act(() => { first.onerror?.() })
    await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
    expect(FakeEventSource.all).toHaveLength(2)
    const second = FakeEventSource.all[1]
    expect(new URL(second.url, 'http://flow.test').searchParams.get('since')).toBe('evt_41~3f2a9c01d4e5')
    // What the server answers for a cursor outside its window (or another instance's).
    act(() => {
      second.onopen?.()
      second.emit('connected_2', { type: 'connected', payload: { presence: [], cursor: 340 } })
      second.emit('resync_1~3f2a9c01d4e5', { type: 'workspace.resync_required' })
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
    expect(onRemoteSync).toHaveBeenLastCalledWith(expect.objectContaining({ type: 'workspace.resync_required' }))
    unmount()
  })

  it('applies a burst of self-contained issue patches in one task, but yields around events that fetch', async () => {
    const order: string[] = []
    const onRemoteSync = vi.fn(async (event: { id: string }) => { order.push(event.id) })
    renderHook(() => useWorkspaceRealtime({ workspaceKey: 'acme', viewerId: 'u1', route: '/acme', baselineCursor: 'evt_0', onRemoteSync }))
    const stream = FakeEventSource.all[0]
    const patch = (id: string) => stream.emit(id, { type: 'issue.updated', aggregateId: id, payload: { issue: { id, identifier: 'A-1' } }, clientId: 'other' })
    act(() => {
      patch('p1'); patch('p2'); patch('p3')
      stream.emit('comment_1', { type: 'label.created', aggregateId: 'x', clientId: 'other' })
      patch('p4')
      // A macrotask queued behind the drain: it only runs once the drain yields.
      setTimeout(() => order.push('yield'), 80)
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(80) })
    // The three patches ran back to back (before the queued macrotask); the next, non-patch event waited for a new task.
    expect(order).toEqual(['p1', 'p2', 'p3', 'yield'])
    await act(async () => { await vi.advanceTimersByTimeAsync(10) })
    expect(order).toEqual(['p1', 'p2', 'p3', 'yield', 'comment_1', 'p4'])
  })
})
