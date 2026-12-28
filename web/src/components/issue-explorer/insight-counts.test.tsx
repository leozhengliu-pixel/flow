import { act, fireEvent, render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap, makeIssue, teammate } from '@/test/fixtures'
import type { BootstrapData, SavedView } from '@/types/flow'
import type { IssueQueryInput } from '@/lib/api'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { linkRemoteIssues } from '@/store/apply-realtime-patch'
import { SavedViewDetailsPanel } from './saved-view-panels'
import { SavedViewInsightsPanel } from './insights-panel'

const { counts, pages, groups } = vi.hoisted(() => ({ counts: vi.fn(), pages: vi.fn(), groups: vi.fn() }))
vi.mock('@/lib/api', () => ({ listInsightCounts: counts, listIssueRecords: pages, listIssueRecordGroups: groups }))
const state = makeIssue().state
const item = makeIssue({ state, priority: 2 })
const reply = (count = 1) => ({
  kind: 'insightCountsV1', complete: true, slice: 'status', segment: 'priority', issueCount: count,
  rows: [{ key: state.id, count }], segments: [{ key: '2', count }],
  cells: [{ row: state.id, segment: '2', count }], states: [state],
})
const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const invalidate = (detail: object) => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, ...detail } }))
const data = makeBootstrap({ issueCollectionPaged: true, issues: [item] })
const drill = vi.fn()
const panel = (snapshot = data, query: IssueQueryInput | ((now: number) => IssueQueryInput) = {}, insights = {}) =>
  <MemoryRouter><I18nProvider><SavedViewInsightsPanel data={snapshot} allRows={[]} rows={[]} query={query}
    view={{ id: 'counts', name: 'Counts', insights } as SavedView} onSave={vi.fn()} onClose={vi.fn()} onDrillChange={drill}/></I18nProvider></MemoryRouter>
