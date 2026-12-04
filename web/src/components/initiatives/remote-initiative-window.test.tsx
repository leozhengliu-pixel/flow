import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { makeBootstrap } from '@/test/fixtures'
import { SyncClient } from '@/lib/sync-client'
import { ApiError } from '@/lib/api-client'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { useRemoteInitiativeWindow } from './remote-initiative-window'
import type { Initiative, SyncManifest } from '@/types/flow'

const api = vi.hoisted(() => ({ readQueryWindow: vi.fn(), fetchSyncManifest: vi.fn() }))
vi.mock('@/lib/query-window-api', async original => ({ ...await original<typeof import('@/lib/query-window-api')>(), ...api }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), fetchSyncManifest: api.fetchSyncManifest }))
afterEach(() => vi.resetAllMocks())
function scope(capabilities = ['sync-v2', 'query-windows-v1']) {
  const core = makeBootstrap({ initiatives: [], projects: [] })
  const manifest: SyncManifest = { schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, authzEpoch: 'epoch', head: '0', capabilities, collections: {}, core }
  const client = new SyncClient(manifest, core.workspace.urlKey)
  api.fetchSyncManifest.mockResolvedValue(manifest)
  const data = client.adapt()
  const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
  return { client, wrapper }
}
const row = (id: string) => ({ id, name: id, labelIds: [] }) as unknown as Initiative
const result = (id: string, offset = 0) => ({ schema: 1, revision: '99', versions: { [id]: '1' }, authzEpoch: 'epoch', items: [row(id)], entries: [{ kind: 'initiative', key: id, id, depth: 0, childCount: 0 }], aggregates: { [id]: { projects: 23210, completed: 7100, needingUpdate: 6210, hasUpdates: false } }, total: 205, offset, hasMore: true, nextCursor: `cursor-${offset + 1}` })

describe('remote initiative windows', () => {
  it('keeps complete aggregates and selected row labels across page and filter changes', async () => {
    const { wrapper } = scope()
    api.readQueryWindow.mockResolvedValueOnce(result('first')).mockResolvedValueOnce(result('second', 1)).mockResolvedValueOnce(result('filtered'))
    const hook = renderHook(({ filter, selected }) => useRemoteInitiativeWindow({ schema: 1, view: filter }, selected), { wrapper, initialProps: { filter: 'active', selected: new Set<string>() } })
    await waitFor(() => expect(hook.result.current.page?.items[0].id).toBe('first'))
    expect(hook.result.current.page!.aggregates!.first.projects).toBe(23210)
    hook.rerender({ filter: 'active', selected: new Set(['first']) })
    await act(() => hook.result.current.load(1))
    expect(hook.result.current.selectedItems.map(item => item.name)).toEqual(['first'])
    hook.rerender({ filter: 'planned', selected: new Set(['first']) })
    await waitFor(() => expect(hook.result.current.page?.items[0].id).toBe('filtered'))
    expect(hook.result.current.index).toBe(0)
    expect(hook.result.current.selectedItems.map(item => item.name)).toEqual(['first'])
    hook.unmount()
  })
  it('discards a response that arrives after a filter change and cancels the previous request', async () => {
    const { wrapper } = scope()
    let finish!: (value: unknown) => void
    api.readQueryWindow.mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValueOnce(result('current'))
    const hook = renderHook(({ view }) => useRemoteInitiativeWindow({ schema: 1, view }, new Set()), { wrapper, initialProps: { view: 'active' } })
    await waitFor(() => expect(api.readQueryWindow).toHaveBeenCalledTimes(1))
    const signal = api.readQueryWindow.mock.calls[0][4] as AbortSignal
    hook.rerender({ view: 'planned' })
    await waitFor(() => expect(hook.result.current.page?.items[0].id).toBe('current'))
    await act(async () => finish(result('stale')))
    expect(signal.aborted).toBe(true)
    expect(hook.result.current.page?.items[0].id).toBe('current')
  })
  it('requires the query-window capability even on a Sync V2 server', () => {
    const { wrapper } = scope(['sync-v2'])
    const hook = renderHook(() => useRemoteInitiativeWindow({ schema: 1 }, new Set()), { wrapper })
    expect(hook.result.current.enabled).toBe(false)
    expect(api.readQueryWindow).not.toHaveBeenCalled()
  })

  it('restarts a conflicted continuation once and falls back if the first page also conflicts', async () => {
    const { wrapper, client } = scope()
    api.readQueryWindow.mockResolvedValueOnce(result('first')).mockRejectedValue(new ApiError('cursor changed', 409))
    const hook = renderHook(() => useRemoteInitiativeWindow({ schema: 1 }, new Set()), { wrapper })
    await waitFor(() => expect(hook.result.current.page?.items[0].id).toBe('first'))
    await act(() => hook.result.current.load(1))
    expect(api.readQueryWindow.mock.calls.map(([, , , cursor]) => cursor)).toEqual([undefined, 'cursor-1', undefined])
    expect(client.legacyRequired).toBe(true)
    expect(hook.result.current.error).toBeUndefined()
  })

  it('drops both the page and selected rows on epoch revocation', async () => {
    const { wrapper, client } = scope()
    api.readQueryWindow.mockResolvedValueOnce(result('initial')).mockResolvedValueOnce({ ...result('restricted'), authzEpoch: 'revoked' })
    const selected = new Set(['initial'])
    const hook = renderHook(({ view }) => useRemoteInitiativeWindow({ schema: 1, view }, selected), { wrapper, initialProps: { view: 'active' } })
    await waitFor(() => expect(hook.result.current.selectedItems.map(item => item.id)).toEqual(['initial']))
    hook.rerender({ view: 'planned' })
    await waitFor(() => expect(client.disposed).toBe(true))
    hook.rerender({ view: 'planned' })
    expect(hook.result.current.page).toBeUndefined()
    expect(hook.result.current.selectedItems).toEqual([])
  })
})
