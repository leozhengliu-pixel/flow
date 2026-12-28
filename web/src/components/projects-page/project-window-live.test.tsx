import { useEffect, useState, type ReactNode } from 'react'
import { act, cleanup, renderHook } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap, project, viewer } from '@/test/fixtures'
import { ApiError, cancelPendingReads } from '@/lib/api-client'
import { SyncClient, SyncResetRequired } from '@/lib/sync-client'
import { useMilestoneIssueProgress } from '@/components/issue/use-milestone-issue-progress'
import type { BootstrapData, Project, SyncManifest, SyncTransaction } from '@/types/flow'
import { useProjectQueryWindow } from './project-query-window'

const api = vi.hoisted(() => ({ fetchSyncManifest: vi.fn(), listIssueRecordGroups: vi.fn(), readQueryWindow: vi.fn() }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))
vi.mock('@/lib/query-window-api', async original => ({ ...await original<typeof import('@/lib/query-window-api')>(), readQueryWindow: api.readQueryWindow }))
afterEach(() => { cleanup(); vi.useRealTimers(); vi.restoreAllMocks(); vi.resetAllMocks() })

const first = { ...project, issueCount: 2, progress: 0, creator: viewer, createdAt: '2026-01-01', updatedAt: '2026-01-02' }
const second = { ...first, id: 'other', name: 'Other', issueCount: 1 }
const issue = { key: { kind: 'issue', id: 'i' }, version: '2', completeness: 'summary' as const, value: { id: 'i', project: { id: second.id } } }
function summary(p: Project) {
  const { id, name, slugId, icon, color, priority, priorityLabel, status, teamIds, dependencyIds, health, lead, creator, progress, createdAt, updatedAt } = p
  return { key: { kind: 'project', id }, version: '2', completeness: 'summary' as const, detailStale: true,
    value: { id, name, slugId, icon, color, priority, priorityLabel, status, teamIds, dependencyIds, health, lead, creator, progress, createdAt, updatedAt } }
}
function page(items: Project[] = [first, second], version = '1') {
  return { items, total: items.length, hasMore: false, authzEpoch: 'epoch', versions: Object.fromEntries(items.map(item => [item.id, version])) }
}
function pendingPage() {
  let resolve!: (value: ReturnType<typeof page>) => void
  let reject!: (error: Error) => void
  const promise = new Promise<ReturnType<typeof page>>((finish, fail) => { resolve = finish; reject = fail })
  return { promise, resolve, reject }
}
const tick = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

async function open(pin?: 'favorite' | 'detail') {
  vi.useFakeTimers()
  const favorites = pin === 'favorite' ? [{ id: 'favorite', userId: viewer.id, resourceId: first.id, resourceType: 'project', position: 0, createdAt: first.createdAt }] : []
  const core = makeBootstrap({ projects: [], issues: [], favorites, issueCollectionPaged: true })
  const manifest: SyncManifest = { schema: 2, head: '0', authzEpoch: 'epoch', workspaceId: core.workspace.id, viewerId: core.viewer.id, core,
    capabilities: ['sync-v2', 'query-windows-v1'], collections: {} }
  const changes = vi.fn()
  const client = new SyncClient(manifest, core.workspace.urlKey, { changes, batch: vi.fn(), page: vi.fn() })
  client.surface = 'projects-page'
  if (pin === 'detail') client.install([{ key: summary(first).key, version: '1', completeness: 'detail', value: { ...first } }])
  api.fetchSyncManifest.mockResolvedValue(manifest)
  api.readQueryWindow.mockResolvedValue(page())
  api.listIssueRecordGroups.mockImplementation(query => Promise.resolve({ groups: [{ value: 'm', count: query.filter ? 1 : 2 }] }))
  function Wrapper({ children }: { children: ReactNode }) {
    const [data, setData] = useState<BootstrapData | null>(() => client.adapt())
    useEffect(() => client.subscribe(() => setData(old => client.disposed ? null : client.adapt(old))), [])
    return <WorkspaceStoreProvider data={data} session={null} account={null}>{children}</WorkspaceStoreProvider>
  }
  const hook = renderHook((search?: string | null) => {
    const list = useProjectQueryWindow(core.workspace.urlKey, { window: { schema: 1, search: search ?? undefined } }, search !== null)
    const progress = useMilestoneIssueProgress(list.enabled ? core : undefined, [], [first.id], list.groupRefresh)
    return { ...list, progress: progress(first.id, 'm') }
  }, { wrapper: Wrapper })
  await tick(0)
  expect(hook.result.current.page?.items.map(row => row.issueCount)).toEqual([2, 1])
  let n = 0
  function transaction(fields: Partial<SyncTransaction> = {}) {
    const seq = String(++n)
    return { seq, txId: seq, upserts: [{ ...issue, version: seq }], removals: [], invalidations: [], ...fields }
  }
  async function send(fields?: Partial<SyncTransaction>) {
    await act(async () => { expect(client.applyFrame({ schema: 2, authzEpoch: 'epoch', transaction: transaction(fields) })).toBe(true) })
  }
  return { ...hook, client, send, changes, transaction }
}

