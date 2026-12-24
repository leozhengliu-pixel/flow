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
const invalidate = () => act(() => {
  window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } }))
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

const hooks = {
  scoped: () => useScopedIssueRecords(data, {}).issues[0]?.title,
  groups: () => useIssueRecordGroupBatch(data, [{ groupBy: 'team' }])?.[0][0].count.toString(),
  linked: () => useIssuesById(['issue-1'], data).get('issue-1')?.title,
  insights: () => useInsightSource(data, {}, 0).rows[0]?.title,
  triage: () => useTriageCounts(data, data.teams).get('team-1')?.toString(),
}

it.each(Object.entries(hooks))('keeps %s results and retries a busy refresh with increasing waits', async (_, useRead) => {
  const { result, unmount } = renderHook(useRead)
  await advance(150)
  expect(result.current).toBe('1')
  status = 503
  invalidate()
  await advance(150)
  expect(read).toHaveBeenCalledTimes(2)
  expect(result.current).toBe('1')
  await advance(750)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(1200)
  expect(read).toHaveBeenCalledTimes(3)
  status = 200
  await advance(300)
  expect(result.current).toBe('4')
  status = 503
  invalidate()
  await advance(150)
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
  const { result } = renderHook(hooks.scoped)
  await advance(0)
  expect(result.current).toBe('1')
  status = 503
  clearNavigationCache(data.viewer.id, data.workspace.urlKey)
  invalidate()
  await advance(0)
  expect(result.current).toBeUndefined()
})
