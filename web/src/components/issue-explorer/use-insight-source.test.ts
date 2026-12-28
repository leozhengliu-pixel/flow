import { act, renderHook } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { listIssueRecords } from '@/lib/api'
import { applyRealtimePatch } from '@/store/apply-realtime-patch'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { readInsightPages, useInsightSource } from './use-insight-source'

vi.mock('@/lib/api', () => ({ listIssueRecords: vi.fn() }))
describe('complete insight source', () => {
  it('reads beyond the visible page with a stable filter and workspace', async () => {
    vi.mocked(listIssueRecords).mockReset()
    for (let page = 0; page < 20; page++) vi.mocked(listIssueRecords).mockResolvedValueOnce({
      items: Array.from({ length: 500 }, (_, i) => makeIssue({ id: `issue-${page * 500 + i}` })), total: -1,
      hasMore: page < 19, nextCursor: `page-${page+1}`,
    })
    const abort = new AbortController()
    const query = { filter: { field: 'assignee', values: ['viewer'] }, archived: 'all' as const }
    const result = await readInsightPages(query, abort.signal, 'workspace')
    expect(result.items).toHaveLength(10000)
    expect(listIssueRecords).toHaveBeenCalledTimes(20)
    expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ ...query, cursor: 'page-19', limit: 500, includeTotal: false }), abort.signal, 'workspace')
  })
  it('rejects broken pagination instead of silently showing partial statistics', async () => {
    vi.mocked(listIssueRecords).mockReset().mockResolvedValue({ items: [], total: -1, hasMore: true })
    await expect(readInsightPages({}, new AbortController().signal, 'workspace')).rejects.toThrow('Invalid insights cursor')
  })
  it('stops a superseded query before publishing stale data', async () => {
    const abort = new AbortController()
    vi.mocked(listIssueRecords).mockReset().mockImplementationOnce(async () => {
      abort.abort()
      return { items: [makeIssue()], hasMore: true, nextCursor: 'next', total: -1 }
    })
    await expect(readInsightPages({}, abort.signal, 'workspace')).rejects.toThrow()
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
  })
})

