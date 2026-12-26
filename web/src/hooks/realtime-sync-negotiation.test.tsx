import { useEffect } from 'react'
import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { SyncClient } from '@/lib/sync-client'
import { SYNC_V2_STREAM_SCHEMA } from '@/lib/sync-wire'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import type { BootstrapData } from '@/types/flow'
import { useWorkspaceRealtime } from './use-workspace-realtime'

const transport = vi.hoisted(() => ({
  connect: vi.fn(), disconnect: vi.fn(), presence: vi.fn(), save: vi.fn(),
}))
vi.mock('@/lib/shared-realtime', () => ({ connectSharedRealtime: transport.connect }))
vi.mock('@/lib/api', () => ({ realtimeClientId: () => 'p13-client', updatePresence: transport.presence }))
vi.mock('@/lib/realtime-cache', () => ({ saveRealtimeCursor: transport.save }))

beforeEach(() => {
  vi.clearAllMocks()
  vi.stubGlobal('navigator', { sendBeacon: vi.fn() })
  transport.connect.mockReturnValue(transport.disconnect)
  transport.presence.mockResolvedValue([])
})
afterEach(() => { vi.useRealTimers(); vi.unstubAllEnvs(); vi.unstubAllGlobals() })

describe('realtime negotiation', () => {
  it('uses the fresh manifest head, applied delivery, and a separate stream namespace', () => {
    const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', viewerId: 'viewer', route: '/workspace/document/doc', syncV2: true, syncCursor: '9007199254740993', onRemoteSync: async () => {} }))
    const options = transport.connect.mock.calls[0][0]
    expect(options.schema).toBe(SYNC_V2_STREAM_SCHEMA)
    expect(options.cursor()).toBe('9007199254740993')
    const url = new URL(options.url(options.cursor()), 'http://localhost')
    expect(url.searchParams.get('sync')).toBe('2')
    expect(url.searchParams.get('since')).toBe('9007199254740993')
    view.unmount()
  })

  it.each(['projects-page', 'initiatives-page'])('keeps the %s stream separate from open issue history', surface => {
    const snapshot = { workspace: { id: 'workspace-id' }, sync: { surface, authzEpoch: 'current' } } as BootstrapData
    const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', viewerId: 'viewer', route: '/workspace/projects', snapshot, syncV2: true, syncCursor: '10', onRemoteSync: async () => {} }))
    const options = transport.connect.mock.calls[0][0]
    const { searchParams } = new URL(options.url(), 'http://localhost')
    expect(searchParams.get('authzEpoch')).toBe('current')
    expect(searchParams.get('surface')).toBe(surface)
    expect(searchParams.get('workspaceId')).toBe('workspace-id')
    expect(options.schema).not.toBe(SYNC_V2_STREAM_SCHEMA)
    view.unmount()
  })

  it('restores the legacy stream options when negotiation is absent', () => {
    const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', viewerId: 'viewer', route: '/workspace/inbox', onRemoteSync: async () => {} }))
    const options = transport.connect.mock.calls[0][0]
    expect(options.schema).not.toBe(SYNC_V2_STREAM_SCHEMA)
    expect(options.cursor()).toBeUndefined()
    expect(new URL(options.url(options.cursor()), 'http://localhost').searchParams.has('sync')).toBe(false)
    view.unmount()
  })

  it('checks the follower baseline and still invalidates queries on server resync', async () => {
    vi.useFakeTimers()
    const onRemoteSync = vi.fn(async () => {})
    const invalidation = vi.fn()
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidation)
    const view = renderHook(() => useWorkspaceRealtime({ workspaceKey: 'workspace', viewerId: 'viewer', route: '/workspace/document/doc', resourceWindow: true, onRemoteSync }))
    const { onMessage } = transport.connect.mock.calls[0][0]
    const acknowledge = vi.fn()
    try {
      onMessage({ data: JSON.stringify({ id: 'joining', type: 'resync' }), lastEventId: '', followerBaseline: true }, acknowledge)
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })
      expect(onRemoteSync).toHaveBeenLastCalledWith(expect.objectContaining({ type: 'sync.resource_baseline' }))
      expect(invalidation).not.toHaveBeenCalled()
      expect(acknowledge).toHaveBeenCalledTimes(1)

      onMessage({ data: JSON.stringify({ id: 'expired', type: 'workspace.resync_required' }), lastEventId: 'expired' }, acknowledge)
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })
      expect(onRemoteSync).toHaveBeenLastCalledWith(expect.objectContaining({ type: 'workspace.resync_required' }))
      expect(invalidation).toHaveBeenCalled()
      expect(acknowledge).toHaveBeenCalledTimes(2)
    } finally {
      view.unmount()
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidation)
    }
  })
})