const cells = () => within(screen.getByRole('table')).getAllByRole('cell').map(cell => cell.textContent)
beforeEach(() => {
  vi.useFakeTimers()
  localStorage.clear()
  drill.mockReset()
  counts.mockReset().mockResolvedValue(reply())
  pages.mockReset().mockResolvedValue({ items: [item], total: -1, hasMore: false })
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

it.each([
  ['reconnect', 50, 50], ['immediate', 50, 50], ['foreign', 6, 0], ['invalidations', 6, 1], ['removals', 6, 1], ['burst', 1, 1],
] as const)('bounds panel reads for %s and stays idle after settlement', async (mode, charts, summaries) => {
  const snapshot = { ...data, sync: { ...data.sync, authzEpoch: '1' } } as BootstrapData
  const delayed = (result: unknown) => () => new Promise(resolve => setTimeout(() => resolve(result), 1))
  counts.mockImplementation(delayed(reply()))
  pages.mockImplementation(delayed({ items: [item] }))
  groups.mockReset().mockImplementation(delayed({ groups: [{ value: '', count: 4 }] }))
  const panels = (issues: BootstrapData['issues']) => <>
    {panel({ ...snapshot, issues })}
    {panel({ ...snapshot, issues }, { filter: { field: 'createdAt' } })}
    <I18nProvider><SavedViewDetailsPanel inline viewerId={data.viewer.id} authzEpoch="1" favorite={false} menu={null}
      onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users}
      view={{ id: 'v', name: 'Queue' } as SavedView} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>
  </>
  const reads = () => [counts, pages, groups].map(read => read.mock.calls.length)
  let issues = data.issues
  const { rerender } = render(panels(issues))
  await advance(2)
  expect(reads()).toEqual([1, 1, 1])
  if (mode === 'immediate') vi.spyOn(Math, 'random').mockReturnValue(0)
  if (mode === 'reconnect' || mode === 'immediate') {
    for (let i = 0; i < 50; i++) {
      const event = { force: true, eventId: String(i) }
      act(() => invalidate({ ...event, reconnect: true }))
      if (mode === 'immediate') await advance(2)
      act(() => invalidate({ ...event, appliedEventId: event.eventId }))
      await advance(2100)
    }
  } else if (mode === 'burst') {
    act(() => { for (let i = 0; i < 600; i++) invalidate({ issueId: String(i) }) })
  } else {
    for (let i = 0; i < 600; i++) {
      if (mode === 'foreign') {
        const next = [{ ...item, version: i + 1 }]
        linkRemoteIssues(issues, next)
        issues = next
        rerender(panels(issues))
      } else act(() => invalidate(mode === 'removals' ? { removedIssueIds: [String(i)] } : { issueId: String(i) }))
      await advance(100)
    }
  }
  await advance(11000)
  await advance(2)
  expect(reads()).toEqual([1 + charts, 1 + charts, 1 + summaries])
  const settled = reads()
  await advance(30000)
  expect(reads()).toEqual(settled)
})

it('counts 20,000 matches once on open and once per edit burst without list pages', async () => {
  counts.mockResolvedValue(reply(20000))
  pages.mockImplementation(async ({ cursor = '0' }) => ({
    items: Array.from({ length: 500 }, (_, i) => ({ ...item, id: cursor + '-' + i })),
    hasMore: Number(cursor) < 39, nextCursor: String(Number(cursor) + 1),
  }))
  const view = render(panel())
  await advance()
  expect(cells()).toEqual([state.name, '20000', '20000'])
  expect.soft([counts.mock.calls.length, pages.mock.calls.length]).toEqual([1, 0])
  view.rerender(panel({ ...data, issues: [{ ...item, title: 'Changed' }] }))
  invalidate({ issueIds: Array.from({ length: 51 }, (_, i) => String(i)) })
  invalidate({ issueId: 'child' })
  await advance(6000)
  expect([counts.mock.calls.length, pages.mock.calls.length]).toEqual([2, 0])
})

it('replaces counts and selection together from every page including byte splits', async () => {
  counts.mockResolvedValue(reply(9))
  pages.mockResolvedValueOnce({ items: [item], hasMore: true, nextCursor: 'split' })
    .mockResolvedValueOnce({ items: [{ ...item, version: 9 }, { ...item, id: 'other' }], hasMore: false })
  render(panel(data, { includeViewerActivity: true }))
  await advance()
  expect(pages).not.toHaveBeenCalled()
  fireEvent.click(within(screen.getAllByRole('row')[1]).getAllByRole('button')[0])
  expect(drill.mock.lastCall?.[0]).toEqual([])
  await advance()
  expect(pages).toHaveBeenLastCalledWith(expect.objectContaining({ cursor: 'split', includeViewerActivity: true }), expect.anything(), data.workspace.urlKey)
  expect(cells()).toEqual([state.name, '2', '2'])
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: item.id, version: 9 }, { id: 'other' }])
  act(() => invalidate({ removedIssueIds: ['blocker'] }))
  await advance(5000)
  expect(cells()).toEqual([state.name, '1', '1'])
  expect(drill.mock.lastCall?.[0]).toHaveLength(1)
  expect(counts).toHaveBeenCalledTimes(1)
})

it.each([400, 413, 414])('reads the original query on a %i capability or size refusal', async status => {
  counts.mockRejectedValue(new ApiError('Unsupported aggregate', status))
  render(panel(data, { teamId: 't' }))
  await advance()
  expect(counts).toHaveBeenCalledTimes(1)
  expect(pages).toHaveBeenCalledTimes(1)
  expect(pages.mock.calls[0][0].teamId).toBe('t')
})
it.each([400, 401, 403, 404])('never downgrades a %i query or access error', async status => {
  counts.mockRejectedValue(new ApiError('Denied', status))
  render(panel())
  await advance()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(pages).not.toHaveBeenCalled()
})
it.each([{ groups: [] }, { kind: 'insightCountsV1', complete: false, fallback: 'pages' },
  { ...reply(), issueCount: 3 }, { ...reply(), states: [] }, { ...reply(), cells: [] },
  { ...reply(), segments: [{ key: '2', count: 7 }] }, { ...reply(), slice: 'priority' },
])('uses pages for incomplete or inconsistent counts %#', async value => {
  counts.mockResolvedValue(value)
  render(panel())
  await advance()
  expect(counts).toHaveBeenCalledTimes(1)
  expect(pages).toHaveBeenCalledTimes(1)
  expect(cells()).toEqual([state.name, '1', '1'])
})

