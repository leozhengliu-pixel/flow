import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap, project } from '@/test/fixtures'
import { SyncClient } from '@/lib/sync-client'
import { useProjectQueryWindow, useProjectWindowFilterCounts } from './project-query-window'
import { useProjectUpdateWindow } from './use-project-update-window'
import type { SyncManifest, ProjectUpdate } from '@/types/flow'
import { ApiError, cancelPendingReads, request } from '@/lib/api-client'
import { projectWindowSummary } from '@/lib/project-window-summary'
import { releaseQueryWindowBytes, retainedQueryWindowBytes, retainQueryWindowBytes, QUERY_DIRECTORY_MAX_BYTES } from '@/lib/query-window-budget'
import { PROJECT_WINDOW_RETRIES, projectWindowsFellBack } from '@/lib/project-window-fallback'

const api = vi.hoisted(() => ({ listProjectRecords: vi.fn(), fetchSyncManifest: vi.fn(), fetchSyncBatch: vi.fn(), listProjectUpdates: vi.fn() }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))
vi.mock('@/lib/query-window-api', async original => ({ ...await original<typeof import('@/lib/query-window-api')>(), readUpdateWindow: async (workspace: string, id: string, _cursor: string | undefined, signal: AbortSignal) => {
  const items = await api.listProjectUpdates(id, signal, workspace)
  return { schema: 1, items, total: items.length, offset: 0, revision: '1', authzEpoch: 'epoch-1', hasMore: false }
} }))
afterEach(() => { vi.unstubAllEnvs(); vi.resetAllMocks() })

function scope(principal = 'member', epoch = 'epoch-1', workspace = 'workspace') {
  const core = makeBootstrap()
  core.viewer = { ...core.viewer, id: principal }
  core.workspace = { ...core.workspace, id: workspace, urlKey: workspace }
  const manifest: SyncManifest = { schema: 2, workspaceId: workspace, viewerId: principal, core, authzEpoch: epoch, head: '0', capabilities: ['sync-v2'], collections: {} }
  const client = new SyncClient(manifest, workspace)
  client.surface = 'projects-page'
  const data = client.adapt()
  api.fetchSyncManifest.mockResolvedValue(manifest)
  api.fetchSyncBatch.mockImplementation(async (_workspace: string, keys: Array<{ kind: string; id: string }>) => ({ authzEpoch: epoch, items: keys.map(key => ({ key, version: '1', completeness: 'summary', value: { ...project, id: key.id } })) }))
  const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
  return { client, manifest, wrapper }
}

