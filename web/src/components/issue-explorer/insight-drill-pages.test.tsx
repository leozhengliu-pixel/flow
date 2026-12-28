import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { MyIssuesPage } from '@/components/my-issues/my-issues-page'
import type { MyIssuesDisplayOptions } from '@/components/my-issues/my-issues-surface'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as api from '@/lib/api'
import { clearPagedIssueListCache } from './paged-issue-list-cache'
import { I18nProvider } from '@/i18n/i18n'
import { linkRemoteIssues } from '@/store/apply-realtime-patch'
import { backlog, makeBootstrap, makeIssue } from '@/test/fixtures'
import type { BootstrapData, SavedView } from '@/types/flow'
import { encodeFiltersParam } from './advanced-filter'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { IssueExplorerPage } from './issue-explorer-page'

vi.mock('@nivo/bar', () => ({ ResponsiveBar: () => <svg/> }))

afterEach(() => {
  clearPagedIssueListCache()
  localStorage.clear()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

const pages = ['workspace', 'assigned'] as const

function showPage(page: typeof pages[number] | 'activity', data: BootstrapData, options: Partial<MyIssuesDisplayOptions>, saved = false) {
  const slug = data.workspace.urlKey
  const key = page === 'workspace' ? `${slug}:issue-explorer:workspace:all` : `${slug}:my-issues:${page}`
  const display = { layout: 'list', grouping: 'none', ordering: 'priority', nestedSubIssues: false, ...options, properties: [...options.properties ?? ['id']] }
  localStorage.setItem(`${key}:display`, JSON.stringify(display))
  const savedView: SavedView | undefined = saved ? { id: 'view-1', name: 'Mine', description: '', resource: 'issues', scope: 'personal', ownerId: data.viewer.id, view: 'all', filters: [], display, createdAt: '', updatedAt: '' } : undefined
  const props = { onOpenIssue: vi.fn(), onUpdateIssue: vi.fn(), onUpdateIssues: vi.fn(), onDeleteIssues: vi.fn() }
  const pageView = (data: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
    {page === 'workspace'
      ? <IssueExplorerPage {...props} savedView={savedView} data={data} scope={{ kind: 'workspace' }} view="all" viewHref={view => `#${view}`} onNavigateView={vi.fn()}/>
      : <MyIssuesPage {...props} data={data} initialView={page} renderIssuePreview={issue => <div title={issue.title}>Preview {issue.identifier}</div>}/>}
  </VirtuosoMockContext.Provider></TooltipProvider></I18nProvider></MemoryRouter>
  const view = render(pageView(data))
  return (patch: Partial<BootstrapData>) => view.rerender(pageView({ ...data, ...patch }))
}

async function drillStatus() {
  fireEvent.click(screen.getByRole('button', { name: /^Open insights$/i }))
  const table = await screen.findByRole('table', { name: 'Insights table' })
  const status = within(table).getAllByRole('row')[1]
  fireEvent.click(within(status).getAllByRole('button')[0])
}

it.each(pages)('counts drill matches in a hidden priority group on %s', async page => {
  const requests = vi.spyOn(globalThis, 'fetch')
  const issue = makeIssue({ priority: 2 })
  showPage(page, makeBootstrap({ issues: [issue], issueSlas: [] }), { grouping: 'priority', hiddenGroupIds: ['priority-2'] })
  await drillStatus()
  expect(screen.queryByText(issue.title)).toBeNull()
  expect(requests).not.toHaveBeenCalled()
  expect(screen.getByText('1 issues hidden by display options')).toBeVisible()
  fireEvent.click(screen.getByRole('button', { name: 'Show hidden issues' }))
  expect(screen.getByText(issue.title)).toBeVisible()
  expect(requests).not.toHaveBeenCalled()
})

it.each(pages)('reveals archived drill matches including triage on %s', async page => {
  const requests = vi.spyOn(globalThis, 'fetch')
  const archivedAt = '2026-09-01T00:00:00Z'
  const issue = makeIssue({ archivedAt, state: backlog, triagedAt: '2026-08-01T00:00:00Z' })
  const triage = makeIssue({ archivedAt, state: backlog, id: 'other', identifier: 'TST-2', title: 'Awaiting triage' })
  const data = makeBootstrap({ issues: [issue, triage], issueSlas: [], teamSettings: {} })
  data.teamSettings[issue.team.id] = { teamId: issue.team.id, triageEnabled: true } as BootstrapData['teamSettings'][string]
  const view = page === 'workspace' ? 'workspace:issue-explorer:workspace:all' : 'my-issues-assigned'
  localStorage.setItem(`flow:saved-view:${view}:insights`, JSON.stringify({ showArchived: true }))
  showPage(page, data, { showArchived: false, showTriageIssues: false })
  await drillStatus()
  expect(screen.getByText('2 issues hidden by display options')).toBeVisible()
  fireEvent.click(screen.getByRole('button', { name: 'Show hidden issues' }))
  expect(requests).not.toHaveBeenCalled()
  expect(screen.getByText(issue.title)).toBeVisible()
  expect(screen.getByText(triage.title)).toBeVisible()
  expect(screen.queryByText('Show hidden issues')).toBeNull()
})

const activityDate = '2026-08-03T12:00:00Z'

function pagedReads(first = makeIssue(), matches = [first]) {
  vi.spyOn(api, 'listInsightCounts').mockResolvedValue({ kind: 'insightCountsV1', complete: false, fallback: 'pages' })
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => {
    const items = query?.includeStatusHistory === undefined ? [first] : matches
    return { total: items.length, items: items.map(issue => query?.includeViewerActivity ? { ...issue, myActivityAt: activityDate } : issue), hasMore: false }
  })
  const detail = vi.spyOn(api, 'fetchIssueRecord').mockImplementation(async id => matches.find(issue => issue.id === id)!)
  return () => [groups.mock.calls.length, records.mock.calls.length, detail.mock.calls.length]
}

it.each(['workspace', 'activity'] as const)('keeps the My activity date in a paged %s drill', async page => {
  const counts = pagedReads()
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  showPage(page, data, { properties: new Set(['id', 'myActivity']) })
  expect(await screen.findByLabelText(/^My activity /)).toHaveAttribute('datetime', activityDate)
  expect(counts()).toEqual([1, 1, 0])
  await drillStatus()
  expect(counts()).toEqual([1, 2, 0])
  expect(screen.queryByLabelText('No activity')).toBeNull()
  expect(screen.getByLabelText(/^My activity /)).toHaveAttribute('datetime', activityDate)
})

async function refreshDrill(change: () => void) {
  vi.useFakeTimers()
  try {
    act(change)
    await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
  } finally { vi.useRealTimers() }
}

async function splitDrill() {
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(min-width: 801px)', addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const first = makeIssue({ priority: 1 })
  const second = makeIssue({ id: 'other', identifier: 'TST-2', title: 'Insights only', priority: 2 })
  const matches = [first, second]
  const counts = pagedReads(first, matches)
  const refresh = showPage('assigned', makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} }), { layout: 'split' })
  expect(await screen.findByText('Preview TST-1')).toBeVisible()
  expect(counts()).toEqual([1, 1, 0])
  await drillStatus()
  const link = screen.getByText(second.title).closest('a')!
  expect(counts()).toEqual([1, 2, 0])
  return { counts, link, second, matches, refresh }
}