it('uses encounter order from pages when the workflow comparator ties', async () => {
  const states = [{ ...state, name: 'é', id: 'first' }, { ...state, name: 'e\u0301', id: 'second' }]
  counts.mockResolvedValue({ ...reply(2), states, rows: states.map(s => ({ key: s.id, count: 1 })), cells: states.map(s => ({ row: s.id, segment: '2', count: 1 })) })
  pages.mockResolvedValue({ items: states.toReversed().map(s => ({ ...item, id: s.id, state: s })) })
  render(panel({ ...data, states }))
  await advance()
  expect(pages).toHaveBeenCalledTimes(1)
  expect(cells()[0]).toBe(states[1].name)
})

it.each(['counts', 'pages'])('hides the %s chart until reconnect confirms access and retries failed reads', async source => {
  const snapshot = { ...data, sync: { ...data.sync, authzEpoch: '1' } } as BootstrapData
  const query = source === 'pages' ? { filter: { field: 'createdAt' } } : {}
  const read = source === 'pages' ? pages : counts
  const { rerender } = render(panel(snapshot, query))
  await advance()
  const frame = screen.getByLabelText('View insights')
  expect(cells()).toContain('1')
  read.mockResolvedValue(source === 'pages' ? { items: [item, { ...item, id: 'second' }] } : reply(2))
  act(() => invalidate({ force: true, reconnect: true }))
  expect.soft(screen.queryByRole('table')).toBeNull()
  expect(screen.getByLabelText('View insights')).toBe(frame)
  fireEvent.keyDown(screen.getByRole('button', { name: 'Open menu' }), { key: 'Enter' })
  await advance()
  for (const name of ['Export insights as CSV…', 'Copy insights as Markdown']) {
    expect.soft(screen.getByRole('menuitem', { name })).toHaveAttribute('aria-disabled', 'true')
  }
  fireEvent.keyDown(screen.getByRole('menu'), { key: 'Escape' })
  await advance(2100)
  expect(cells()).toContain('2')
  expect(read).toHaveBeenCalledTimes(2)
  const changed = { ...snapshot, sync: { ...snapshot.sync!, authzEpoch: '2' } }
  for (const next of [changed, { ...changed, viewer: teammate }, { ...changed, viewer: teammate, workspace: { ...data.workspace, id: 'different' } }]) {
    rerender(panel(next, query))
    expect(screen.getByLabelText('View insights')).toBe(frame)
    expect(screen.queryByRole('table')).toBeNull()
    await advance()
    expect(cells()).toContain('2')
  }
  act(() => invalidate({ force: true }))
  expect(screen.queryByRole('table')).toBeNull()
  await advance()
  read.mockRejectedValueOnce(new ApiError('Denied', 403))
  act(() => invalidate({ force: true, reconnect: true }))
  expect.soft(screen.queryByRole('table')).toBeNull()
  await advance(2100)
  expect(screen.queryByRole('table')).toBeNull()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(read).toHaveBeenCalledTimes(7)
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance()
  expect(cells()).toContain('2')
  read.mockRejectedValue(new ApiError('Busy', 503))
  act(() => invalidate({ force: true, reconnect: true }))
  await advance(180000)
  expect(screen.queryByRole('table')).toBeNull()
  expect(read).toHaveBeenCalledTimes(14)
  read.mockResolvedValue(source === 'pages' ? { items: [item] } : reply())
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(60000)
  expect(cells()).toContain('1')
  expect(read).toHaveBeenCalledTimes(15)
})