describe('scope and authorization barriers', () => {
  it.each(['admin', 'admin-private-outsider', 'member', 'guest-grant', 'private-outsider', 'sub-team', 'key-unrestricted', 'key-selected-empty', 'key-selected-set', 'old-slug'])('uses only the server projection and total for %s', async principal => {
    const { wrapper } = scope(principal)
    const empty = ['private-outsider', 'key-selected-empty'].includes(principal)
    api.listProjectRecords.mockResolvedValue({ items: empty ? [] : [project], total: empty ? 0 : 312, hasMore: !empty, nextCursor: empty ? undefined : 'authorized-position' })
    const hook = renderHook(() => useProjectQueryWindow('workspace', { q: 'old-slug', archived: 'all' }), { wrapper })
    await waitFor(() => expect(hook.result.current.page).toBeDefined())
    expect(hook.result.current.page!.items).toEqual(empty ? [] : [projectWindowSummary(project)])
    expect(hook.result.current.page!.total).toBe(empty ? 0 : 312)
    expect(api.listProjectRecords.mock.calls[0][2]).toBe('workspace')
  })

  it.each(['1', '2', '3'])('compares deletion version %s with the directory summary before accepting it', async version => {
    const { wrapper, client, manifest } = scope()
    const key = { kind: 'project', id: project.id }
    client.install([{ key, version, completeness: 'deleted' }])
    api.listProjectRecords.mockResolvedValueOnce({ items: [project], total: 1, hasMore: false })
      .mockResolvedValue({ items: [], total: 0, hasMore: false })
    api.fetchSyncBatch.mockResolvedValue({ authzEpoch: manifest.authzEpoch, items: [{ key, version: '2', completeness: 'summary', value: project }] })
    const hook = renderHook(() => useProjectQueryWindow('workspace', {}), { wrapper })
    await waitFor(() => expect(hook.result.current.page).toBeDefined())
    expect(hook.result.current.page!.items).toEqual(version === '1' ? [projectWindowSummary(project)] : [])
    expect(api.listProjectRecords).toHaveBeenCalledTimes(version === '1' ? 1 : 2)
  })

  it('rejects a late page after revocation, even if its request returned rows', async () => {
    const { wrapper, client, manifest } = scope()
    let finish!: (value: unknown) => void
    api.listProjectRecords.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const hook = renderHook(() => useProjectQueryWindow('workspace', {}), { wrapper })
    await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalled())
    api.fetchSyncManifest.mockResolvedValue({ ...manifest, authzEpoch: 'revoked' })
    await act(async () => { finish({ items: [project], total: 999, hasMore: false }) })
    await waitFor(() => expect(client.disposed).toBe(true))
    expect(hook.result.current.page).toBeUndefined()
    expect(hook.result.current.window.retainedProjects).toBe(0)
  })

  it('rejects a queued page when permission checking fails and never reports it as an empty directory', async () => {
    const { wrapper, client } = scope()
    api.listProjectRecords.mockRejectedValue(new ApiError('forbidden', 403))
    const hook = renderHook(() => useProjectQueryWindow('workspace', {}), { wrapper })
    await waitFor(() => expect(client.disposed).toBe(true))
    expect(hook.result.current.page).toBeUndefined()
    expect(client.legacyRequired).toBe(false)
  })

  it('tries a fresh first page once, then waits before retrying the directory', async () => {
    vi.useFakeTimers()
    try {
      const { wrapper, client } = scope()
      const conflict = new ApiError('cursor changed', 409)
      api.listProjectRecords.mockRejectedValueOnce(conflict).mockRejectedValueOnce(conflict)
        .mockResolvedValue({ items: [project], total: 1, hasMore: false })
      const hook = renderHook(() => useProjectQueryWindow('workspace', {}), { wrapper })
      await act(async () => { await vi.advanceTimersByTimeAsync(499) })
      expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
      expect(hook.result.current.enabled).toBe(true)
      expect(hook.result.current.loading).toBe(true)
      await act(async () => { await vi.advanceTimersByTimeAsync(1) })
      expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
      expect(hook.result.current.page?.items).toEqual([projectWindowSummary(project)])
      expect(projectWindowsFellBack(client)).toBe(false)
      expect(client.disposed).toBe(false)
      expect(hook.result.current.error).toBeUndefined()
    } finally {
      vi.useRealTimers()
    }
  })

  it('cancels a directory read when its picker closes', async () => {
    const { wrapper, client } = scope()
    let finish!: (value: unknown) => void
    api.listProjectRecords.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const hook = renderHook((active: boolean) => useProjectQueryWindow('workspace', {}, active), { wrapper, initialProps: true })
    await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalled())
    const signal = api.listProjectRecords.mock.calls[0][1] as AbortSignal
    hook.rerender(false)
    await act(async () => finish({ items: [project], total: 1, hasMore: false }))
    expect(signal.aborted).toBe(true)
    expect(api.fetchSyncBatch).not.toHaveBeenCalled()
    expect(client.get({ kind: 'project', id: project.id })).toBeUndefined()
    expect(hook.result.current.page).toBeUndefined()
  })

  it('cancels pages on unmount and never promotes their cursors', async () => {
    const { wrapper } = scope()
    api.listProjectRecords.mockImplementation(() => new Promise(() => {}))
    const hook = renderHook(() => useProjectQueryWindow('workspace', {}), { wrapper })
    await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalled())
    const signal = api.listProjectRecords.mock.calls[0][1] as AbortSignal
    hook.unmount()
    expect(signal.aborted).toBe(true)
  })

  it('loads only the open project updates and cancels the previous project on navigation', async () => {
    const { wrapper } = scope()
    const before = retainedQueryWindowBytes()
    const update = { id: 'update-1', body: 'Only this project' } as ProjectUpdate
    api.listProjectUpdates.mockResolvedValue([update])
    const hook = renderHook(({ id }) => useProjectUpdateWindow(id, []), { wrapper, initialProps: { id: 'p-1' } })
    await waitFor(() => expect(hook.result.current.items).toEqual([update]))
    const previousSignal = api.listProjectUpdates.mock.calls[0][1] as AbortSignal
    hook.rerender({ id: 'p-2' })
    await waitFor(() => expect(api.listProjectUpdates).toHaveBeenCalledTimes(2))
    expect(previousSignal.aborted).toBe(true)
    expect(api.listProjectUpdates.mock.calls.map(([id]) => id)).toEqual(['p-1', 'p-2'])
    expect(api.listProjectUpdates.mock.calls.every(([, , workspace]) => workspace === 'workspace')).toBe(true)
    expect(retainedQueryWindowBytes()).toBeGreaterThan(before)
    hook.unmount()
    expect(retainedQueryWindowBytes()).toBe(before)
  })

  it('does not overwrite the new preview when an old manifest check ignores cancellation', async () => {
    const { wrapper, manifest } = scope()
    let finish!: (value: SyncManifest) => void
    api.fetchSyncManifest.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    api.listProjectUpdates.mockImplementation(async (id: string) => [{ id, body: id }])
    const hook = renderHook(({ id }) => useProjectUpdateWindow(id, []), { wrapper, initialProps: { id: 'old' } })
    await waitFor(() => expect(api.fetchSyncManifest).toHaveBeenCalled())
    hook.rerender({ id: 'current' })
    await waitFor(() => expect(hook.result.current.items).toEqual([{ id: 'current', body: 'current' }]))
    await act(async () => finish(manifest))
    expect(hook.result.current.items).toEqual([{ id: 'current', body: 'current' }])
  })

  it('retries updates that change while loading a bounded number of times, then shows the panel error without a reset', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const { wrapper, client } = scope()
      api.listProjectUpdates.mockRejectedValue(new ApiError('Update changed while loading', 409))
      const hook = renderHook(() => useProjectUpdateWindow('p-1', []), { wrapper })
      await waitFor(() => expect(api.listProjectUpdates).toHaveBeenCalledTimes(1))
      await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
      await waitFor(() => expect(hook.result.current.error).toBe('Update changed while loading'))
      expect(api.listProjectUpdates).toHaveBeenCalledTimes(1 + PROJECT_WINDOW_RETRIES)
      expect(client.disposed).toBe(false)
      expect(projectWindowsFellBack(client)).toBe(false)
    } finally {
      vi.useRealTimers()
    }
  })

  it('uses the compatibility reads in place when an update preview cannot fit beside other query windows', async () => {
    const { wrapper, client } = scope()
    const otherWindow = {}
    expect(retainQueryWindowBytes(otherWindow, QUERY_DIRECTORY_MAX_BYTES - retainedQueryWindowBytes())).toBe(true)
    api.listProjectUpdates.mockResolvedValue([{ id: 'update', body: 'Preview' }])
    const legacy = [{ id: 'legacy-update', body: 'Loaded' } as ProjectUpdate]
    try {
      const hook = renderHook(() => useProjectUpdateWindow('p-1', legacy), { wrapper })
      await waitFor(() => expect(hook.result.current.enabled).toBe(false))
      expect(projectWindowsFellBack(client)).toBe(true)
      expect(client.disposed).toBe(false)
      expect(hook.result.current.items).toEqual(legacy)
      hook.unmount()
    } finally {
      releaseQueryWindowBytes(otherWindow)
    }
  })
})