it.each(['favorite', 'detail'] as const)('shows the new directory count over a same-version %s', async pin => {
  const { result, send, client } = await open(pin)
  api.readQueryWindow.mockResolvedValue(page([{ ...first, issueCount: 1 }, { ...second, issueCount: 2 }]))
  await send()
  await tick(2000)
  expect(result.current.page?.items.map(row => row.issueCount)).toEqual([1, 2])
  if (pin === 'detail') expect(client.getDetail(summary(first).key)?.description).toBe(first.description)
})

it('keeps the count while a newer partial project overtakes a window read', async () => {
  const { result, send } = await open()
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send({ upserts: [summary({ ...first, name: 'Renamed' })] })
  const newer = { ...first, name: 'Latest' }
  const next = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(next.promise)
  await send({ upserts: [{ ...summary(newer), version: '3' }] })
  await act(async () => pending.resolve(page()))
  expect(result.current.page?.items[0].issueCount).toBe(2)
  await act(async () => next.resolve(page([newer], '3')))
  expect(result.current.page?.items[0]).toMatchObject({ name: 'Latest', issueCount: 2 })
})

it('keeps the window count when a newer summary is installed before the response', async () => {
  const { result, send, client } = await open()
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  await act(async () => client.install([{ ...summary({ ...first, name: 'Latest' }), version: '3' }]))
  await act(async () => pending.resolve(page([first], '2')))
  expect(result.current.page?.items[0]).toMatchObject({ name: 'Latest', issueCount: 2 })
})

it('refreshes both ends of a move, customers and milestone groups on the first deadline', async () => {
  const { result, send } = await open('favorite')
  expect(result.current.progress).toBe(50)
  const moved = { ...page([{ ...second, issueCount: 2 }, { ...first, issueCount: 1 }], '2'), customerSummaries: { other: { customers: [{ id: 'c', important: true }] } } }
  api.readQueryWindow.mockResolvedValue(moved)
  api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'm', count: 1 }] })
  result.current.select([first.id], [first])
  await send({ upserts: [issue, summary(first), summary(second)] })
  await tick(1500)
  await send()
  await tick(499)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(result.current.page?.items.map(row => [row.id, row.issueCount])).toEqual([['other', 2], [first.id, 1]])
  expect(result.current.page?.customerSummaries).toEqual(moved.customerSummaries)
  expect(result.current.selectedProjects).toEqual([{ id: first.id, name: first.name }])
  expect(result.current.progress).toBe(100)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(4)
})