it.each(['click', 'keyboard'])('previews a drill match beyond the loaded page by %s', async method => {
  const { counts, link } = await splitDrill()
  await act(async () => {
    if (method === 'click') fireEvent.click(link)
    else fireEvent.keyDown(document.body, { key: 'j' })
  })
  expect(link).toHaveAttribute('data-active', 'true')
  expect.soft(counts()).toEqual([1, 2, 1])
  expect(screen.getByText('Preview TST-2')).toBeVisible()
  fireEvent.keyDown(document.body, { key: 'k' })
  expect(screen.getByText('Preview TST-1')).toBeVisible()
  expect(counts()).toEqual([1, 2, 1])
})

it('cancels the missing preview when the selection moves back to a loaded issue', async () => {
  const { link, second, counts } = await splitDrill()
  let finish!: (issue: typeof second) => void
  const fetchIssue = vi.mocked(api.fetchIssueRecord).mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  fireEvent.click(link)
  expect(screen.getByLabelText('Issue TST-2')).toBeVisible()
  fireEvent.keyDown(document.body, { key: 'k' })
  expect(fetchIssue.mock.lastCall?.[1]?.aborted).toBe(true)
  await act(async () => finish(second))
  expect(screen.getByText('Preview TST-1')).toBeVisible()
  expect(counts()).toEqual([1, 2, 1])
})