it('clears on access reset, ignores a late reply and clears again on refusal', async () => {
  let finish!: (result: unknown) => void
  counts.mockResolvedValueOnce(reply()).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  const view = render(panel())
  await advance()
  expect(cells()).toContain('1')
  act(() => invalidate({ force: true, reconnect: true }))
  expect(screen.queryByRole('table')).toBeNull()
  await advance(3000)
  view.rerender(panel({ ...data, viewer: teammate }))
  await advance()
  finish(reply(8))
  await advance()
  expect(cells()).toContain('1')
  counts.mockRejectedValueOnce(new ApiError('Denied', 403))
  act(() => invalidate({ issueId: 'child' }))
  await advance(5000)
  expect(screen.queryByRole('table')).toBeNull()
  expect(pages).not.toHaveBeenCalled()
})

it('recounts survivors after removal, revision, relation and title edits, even with a backward clock', async () => {
  counts.mockResolvedValueOnce(reply(2)).mockResolvedValueOnce(reply(3))
  const view = render(panel())
  await advance()
  act(() => invalidate({ removedIssueIds: ['blocker'] }))
  expect(screen.queryByRole('table')).toBeNull()
  const next = { ...data, issueCollectionRevision: 1 }
  view.rerender(panel(next))
  await advance(2999)
  expect(counts).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(cells()).toContain('3')
  vi.setSystemTime(Date.now() - 3600000)
  invalidate({ issueId: 'other-team' })
  view.rerender(panel({ ...next, issues: [{ ...item, title: 'Edited', archivedAt: new Date().toISOString() }] }))
  await advance(5000)
  expect(cells()).toContain('1')
  expect(counts).toHaveBeenCalledTimes(3)
})

it.each(['projects', 'releases', 'customerRequests', 'cycles'] as const)('refreshes after %s change without an issue echo', async field => {
  const view = render(panel())
  await advance()
  view.rerender(panel({ ...data, [field]: [] } as BootstrapData))
  await advance(5000)
  expect(counts).toHaveBeenCalledTimes(2)
})

it.each([{ releaseId: 'r' }, { nested: true }, { filter: { field: 'createdAt', operator: 'after', values: ['2026-01-01T00:00:00Z'] } }])('keeps unsupported scopes on pages %#', async query => {
  render(panel(data, query))
  await advance()
  expect(counts).not.toHaveBeenCalled()
  expect(pages).toHaveBeenCalledTimes(1)
})

it('finishes a slow rolling walk across a clock tick and renews the cutoff on wake', async () => {
  const rolling = (now: number) => ({ filter: { field: 'createdAt', operator: 'after', values: [new Date(now - 604800000).toISOString()] } })
  pages.mockImplementation(async ({ cursor = '0' }) => {
    await new Promise(resolve => setTimeout(resolve, 1600))
    return { items: [{ ...item, id: cursor }], hasMore: Number(cursor) < 39, nextCursor: String(Number(cursor) + 1) }
  })
  render(panel(data, rolling))
  await advance(65000)
  expect(cells()).toEqual([state.name, '40', '40'])
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(3600000)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance()
  expect(pages.mock.lastCall?.[0].filter).toEqual(rolling(Date.now()).filter)
  expect(counts).not.toHaveBeenCalled()
})

it('restarts a hidden split read on wake with a fresh first page', async () => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  pages.mockImplementationOnce(async () => {
    visibility.mockReturnValue('hidden')
    document.dispatchEvent(new Event('visibilitychange'))
    return { items: [{ ...item, id: 'gone' }], hasMore: true, nextCursor: 'more' }
  })
  render(panel(data, { releaseId: 'r' }))
  await advance()
  invalidate({ issueId: 'gone' })
  await advance(3600000)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance()
  expect(pages.mock.lastCall?.[0].cursor).toBeUndefined()
  expect(cells()).toEqual([state.name, '1', '1'])
})

