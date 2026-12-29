import { ApiError, cancelPendingReads } from '@/lib/api-client'
import { retryRead } from '@/lib/read-retry'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { useBoardEstimateTotals } from '@/components/issue-explorer/use-board-estimate-totals'
import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { useIssuesById } from '@/components/issue/use-issues-by-id'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { useInsightSource } from '@/components/issue-explorer/use-insight-source'
import { useTriageCounts } from '@/components/triage/use-triage-count'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { useIssueRecordGroupBatch } from './use-issue-record-groups'
import { useScopedIssueRecords } from './use-scoped-issue-records'

const data = makeBootstrap({ issueCollectionPaged: true, issues: [], teamSettings: { 'team-1': { triageEnabled: true, estimateType: 'fibonacci' } } as never })
const advance = async (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const invalidate = (force = true) => act(() => {
  window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force } }))
})

let status: number
const read = vi.fn(async (url: string) => {
  if (status !== 200) return Response.json({ error: 'unavailable' }, { status })
  const count = read.mock.calls.length
  const issue = makeIssue({ title: String(count) })
  if (url.includes('/groups?')) return Response.json({ groups: [{ value: 'team-1', count, estimatePoints: count }] })
  return Response.json(url.includes('/issue-records?') ? { items: [issue] } : issue)
})
beforeEach(() => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  read.mockClear()
  status = 200
  vi.stubGlobal('fetch', read)
})
afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers() })

it('does not store workspace generations for inactive scopes', () => {
  const writes = vi.spyOn(Map.prototype, 'set')
  for (let i = 0; i < 100; i++) clearNavigationCache('viewer', 'unknown-' + i)
  expect(writes).not.toHaveBeenCalledWith(expect.stringMatching(/^unknown-/), expect.any(Number))
})

it('reconciles an overflowing cycle queue in one refresh', async () => {
  const query = { filter: { field: 'cycle', values: ['current'] } }
  const issueIds = Array.from({ length: 2001 }, (_, i) => String(i))
  renderHook(() => useScopedIssueRecords(data, query))
  await advance(0)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', issueIds } })) })
  await advance(600)
  expect(read).toHaveBeenCalledTimes(2)
  expect(JSON.parse(new URL(read.mock.calls[1][0], location.href).searchParams.get('filter')!)).toEqual(query.filter)
})

it('bounds cycle arrival reads at 20,000 rows and keeps query order and membership', async () => {
  const query = { teamId: 'team-1', archived: 'false' as const, filter: { field: 'cycle', values: ['current'] } }
  const matches = (issue: typeof data.issues[number]) => issue.cycleId === 'current' && !issue.archivedAt
  const template = makeIssue({ cycleId: 'current' })
  const members = Array.from({ length: 19999 }, (_, i) => ({ ...template, id: 'row-' + i, sortOrder: i }))
  const joined = { ...template, cycleId: 'current', id: 'new', sortOrder: 10000, version: 2 }
  let records = members
  let rows = 0
  const requests = vi.fn(async (url: string) => {
    const params = new URL(url, location.href).searchParams
    const filter = JSON.parse(params.get('filter')!)
    const ids: string[] | undefined = filter.and?.find((term: { field: string }) => term.field === 'id')?.values
    const source = ids ? records.filter(issue => ids.includes(issue.id)) : records
    const start = Number(params.get('cursor'))
    const items = source.slice(start, start + Number(params.get('limit')))
    rows += items.length
    const end = start + items.length
    return Response.json({ items, hasMore: end < source.length, nextCursor: String(end) })
  })
  vi.stubGlobal('fetch', requests)
  const { result, rerender } = renderHook((issues: typeof data.issues) => useScopedIssueRecords({ ...data, issues }, query, matches),
    { initialProps: [{ ...joined, cycleId: 'other', version: 1 }] })
  await advance(0)
  expect(result.current.issues).toHaveLength(19999)
  expect(requests).toHaveBeenCalledTimes(40)
  requests.mockClear()
  rows = 0
  records = [...members.slice(0, 10000), joined, ...members.slice(10000)]
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', issueIds: [joined.id] } })) })
  rerender([joined])
  expect(result.current.loading).toBe(false)
  await advance(300)
  expect(result.current.issues.map(issue => issue.id)).toEqual(records.map(issue => issue.id))
  const cost = { requests: requests.mock.calls.length, rows }
  console.info('cycle arrival', cost)
  expect(cost).toEqual({ requests: 1, rows: 1 })
  rerender([{ ...joined, cycleId: 'other', version: 3 }])
  expect(result.current.issues).toHaveLength(19999)
  expect(result.current.issues.some(issue => issue.id === joined.id)).toBe(false)
  records = members.slice(1)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', removedIssueIds: ['row-0'] } })) })
  await advance(300)
  expect(result.current.issues.map(issue => issue.id)).toEqual(records.map(issue => issue.id))
})

