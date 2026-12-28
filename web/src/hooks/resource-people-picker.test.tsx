import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { act, fireEvent, render, renderHook, screen, waitFor } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { ReactNode } from 'react'
import { useResourceMentionDocuments, useResourcePeople } from '@/hooks/resource-pickers'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import { PeopleMenuItems } from '@/components/property/people-menu-items'
import { I18nProvider } from '@/i18n/i18n'
import { SyncClient } from '@/lib/sync-client'
import { applyMemberStatusChange } from '@/lib/member-status-realtime'
import { loadResourceMembers, loadResourcePeople, loadResourceSummaries } from '@/lib/resource-window-adapters'
import { ApiError } from '@/lib/api-client'
import type { FlowDocument } from '@/types/flow'

const api = vi.hoisted(() => ({ request: vi.fn() }))
vi.mock('@/lib/api-client', async importOriginal => ({ ...await importOriginal<object>(), request: api.request }))
afterEach(() => vi.resetAllMocks())
const peoplePage = (users: typeof viewer[], hasMore = false, next = '') => ({ items: users.map(user => ({ key: { kind: 'users', id: user.id }, version: '1', data: user })), revision: '1', authzEpoch: 'epoch', hasMore, next })

describe('people picker scope and completeness', () => {
  it('uses first-visit workspace activity for initiative Owner without membership rows', async () => {
    const core = makeBootstrap({ users: [viewer, { ...teammate, active: false }], members: [] })
    const client = new SyncClient({ schema: 2, workspaceId: core.workspace.id, viewerId: viewer.id, authzEpoch: 'epoch', head: '1', core,
      collections: { user: { revision: '1', complete: true } }, capabilities: ['sync-v2', 'query-windows-v1'] }, core.workspace.urlKey)
    client.surface = 'initiatives-page'
    const data = client.adapt()
    render(<I18nProvider><WorkspaceStoreProvider data={data} session={null} account={null}>
      <DropdownMenu.Root defaultOpen><DropdownMenu.Trigger>Owner</DropdownMenu.Trigger><DropdownMenu.Content>
        <PeopleMenuItems users={data.users} emptyLabel="No owner" onSelect={vi.fn()}/>
      </DropdownMenu.Content></DropdownMenu.Root>
    </WorkspaceStoreProvider></I18nProvider>)
    expect(await screen.findByRole('menuitem', { name: viewer.displayName })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: teammate.displayName })).toBeNull()
    expect(api.request).not.toHaveBeenCalled()
  })

  it('reopens a complete workspace directory without paging and follows live changes and guest scope', () => {
    const users = [viewer, ...Array.from({ length: 4999 }, (_, i) => ({ ...teammate, id: `person-${i + 2}` }))]
    const members = users.map(user => ({ user, status: 'active' as const, role: 'member' as const, joinedAt: '' }))
    let data = makeBootstrap({ users, members, issueCollectionPaged: true })
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    const open = () => renderHook(() => useResourcePeople(data.users), { wrapper })
    api.request.mockImplementation(() => new Promise(() => {}))
    const first = open()
    expect(first.result.current).toEqual(users)
    first.unmount()
    const second = open()
    expect(second.result.current.at(-1)?.id).toBe('person-5000')
    data = applyMemberStatusChange(data, { userId: 'person-5000', status: 'departed' })
    second.rerender()
    expect(second.result.current.at(-1)?.active).toBe(false)
    const renamed = { ...users[1], displayName: 'New name' }
    data = makeBootstrap({ viewerRole: 'guest', users: [viewer, renamed], members: [members[0], { ...members[1], user: renamed }], issueCollectionPaged: true })
    second.rerender()
    expect(second.result.current).toEqual([viewer, renamed])
    expect(api.request).not.toHaveBeenCalled()
  })

  it('uses the complete user window and respects suspended members and disposal', async () => {
    const members = [{ user: teammate, role: 'member' as const, status: 'suspended' as const, joinedAt: '' }]
    const core = makeBootstrap({ users: [], members })
    const page = vi.fn().mockResolvedValue({ ...peoplePage([]), items: [viewer, teammate].map(value => ({ key: { kind: 'user', id: value.id }, version: '1', completeness: 'summary', value })) })
    const client = new SyncClient({ schema: 2, workspaceId: core.workspace.id, viewerId: viewer.id, authzEpoch: 'epoch', head: '1', core,
      collections: { user: { revision: '1', complete: false } }, capabilities: ['resource-windows'] }, core.workspace.urlKey, { page, batch: vi.fn(), changes: vi.fn() })
    const data = await loadResourceSummaries(client.adapt(), { kind: 'user' })
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    api.request.mockImplementation(() => new Promise(() => {}))
    const view = renderHook(() => useResourcePeople(data.users), { wrapper })
    expect(api.request).not.toHaveBeenCalled()
    expect(view.result.current).toEqual([viewer, { ...teammate, active: false }])
    client.dispose()
    view.rerender()
    expect(view.result.current).toEqual([])
  })

  it('asks the server when the project-list projection left out the memberships', async () => {
    const data = makeBootstrap({ users: [viewer, teammate], members: [], issueCollectionPaged: true })
    const wrapper = ({ children }: { children: ReactNode }) => <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
    api.request.mockResolvedValue(peoplePage([viewer]))
    const view = renderHook(() => useResourcePeople(data.users), { wrapper })
    await waitFor(() => expect(view.result.current.find(user => user.id === teammate.id)?.active).toBe(false))
    expect(api.request).toHaveBeenCalled()
  })

  it('reuses workspace memberships for document access', async () => {
    const members = [{ user: viewer, role: 'member' as const, status: 'active' as const, joinedAt: '' }]
    const data = makeBootstrap({ users: [viewer], members, issueCollectionPaged: true })
    api.request.mockResolvedValue(peoplePage([]))
    await expect(loadResourceMembers(data, new AbortController().signal)).resolves.toEqual(members)
    expect(api.request).not.toHaveBeenCalled()
  })

  it('offers a fresh retry when the owner menu needs a missing directory', async () => {
    const data = makeBootstrap({ users: [viewer] })
    api.request.mockRejectedValueOnce(new Error('Unavailable')).mockResolvedValueOnce(peoplePage([viewer, teammate]))
    render(<I18nProvider><WorkspaceStoreProvider data={data} session={null} account={null}>
      <DropdownMenu.Root defaultOpen><DropdownMenu.Trigger>Owner</DropdownMenu.Trigger><DropdownMenu.Content>
        <PeopleMenuItems users={data.users} selectedId={viewer.id} onSelect={vi.fn()}/>
      </DropdownMenu.Content></DropdownMenu.Root>
    </WorkspaceStoreProvider></I18nProvider>)
    fireEvent.click(await screen.findByText('Retry'))
    expect(await screen.findByRole('menuitem', { name: teammate.displayName })).toBeInTheDocument()
    expect(screen.queryByText('Retry')).toBeNull()
    expect(api.request).toHaveBeenCalledTimes(2)
  })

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