it('coalesces dependency picker reads and defers them while hidden', async () => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  try {
    const { client, manifest } = scope()
    let data = client.adapt()
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    api.listProjectRecords.mockResolvedValue({ items: [project], total: 1, hasMore: false })
    const hook = renderHook(() => useProjectQueryWindow('workspace', { q: '' }), { wrapper })
    const edit = async (seq: string) => act(async () => {
      client.applyChanges({ head: seq, next: seq, authzEpoch: manifest.authzEpoch, resyncRequired: false, hasMore: false,
        transactions: [{ seq, txId: seq, upserts: [], removals: [], invalidations: ['projects'] }] })
      data = client.adapt(data)
      hook.rerender()
    })
    await act(async () => { await vi.advanceTimersByTimeAsync(0) })
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    await edit('1')
    await edit('2')
    expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('hidden')
    await act(async () => { await vi.advanceTimersByTimeAsync(5000) })
    expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('visible')
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
    hook.unmount()
  } finally { visibility.mockRestore(); vi.useRealTimers() }
})

it('waits for visibility before filter counts and their final manifest check', async () => {
  const { wrapper } = scope()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const show = () => act(async () => {
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
  })
  try {
    api.listProjectRecords.mockImplementation(async () => {
      visibility.mockReturnValue('hidden')
      return { items: [], total: 3, hasMore: false }
    })
    const options = { status: [{ id: 'started', label: 'Started' }] }
    const hook = renderHook(() => useProjectWindowFilterCounts(true, 'workspace', {}, options), { wrapper })
    expect(api.listProjectRecords).not.toHaveBeenCalled()
    await show()
    expect(api.listProjectRecords).toHaveBeenCalledOnce()
    expect(api.fetchSyncManifest).not.toHaveBeenCalled()
    await show()
    expect(api.fetchSyncManifest).toHaveBeenCalledOnce()
    expect(hook.result.current.status?.[0].count).toBe(3)
  } finally { visibility.mockRestore() }
})