it('reads a newly joined issue into an open paged cycle without adding stale cached members', async () => {
  const member = makeIssue({ id: 'original', cycleId: 'current' })
  const stale = makeIssue({ id: 'stale', cycleId: 'current' })
  const moved = makeIssue({ id: 'moved', cycleId: 'current', version: 2 })
  const query = { teamId: member.team.id, archived: 'false' as const, filter: { field: 'cycle', operator: 'in', values: ['current'] } }
  const matches = (issue: typeof member) => issue.cycleId === 'current' && !issue.archivedAt && issue.team.id === member.team.id
  read.mockResolvedValueOnce(Response.json({ items: [member] })).mockResolvedValueOnce(Response.json({ items: [member, moved] }))
  const { result, rerender } = renderHook((issues: typeof data.issues) => useScopedIssueRecords({ ...data, issues }, query, matches),
    { initialProps: [stale, { ...moved, cycleId: 'previous', version: 1 }] })
  await advance(0)
  expect(result.current.issues).toEqual([member])
  const edited = { ...member, version: member.version + 1, priority: 2 }
  rerender([stale, edited, { ...moved, cycleId: 'previous', version: 1 }])
  await advance(0)
  expect(read).toHaveBeenCalledTimes(1)
  rerender([stale, moved])
  await advance(299)
  expect(read).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(result.current.issues).toEqual([member, moved])
  rerender([stale, { ...moved, priority: 1, version: 3 }])
  await advance(300)
  expect(result.current.issues[1].priority).toBe(1)
  expect(read).toHaveBeenCalledTimes(2)
})

it('refreshes a returning cycle member after a read started while it was away', async () => {
  const member = makeIssue({ cycleId: 'current', version: 1 })
  const returned = { ...member, version: 3 }
  const query = { filter: { field: 'cycle', values: ['current'] } }
  const matches = (issue: typeof member) => issue.cycleId === 'current'
  let finish!: () => void
  read.mockResolvedValueOnce(Response.json({ items: [member] }))
    .mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ items: [] })) }))
    .mockResolvedValueOnce(Response.json({ items: [returned] }))
  const { result, rerender } = renderHook(({ issues, revision }) =>
    useScopedIssueRecords({ ...data, issues, issueCollectionRevision: revision }, query, matches),
    { initialProps: { issues: [member], revision: 1 } })
  await advance(0)
  expect(result.current.issues).toEqual([member])
  rerender({ issues: [{ ...member, cycleId: 'other', version: 2 }], revision: 2 })
  await advance(0)
  expect(result.current.issues).toEqual([])
  rerender({ issues: [returned], revision: 2 })
  await act(async () => finish())
  await advance(300)
  expect(result.current.issues).toEqual([returned])
})