it('exports the full count table before drilling and the refreshed survivors after a blocker is removed', async () => {
  vi.useRealTimers()
  const user = userEvent.setup()
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  const download = async () => {
    await user.click(screen.getByRole('button', { name: 'Open menu' }))
    await user.click(await screen.findByRole('menuitem', { name: 'Export insights as CSV…' }))
    const link = click.mock.contexts.at(-1) as HTMLAnchorElement
    return decodeURIComponent(link.href.slice(link.href.indexOf(',') + 1))
  }
  const filter = { and: [{ field: 'relation:blocked_by', operator: 'isNotEmpty' }] }
  counts.mockResolvedValue(reply(2))
  pages.mockResolvedValueOnce({ items: [item, { ...item, id: 'other' }] })
  const view = render(panel(data, { filter }))
  await screen.findByRole('table')
  expect(await download()).toContain('"In progress","2","2"')
  expect(pages).not.toHaveBeenCalled()
  fireEvent.click(within(screen.getAllByRole('row')[1]).getAllByRole('button')[0])
  await act(async () => {})
  expect(drill.mock.lastCall?.[0]).toHaveLength(2)
  vi.useFakeTimers()
  try {
    act(() => invalidate({ removedIssueIds: ['blocker'] }))
    view.rerender(panel({ ...data, issueCollectionRevision: 1 }, { filter }))
    await advance(3000)
  } finally { vi.useRealTimers() }
  await screen.findByRole('table')
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: item.id }])
  expect(await download()).toContain('"In progress","1","1"')
  expect(pages.mock.lastCall?.[0].filter).toEqual(filter)
})

it('counts automatic parent completion after a reconnect, a batch of 51 children and an archive', async () => {
  const completed = { ...state, id: 'done', name: 'Done', type: 'completed' }
  const child = { ...item, id: 'child', parentId: 'parent' }
  const snapshot = { ...data, issues: [child] }
  const done = { ...reply(), states: [completed], rows: [{ key: completed.id, count: 1 }],
    cells: [{ row: completed.id, segment: '2', count: 1 }] }
  counts.mockResolvedValueOnce(reply(52)).mockResolvedValueOnce(reply(51)).mockResolvedValueOnce(done)
  const view = render(panel(snapshot))
  await advance()
  act(() => invalidate({ force: true, reconnect: true }))
  await advance(3000)
  expect(cells()).toContain('51')
  const ids = [child.id, ...Array.from({ length: 50 }, (_, index) => 'sibling-' + index)]
  act(() => invalidate({ issueIds: ids }))
  view.rerender(panel({ ...snapshot, issues: [{ ...child, archivedAt: new Date().toISOString() }] }))
  await advance(10000)
  expect(cells()).toEqual(['Done', '1', '1'])
  expect(counts).toHaveBeenCalledTimes(3)
  expect(pages).not.toHaveBeenCalled()
})

it('recounts a removed relation after another edit and an independent collection revision', async () => {
  counts.mockResolvedValueOnce(reply(3)).mockResolvedValueOnce(reply(2)).mockResolvedValueOnce(reply(1))
  const query = { filter: { field: 'relation:blocked_by', operator: 'isNotEmpty' } }
  const view = render(panel(data, query))
  await advance()
  act(() => invalidate({ issueId: 'other-end' }))
  const edited = { ...data, issues: [{ ...item, title: 'Updated' }] }
  view.rerender(panel(edited, query))
  await advance(5000)
  expect(cells()).toContain('2')
  view.rerender(panel({ ...edited, issueCollectionRevision: 2 }, query))
  await advance(3000)
  expect(cells()).toEqual([state.name, '1', '1'])
  expect(counts.mock.calls.map(([scope]) => scope.filter)).toEqual([query.filter, query.filter, query.filter])
  expect(pages).not.toHaveBeenCalled()
})

const selectPriority = () => fireEvent.click(within(screen.getAllByRole('row')[1]).getAllByRole('button')[2])

it('merges a renamed workflow before the trailing read and drills both states', async () => {
  const old = { ...state, id: 'other', name: 'Other', position: (state.position ?? 0) + 1 }
  const fresh = { ...old, name: state.name }
  counts.mockResolvedValue({ ...reply(2), states: [state, fresh], rows: [state, fresh].map(s => ({ key: s.id, count: 1 })),
    cells: [...reply().cells, { row: old.id, segment: '2', count: 1 }] })
  pages.mockResolvedValue({ items: [item, { ...item, id: 'second', state: fresh }] })
  const view = render(panel({ ...data, states: [state, old] }))
  await advance()
  view.rerender(panel({ ...data, states: [state, fresh] }))
  expect(cells()).toEqual([state.name, '2', '2'])
  expect(counts).toHaveBeenCalledTimes(1)
  selectPriority()
  await advance()
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: item.id }, { id: 'second' }])
})