it('reads once more after an edit during a slow read, even without further frames', async () => {
  const { result, send } = await open()
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send()
  await tick(2000)
  expect(result.current.loading).toBe(false)
  await send({ upserts: [], removals: [{ key: issue.key, version: '3' }] })
  await act(async () => pending.resolve(page()))
  api.readQueryWindow.mockResolvedValue(page([{ ...first, issueCount: 0 }]))
  await tick(29999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(result.current.page?.items[0].issueCount).toBe(0)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
})

it('retries a failed background read without dropping the list', async () => {
  const { result, send } = await open()
  api.readQueryWindow.mockRejectedValueOnce(new Error('offline'))
  await send({ upserts: [], invalidations: ['issues'] })
  await tick(2000)
  expect(result.current.page?.items).toHaveLength(2)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
})

it('refreshes project changes immediately and covers only earlier issue marks', async () => {
  const { result, send } = await open()
  await tick(2000)
  await send()
  const renamed = { ...first, name: 'New name' }
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send({ upserts: [issue, summary(renamed)] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await send()
  await act(async () => pending.resolve(page([renamed], '2')))
  expect(result.current.page?.items[0].name).toBe('New name')
  await tick(2000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await tick(2000)
  const created = { ...first, id: 'new' }
  api.readQueryWindow.mockResolvedValue(page([created]))
  await send({ upserts: [summary(created)] })
  expect(result.current.page?.items[0].id).toBe('new')
  api.readQueryWindow.mockResolvedValue(page([]))
  await send({ upserts: [], invalidations: ['issues', 'projects'] })
  expect(result.current.page?.items[0].id).toBe('new')
  await tick(2000)
  expect(result.current.page?.items).toHaveLength(0)
})

it('classifies catch-up by transaction and keeps urgent work across a batch', async () => {
  const { client, changes, transaction } = await open()
  await tick(2000)
  async function catchUp(...transactions: SyncTransaction[]) {
    const head = transactions.at(-1)!.seq
    changes.mockResolvedValueOnce({ head, next: head, authzEpoch: 'epoch', transactions, hasMore: false, resyncRequired: false })
    await act(async () => client.catchUp())
  }
  await catchUp(transaction({ upserts: [issue, summary(first)] }))
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  await catchUp(transaction({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] }), transaction())
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(3000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
})

it('flushes overdue work on visibility and stops on navigation and unmount', async () => {
  const { result, send, unmount } = await open()
  api.readQueryWindow.mockResolvedValue({ ...page(), total: 3, hasMore: true, nextCursor: 'next' })
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await send()
  await tick(5000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await send()
  api.readQueryWindow.mockResolvedValue(page([second]))
  await act(async () => result.current.load(1))
  expect(result.current.page?.index).toBe(1)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await send()
  unmount()
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
})

it.each([401, 403])('clears on %i during the delay', async status => {
  const { result, client, send, changes } = await open()
  await send()
  changes.mockRejectedValueOnce(new ApiError('denied', status))
  await act(async () => { await expect(client.catchUp()).rejects.toThrow(SyncResetRequired) })
  expect(result.current.page).toBeUndefined()
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
})

it.each(['epoch', 'resync'])('clears a delayed window on %s', async reason => {
  const { result, send, client } = await open()
  await send()
  await act(async () => {
    expect(() => client.applyChanges({ next: '2', head: '2', transactions: [], hasMore: false,
      authzEpoch: reason === 'epoch' ? 'different' : 'epoch', resyncRequired: reason === 'resync' })).toThrow(SyncResetRequired)
  })
  expect(result.current.page).toBeUndefined()
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
})

it('treats unknown projects, removed fields, mixed changes and project removals as project edits', async () => {
  const { send } = await open()
  await tick(2000)
  await send({ upserts: [issue, summary({ ...first, id: 'unknown' })] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  const changed = summary(first)
  delete changed.value.lead
  await send({ upserts: [issue, changed] })
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await send({ invalidations: ['projectRelations'] })
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  api.readQueryWindow.mockResolvedValue(page([second]))
  await send({ removals: [{ key: summary(first).key, version: '4' }] })
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(5)
})

it('keeps a failed milestone read pending and clears on a denied retry', async () => {
  const { result, send } = await open()
  api.listIssueRecordGroups.mockRejectedValueOnce(new TypeError('offline'))
  await send()
  await tick(2000)
  expect(result.current.progress).toBe(50)
  api.listIssueRecordGroups.mockRejectedValueOnce(new ApiError('denied', 403))
  await tick(30000)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(6)
  expect(result.current.page).toBeUndefined()
})

it.each([400, 404, 409, 422, 425, 499])('stops after a permanent milestone refusal (%i)', async status => {
  const { result, send } = await open()
  api.listIssueRecordGroups.mockRejectedValue(new ApiError('refused', status))
  await send()
  await tick(2000)
  await tick(30000)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(4)
  expect(result.current.progress).toBe(50)
})

it.each([408, 429, 500, 503, 599])('retries a transient milestone failure (%i) on the shared timer', async status => {
  const { send } = await open()
  api.listIssueRecordGroups.mockRejectedValueOnce(new ApiError('temporary', status))
  await send()
  await tick(2000)
  await tick(29999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(6)
})

it('retries a failed urgent read within two seconds even during the issue cooldown, then spaces retries', async () => {
  const { result, send } = await open()
  await send()
  await tick(2000)
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise).mockRejectedValueOnce(new ApiError('unavailable', 503))
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  await send()
  await act(async () => pending.reject(new TypeError('offline')))
  expect(result.current.loading).toBe(false)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await tick(2000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  await tick(29999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(5)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(5)
})

it('navigates normally while a failed urgent read awaits retry', async () => {
  const { result, send } = await open()
  await tick(2000)
  api.readQueryWindow.mockResolvedValueOnce({ ...page(), total: 3, hasMore: true, nextCursor: 'next' })
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  api.readQueryWindow.mockRejectedValueOnce(new TypeError('offline'))
  await send({ invalidations: ['projects'] })
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  let navigation!: Promise<unknown>
  await act(async () => { navigation = result.current.load(1) })
  expect(result.current.loading).toBe(true)
  await tick(2500)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  await act(async () => { pending.resolve(page([second])); await navigation })
  expect(result.current.loading).toBe(false)
  expect(result.current.page?.index).toBe(1)
  expect(result.current.page?.items.map(item => item.id)).toEqual([second.id])
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
})

it('does not retry malformed milestone responses', async () => {
  const { send } = await open()
  api.listIssueRecordGroups.mockRejectedValue(new SyntaxError('invalid response'))
  await send()
  await tick(2000)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
})

it('finishes a refresh through repeated issue edits with project summaries', async () => {
  const { result, send, client, unmount } = await open()
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send()
  await tick(2000)
  const signal: AbortSignal = api.readQueryWindow.mock.calls[1][4]
  for (const version of ['2', '3', '4']) {
    await send({ upserts: [issue, { ...summary(first), version }, { ...summary(second), version }] })
  }
  expect(signal.aborted).toBe(false)
  expect(client.projectWindowRevision).toBe(0)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await act(async () => pending.resolve(page([{ ...first, issueCount: 3 }], '4')))
  expect(result.current.page?.items[0].issueCount).toBe(3)
  expect(client.get(summary(second).key)).toBeUndefined()
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  unmount()
  expect(client.get(summary(first).key)).toBeUndefined()
})

it('keeps the shown records across failure, cursor recovery and cancellation', async () => {
  const { result, send, client, unmount } = await open()
  const pending = pendingPage()
  api.readQueryWindow.mockRejectedValueOnce(new TypeError('offline'))
    .mockRejectedValueOnce(new ApiError('cursor changed', 409))
    .mockReturnValueOnce(pending.promise)
  await send()
  await tick(2000)
  expect(client.get(summary(first).key)).toBeDefined()
  await tick(30000)
  await send({ upserts: [issue, summary(first)] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  unmount()
  await act(async () => pending.resolve(page()))
  expect(client.get(summary(first).key)).toBeUndefined()
  expect(client.get(summary(second).key)).toBeUndefined()
  expect(result.current.window.retainedProjects).toBe(0)
})

it.each(['filter', 'retry', 'same page', 'next page'])('refreshes pending milestone progress on %s', async action => {
  const { result, send, rerender } = await open()
  await tick(2000)
  api.readQueryWindow.mockResolvedValue({ ...page(), hasMore: true, nextCursor: 'next', total: 4 })
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  expect(result.current.progress).toBe(50)
  api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'm', count: 1 }] })
  await send()
  api.readQueryWindow.mockResolvedValue(page())
  await act(async () => {
    if (action === 'filter') rerender('other')
    else if (action === 'retry') await result.current.retry()
    else await result.current.load(action === 'next page' ? 1 : 0)
  })
  expect(result.current.page?.index).toBe(action === 'next page' ? 1 : 0)
  expect(result.current.progress).toBe(100)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(6)
})

it.each(['favorite', 'detail'] as const)('uses the full directory row over a same-version %s after a project edit', async pin => {
  const { result, send, client } = await open(pin)
  await tick(2000)
  const old = { ...first, position: 2, startDate: '2026-01-01', targetDate: '2026-03-01' }
  await act(async () => client.install([{ ...summary(old), version: '2', value: old }]))
  const fresh = { ...first, position: 9, labelIds: ['label'], customers: ['c'], milestones: [
    { id: 'm', projectId: first.id, name: 'Release', description: '', createdAt: first.createdAt, updatedAt: first.updatedAt },
  ] }
  delete fresh.lead
  api.readQueryWindow.mockResolvedValue(page([fresh], '3'))
  const next = summary(fresh)
  delete next.value.lead
  await send({ upserts: [{ ...next, version: '3' }] })
  const row = result.current.page!.items[0]
  expect(row).toMatchObject({ position: 9, labelIds: ['label'], customers: ['c'], milestones: [{ id: 'm' }] })
  expect(row.lead).toBeUndefined()
  expect(row.startDate).toBeUndefined()
  expect(row.targetDate).toBeUndefined()
})

it.each(['total', 'completed'])('keeps both milestone counts together when the %s read fails', async failed => {
  const { result, send } = await open()
  api.listIssueRecordGroups.mockImplementation(query => {
    if (Boolean(query.filter) === (failed === 'completed')) return Promise.reject(new TypeError('offline'))
    return Promise.resolve({ groups: [{ value: 'm', count: query.filter ? 2 : 4 }] })
  })
  await send()
  await tick(2000)
  expect(result.current.progress).toBe(50)
  api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'm', count: 3 }] })
  await tick(30000)
  expect(result.current.progress).toBe(100)
})

it.each([
  ['deletion', ['trash']],
  ['SLA', ['issueSlas', 'slaEvents']],
  ['triage', ['triageAssignments', 'triageResponsibilities', 'issueSuggestions']],
  ['bulk edit', ['issueSlas', 'slaEvents', 'issueSuggestions']],
] as const)('keeps issue counts and milestone progress live after %s', async (_, kinds) => {
  const { client, send, result } = await open()
  api.readQueryWindow.mockResolvedValue(page([{ ...first, issueCount: 1 }], '2'))
  api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'm', count: 1 }] })
  await send({ upserts: [], invalidations: ['issues', ...kinds] })
  expect(client.head).toBe('1')
  expect(client.legacyRequired).toBe(false)
  await tick(1999)
  expect(result.current.page?.items[0].issueCount).toBe(2)
  await tick(1)
  expect(result.current.page?.items[0].issueCount).toBe(1)
  expect(result.current.progress).toBe(100)
  api.readQueryWindow.mockResolvedValue(page([{ ...first, issueCount: 0 }], '3'))
  await send({ upserts: [], invalidations: ['issues', ...kinds] })
  await tick(29999)
  expect(result.current.page?.items[0].issueCount).toBe(1)
  await tick(1)
  expect(result.current.page?.items[0].issueCount).toBe(0)
})