it.each(['running', 'idle'])('coalesces 20 cycle arrivals while the read is %s', async phase => {
  const joined = Array.from({ length: 20 }, (_, i) => makeIssue({ id: 'joined-' + i, cycleId: 'current' }))
  const query = { filter: { field: 'cycle', operator: 'in', values: ['current'] } }
  const matches = (issue: typeof joined[number]) => issue.cycleId === 'current'
  let finish!: () => void
  let signal!: AbortSignal
  const requests = vi.fn(async (_url: string, init: RequestInit): Promise<Response> => {
    if (requests.mock.calls.length > 1) return Response.json({ items: joined })
    signal = init.signal!
    return new Promise<Response>(resolve => { finish = () => resolve(Response.json({ items: [] })) })
  })
  vi.stubGlobal('fetch', requests)
  const { result, rerender } = renderHook((issues: typeof data.issues) => useScopedIssueRecords({ ...data, issues }, query, matches),
    { initialProps: data.issues })
  await advance(0)
  if (phase === 'idle') await act(async () => finish())
  for (let count = 1; count <= joined.length; count++) {
    rerender(joined.slice(0, count))
    await advance(50)
  }
  if (phase === 'running') {
    await advance(500)
    expect(signal.aborted).toBe(false)
    await act(async () => finish())
  }
  expect(requests).toHaveBeenCalledTimes(1)
  await advance(300)
  expect(result.current.issues).toEqual(joined)
  await advance(1000)
  expect(requests).toHaveBeenCalledTimes(2)
})

it('uses the conflict version for an out-of-scope child on the next nested selection', async () => {
  const parent = makeIssue({ id: 'parent', subIssueIds: ['child'], version: 2 })
  const child = makeIssue({ id: 'child', parentId: parent.id, assignee: undefined, version: 1 })
  read.mockResolvedValueOnce(Response.json({ items: [parent] })).mockResolvedValueOnce(Response.json({ items: [child] }))
  const { result, rerender } = renderHook((issues: typeof data.issues) => useScopedIssueRecords({ ...data, issues }, {}, undefined, true, 'tree'), { initialProps: data.issues })
  await advance(0)
  expect(result.current.hierarchy.map(row => row.version)).toEqual([2, 1])
  rerender([{ ...child, version: 3, priority: 4 }])
  expect(result.current.hierarchy[1]).toMatchObject({ version: 3, priority: 4 })
  expect(result.current.issues).toEqual([parent])
  expect(read).toHaveBeenCalledTimes(2)
})

const hooks = {
  useScoped: () => useScopedIssueRecords(data, {}).issues[0]?.title,
  useGroups: () => useIssueRecordGroupBatch(data, [{ groupBy: 'team' }])?.[0][0].count.toString(),
  useLinked: () => useIssuesById(['issue-1'], data).get('issue-1')?.title,
  useInsights: () => useInsightSource(data, {}, 0).rows[0]?.title,
  useTriage: () => useTriageCounts(data, data.teams).get('team-1')?.toString(),
}

async function busyRefresh(name: string) {
  status = 503
  invalidate(false)
  // Insights spaces live reads from completion. The initial read finished at 0 ms.
  await advance(name === 'useInsights' ? 3000 - 150 : 300)
  expect(read).toHaveBeenCalledTimes(2)
}

it.each(Object.entries(hooks))('keeps %s results and retries a busy refresh with increasing waits', async (name, useRead) => {
  const { result, unmount } = renderHook(useRead)
  await advance(150)
  expect(result.current).toBe('1')
  await busyRefresh(name)
  expect(result.current).toBe('1')
  await advance(750)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(1200)
  expect(read).toHaveBeenCalledTimes(3)
  status = 200
  await advance(300)
  expect(result.current).toBe('4')
  status = 503
  invalidate(false)
  // Retry waits count toward Insights spacing, capped at the first edit's deadline.
  if (name === 'useInsights') {
    await advance(9999)
    expect(read).toHaveBeenCalledTimes(4)
    await advance(1)
  } else await advance(300)
  expect(read).toHaveBeenCalledTimes(5)
  unmount()
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(5)
})

it('shares a single retry across a batch and cancels it on a newer read', async () => {
  const { result } = renderHook(() => useIssueRecordGroupBatch(data, [{ groupBy: 'team' }, { groupBy: 'project' }]))
  await advance(0)
  status = 503
  invalidate()
  await advance(0)
  expect(vi.getTimerCount()).toBe(1)
  status = 200
  invalidate()
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(6)
  expect(result.current?.[0][0].count).toBe(5)
})