it('keeps a fallback drill scoped while a removal is rechecked', async () => {
  counts.mockResolvedValue({ kind: 'insightCountsV1', complete: false, fallback: 'pages' })
  render(panel())
  await advance()
  selectPriority()
  expect(drill.mock.lastCall?.[0]).toHaveLength(1)
  act(() => invalidate({ removedIssueIds: ['unrelated'] }))
  expect(drill.mock.lastCall?.[0]).toEqual([])
  await advance(3000)
  expect(drill.mock.lastCall?.[0]).toHaveLength(1)
})

it('keeps the parent list empty on drill refusal', async () => {
  pages.mockRejectedValue(new ApiError('Denied', 403))
  render(panel())
  await advance()
  selectPriority()
  await advance()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(drill.mock.lastCall?.[0]).toEqual([])
})

it('queues one trailing refresh for collection revisions during an active count', async () => {
  let finish!: () => void
  counts.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(reply()) }))
  const view = render(panel())
  await advance()
  for (const revision of [1, 2, 3]) {
    view.rerender(panel({ ...data, issueCollectionRevision: revision }))
    await advance(100)
  }
  expect(counts).toHaveBeenCalledTimes(1)
  finish()
  await advance(2999)
  expect(counts).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(counts).toHaveBeenCalledTimes(2)
})

it('caps the first edit deadline after a slow load', async () => {
  counts.mockImplementationOnce(async () => { await new Promise(resolve => setTimeout(resolve, 3000)); return reply() })
  render(panel())
  await advance(3001)
  act(() => invalidate({ issueId: 'a' }))
  await advance(2999)
  expect(counts).toHaveBeenCalledTimes(1)
  await advance(7001)
  expect(counts).toHaveBeenCalledTimes(2)
})

it('spaces rolling renewals from the last completed walk', async () => {
  vi.setSystemTime(new Date(2026, 0, 1, 12, 0, 59, 500))
  render(panel(data, now => ({ filter: { field: 'createdAt', operator: 'after', values: [new Date(now - 86400000).toISOString()] } })))
  await advance(2999)
  expect(pages).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(pages).toHaveBeenCalledTimes(2)
})

it('keeps a sorted table mounted while drilling from counts into matching issues', async () => {
  const done = { ...state, id: 'done', type: 'completed' as const, name: 'Done' }
  counts.mockResolvedValue({ ...reply(3), states: [state, done], rows: [{ key: state.id, count: 1 }, { key: done.id, count: 2 }],
    cells: [...reply().cells, { row: done.id, segment: '2', count: 2 }] })
  pages.mockResolvedValue({ items: [item, { ...item, id: 'd1', state: done }, { ...item, id: 'd2', state: done }] })
  render(panel({ ...data, states: [state, done] }))
  await advance()
  const table = screen.getByRole('table')
  const header = screen.getAllByRole('columnheader')[1]
  fireEvent.click(within(header).getByRole('button'))
  expect(cells()[0]).toBe('Done')
  selectPriority()
  expect(screen.queryByRole('table')).toBe(table)
  expect(screen.getByRole('status')).toHaveTextContent('Loading')
  expect(drill.mock.lastCall?.[0]).toEqual([])
  await advance()
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: 'd1' }, { id: 'd2' }])
  expect(screen.getByRole('table')).toBe(table)
  expect(header).toHaveAttribute('aria-sort', 'descending')
  expect(cells()[0]).toBe('Done')
  selectPriority()
  expect(screen.queryByRole('table')).toBe(table)
  expect(drill.mock.lastCall?.[0]).toBeUndefined()
  expect(header).toHaveAttribute('aria-sort', 'descending')
  expect(cells()[0]).toBe('Done')
  selectPriority()
  await advance()
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: 'd1' }, { id: 'd2' }])
  selectPriority()
  await advance()
  expect([counts.mock.calls.length, pages.mock.calls.length]).toEqual([1, 1])
  act(() => invalidate({ issueId: item.id }))
  await advance(4000)
  expect([counts.mock.calls.length, pages.mock.calls.length]).toEqual([2, 1])
  expect(screen.getByRole('table')).toBe(table)
  expect(header).toHaveAttribute('aria-sort', 'descending')
  act(() => invalidate({ force: true }))
  expect(screen.queryByRole('table')).toBeNull()
})