describe('live insight refreshes', () => {
  afterEach(() => {
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  async function setup(duration = 0) {
    vi.useFakeTimers()
    const data = makeBootstrap({ issueCollectionPaged: true })
    let latest = 0
    const starts: number[] = []
    const read = vi.mocked(listIssueRecords).mockReset().mockImplementation(async (query = {}) => {
      const start = Number(query.cursor ?? 0)
      const title = String(latest)
      if (!start) {
        starts.push(Date.now())
        if (duration) await new Promise(resolve => setTimeout(resolve, duration))
      }
      const end = Math.min(1200, start + 500)
      const items = Array.from({ length: end - start }, (_, i) => makeIssue({ id: String(i + start), title }))
      return { items, total: 1200, hasMore: end < 1200, nextCursor: String(end) }
    })
    const props = { data, query: { q: '' }, refresh: 0 }
    const view = renderHook(({ data, query, refresh }) => useInsightSource(data, query, refresh, true), { initialProps: props })
    const edit = () => {
      latest++
      view.rerender({ ...props, data: { ...data, issues: [makeIssue({ title: String(latest) })] } })
    }
    const change = (id: number, actorId = teammate.id) => {
      latest = id
      const issue = makeIssue({ title: String(id), version: id })
      const patch = applyRealtimePatch(props.data, { type: 'issue.updated', actorId, id: String(id),
        aggregateId: issue.id, createdAt: issue.updatedAt, payload: { entity: issue } })
      if (!patch.handled) throw Error('Issue edit missing')
      props.data = patch.data
      view.rerender({ ...props })
    }
    const invalidate = () => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } }))
    await advance(duration)
    return { ...view, props, read, starts, edit, change, invalidate, title: () => view.result.current.rows[0]?.title }
  }

  it('coalesces twenty edits over ten seconds and finishes on the last value', async () => {
    const { read, edit, title, result } = await setup()
    for (let i = 0; i < 20; i++) { await advance(500); edit() }
    await advance(4000)
    expect(result.current.rows).toHaveLength(1200)
    expect(title()).toBe('20')
    expect(read.mock.calls.length - 3).toBeLessThanOrEqual(12)
  })

  it('combines remote chart scans after idle and keeps a local edit on its original deadline', async () => {
    const { change, starts, title } = await setup()
    await advance(5000)
    for (let i = 1; i <= 20; i++) { change(i); await advance(500) }
    await advance(4000)
    expect(starts).toHaveLength(2)
    expect(title()).toBe('20')
    change(21)
    change(22, viewer.id)
    await advance(60)
    change(23)
    await advance(60)
    expect(title()).toBe('23')
    expect(starts).toHaveLength(3)
    await advance(5000)
    expect(starts).toHaveLength(3)
  })

  it('keeps the first deadline when a remote burst includes sustained edits by the viewer', async () => {
    const { change, starts, title } = await setup()
    await advance(3000)
    change(1)
    for (let i = 2; i <= 100; i++) {
      await advance(100)
      change(i, viewer.id)
    }
    expect(starts).toHaveLength(1)
    await advance(100)
    expect(title()).toBe('100')
    change(101, viewer.id)
    await advance(3000)
    expect(title()).toBe('101')
    expect(starts).toHaveLength(3)
  })

  it('overlaps the remote edit deadline with the quiet period after a slow scan', async () => {
    const { change, starts, title } = await setup(2000)
    for (let i = 1; i <= 20; i++) { change(i); await advance(500) }
    expect(starts[1] - starts[0]).toBe(12000)
    await advance(2000)
    expect(title()).toBe('20')
    expect(starts).toHaveLength(2)
  })

  it('publishes during sustained edits and spaces slow reads from completion', async () => {
    const { edit, title, starts, read } = await setup(1000)
    const seen = new Set<string>()
    for (let i = 0; i < 50; i++) {
      edit()
      await advance(300)
      if (title() && title() !== '0') seen.add(title()!)
    }
    expect(seen.size).toBeGreaterThanOrEqual(2)
    await advance(7000)
    expect(title()).toBe('50')
    expect(read).toHaveBeenCalledTimes(starts.length * 3)
    starts.slice(1).forEach((time, i) => expect(time - starts[i]).toBeGreaterThanOrEqual(6000))
  })

  it('waits for quiet and merges patch and invalidation signals, including delayed confirmation', async () => {
    const { edit, invalidate, title, starts } = await setup()
    await advance(3000)
    for (let i = 0; i < 20; i++) { edit(); invalidate(); await advance(20) }
    await advance(99)
    expect(starts).toHaveLength(1)
    await advance(1)
    expect(title()).toBe('20')
    await advance(720)
    edit()
    await advance(2280)
    expect(title()).toBe('21')
    expect(starts).toHaveLength(3)
  })

  it('defers a hidden initial read and folds hidden edits into a single read on return', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    const { edit, invalidate, starts, title } = await setup()
    expect(starts).toHaveLength(0)
    const show = async () => {
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(0)
    }
    await show()
    visibility.mockReturnValue('hidden')
    document.dispatchEvent(new Event('visibilitychange'))
    for (let i = 0; i < 10; i++) { edit(); invalidate(); await advance(500) }
    expect(starts).toHaveLength(1)
    await show()
    expect(title()).toBe('10')
    await advance(6000)
    expect(starts).toHaveLength(2)
  })

  it('queues revisions and aborts superseded reads on explicit refresh, new query and unmount', async () => {
    const { props, edit, starts, rerender, read, unmount } = await setup(1000)
    edit()
    rerender({ ...props, refresh: 1 })
    await advance(0)
    const data = { ...props.data, issueCollectionRevision: 1 }
    rerender({ ...props, data, refresh: 1 })
    await advance(0)
    expect(starts).toHaveLength(2)
    const previous = read.mock.calls[3][1]
    expect(previous?.aborted).toBe(false)
    rerender({ ...props, data, refresh: 2 })
    await advance(0)
    expect(starts).toHaveLength(3)
    expect(previous?.aborted).toBe(true)
    const replacement = read.mock.calls[4][1]
    expect(replacement?.aborted).toBe(false)
    rerender({ data, refresh: 2, query: { q: 'changed' } })
    await advance(0)
    expect(starts).toHaveLength(4)
    expect(replacement?.aborted).toBe(true)
    const pending = read.mock.calls.at(-1)?.[1]
    unmount()
    expect(pending?.aborted).toBe(true)
    await advance(5000)
    expect(starts).toHaveLength(4)
    expect(read).toHaveBeenCalledTimes(6)
  })
})

it('keeps the drill reply status until the directory changes after the request starts', async () => {
  const issue = makeIssue()
  const data = makeBootstrap({ issueCollectionPaged: true, states: [{ ...issue.state, name: 'Earlier' }] })
  vi.mocked(listIssueRecords).mockReset().mockResolvedValue({ items: [issue], total: 1, hasMore: false })
  const view = renderHook(snapshot => useInsightSource(snapshot, {}, 0, true, undefined, true), { initialProps: data })
  await act(async () => {})
  const status = () => view.result.current.detail!(view.result.current.rows[0]).state.name
  expect(status()).toBe(issue.state.name)
  view.rerender({ ...data, states: [{ ...issue.state, name: 'Renamed' }] })
  expect(status()).toBe('Renamed')
})
