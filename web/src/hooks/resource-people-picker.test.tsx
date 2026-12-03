import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { useResourceMentionDocuments, useResourcePeople } from '@/hooks/resource-pickers'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { loadResourcePeople } from '@/lib/resource-window-adapters'
import { ApiError } from '@/lib/api-client'
import type { FlowDocument } from '@/types/flow'

const api = vi.hoisted(() => ({ request: vi.fn() }))
vi.mock('@/lib/api-client', async importOriginal => ({ ...await importOriginal<object>(), request: api.request }))
afterEach(() => vi.resetAllMocks())
const peoplePage = (users: typeof viewer[], hasMore = false, next = '') => ({ items: users.map(user => ({ key: { kind: 'users', id: user.id }, version: '1', data: user })), revision: '1', authzEpoch: 'epoch', hasMore, next })

describe('people picker scope and completeness', () => {
  it('does not search without an active workspace', () => {
    const hook = renderHook(() => useResourcePeople([viewer]))
    expect(hook.result.current).toEqual([viewer])
    expect(api.request).not.toHaveBeenCalled()
  })

  it('follows every page, retaining the complete set for fuzzy search and explicit selection', async () => {
    api.request.mockResolvedValueOnce(peoplePage([viewer], true, 'next'))
      .mockResolvedValueOnce(peoplePage([teammate]))
    expect(await loadResourcePeople('workspace', new AbortController().signal)).toEqual([viewer, teammate])
    expect(api.request.mock.calls[1][0]).toContain('cursor=next')
    expect(api.request.mock.calls[1][1].headers).toEqual({ 'X-Workspace-Key': 'workspace' })
  })

  it('rejects a nonadvancing page instead of declaring a partial set complete', async () => {
    api.request.mockResolvedValue(peoplePage([viewer], true))
    await expect(loadResourcePeople('workspace', new AbortController().signal)).rejects.toThrow('did not advance')
  })

  it('retains a departed reference as inactive, and ignores a response from the previous viewer', async () => {
    let data = makeBootstrap()
    let finish!: (value: unknown) => void
    api.request.mockResolvedValueOnce(peoplePage([viewer]))
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    const view = renderHook(() => useResourcePeople(data.users), { wrapper })
    await waitFor(() => expect(view.result.current.find(user => user.id === teammate.id)?.active).toBe(false))
    api.request.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    data = makeBootstrap({ viewer: { ...viewer, id: 'other-viewer' } })
    view.rerender()
    await waitFor(() => expect(api.request).toHaveBeenCalledTimes(2))
    const oldSignal = api.request.mock.calls[1][1].signal as AbortSignal
    api.request.mockResolvedValueOnce(peoplePage([teammate]))
    data = makeBootstrap({ workspace: { ...data.workspace, id: 'other-workspace', urlKey: 'other-workspace' } })
    view.rerender()
    expect(oldSignal.aborted).toBe(true)
    await waitFor(() => expect(view.result.current.find(user => user.id === viewer.id)?.active).toBe(false))
    await act(async () => { finish(peoplePage([viewer])) })
    expect(view.result.current.find(user => user.id === viewer.id)?.active).toBe(false)
    view.unmount()
  })

  it('keeps intentionally restricted picker pools intact instead of adding workspace-wide candidates', () => {
    const data = makeBootstrap({ users: [viewer, teammate] })
    const users = [viewer]
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    const view = renderHook(() => useResourcePeople(users), { wrapper })
    expect(view.result.current).toBe(users)
    expect(api.request).not.toHaveBeenCalled()
  })

  it('uses authorized REST pages when resource windows are unavailable', async () => {
    api.request.mockRejectedValueOnce(new ApiError('Resource window unavailable', 501))
      .mockResolvedValueOnce({ nodes: [viewer], pageInfo: { hasNextPage: true, endCursor: 'next' } })
      .mockResolvedValueOnce({ nodes: [teammate], pageInfo: { hasNextPage: false } })
    expect(await loadResourcePeople('workspace', new AbortController().signal)).toEqual([viewer, teammate])
    expect(api.request.mock.calls.map(([path]) => path)).toEqual([
      '/api/resource-windows/members?collection=users&limit=50', '/api/users?first=50', '/api/users?first=50&after=next',
    ])
  })

  it('clears previously loaded candidates when a reopened picker is denied', async () => {
    const data = makeBootstrap({ users: [viewer] })
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    api.request.mockResolvedValueOnce(peoplePage([viewer, teammate]))
    const hook = renderHook(({ active }) => useResourcePeople(data.users, active), { wrapper, initialProps: { active: true } })
    await waitFor(() => expect(hook.result.current.map(user => user.id)).toEqual([viewer.id, teammate.id]))
    hook.rerender({ active: false })
    api.request.mockRejectedValueOnce(new ApiError('Workspace access revoked', 403))
    hook.rerender({ active: true })
    await waitFor(() => expect(hook.result.current).toEqual([]))
    expect(api.request).toHaveBeenCalledTimes(2)
  })

  it('uses the scoped document search result and clears it on revocation', async () => {
    const old = { id: 'old', title: 'Old notes' } as FlowDocument
    const doc = { id: 'new', title: 'New notes' } as FlowDocument
    const data = makeBootstrap({ documents: [old] })
    api.request.mockResolvedValueOnce({ nodes: [doc], pageInfo: { hasNextPage: false } })
    const hook = renderHook(({ active }) => useResourceMentionDocuments(data, active, 'notes'), { initialProps: { active: true } })
    await waitFor(() => expect(hook.result.current).toEqual([doc]))
    expect(api.request).toHaveBeenCalledWith('/api/documents?first=20&orderBy=updatedAt&query=notes', {
      headers: { 'X-Workspace-Key': data.workspace.urlKey }, signal: expect.any(AbortSignal),
    })
    hook.rerender({ active: false })
    api.request.mockRejectedValueOnce(new ApiError('Workspace access revoked', 403))
    hook.rerender({ active: true })
    await waitFor(() => expect(hook.result.current).toEqual([]))
    expect(api.request).toHaveBeenCalledTimes(2)
  })
})