it('cancels hidden project filter counts when signing out', async () => {
  const { wrapper, client } = scope()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  try {
    const options = { status: [{ id: 'started', label: 'Started' }] }
    renderHook(() => useProjectWindowFilterCounts(true, 'workspace', {}, options), { wrapper })
    await act(async () => cancelPendingReads())
    visibility.mockReturnValue('visible')
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    expect(api.listProjectRecords).not.toHaveBeenCalled()
    expect(projectWindowsFellBack(client)).toBe(false)
  } finally { visibility.mockRestore() }
})

it('opens the new workspace window on a hidden workspace switch', async () => {
  let data = scope().client.adapt()
  const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
  api.listProjectRecords.mockResolvedValue({ items: [project], total: 1, hasMore: false })
  const hook = renderHook((key: string) => useProjectQueryWindow(key, {}), { wrapper, initialProps: 'workspace' })
  await waitFor(() => expect(hook.result.current.page).toBeDefined())
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  try {
    data = scope('member', 'epoch-2', 'next').client.adapt()
    await act(async () => hook.rerender('next'))
    expect(api.listProjectRecords.mock.calls.map(call => call[2])).toEqual(['workspace', 'next'])
    expect(hook.result.current.page?.items).toHaveLength(1)
  } finally { visibility.mockRestore() }
})

it.each([409, 503])('opens updates once while hidden and stops retries with the session (%i)', async status => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  try {
    const { wrapper } = scope()
    const busy = vi.fn(async () => new Response(null, { status, headers: { 'Retry-After': '10' } }))
    vi.stubGlobal('fetch', busy)
    api.listProjectUpdates.mockImplementation((_id, signal) => request('/api/projects/p/updates', { signal }))
    renderHook(() => useProjectUpdateWindow('p', []), { wrapper })
    const tick = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    await tick(5000)
    expect(busy).toHaveBeenCalledOnce()
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await tick(4999)
    expect(busy).toHaveBeenCalledOnce()
    await tick(1)
    expect(busy).toHaveBeenCalledTimes(2)
    cancelPendingReads()
    expect(api.listProjectUpdates.mock.calls.at(-1)![1].aborted).toBe(true)
    await tick(60_000)
    expect(busy).toHaveBeenCalledTimes(2)
  } finally { visibility.mockRestore(); vi.unstubAllGlobals(); vi.useRealTimers() }
})