it('follows a refreshed drill record when the same issue stays selected', async () => {
  const { link, second, matches, refresh, counts } = await splitDrill()
  await act(async () => { fireEvent.click(link) })
  expect(screen.getByText('Preview TST-2')).toHaveAttribute('title', second.title)
  matches[1] = { ...second, version: 2, title: 'Updated off page' }
  await refreshDrill(() => refresh({ issueCollectionRevision: 1 }))
  expect(screen.getByText(matches[1].title)).toBeVisible()
  expect(screen.getByText('Preview TST-2')).toHaveAttribute('title', matches[1].title)
  expect(counts()).toEqual([1, 3, 2])
  await act(async () => refresh({ issueCollectionRevision: 1, issues: [{ ...second, version: 3, title: 'Updated in workspace' }] }))
  expect(screen.getByText('Preview TST-2')).toHaveAttribute('title', 'Updated in workspace')
  expect(counts()).toEqual([1, 3, 2])
})

it('falls back to the current drill row when refreshing its older detail fails', async () => {
  const { link, second, matches, refresh } = await splitDrill()
  await act(async () => { fireEvent.click(link) })
  expect(screen.getByText('Preview TST-2')).toHaveAttribute('title', second.title)
  matches[1] = { ...second, version: 2, title: 'Updated off page' }
  vi.mocked(api.fetchIssueRecord).mockRejectedValueOnce(new api.ApiError('Unavailable', 503))
  await refreshDrill(() => refresh({ issueCollectionRevision: 1 }))
  expect(screen.getAllByText(matches[1].title).length).toBeGreaterThan(0)
  expect(screen.queryByText('Preview TST-2')).toBeNull()
})

it.each(['removal', 'access reset'])('drops the off-page preview immediately on %s during a scan', async reason => {
  const { link, second, refresh } = await splitDrill()
  await act(async () => { fireEvent.click(link) })
  expect(screen.getByText('Preview TST-2')).toBeVisible()
  let finish!: () => void
  const records = vi.mocked(api.listIssueRecords)
  records.mockImplementationOnce(() => new Promise(resolve => {
    finish = () => resolve({ items: [makeIssue(), second], total: 2, hasMore: false })
  }))
  await refreshDrill(() => refresh({ issueCollectionRevision: 1 }))
  const signal = records.mock.lastCall?.[1]
  records.mockResolvedValue({ items: [makeIssue()], total: 1, hasMore: false })
  const detail = { workspaceKey: 'workspace', ...(reason === 'removal' ? { removedIssueIds: [second.id] } : { force: true }) }
  await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail })) })
  expect(screen.queryByText('Preview TST-2')).toBeNull()
  expect(signal?.aborted).toBe(true)
  await act(async () => finish())
  expect(screen.queryAllByText(second.title)).toHaveLength(0)
})