it('refreshes a quiet view promptly after a slow load and three seconds of idle time', async () => {
  counts.mockImplementationOnce(async () => { await new Promise(resolve => setTimeout(resolve, 3000)); return reply() })
  const view = render(panel())
  await advance(6000)
  view.rerender(panel({ ...data, issueCollectionRevision: 1 }))
  await advance(1100)
  expect(counts).toHaveBeenCalledTimes(2)
})

it('discards the retained table and the pending page immediately on an access reset', async () => {
  let finish!: () => void
  pages.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items: [item] }) }))
  pages.mockRejectedValueOnce(new ApiError('Denied', 403))
  render(panel())
  await advance()
  selectPriority()
  await advance()
  expect(screen.getByRole('table')).toBeVisible()
  act(() => invalidate({ force: true }))
  expect(screen.queryByRole('table')).toBeNull()
  expect(pages.mock.calls[0][1].aborted).toBe(true)
  finish()
  await advance()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(drill.mock.lastCall?.[0]).toEqual([])
})

it('allows CSV and Markdown between long rolling walks and checks once at the next minute', async () => {
  vi.setSystemTime(new Date(2026, 0, 2, 12))
  const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {})
  const rolling = (now: number) => ({ filter: { field: 'createdAt', operator: 'after', values: [new Date(now - 86400000).toISOString()] } })
  pages.mockImplementation(async ({ cursor = '0' }) => {
    await new Promise(resolve => setTimeout(resolve, 1600))
    return { items: [{ ...item, id: cursor }], hasMore: Number(cursor) < 39, nextCursor: String(Number(cursor) + 1) }
  })
  render(panel(data, rolling))
  for (let walk = 1; walk <= 3; walk++) {
    await advance(65000)
    expect(cells()).toEqual([state.name, '40', '40'])
    fireEvent.keyDown(screen.getByRole('button', { name: 'Open menu' }), { key: 'Enter' })
    await advance()
    const csv = screen.getByRole('menuitem', { name: 'Export insights as CSV…' })
    expect(csv).not.toHaveAttribute('aria-disabled', 'true')
    expect(screen.getByRole('menuitem', { name: 'Copy insights as Markdown' })).not.toHaveAttribute('aria-disabled', 'true')
    fireEvent.click(csv)
    await advance()
    expect(click).toHaveBeenCalledTimes(walk)
    await advance(54999)
    expect(pages).toHaveBeenCalledTimes(walk * 40)
    await advance(1)
    expect(pages).toHaveBeenCalledTimes(walk * 40 + 1)
    expect(pages.mock.lastCall?.[0].filter).toEqual(rolling(Date.now()).filter)
  }
})

it('finishes a trailing count by the first removal deadline and rejects obsolete totals', async () => {
  const completed: number[] = []
  counts.mockImplementation(async (_, __, signal) => {
    const attempt = counts.mock.calls.length
    await new Promise(resolve => setTimeout(resolve, 4000))
    if (!signal.aborted) completed.push(attempt)
    return reply(attempt)
  })
  render(panel())
  for (let second = 1; second <= 11; second++) {
    await advance(1000)
    act(() => invalidate({ removedIssueIds: ['gone-' + second] }))
  }
  expect(completed).toEqual([2])
  expect(screen.queryByRole('table')).toBeNull()
  await advance(1000)
  expect(counts).toHaveBeenCalledTimes(3)
  await advance(4000)
  expect(completed).toEqual([2, 3])
  expect(cells()).toEqual([state.name, '3', '3'])
})