it('signals directory edits and scope changes before queued metadata reads', () => {
  vi.useFakeTimers()
  const received: unknown[] = []
  const collect = (e: Event) => { received.push((e as CustomEvent).detail) }
  const workspaceKey = 'workspace'
  const view = renderHook(() => useWorkspaceRealtime({ workspaceKey, viewerId: 'viewer', route: '/workspace/projects', onRemoteSync: async () => {} }))
  window.addEventListener('flow:project-directory', collect)
  try {
    const { onMessage } = transport.connect.mock.calls[0][0]
    const emit = (type: string, aggregateId?: string, payload?: unknown) => onMessage({ data: JSON.stringify({ id: String(received.length), type, aggregateId, payload }) }, vi.fn())
    emit('issue.updated', 'issue')
    for (const type of ['project.created', 'project.updated', 'project.update_created', 'project.update_updated', 'project.update_deleted']) emit(type, 'project')
    emit('project.deleted', 'project')
    emit('project.deleted')
    emit('project.update_created')
    emit('project.created')
    emit('project.updated')
    emit('project.updated', 'project', { scopeChanged: true })
    emit('team_member.removed', 'member')
    emit('workspace.resync_required')
    expect(received).toEqual([
      ...Array(5).fill({ workspaceKey, force: false }),
      ...Array(4).fill({ workspaceKey, force: false }),
      ...Array(4).fill({ workspaceKey, force: true }),
    ])
  } finally { window.removeEventListener('flow:project-directory', collect); view.unmount() }
})

it.each(['people-directory', 'document-directory', 'trash-directory'])('waits for the new %s stream before catching up', async surface => {
  const connectedHeads: string[] = []
  const view = renderHook((baselineCursor: string) => {
    const { connected } = useWorkspaceRealtime({
      workspaceKey: 'workspace', viewerId: 'viewer', route: '/workspace/settings/members',
      snapshot: { workspace: { id: 'workspace' }, sync: { surface } } as BootstrapData,
      resourceWindow: true, baselineCursor, onRemoteSync: async () => {},
    })
    useEffect(() => { if (connected) connectedHeads.push(baselineCursor) }, [connected, baselineCursor])
  }, { initialProps: '1' })
  await act(async () => { transport.connect.mock.calls[0][0].onStatus(true) })
  view.rerender('2')
  expect(connectedHeads).toEqual(['1'])
  await act(async () => { transport.connect.mock.calls[1][0].onStatus(true) })
  expect(connectedHeads).toEqual(['1', '2'])
  view.unmount()
})

for (const surface of ['people-directory', 'document-directory', 'trash-directory'] as const) {
  it.each(['offline', 'resync', 'workspace.resync_required', 'workspace_member.updated', 'team.updated', 'team_member.updated', 'sync.delta'])(
    `retires a pending ${surface} immediately on %s`, type => {
      const core = makeBootstrap()
      const client = new SyncClient({ schema: 2, viewerId: core.viewer.id, workspaceId: core.workspace.id, core,
        authzEpoch: 'epoch', head: '1', capabilities: ['sync-v2', 'resource-windows'], collections: {} }, core.workspace.urlKey)
      client.surface = surface
      client.replacingBaseline = true
      const snapshot = client.adapt()
      const view = renderHook(() => useWorkspaceRealtime({
        workspaceKey: core.workspace.urlKey, viewerId: core.viewer.id, route: '/', snapshot,
        resourceWindow: true, baselineCursor: client.head, onRemoteSync: async () => {},
      }))
      const { onStatus, onMessage } = transport.connect.mock.calls[0][0]
      if (type === 'offline') onStatus(false)
      else onMessage({ data: JSON.stringify({ type, id: 'event', payload: { authzEpoch: 'changed' } }) }, vi.fn())
      view.unmount()
      expect(client.disposed).toBe(true)
    })
}