it('reads the off-page preview again after closing and reopening Insights', async () => {
  const { link, second, matches, counts } = await splitDrill()
  await act(async () => { fireEvent.click(link) })
  fireEvent.click(screen.getByRole('button', { name: 'Close view insights' }))
  expect(await screen.findByText('Preview TST-1')).toBeVisible()
  matches[1] = { ...second, title: 'Changed while closed' }
  await drillStatus()
  await act(async () => { fireEvent.click(screen.getByText(matches[1].title)) })
  expect(screen.getByText('Preview TST-2')).toHaveAttribute('title', matches[1].title)
  expect(counts()[2]).toBe(2)
})

it.each([403, 404])('drops a drill result when the detail read returns %s', async status => {
  const { link, second, matches } = await splitDrill()
  vi.mocked(api.fetchIssueRecord).mockRejectedValueOnce(new api.ApiError('Unavailable', status))
  vi.useFakeTimers()
  try {
    await act(async () => { fireEvent.click(link) })
    expect(screen.queryAllByText(second.title)).toHaveLength(0)
    expect(screen.queryByText('Preview TST-1')).toBeNull()
    matches.pop()
    await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
    expect(screen.queryAllByText(second.title)).toHaveLength(0)
    expect(screen.getByText('Preview TST-1')).toBeVisible()
  } finally { vi.useRealTimers() }
})

it.each(pages)('loads the whole %s drill on demand from a count chart', async page => {
  const item = makeIssue({ priority: 2, version: 3 })
  pagedReads(item)
  const state = item.state
  const counts = vi.mocked(api.listInsightCounts).mockResolvedValue({
    kind: 'insightCountsV1', complete: true, slice: 'status', segment: 'priority', issueCount: 1,
    rows: [{ key: state.id, count: 1 }], segments: [{ key: '2', count: 1 }], states: [state],
    cells: [{ row: state.id, segment: '2', count: 1 }],
  })
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  showPage(page, data, {})
  fireEvent.click(screen.getByRole('button', { name: /^Open insights$/i }))
  const table = await screen.findByRole('table', { name: 'Insights table' })
  const reads = () => vi.mocked(api.listIssueRecords).mock.calls.filter(([q]) => q?.includeStatusHistory === false)
  expect(counts).toHaveBeenCalledTimes(1)
  expect(reads()).toHaveLength(0)
  await act(async () => fireEvent.click(within(within(table).getAllByRole('row')[1]).getAllByRole('button')[0]))
  expect(reads()).toHaveLength(1)
  expect(reads()[0][0]?.filter).toEqual(counts.mock.calls[0][0].filter)
  expect(screen.getByText(item.title)).toBeVisible()
})

it('rebuilds a rolling workspace filter after waking on the same day', async () => {
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  localStorage.setItem('workspace:issue-explorer:workspace:all:filters', JSON.stringify([
    { id: 'recent', field: 'dates', fieldLabel: 'Dates', operator: 'after', value: 'created:-1w', valueLabel: '1 week ago' },
  ]))
  pagedReads()
  vi.useFakeTimers({ now: new Date(2026, 10, 1, 11) })
  const since = () => new Date(Date.now() - 7 * 86400000).toISOString()
  const filter = () => vi.mocked(api.listIssueRecords).mock.calls.flatMap(([query]) => query?.includeStatusHistory === false ? [JSON.stringify(query.filter)] : []).at(-1)
  try {
    await act(async () => { showPage('workspace', data, {}) })
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: /^Open insights$/i })) })
    expect(filter()).toContain(since())
    await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
    vi.setSystemTime(Date.now() + 120000)
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    expect(filter()).toContain(since())
    expect(api.listInsightCounts).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})

it('clears the first-page split preview when a drill refresh is refused', async () => {
  await splitDrill()
  expect(screen.getByText('Preview TST-1')).toBeVisible()
  vi.mocked(api.listIssueRecords).mockRejectedValue(new api.ApiError('Denied', 403))
  await act(async () => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } }))
  })
  expect(await screen.findByText('Could not load insights')).toBeVisible()
  expect(screen.queryByText('Preview TST-1')).toBeNull()
})