it('stops on a refusal and never carries rows into another query', async () => {
  const { result, rerender } = renderHook((q: string) => useScopedIssueRecords(data, { q }), { initialProps: 'first' })
  await advance(0)
  status = 503
  rerender('second')
  await advance(0)
  expect(result.current.issues).toEqual([])
  status = 403
  await advance(60_000)
  expect(result.current.error).toBe('unavailable')
  expect(read).toHaveBeenCalledTimes(3)
})

it('keeps estimate totals through a busy revision', async () => {
  const { result, rerender } = renderHook(revision => useBoardEstimateTotals({ groupBy: 'team' }, [{ value: 'team-1' }], data, revision), { initialProps: 0 })
  await advance(0)
  expect(result.current?.['team-1']).toBe(1)
  status = 503
  rerender(1)
  await advance(0)
  expect(result.current?.['team-1']).toBe(1)
  status = 200
  await advance(1000)
  expect(result.current?.['team-1']).toBe(3)
})

it('discards protected rows when access is invalidated before a busy read', async () => {
  const { result } = renderHook(hooks.useScoped)
  await advance(0)
  expect(result.current).toBe('1')
  status = 503
  clearNavigationCache(data.viewer.id, data.workspace.urlKey)
  invalidate()
  await advance(0)
  expect(result.current).toBeUndefined()
})

it.each(['automatic', 'manual', 'hidden'])('reports the third scoped failure and recovers once (%s)', async mode => {
  status = 503
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(2249)
  expect(read).toHaveBeenCalledTimes(2)
  expect(result.current).toMatchObject({ loading: true, error: undefined })
  if (mode === 'hidden') {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    await advance(60_000)
    expect(read).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
  }
  await advance(mode === 'hidden' ? 1000 : 1)
  expect(read).toHaveBeenCalledTimes(3)
  expect(result.current).toMatchObject({ loading: false, error: 'unavailable' })
  status = 200
  if (mode === 'manual') act(() => result.current.retry())
  await advance(mode === 'manual' ? 0 : 30_000)
  expect(result.current.error).toBeUndefined()
  expect(result.current.issues[0]?.title).toBe('4')
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(4)
})

it('counts each busy response with Retry-After once and pauses while hidden', async () => {
  const busy = vi.fn(async () => Response.json({ error: 'busy' }, { status: 503, headers: { 'Retry-After': '1' } }))
  vi.stubGlobal('fetch', busy)
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(0)
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await advance(5000)
  expect(busy).toHaveBeenCalledTimes(1)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(2500)
  expect(busy).toHaveBeenCalledTimes(3)
  expect(result.current.error).toBe('busy')
})

it('replaces the initial insights error on recovery', async () => {
  status = 503
  const { result } = renderHook(() => useInsightSource(data, {}, 0))
  await advance(749)
  expect(read).toHaveBeenCalledOnce()
  await advance(1)
  expect(read).toHaveBeenCalledTimes(2)
  await advance(1499)
  expect(read).toHaveBeenCalledTimes(2)
  await advance(1)
  expect(result.current).toMatchObject({ loading: false, error: 'unavailable' })
  status = 200
  await advance(29_999)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(1)
  expect(result.current.error).toBeUndefined()
  expect(result.current.rows[0]?.title).toBe('4')
})

it.each([401, 403, 404])('keeps the scoped rows through three failures and clears them on %i', async refusal => {
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(0)
  status = 503
  invalidate(false)
  await advance(300)
  await advance(2250)
  expect(result.current.error).toBeUndefined()
  expect(result.current.issues[0]?.title).toBe('1')
  status = refusal
  await advance(60_000)
  expect(result.current.issues).toEqual([])
  expect(result.current.error).toBe('unavailable')
  expect(read).toHaveBeenCalledTimes(5)
})

it('drops displayed rows on a cache clear before the next refresh event', async () => {
  const { result, rerender } = renderHook(hooks.useScoped)
  await advance(0)
  expect(result.current).toBe('1')
  status = 503
  clearNavigationCache(data.viewer.id, data.workspace.urlKey)
  rerender()
  expect(result.current).toBeUndefined()
})