it('withholds a removed drill row during a trailing walk and still aborts on lost access', async () => {
  render(panel())
  await advance()
  selectPriority()
  await advance()
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: item.id }])
  pages.mockImplementation(async () => {
    await new Promise(resolve => setTimeout(resolve, 4000))
    return { items: [item] }
  })
  act(() => invalidate({ removedIssueIds: ['other'] }))
  await advance(4000)
  act(() => invalidate({ removedIssueIds: [item.id] }))
  expect(drill.mock.lastCall?.[0]).toEqual([])
  await advance(3000)
  expect(pages.mock.calls[1][1].aborted).toBe(false)
  expect(drill.mock.lastCall?.[0]).toEqual([])
  await advance(7000)
  expect(pages).toHaveBeenCalledTimes(3)
  pages.mockRejectedValueOnce(new ApiError('Denied', 403))
  act(() => invalidate({ force: true }))
  expect(pages.mock.calls[2][1].aborted).toBe(true)
  await advance()
  expect(screen.getByRole('alert')).toBeVisible()
  expect(drill.mock.lastCall?.[0]).toEqual([])
})

const today = (now: number) => ({ filter: { field: 'dueDate', operator: 'is', values: [new Date(now).toDateString()] } })

it('shows Loading at midnight and blocks yesterday’s cells until the new cutoff settles', async () => {
  vi.setSystemTime(new Date(2026, 0, 2, 23, 59, 59, 500))
  render(panel(data, today))
  await advance()
  const table = screen.getByRole('table')
  pages.mockImplementationOnce(async () => {
    await new Promise(resolve => setTimeout(resolve, 5000))
    return { items: [{ ...item, id: 'today' }] }
  })
  await advance(1500)
  selectPriority()
  expect(drill.mock.lastCall?.[0]).toBeUndefined()
  expect(screen.getByRole('status')).toHaveTextContent('Loading')
  expect(screen.getByRole('table')).toBe(table)
  await advance(2000)
  expect(pages.mock.lastCall?.[0].filter).toEqual(today(Date.now()).filter)
  selectPriority()
  expect(drill.mock.lastCall?.[0]).toBeUndefined()
  await advance(4500)
  expect(screen.queryByRole('status')).toBeNull()
  selectPriority()
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: 'today' }])
})

it('clears a selected drill on wake until the new day arrives', async () => {
  vi.setSystemTime(new Date(2026, 0, 2, 23, 59))
  render(panel(data, today))
  await advance()
  selectPriority()
  expect(drill.mock.lastCall?.[0]).toHaveLength(1)
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(61000)
  pages.mockImplementationOnce(async () => {
    await new Promise(resolve => setTimeout(resolve, 2000))
    return { items: [{ ...item, id: 'new' }] }
  })
  visibility.mockReturnValue('visible')
  act(() => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(drill.mock.lastCall?.[0]).toEqual([])
  expect(screen.getByRole('status')).toHaveTextContent('Loading')
  await advance(2000)
  expect(drill.mock.lastCall?.[0]).toMatchObject([{ id: 'new' }])
})

it('exports the displayed snapshot during an edit refresh until a removal clears it', async () => {
  render(panel())
  await advance()
  counts.mockImplementationOnce(() => new Promise(() => {}))
  act(() => invalidate({ issueId: item.id }))
  fireEvent.keyDown(screen.getByRole('button', { name: 'Open menu' }), { key: 'Enter' })
  await advance()
  const exports = () => ['Export insights as CSV…', 'Copy insights as Markdown'].map(name => screen.getByRole('menuitem', { name }))
  for (const action of exports()) expect(action).not.toHaveAttribute('aria-disabled', 'true')
  await advance(3000)
  expect(counts).toHaveBeenCalledTimes(2)
  for (const action of exports()) expect(action).not.toHaveAttribute('aria-disabled', 'true')
  act(() => invalidate({ removedIssueIds: [item.id] }))
  for (const action of exports()) expect(action).toHaveAttribute('aria-disabled', 'true')
})