it('refreshes the hidden total with the paged list for remote edits and immediately for local edits', async () => {
  localStorage.setItem('workspace:issue-explorer:workspace:all:filters', JSON.stringify([
    { id: 'p', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '2', valueLabel: 'High' },
  ]))
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [] })
  let total = 1
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async () => ({ items: [], hasMore: false, total }))
  const totals = () => records.mock.calls.filter(([query]) => query?.includeTotal).length
  let issues: BootstrapData['issues'] = []
  vi.useFakeTimers()
  try {
    const refresh = showPage('workspace', makeBootstrap({ issueCollectionPaged: true, issues, issueSlas: [], teamSettings: {} }), {})
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    await advance(0)
    expect(screen.getByText('1 issue')).toBeVisible()
    for (let i = 0; i < 4; i++) {
      const next = [makeIssue({ id: String(i), priority: 2 })]
      linkRemoteIssues(issues, next)
      issues = next
      total++
      refresh({ issues })
      await advance(1000)
    }
    expect(totals()).toBe(groups.mock.calls.length)
    await advance(1100)
    expect(groups).toHaveBeenCalledTimes(3)
    expect(totals()).toBe(3)
    expect(screen.getByText('5 issues')).toBeVisible()
    // An issue outside the filter changes only the base count.
    const hidden = [makeIssue({ id: 'outside', priority: 1 })]
    linkRemoteIssues(issues, hidden)
    total++
    refresh({ issues: hidden })
    await advance(3000)
    expect(groups).toHaveBeenCalledTimes(3)
    expect(screen.getByText('6 issues')).toBeVisible()
    total++
    refresh({ issues: [makeIssue({ priority: 1 })] })
    await advance(0)
    expect(screen.getByText('7 issues')).toBeVisible()
  } finally { vi.useRealTimers() }
})

it.each(['refusal', 'removal', 'reconnect'])('checks the Assigned preview after closing a drill on %s', async reason => {
  const { matches, link } = await splitDrill()
  if (reason === 'reconnect') await act(async () => { fireEvent.click(link) })
  else {
    vi.mocked(api.listIssueRecords).mockRejectedValue(new api.ApiError('Denied', 403))
    vi.mocked(api.listIssueRecordGroups).mockRejectedValue(new api.ApiError('Denied', 403))
  }
  const detail = { workspaceKey: 'workspace', eventId: 'sync', ...(reason === 'removal' ? { removedIssueIds: [matches[0].id] } : { force: true, reconnect: true }) }
  await refreshDrill(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail })))
  if (reason === 'reconnect') {
    expect(screen.getByText('Preview TST-2')).toBeVisible()
    // Applying the event repeats its ID after the announcement.
    await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { ...detail, reconnect: undefined, appliedEventId: 'sync' } })) })
    expect(screen.getByText('Preview TST-2')).toBeVisible()
    fireEvent.keyDown(document.body, { key: 'k' })
    expect(await screen.findByText('Preview TST-1')).toBeVisible()
  } else {
    expect(await screen.findByText('Could not load insights')).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: 'Close view insights' }))
    expect(await screen.findByText('Could not load issues')).toBeVisible()
    fireEvent.keyDown(document.body, { key: 'j' })
    expect(screen.queryByText(/^Preview TST-/)).toBeNull()
  }
})

const high = { id: 'p', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '2', valueLabel: 'High' } as const
const windows = ['pastDay', 'pastWeek', 'pastMonth'] as const
const layouts = ['list', 'board'] as const
const rollingCases = windows.flatMap(completedWindow => layouts.flatMap(layout =>
  [true, false].flatMap(saved => [true, false].map(match => ({ completedWindow, layout, saved, match })))))