it.each(Object.entries(hooks))('stops %s on a session refusal during a refresh', async (name, useRead) => {
  const { result } = renderHook(useRead)
  await advance(150)
  expect(result.current).toBe('1')
  await busyRefresh(name)
  expect(result.current).toBe('1')
  status = 401
  await advance(750)
  expect(result.current).toBeUndefined()
  await advance(60_000)
  expect(result.current).toBeUndefined()
  expect(read).toHaveBeenCalledTimes(3)
})

it('clears insights on a session refusal while a live refresh is queued', async () => {
  const { result } = renderHook(hooks.useInsights)
  await advance(0)
  expect(result.current).toBe('1')
  invalidate(false)
  act(() => cancelPendingReads(new ApiError('Unauthorized', 401)))
  expect(result.current).toBeUndefined()
  await advance(60_000)
  expect(read).toHaveBeenCalledOnce()
})

it.each([403, 404])('clears insights as soon as a refresh returns %i', async refusal => {
  const { result } = renderHook(hooks.useInsights)
  await advance(150)
  await busyRefresh('useInsights')
  expect(result.current).toBe('1')
  status = refusal
  await advance(750)
  expect(result.current).toBeUndefined()
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(3)
})

it.each(Object.entries(hooks))('clears %s immediately on force without a navigation clear', async (_, useRead) => {
  const { result } = renderHook(useRead)
  await advance(150)
  expect(result.current).toBe('1')
  status = 503
  invalidate()
  expect(result.current).toBeUndefined()
  await advance(1000)
  expect(result.current).toBeUndefined()
})

it('keeps the first successful answer for a new query after a cache clear', async () => {
  status = 403
  const { result, rerender } = renderHook((q: string) => useInsightSource(data, { q }, 0), { initialProps: 'old' })
  await advance(0)
  status = 200
  act(() => { clearNavigationCache(data.viewer.id, data.workspace.urlKey); rerender('new') })
  await advance(0)
  expect(result.current.rows[0]?.title).toBe('2')
  expect(read).toHaveBeenCalledTimes(2)
})

it('does not restore a linked issue from before local eviction', async () => {
  const { result, rerender } = renderHook((issues: typeof data.issues) => useIssuesById(['issue-1'], { ...data, issues }), { initialProps: data.issues })
  await advance(0)
  expect(result.current.size).toBe(1)
  rerender([makeIssue({ id: 'issue-1', title: 'local' })])
  expect(result.current.get('issue-1')?.title).toBe('local')
  status = 503
  rerender([])
  expect(result.current.size).toBe(0)
})

it('ends pending siblings after one session refusal', async () => {
  const { result } = renderHook(() => [hooks.useLinked(), hooks.useGroups()])
  await advance(0)
  expect(read).toHaveBeenCalledTimes(2)
  status = 503
  read.mockImplementationOnce(async () => Response.json({ error: 'ended' }, { status: 401 }))
  invalidate()
  await advance(60_000)
  expect(result.current).toEqual([undefined, undefined])
  expect(read).toHaveBeenCalledTimes(4)
})

it('waits 30 seconds after the third failure then 60 seconds between reads', async () => {
  status = 502
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(2250)
  expect(result.current.error).toBe('unavailable')
  await advance(29_999)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(1)
  expect(read).toHaveBeenCalledTimes(4)
  await advance(59_999)
  expect(read).toHaveBeenCalledTimes(4)
  await advance(1)
  expect(read).toHaveBeenCalledTimes(5)
})

it.each(['online', 'visibilitychange'])('spreads a waiting read on %s', async event => {
  status = 504
  renderHook(hooks.useScoped)
  await advance(2250)
  const target = event === 'online' ? window : document
  target.dispatchEvent(new Event(event))
  target.dispatchEvent(new Event(event))
  await advance(999)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(1)
  expect(read).toHaveBeenCalledTimes(4)
})

it.each([90, 600])('honors a Retry-After of %i seconds up to five minutes', async seconds => {
  const busy = vi.fn(async () => Response.json({}, { status: 429, headers: { 'Retry-After': String(seconds) } }))
  vi.stubGlobal('fetch', busy)
  renderHook(hooks.useScoped)
  await advance(0)
  window.dispatchEvent(new Event('online'))
  await advance(Math.min(seconds, 300) * 1000 - 1)
  expect(busy).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(busy).toHaveBeenCalledTimes(2)
})