it('keeps project invalidations urgent during catch-up and skips unrelated issue metadata alone', async () => {
  const { client, changes, transaction, result, send } = await open()
  await send({ upserts: [], invalidations: ['trash', 'issueSuggestions'] })
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  expect(client.head).toBe('1')
  api.readQueryWindow.mockResolvedValue(page([{ ...first, issueCount: 1 }], '2'))
  changes.mockResolvedValueOnce({ head: '2', next: '2', authzEpoch: 'epoch', hasMore: false, resyncRequired: false,
    transactions: [transaction({ upserts: [], invalidations: ['issues', 'projects', 'trash', 'issueSuggestions'] })] })
  await act(async () => client.catchUp())
  expect(client.head).toBe('2')
  expect(result.current.page?.items[0].issueCount).toBe(1)
})

it('checks access before accepting issue metadata', async () => {
  const { client, transaction, result } = await open()
  await act(async () => {
    expect(() => client.applyFrame({ schema: 2, authzEpoch: 'changed', transaction: transaction({ invalidations: ['trash'] }) })).toThrow(SyncResetRequired)
  })
  expect(client.legacyRequired).toBe(false)
  expect(result.current.page).toBeUndefined()
})

it('leaves related deletion records out of the project cache', async () => {
  const { client, send } = await open()
  await send({
    upserts: [{ ...issue, key: { kind: 'trash', id: 'i' } }],
    removals: [{ key: { kind: 'issueSuggestions', id: 's' }, version: '1' }],
    invalidations: ['issues', 'asks', 'drafts', 'releases'],
  })
  expect(client.get({ kind: 'trash', id: 'i' })).toBeUndefined()
  expect(client.get({ kind: 'issueSuggestions', id: 's' })).toBeUndefined()
  await tick(2000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
})

it('cancels a live read on deactivation even when the response ignores the signal', async () => {
  const { rerender, send, client, result } = await open()
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  await send({ upserts: [], invalidations: ['projects'] })
  const signal: AbortSignal = api.readQueryWindow.mock.calls[1][4]
  const late = { ...first, id: 'late' }
  rerender(null)
  await act(async () => pending.resolve(page([late], '2')))
  expect.soft(signal.aborted).toBe(true)
  expect.soft(client.get(summary(late).key)).toBeUndefined()
  expect(result.current.page?.items.map(item => item.id)).not.toContain(late.id)
})

async function conflictingRefresh(conflicts: number) {
  const hook = await open()
  await tick(2000)
  const start = { ...page([first]), total: 2, hasMore: true, nextCursor: 'old' }
  api.readQueryWindow.mockResolvedValueOnce(start).mockResolvedValueOnce(page([second]))
  await hook.send({ upserts: [], invalidations: ['projects'] })
  await act(async () => { await hook.result.current.load(1) })
  expect(hook.result.current.page?.index).toBe(1)
  await tick(2000)
  api.readQueryWindow.mockClear()
  let generation = 0
  api.readQueryWindow.mockImplementation(async (_workspace, _kind, _query, cursor) => {
    if (generation++ < conflicts) throw new ApiError('cursor changed', 409)
    if (!cursor) return { ...start, nextCursor: 'fresh' }
    return page([{ ...second, issueCount: 5 }], '2')
  })
  await hook.send({ upserts: [], invalidations: ['projects'] })
  return hook
}

it('restarts at page one with capped backoff through repeated cursor changes', async () => {
  const { result, client } = await conflictingRefresh(7)
  const cursors = () => api.readQueryWindow.mock.calls.map(call => call[3])
  expect(cursors()).toEqual(['old', undefined])
  expect(result.current.enabled).toBe(true)
  const expected = cursors()
  for (const delay of [500, 1000, 2000, 4000, 8000, 8000]) {
    await tick(delay - 1)
    expect(cursors()).toEqual(expected)
    expect(result.current.page?.items[0].issueCount).toBe(1)
    await tick(1)
    expected.push(undefined)
    expect(cursors()).toEqual(expected)
  }
  expect(result.current.page).toMatchObject({ index: 0, offset: 0, items: [{ id: first.id }] })
  await act(async () => { await result.current.load(1) })
  expect(cursors()).toEqual([...expected, 'fresh'])
  expect(result.current.page?.index).toBe(1)
  expect(result.current.page?.items[0].issueCount).toBe(5)
  expect(client.disposed).toBe(false)
})

it.each(['leave', 'reset', 'denied'] as const)('cancels cursor recovery on %s', async reason => {
  const { result, client, rerender } = await conflictingRefresh(2)
  expect(result.current.enabled).toBe(true)
  if (reason === 'leave') rerender(null)
  if (reason === 'reset') act(() => client.requestReset())
  if (reason === 'denied') api.fetchSyncManifest.mockRejectedValueOnce(new ApiError('denied', 403))
  await tick(30000)
  expect(api.readQueryWindow.mock.calls.map(call => call[3])).toEqual(['old', undefined])
  if (reason !== 'leave') expect(result.current.page).toBeUndefined()
})

it('coalesces twenty project edits while a window read is in flight', async () => {
  const { send, result } = await open()
  await tick(2000)
  const pending = pendingPage()
  api.readQueryWindow.mockReturnValueOnce(pending.promise)
  for (let i = 0; i < 20; i++) {
    await send({ upserts: [{ ...summary({ ...first, name: 'Edit ' + i }), version: String(i + 2) }] })
    await tick(50)
  }
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await act(async () => pending.resolve(page()))
  api.readQueryWindow.mockResolvedValue(page([{ ...first, name: 'Edit 19', issueCount: 8 }], '21'))
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  expect(result.current.page?.items[0]).toMatchObject({ name: 'Edit 19', issueCount: 8 })
})

it('keeps the cursor retry deadline through edits and defers it while hidden', async () => {
  const { send, result } = await conflictingRefresh(3)
  await tick(400)
  await send({ upserts: [], invalidations: ['projectRelations'] })
  await tick(99)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await tick(5000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  expect(result.current.page?.index).toBe(0)
  await act(async () => { await result.current.load(1) })
  expect(api.readQueryWindow.mock.calls.at(-1)![3]).toBe('fresh')
  expect(result.current.page?.index).toBe(1)
})

it('holds hidden project edits for one visible refresh', async () => {
  const { send } = await open()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  await send({ upserts: [], invalidations: ['projectRelations'] })
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
})

it('leaves a permanent window error for manual retry', async () => {
  const { result, send } = await open()
  api.fetchSyncManifest.mockRejectedValueOnce(new ApiError('Invalid request', 400))
  await act(async () => { await result.current.retry() })
  expect(result.current.error).toBe('Invalid request')
  await send({ upserts: [], invalidations: ['projects'] })
  await tick(60000)
  expect(api.fetchSyncManifest).toHaveBeenCalledTimes(3)
})

it('keeps rows and accepts the next edit after a background 400', async () => {
  const { result, send } = await open()
  await tick(2000)
  api.readQueryWindow.mockRejectedValueOnce(new ApiError('Invalid request', 400))
  await send({ upserts: [], invalidations: ['projects'] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  expect(result.current.error).toBeUndefined()
  expect(result.current.page?.items).toHaveLength(2)
  api.readQueryWindow.mockResolvedValue(page([second]))
  await send({ upserts: [], invalidations: ['projects'] })
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(result.current.page?.items.map(item => item.id)).toEqual([second.id])
})

it.each(['first load', 'issue refresh'])('spaces project edits two seconds after the %s', async source => {
  const { send } = await open()
  if (source === 'issue refresh') {
    await send()
    await tick(2000)
  }
  const reads = source === 'issue refresh' ? 2 : 1
  expect(api.readQueryWindow).toHaveBeenCalledTimes(reads)
  await send({ upserts: [], invalidations: ['projects'] })
  await tick(1999)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(reads)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(reads + 1)
})

it.each([true, false])('waits for visibility and drops superseded milestone reads (window refresh %s)', async live => {
  const data = makeBootstrap({ issueCollectionPaged: true })
  vi.useFakeTimers()
  const refresh = live ? { revision: 1, onError: vi.fn() } : undefined
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  api.listIssueRecordGroups.mockResolvedValue({ groups: [] })
  const hook = renderHook((id: string) => useMilestoneIssueProgress(data, [], [id], refresh), { initialProps: first.id })
  hook.rerender(second.id)
  expect(api.listIssueRecordGroups).not.toHaveBeenCalled()
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  await tick(2000)
  expect(api.listIssueRecordGroups.mock.calls.map(([query]) => query.projectId)).toEqual([[second.id], [second.id]])
})

it.each([true, false])('cancels hidden milestone reads when signing out (window refresh %s)', async live => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const data = makeBootstrap({ issueCollectionPaged: true })
  const refresh = live ? { revision: 1, onError: vi.fn() } : undefined
  renderHook(() => useMilestoneIssueProgress(data, [], [first.id], refresh))
  await act(async () => cancelPendingReads())
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.listIssueRecordGroups).not.toHaveBeenCalled()
  if (refresh) expect(refresh.onError).not.toHaveBeenCalled()
})

it('drops a pending window refresh when signing out while hidden', async () => {
  const { send } = await open()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await send({ upserts: [summary({ ...first, updatedAt: '2026-01-03' })] })
  await tick(3000)
  await act(async () => cancelPendingReads())
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.readQueryWindow).toHaveBeenCalledOnce()
})

it('keeps the 30-second issue cooldown when async project progress commits in its own transaction, while real project edits stay immediate', async () => {
  const { send, client } = await open()
  await send()
  await tick(200)
  await send({ upserts: [{ ...summary(first), version: '3' }] })
  expect(client.projectWindowRevision).toBe(0)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  await tick(1799)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await send()
  await tick(200)
  await send({ upserts: [{ ...summary(first), version: '5' }] })
  expect(client.projectWindowRevision).toBe(0)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(29799)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
  await tick(2000)
  await send({ upserts: [{ ...summary({ ...first, updatedAt: '2026-01-03' }), version: '6' }] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(4)
  await tick(2000)
  await send({ upserts: [{ ...summary({ ...first, name: 'Edited', updatedAt: '2026-01-04' }), version: '7' }] })
  expect(api.readQueryWindow).toHaveBeenCalledTimes(5)
})

it('refreshes within the issue cooldown when project progress commits after the refresh', async () => {
  const { send, client } = await open()
  await send()
  await tick(2000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(1000)
  await send({ upserts: [{ ...summary(first), version: '3' }] })
  expect(client.projectWindowRevision).toBe(0)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
  await tick(30000)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(3)
})