it.each(rollingCases)('settles delayed $completedWindow reads on $layout (saved=$saved, match=$match)', async ({ completedWindow, layout, saved, match }) => {
  const url = location.href
  if (saved) history.replaceState(null, '', '?filter=' + encodeFiltersParam([high]))
  else localStorage.setItem('workspace:issue-explorer:workspace:all:filters', JSON.stringify([high]))
  const items = match ? [makeIssue({ priority: 2 })] : []
  const later = () => new Promise<void>(resolve => setTimeout(resolve, 1))
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => {
    await later()
    return { groups: match ? [{ value: 'all', count: 1 }] : [] }
  })
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => {
    await later()
    return { items, total: query?.includeTotal ? 3 : items.length, hasMore: false }
  })
  const counts = vi.spyOn(api, 'listInsightCounts').mockImplementation(async () => {
    await later()
    return { kind: 'insightCountsV1', complete: false, fallback: 'pages' }
  })
  const settle = async () => {
    for (let i = 0; i < 5; i++) await act(async () => { await vi.advanceTimersByTimeAsync(2) })
  }
  const calls = () => [groups.mock.calls.length, records.mock.calls.length, counts.mock.calls.length]
  vi.useFakeTimers({ now: new Date(2026, 10, 1, 11) })
  try {
    const cutoff = Date.now()
    const refresh = showPage('workspace', makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {}, favorites: [], subscriptions: [] }), { layout, completedWindow }, saved)
    await settle()
    expect(calls()).toEqual([1, 2, 0])
    const since = new Date(cutoff - [1, 7, 30][windows.indexOf(completedWindow)] * 86400000).toISOString()
    expect(JSON.stringify(groups.mock.calls[0][0].filter)).toContain(since)
    expect(JSON.stringify(records.mock.calls.find(([query]) => query?.includeTotal)?.[0]?.filter)).toContain(since)
    if (match) expect(screen.getByText(items[0].title)).toBeVisible()
    else expect(screen.getAllByRole('button', { name: 'Clear Filters' })[0]).toBeVisible()
    refresh({})
    const toggle = screen.getByRole('button', { name: saved ? 'Open view insights' : 'Open insights' })
    fireEvent.click(toggle)
    await settle()
    expect(calls()).toEqual([1, 3, 1])
    fireEvent.click(toggle)
    await settle()
    expect(calls()).toEqual([1, 3, 1])
    await act(async () => { await vi.advanceTimersByTimeAsync(60000) })
    await settle()
    expect(calls()).toEqual([1, 3, 1])
    await act(async () => { await vi.advanceTimersByTimeAsync(new Date().setHours(24, 0, 0, 0) - Date.now()) })
    await settle()
    expect(calls()).toEqual([2, 5, 1])
    expect(JSON.stringify(groups.mock.calls[1][0].filter)).not.toContain(since)
  } finally {
    vi.useRealTimers()
    history.replaceState(null, '', url)
  }
})

it.each(layouts)('publishes the filtered %s before the optional total and retries a failed page', async layout => {
  localStorage.setItem('workspace:issue-explorer:workspace:all:filters', JSON.stringify([high]))
  const item = makeIssue({ priority: 2 })
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
  let refuse = true
  const signals: AbortSignal[] = []
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async (query, signal) => {
    if (query?.includeTotal) {
      signals.push(signal!)
      return new Promise(() => {})
    }
    if (refuse) throw new api.ApiError('Invalid page', 400)
    return { items: [item], total: 1, hasMore: false }
  })
  showPage('workspace', makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} }), { layout, properties: new Set(['id', 'priority']) })
  await act(async () => {})
  expect(screen.getByText('Could not load issues')).toBeVisible()
  refuse = false
  fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
  expect(await screen.findByText(item.title)).toBeVisible()
  expect(signals.map(signal => signal.aborted)).toEqual([true, false])
  fireEvent.click(document.querySelector('[data-property="priority"]')!)
  expect(await screen.findByRole('option', { name: /Low/ })).toBeVisible()
  expect(records).toHaveBeenCalledTimes(4)
})