it('keeps successful groups within one read', async () => {
  read.mockImplementationOnce(async () => Response.json({ groups: [{ value: 'a', count: 1 }] }))
  status = 503
  const { result } = renderHook(() => useIssueRecordGroupBatch(data, [{ groupBy: 'team' }, { groupBy: 'project' }]))
  await advance(0)
  status = 200
  await advance(750)
  expect(read).toHaveBeenCalledTimes(3)
  expect(result.current?.[0][0].value).toBe('a')
})

it('resumes the limited page with the loaded rows after the list window', async () => {
  read.mockImplementationOnce(async () => Response.json({ items: [makeIssue({ id: 'first' })], hasMore: true, nextCursor: 'next' }))
    .mockImplementationOnce(async () => Response.json({}, { status: 429, headers: { 'Retry-After': '590', 'X-RateLimit-List-Remaining': '0' } }))
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(590000)
  window.dispatchEvent(new Event('online'))
  await advance(2499)
  expect(read).toHaveBeenCalledTimes(2)
  await advance(1)
  expect(read.mock.calls[2][0]).toBe(read.mock.calls[1][0])
  expect(read.mock.calls[2][0]).toContain('cursor=next')
  expect(result.current.issues).toHaveLength(2)
  expect(result.current.issues[0].id).toBe('first')
})

it('resumes a scoped read on the unfinished page', async () => {
  read.mockImplementationOnce(async () => Response.json({ items: [makeIssue({ id: 'a' })], hasMore: true, nextCursor: 'next' }))
  status = 503
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(0)
  status = 200
  await advance(750)
  expect(read.mock.calls[2][0]).toContain('cursor=next')
  expect(result.current.issues).toHaveLength(2)
})

it('clears on reconnect before spreading the replacement reads over two seconds', async () => {
  const { result } = renderHook(hooks.useScoped)
  await advance(0)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true, reconnect: true } })) })
  expect(result.current).toBeUndefined()
  await advance(999)
  expect(read).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(result.current).toBe('2')
})

it.each(['scoped', 'insights'])('shows loading during a manual %s retry', async kind => {
  status = 429
  const { result, rerender } = renderHook((revision: number) => {
    const scoped = useScopedIssueRecords(data, {}, undefined, kind === 'scoped')
    const insights = useInsightSource(data, kind === 'insights' ? {} : undefined, revision)
    return { current: kind === 'scoped' ? scoped : insights, retry: scoped.retry }
  }, { initialProps: 0 })
  await advance(2250)
  expect(result.current.current.error).toBe('unavailable')
  status = 200
  if (kind === 'scoped') act(() => result.current.retry())
  else rerender(1)
  expect(result.current.current.loading).toBe(true)
  expect(result.current.current.error).toBeUndefined()
  await advance(0)
  expect(read).toHaveBeenCalledTimes(4)
  expect(result.current.current.loading).toBe(false)
  await advance(60_000)
  expect(result.current.current.loading).toBe(false)
  expect(read).toHaveBeenCalledTimes(4)
})

it.each([200, 503])('reads all scoped pages while hidden and waits after a failure (%i)', async code => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  read.mockImplementationOnce(async () => Response.json({ items: [makeIssue({ id: 'a' })], hasMore: true, nextCursor: 'next' }))
  status = code
  const { result } = renderHook(() => useScopedIssueRecords(data, {}))
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(2)
  if (code === 503) {
    expect(result.current.issues).toHaveLength(0)
    status = 200
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await advance(1000)
    expect(read).toHaveBeenCalledTimes(3)
    expect(read.mock.calls[2][0]).toContain('cursor=next')
  }
  expect(result.current.issues).toHaveLength(2)
})

it('refreshes scoped rows on hidden edits and spreads the first read after reconnect', async () => {
  const { result } = renderHook(hooks.useScoped)
  await advance(0)
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  invalidate(false)
  await advance(300)
  expect(result.current).toBe('2')
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true, reconnect: true } })) })
  await advance(999)
  expect(read).toHaveBeenCalledTimes(2)
  await advance(1)
  expect(result.current).toBe('3')
})

it.each(['sign out', 'abort'])('settles the hidden retry and removes both wake listeners on %s', async reason => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const added = vi.spyOn(document, 'addEventListener')
  const removed = vi.spyOn(document, 'removeEventListener')
  const offline = vi.spyOn(window, 'removeEventListener')
  const controller = new AbortController()
  const busy = vi.fn(async () => { throw new ApiError('busy', 503) })
  const pending = retryRead(controller.signal, busy)
  await advance(0)
  const wake = added.mock.calls.find(([type]) => type === 'visibilitychange')?.[1]
  expect(wake).toBeTypeOf('function')
  if (reason === 'sign out') cancelPendingReads()
  else controller.abort()
  await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
  expect(removed).toHaveBeenCalledWith('visibilitychange', wake)
  expect(offline).toHaveBeenCalledWith('online', wake)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  window.dispatchEvent(new Event('online'))
  await advance(60_000)
  expect(busy).toHaveBeenCalledOnce()
})

it.each(['workspace switch', 'unmount'])('drops a hidden scoped retry on %s', async action => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  status = 503
  const hook = renderHook((urlKey: string) => useScopedIssueRecords({ ...data, workspace: { ...data.workspace, urlKey } }, {}), { initialProps: 'workspace' })
  await advance(0)
  expect(read).toHaveBeenCalledOnce()
  status = 200
  if (action === 'unmount') hook.unmount()
  else {
    hook.rerender('next')
    await advance(0)
    expect(hook.result.current.issues[0]?.title).toBe('2')
  }
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  window.dispatchEvent(new Event('online'))
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(action === 'unmount' ? 1 : 2)
})

it('hands a busy milestone read to the project window after one HTTP attempt', async () => {
  const refresh = { revision: 1, onError: vi.fn() }
  read.mockImplementationOnce(async () => new Response(null, { status: 503, headers: { 'Retry-After': '1' } }))
  renderHook(() => useIssueRecordGroupBatch(data, [{ groupBy: 'milestone' }], refresh))
  await advance(0)
  expect(refresh.onError).toHaveBeenCalledWith(expect.objectContaining({ status: 503 }))
  await advance(5000)
  expect(read).toHaveBeenCalledOnce()
})

it.each([200, 403])('ignores a late window milestone response after session end (%i)', async response => {
  const refresh = { revision: 1, onError: vi.fn() }
  const { result, rerender } = renderHook(windowRefresh => useIssueRecordGroupBatch(data, [{ groupBy: 'milestone' }], windowRefresh), { initialProps: refresh })
  await advance(0)
  const previous = result.current
  expect(previous?.[0][0].count).toBe(1)
  let finish!: () => void
  let signal!: AbortSignal
  vi.stubGlobal('fetch', (_url: string, init: RequestInit) => {
    signal = init.signal!
    return new Promise<Response>(resolve => { finish = () => resolve(Response.json({ groups: [] }, { status: response })) })
  })
  rerender({ ...refresh, revision: 2 })
  await act(async () => { cancelPendingReads(); finish() })
  expect.soft(signal.aborted).toBe(true)
  expect(result.current).toBe(previous)
  expect(refresh.onError).not.toHaveBeenCalled()
})

it('reads 20,000 scoped issues in 40 requests with no partial display', async () => {
  const template = makeIssue()
  const requests = vi.fn(async (url: string) => {
    const params = new URL(url, location.href).searchParams
    const start = Number(params.get('cursor'))
    const end = Math.min(20000, start + Number(params.get('limit')))
    const items = Array.from({ length: end - start }, (_, i) => ({ ...template, id: String(start + i) }))
    return Response.json({ items, hasMore: end < 20000, nextCursor: String(end) })
  })
  vi.stubGlobal('fetch', requests)
  const displayed = new Set<number>()
  const { result } = renderHook(() => {
    const scope = useScopedIssueRecords(data, {})
    displayed.add(scope.issues.length)
    return scope
  })
  await advance(0)
  expect(result.current.issues).toHaveLength(20000)
  expect([...displayed]).toEqual([0, 20000])
  expect(requests).toHaveBeenCalledTimes(40)
})