it.each(layouts)('keeps one immediate total through a local %s refresh and renews on invalidation', async layout => {
  localStorage.setItem('workspace:issue-explorer:workspace:all:filters', JSON.stringify([high]))
  const item = makeIssue({ priority: 2 })
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
  const signals: AbortSignal[] = []
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  vi.spyOn(api, 'listIssueRecords').mockImplementation(async (query, signal) => {
    if (query?.includeTotal) {
      signals.push(signal!)
      if (signals.length === 2) await pending
    }
    return { items: [item], total: 3, hasMore: false }
  })
  vi.useFakeTimers()
  try {
    const refresh = showPage('workspace', makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} }), { layout, properties: new Set(['id', 'priority']) })
    await act(async () => {})
    fireEvent.click(document.querySelector('[data-property="priority"]')!)
    expect(screen.getByRole('option', { name: /Low/ })).toBeVisible()
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
    refresh({ issues: [{ ...item, priority: 4, version: 2 }] })
    expect(signals).toHaveLength(2)
    await act(async () => { await vi.advanceTimersByTimeAsync(500) })
    expect(groups).toHaveBeenCalledTimes(2)
    expect(signals).toHaveLength(2)
    expect(signals[1].aborted).toBe(false)
    await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } })) })
    expect(signals[1].aborted).toBe(true)
    expect(signals).toHaveLength(3)
    await act(async () => release())
    fireEvent.click(document.querySelector('[data-property="priority"]')!)
    expect(screen.getByRole('option', { name: /High/ })).toBeVisible()
  } finally { vi.useRealTimers() }
})

it('settles delayed Assigned reads with a relative filter and subgroups', async () => {
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  localStorage.setItem('workspace:my-issues:assigned:filters', JSON.stringify([
    { id: 'recent', field: 'dates', fieldLabel: 'Dates', operator: 'is', value: 'created:-1w', valueLabel: '1 week ago' },
  ]))
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async () => {
    await new Promise(resolve => setTimeout(resolve, 1))
    return { items: [makeIssue({ createdAt: new Date(2026, 10, 2, 10).toISOString() })], total: 1, hasMore: false }
  })
  vi.useFakeTimers({ now: new Date(2026, 10, 2, 11) })
  try {
    const refresh = showPage('assigned', data, { grouping: 'status', subGrouping: 'priority' })
    for (let i = 0; i < 5; i++) await act(async () => { await vi.advanceTimersByTimeAsync(2) })
    expect(records).toHaveBeenCalledTimes(1)
    expect(JSON.stringify(records.mock.calls[0][0]?.filter)).toContain('createdAt')
    expect(screen.getByText('Test issue')).toBeVisible()
    await act(async () => { await vi.advanceTimersByTimeAsync(600000) })
    const issues = [makeIssue({ id: 'other', title: 'Updated' })]
    linkRemoteIssues(data.issues, issues)
    refresh({ issues })
    expect(records).toHaveBeenCalledTimes(1)
    expect(screen.getByText('Test issue')).toBeVisible()
    await act(async () => { await vi.advanceTimersByTimeAsync(new Date().setHours(24, 0, 0, 0) - Date.now()) })
    for (let i = 0; i < 5; i++) await act(async () => { await vi.advanceTimersByTimeAsync(2) })
    expect(records).toHaveBeenCalledTimes(2)
    expect(records.mock.calls[1][0]?.filter).not.toEqual(records.mock.calls[0][0]?.filter)
    fireEvent.click(within(screen.getByText('Test issue').closest('a')!).getByRole('checkbox'))
    expect(screen.getByRole('toolbar', { name: '1 selected issue' })).toBeVisible()
  } finally { vi.useRealTimers() }
})
