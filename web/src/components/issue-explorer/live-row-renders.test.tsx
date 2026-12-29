import * as header from '@/components/content-view'
import * as filter from '@/components/my-issues/my-issues-filter-menu'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { CycleDetailPage } from '@/components/cycles/cycle-detail-page'
import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { MyIssuesPage } from '@/components/my-issues/my-issues-page'
import * as menu from '@/components/property/property-menu'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { createIssueChoices, IssueChoices } from '@/lib/issue-label-choices'
import { completed, label, makeIssue } from '@/test/fixtures'
import { visibilitySelectors } from '@/test/visibility-selectors'
import type { BootstrapData } from '@/types/flow'
import { IssueExplorerPage } from './issue-explorer-page'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { clearPagedIssueListCache } from './paged-issue-list-cache'

vi.mock('@/components/cycles/use-cycle-graph', () => ({ useCycleGraph: () => ({}) }))

afterEach(() => {
  clearPagedIssueListCache()
  localStorage.clear()
  vi.restoreAllMocks()
})

const pages = ['Assigned', 'Cycle', 'Saved view'] as const

async function liveRows(surface: typeof pages[number], statusChangedAt?: string) {
  const data = mentionFixture({ teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const cycleId = data.cycles[0].id
  const first = makeIssue({ cycleId, version: 1, statusChangedAt })
  const second = makeIssue({ id: 'other', identifier: 'TST-2', title: 'Second issue', cycleId, version: 1 })
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 2 }] })
  vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items: [first, second], total: 2, hasMore: false })
  const menus = vi.spyOn(menu, 'PropertyMenu')
  const priorityCalls = () => menus.mock.calls.filter(([props]) => props.label === 'Priority').length
  const onUpdateIssue = vi.fn().mockResolvedValue({ ...second, state: completed, version: 2 })
  const props = { onOpenIssue: vi.fn(), onUpdateIssue, onUpdateIssues: vi.fn(), onDeleteIssues: vi.fn() }
  const display = { layout: 'list', grouping: 'none', nestedSubIssues: false, properties: ['priority', 'status', ...(statusChangedAt ? ['timeInStatus'] : [])] }
  localStorage.setItem('workspace:my-issues:assigned:display', JSON.stringify({ ...display, orderCompletedByRecency: true }))
  localStorage.setItem('workspace:cycle-view:team-1:display', JSON.stringify(display))
  const savedView = { ...data.savedViews[0], display }
  const content = (data: BootstrapData) => {
    if (surface === 'Cycle') return <CycleDetailPage data={data} cycle={data.cycles[0]} team={data.teams[0]} onUpdateIssue={onUpdateIssue}
      onBack={vi.fn()} onUpdateCycle={vi.fn()} onStartCycle={vi.fn()} onOpenSidebar={vi.fn()} onCreateIssue={vi.fn()} onReload={vi.fn()} onNavigate={vi.fn()}/>
    if (surface === 'Saved view') return <IssueExplorerPage {...props} data={data} scope={{ kind: 'workspace' }} savedView={savedView}
      view="all" viewHref={view => '#' + view} onNavigateView={vi.fn()}/>
    return <MyIssuesPage {...props} data={data} initialView="assigned"/>
  }
  const page = (data: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>{content(data)}</VirtuosoMockContext.Provider>
  </TooltipProvider></I18nProvider></MemoryRouter>
  const view = render(page(data))
  await screen.findByText(second.title)
  expect(priorityCalls()).toBeGreaterThanOrEqual(2)
  menus.mockClear()
  const edited = { ...first, title: 'Edited by teammate', version: 2 }
  if (surface === 'Saved view') {
    vi.mocked(api.listIssueRecords).mockResolvedValue({ items: [edited, structuredClone(second)], total: 2, hasMore: false })
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', issue: edited } }))
  } else view.rerender(page({ ...data, issues: [edited] }))
  await screen.findByText(edited.title)
  return { priorityCalls, onUpdateIssue }
}

it.each(pages)('updates only one closed priority picker after a teammate edit in %s', async surface => {
  const { priorityCalls } = await liveRows(surface)
  expect(priorityCalls()).toBe(1)
})

it.each(pages)('shows a teammate edit and handles the first status selection on another row in %s', async surface => {
  const { onUpdateIssue } = await liveRows(surface)
  const row = screen.getByText('Second issue').closest<HTMLElement>('[data-issue-row-id]')!
  fireEvent.click(within(row).getByLabelText(/Change status/))
  fireEvent.click(await screen.findByRole('option', { name: /Done/ }))
  const target = surface === 'Cycle' ? expect.objectContaining({ id: 'other' }) : 'other'
  await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledWith(target, { stateId: completed.id }))
})

it.each(pages)('ticks only the visible status time in %s and keeps its picker usable', async surface => {
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
  try {
    const { priorityCalls } = await liveRows(surface, new Date(Date.now() - 300_000).toISOString())
    const before = priorityCalls()
    const time = screen.getByLabelText('5m in status')
    act(() => vi.advanceTimersByTime(60_000))
    expect(time).toHaveTextContent('6m')
    expect(time).toHaveAccessibleName('6m in status')
    expect(priorityCalls()).toBe(before)
    fireEvent.click(within(time.closest<HTMLElement>('[data-issue-row-id]')!).getByLabelText(/Change status/))
    expect(await screen.findByRole('option', { name: /Done/ })).toBeVisible()
  } finally { vi.useRealTimers() }
})

function cyclePage(snapshot: BootstrapData, navigate = vi.fn(), update = vi.fn()) {
  return <MemoryRouter><I18nProvider><TooltipProvider>
    <CycleDetailPage data={snapshot} cycle={snapshot.cycles[0]} team={snapshot.teams[0]} onUpdateIssue={update} onBack={vi.fn()}
      onUpdateCycle={vi.fn()} onStartCycle={vi.fn()} onOpenSidebar={vi.fn()} onCreateIssue={vi.fn()} onReload={vi.fn()} onNavigate={navigate}/>
  </TooltipProvider></I18nProvider></MemoryRouter>
}

it('matches the phone visibility rule for Chinese cycle insights', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  onTestFinished(() => { vi.unstubAllGlobals() })
  render(cyclePage(mentionFixture({ teamMembers: [], favorites: [], issues: [], issueSlas: [], teamSettings: {} })))
  const hidden = visibilitySelectors('cycles/cycles', '.flow-cycle-toolbar>')
  expect(screen.getByRole('button', { name: /周期洞察/ }).matches(hidden)).toBe(true)
  expect(screen.getByRole('button', { name: /周期详情/ }).matches(hidden)).toBe(false)
})

it.each([
  ['Due date', 'Overdue', '2026-11-02T23:59:55', '2026-11-03T00:00:05', false],
  ['Created date', '1 day ago', '2026-11-02T10:00:00', '2026-11-02T10:01:00', true],
] as const)('refreshes open cycle counts for %s with unchanged issues', async (field, preset, before, after, counted) => {
  vi.useFakeTimers({ toFake: ['Date'] })
  try {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    vi.setSystemTime(new Date(before))
    const data = mentionFixture({ teamMembers: [], favorites: [], issueSlas: [], teamSettings: {} })
    data.issues = [makeIssue({ cycleId: data.cycles[0].id, dueDate: '2026-11-02', createdAt: new Date('2026-11-01T10:00:30').toISOString() })]
    const view = render(cyclePage(data))
    fireEvent.click(screen.getByRole('button', { name: 'Add filter' }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Dates/ }))
    const dates = await screen.findByRole('listbox', { name: 'Dates' })
    fireEvent.pointerMove(within(dates).getByRole('option', { name: new RegExp(field) }), { pointerType: 'mouse' })
    await screen.findByRole('listbox', { name: field })
    const hasCount = () => screen.getByRole('option', { name: new RegExp('^' + preset) }).textContent?.includes('1 issue')
    expect(hasCount()).toBe(counted)
    vi.setSystemTime(new Date(after))
    view.rerender(cyclePage(data))
    expect(hasCount()).toBe(!counted)
  } finally { vi.useRealTimers(); vi.unstubAllGlobals() }
})

it('keeps cycle controls idle and follows renamed cycles on the first menu selection', async () => {
  const crumbs = vi.spyOn(header, 'ContentViewHeaderBreadcrumb')
  const menu = vi.spyOn(filter, 'MyIssuesFilterMenu')
  const data = mentionFixture({ teamMembers: [], favorites: [], issues: [], issueSlas: [], teamSettings: {} })
  const cycle = data.cycles[0]
  const view = render(cyclePage(data))
  expect(crumbs).toHaveBeenCalled()
  expect(menu).toHaveBeenCalled()
  crumbs.mockClear()
  menu.mockClear()
  view.rerender(cyclePage({ ...data, issues: [makeIssue({ title: 'Remote edit' })] }))
  expect.soft(crumbs).not.toHaveBeenCalled()
  expect.soft(menu).not.toHaveBeenCalled()
  const next = { ...cycle, id: 'next', number: 72, name: 'Renamed cycle' }
  const changed = { ...data, cycles: [cycle, next] }
  const navigate = vi.fn()
  view.rerender(cyclePage(changed))
  view.rerender(cyclePage(changed, navigate))
  fireEvent.click(screen.getByRole('button', { name: 'Open cycle' }))
  fireEvent.click(await screen.findByRole('option', { name: /Renamed cycle/ }))
  expect(navigate).toHaveBeenCalledWith(expect.stringContaining('/cycle/72'))
})

function renderReloadView(data: BootstrapData, display: { layout: string; grouping: string; properties: string[] }, cycle = false, store?: ReturnType<typeof createIssueChoices>) {
  const update = vi.fn()
  render(<IssueChoices.Provider value={store && { store, directory: data, write: vi.fn() }}><button>Elsewhere</button>{cycle ? <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>{cyclePage(data, undefined, update)}</VirtuosoMockContext.Provider> : <MemoryRouter><I18nProvider><TooltipProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
      <IssueExplorerPage data={data} scope={{ kind: 'workspace' }} savedView={{ ...data.savedViews[0], display }}
        view="all" viewHref={view => '#' + view} onNavigateView={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={update} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()}/>
    </VirtuosoMockContext.Provider>
  </TooltipProvider></I18nProvider></MemoryRouter>}</IssueChoices.Provider>)
  return update
}

it.each(['list', 'board', 'cycle', 'cycle-board', 'missing', 'blurred', 'moved'] as const)('checks the open picker after a forced reload (%s)', async mode => {
  const data = mentionFixture({ teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const item = makeIssue({ cycleId: data.cycles[0].id, priority: 2 })
  const result = { items: [item], total: 1, hasMore: false }
  const reads = vi.spyOn(api, 'listIssueRecords').mockResolvedValue(result)
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
  const display = { layout: mode.endsWith('board') ? 'board' : 'list', grouping: 'none', properties: ['priority'] }
  localStorage.setItem('workspace:cycle-view:team-1:display', JSON.stringify(display))
  const update = renderReloadView(data, display, mode.startsWith('cycle'))
  fireEvent.click(await screen.findByRole('combobox', { name: /high priority/i }))
  const search = await screen.findByPlaceholderText('Change priority to...')
  act(() => search.focus())
  fireEvent.change(search, { target: { value: 'urg' } })
  let finish!: () => void
  reads.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ ...result, items: [{ ...item, title: 'Confirmed', id: mode === 'missing' ? 'different' : item.id }] }) }))
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  await waitFor(() => expect(finish).toBeDefined())
  expect(screen.queryByText(item.title)).toBeNull()
  expect(search).not.toBeInTheDocument()
  if (mode === 'moved' || mode === 'blurred') {
    act(() => screen.getByText('Elsewhere').focus())
    expect(screen.getByText('Elsewhere')).toHaveFocus()
    if (mode === 'blurred') screen.getByText('Elsewhere').blur()
  }
  await act(async () => finish())
  await screen.findByText('Confirmed')
  const restored = screen.queryByPlaceholderText('Change priority to...')
  if (mode === 'missing' || mode === 'moved' || mode === 'blurred') expect(restored).toBeNull()
  else {
    expect(restored).toHaveValue('urg')
    expect(document.getElementById(restored!.getAttribute('aria-activedescendant')!)).toHaveTextContent('Urgent')
  }
  if (mode === 'moved') expect(screen.getByText('Elsewhere')).toHaveFocus()
  expect(update).not.toHaveBeenCalled()
})

it.each(['list', 'board', 'cycle', 'virtual cycle'].flatMap(surface =>
  ['returned', 'missing', 'blurred'].map(mode => ({ surface, mode }))
))('restores priority only in the original label group after a delayed reload ($surface, $mode)', async ({ surface, mode }) => {
  const cycle = surface.endsWith('cycle')
  const labels = [{ ...label, name: 'A' }, { ...label, id: 'label-2', name: 'B' }]
  const data = mentionFixture({ labels, teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const item = makeIssue({ labels, cycleId: data.cycles[0].id })
  const others = surface === 'virtual cycle' ? Array.from({ length: 80 }, (_, i) =>
    makeIssue({ id: 'other-' + i, cycleId: item.cycleId, priority: 4, labels: [] })) : []
  const result = { items: [item, ...others], total: 1 + others.length, hasMore: false }
  const reads = vi.spyOn(api, 'listIssueRecords').mockResolvedValue(result)
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: labels.map(({ id }) => ({ value: id, count: 1 })) })
  const display = { layout: surface === 'board' ? 'board' : 'list', grouping: 'label', properties: ['priority'] }
  if (cycle) localStorage.setItem('workspace:cycle-view:team-1:display', JSON.stringify(display))
  const update = renderReloadView(data, display, cycle)
  const triggers = () => screen.getAllByRole('combobox', { name: /high priority/i })
  await waitFor(() => expect(triggers()).toHaveLength(2))
  fireEvent.click(triggers()[1])
  const search = await screen.findByPlaceholderText('Change priority to...')
  act(() => search.focus())
  fireEvent.change(search, { target: { value: 'urg' } })
  let finish!: () => void
  const missing = cycle ? { ...item, labels: labels.slice(0, 1) } : makeIssue({ id: 'other' })
  reads.mockClear().mockImplementation(async query => cycle || query?.groupValue === labels[1].id
    ? new Promise<typeof result>(resolve => { finish = () => resolve(mode === 'missing' ? { ...result, items: [missing, ...others] } : result) })
    : result)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  await waitFor(() => expect(finish).toBeDefined())
  if (cycle) expect(search).not.toBeInTheDocument()
  else {
    expect(triggers()).toHaveLength(1)
    expect(triggers()[0]).toHaveAttribute('aria-expanded', 'false')
  }
  expect(screen.queryByPlaceholderText('Change priority to...')).toBeNull()
  if (mode === 'blurred') {
    screen.getByText('Elsewhere').focus()
    screen.getByText('Elsewhere').blur()
  }
  await act(async () => finish())
  await waitFor(() => expect(triggers()).toHaveLength(cycle && mode === 'missing' ? 1 : 2))
  expect(triggers()[0]).toHaveAttribute('aria-expanded', 'false')
  if (mode === 'returned') {
    expect(triggers()[1]).toHaveAttribute('aria-expanded', 'true')
    const restored = screen.getByPlaceholderText('Change priority to...')
    expect(restored).toHaveValue('urg')
    await waitFor(() => expect(restored).toHaveFocus())
  } else expect(screen.queryByPlaceholderText('Change priority to...')).toBeNull()
  expect(reads).toHaveBeenCalledTimes(cycle ? 1 : 2)
  expect(update).not.toHaveBeenCalled()
})

it.each([
  ['paged', 'chip'], ['paged', 'second chip'], ['paged', 'removed'], ['cycle', 'chip'], ['cycle', 'removed'], ['cycle', 'overflow'],
])('restores only the original Labels trigger on the %s board (%s)', async (surface, mode) => {
  const cycle = surface === 'cycle'
  const labels = (mode === 'overflow' ? ['A', 'B', 'C', 'D', 'E'] : ['A', 'B']).map(name => ({ ...label, name, id: 'label-' + name }))
  const data = mentionFixture({ labels, teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const item = makeIssue({ labels, cycleId: data.cycles[0].id })
  const result = { items: [item], total: 1, hasMore: false }
  const reads = vi.spyOn(api, 'listIssueRecords').mockResolvedValue(result)
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: labels.map(({ id }) => ({ value: id, count: 1 })) })
  const display = { layout: 'board', grouping: 'label', properties: ['labels'] }
  if (cycle) localStorage.setItem('workspace:cycle-view:team-1:display', JSON.stringify(display))
  const update = renderReloadView(data, display, cycle)
  const chips = () => Array.from(screen.queryByRole('listitem', { name: 'B' })?.querySelectorAll<HTMLElement>('[data-property="labels"]') ?? [])
  const original = () => mode === 'overflow' ? chips().at(-1)! : chips()[mode === 'second chip' ? 1 : 0]
  await waitFor(() => expect(chips()).toHaveLength(labels.length))
  expect(original()).toHaveTextContent(mode === 'overflow' ? '+1 labels' : mode === 'second chip' ? 'B' : 'A')
  fireEvent.click(original())
  const placeholder = 'Change or add labels...'
  const search = await screen.findByPlaceholderText(placeholder)
  act(() => search.focus())
  fireEvent.change(search, { target: { value: 'B' } })
  let finish!: () => void
  const next = mode === 'removed' ? { ...item, labels: labels.slice(1) } : item
  reads.mockClear().mockImplementation(async query => cycle || query?.groupValue === labels[1].id
    ? new Promise<typeof result>(resolve => { finish = () => resolve({ ...result, items: [next] }) }) : result)
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  await waitFor(() => expect(finish).toBeDefined())
  expect(chips()).toHaveLength(0)
  expect(screen.queryByPlaceholderText(placeholder)).toBeNull()
  await act(async () => finish())
  await waitFor(() => expect(chips()).toHaveLength(next.labels.length))
  const expanded = () => document.querySelectorAll('[data-property="labels"][aria-expanded="true"]')
  expect(expanded()).toHaveLength(mode === 'removed' ? 0 : 1)
  if (mode !== 'removed') {
    expect(expanded()[0]).toBe(original())
    const restored = screen.getByPlaceholderText(placeholder)
    expect(restored).toHaveValue('B')
    await waitFor(() => expect(restored).toHaveFocus())
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(original()).toHaveFocus())
  }
  expect(screen.queryByPlaceholderText(placeholder)).toBeNull()
  expect(reads).toHaveBeenCalledTimes(cycle ? 1 : 2)
  expect(update).not.toHaveBeenCalled()
})

it.each(['paged chip', 'cycle last label', 'cycle overflow', 'cycle click'])('keeps the restored Labels search open after removing its trigger (%s)', async mode => {
  const cycle = mode !== 'paged chip'
  const names = mode === 'cycle overflow' ? ['A', 'B', 'C', 'D', 'Bug'] : cycle ? ['Bug'] : ['Bug', 'B']
  const labels = names.map(name => ({ ...label, groupId: undefined, name, id: 'label-' + name }))
  const data = mentionFixture({ labels, teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const item = makeIssue({ labels, cycleId: data.cycles[0].id })
  const result = { items: [item], total: 1, hasMore: false }
  const reads = vi.spyOn(api, 'listIssueRecords').mockResolvedValue(result)
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: labels.map(({ id }) => ({ value: id, count: 1 })) })
  const display = { layout: 'board', grouping: cycle ? 'status' : 'label', properties: ['labels'] }
  if (cycle) localStorage.setItem('workspace:cycle-view:team-1:display', JSON.stringify(display))
  const store = createIssueChoices()
  const update = renderReloadView(data, display, cycle, store)
  update.mockImplementation(async (_, input) => { store.begin([item.id], input); return item })
  const trigger = () => within(cycle ? document.querySelector<HTMLElement>('[data-board-card]')! : screen.getByRole('listitem', { name: 'B' }))
    .getByText(mode === 'cycle overflow' ? '+1 labels' : 'Bug')
  const user = userEvent.setup()
  await user.click(await waitFor(trigger))
  const placeholder = 'Change or add labels...'
  await user.type(await screen.findByPlaceholderText(placeholder), 'Bug')
  let finish!: () => void
  reads.mockClear().mockImplementation(async query => cycle || query?.groupValue === 'label-B'
    ? new Promise<typeof result>(resolve => { finish = () => resolve(result) }) : result)
  groups.mockClear()
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  await waitFor(() => expect(finish).toBeDefined())
  expect(screen.queryByPlaceholderText(placeholder)).toBeNull()
  await act(async () => finish())
  const restored = await screen.findByPlaceholderText(placeholder)
  await waitFor(() => expect(restored).toHaveFocus())
  expect(groups.mock.calls.map(([query]) => query?.groupBy)).toEqual(cycle ? [] : ['labels', 'none'])
  groups.mockClear()
  const option = () => screen.getByRole('option', { name: /Bug/ })
  expect(option()).toHaveAttribute('aria-checked', 'true')
  const target = cycle ? expect.objectContaining({ id: item.id }) : item.id
  if (mode === 'cycle click') await user.click(option())
  else await user.keyboard('{Enter}')
  expect(update).toHaveBeenCalledExactlyOnceWith(target, { removedLabelIds: ['label-Bug'] })
  expect(restored).toBeInTheDocument()
  expect(mode === 'cycle click' ? option() : restored).toHaveFocus()
  expect(restored).toHaveValue('Bug')
  expect(option()).toHaveAttribute('aria-checked', 'false')
  await user.click(option())
  expect(update).toHaveBeenCalledTimes(2)
  expect(update).toHaveBeenLastCalledWith(target, { addedLabelIds: ['label-Bug'] })
  expect(option()).toHaveAttribute('aria-checked', 'true')
  await user.keyboard('{Escape}')
  await waitFor(() => expect(trigger().closest('button')).toHaveFocus())
  expect(screen.queryByPlaceholderText(placeholder)).toBeNull()
  expect(reads).toHaveBeenCalledTimes(cycle ? 1 : 2)
  expect(groups).not.toHaveBeenCalled()
})

it.each(['second', 'moved chip', 'more', 'missing'])('restores only the open board label chip after a reload (%s)', async mode => {
  const labels = ['Alpha', 'Beta', 'Gamma', 'Theta', 'Zeta'].map(name => ({ ...label, id: name, name }))
  const data = mentionFixture({ labels, teamMembers: [], favorites: [], issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  const item = makeIssue({ labels })
  const result = { items: [item], total: 1, hasMore: false }
  const reads = vi.spyOn(api, 'listIssueRecords').mockResolvedValue(result)
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
  const update = renderReloadView(data, { layout: 'board', grouping: 'none', properties: ['labels'] })
  const triggers = () => screen.getAllByRole('combobox', { name: /^Change labels/ })
  const placeholder = 'Change or add labels...'
  await waitFor(() => expect(triggers()).toHaveLength(5))
  fireEvent.click(triggers()[mode === 'more' ? 4 : 1])
  const search = await screen.findByPlaceholderText(placeholder)
  await waitFor(() => expect(search).toHaveFocus())
  fireEvent.change(search, { target: { value: 'bet' } })
  const returned = mode === 'more' || mode === 'second' ? labels : labels.filter(label => label.name !== (mode === 'missing' ? 'Beta' : 'Alpha'))
  reads.mockResolvedValueOnce({ ...result, items: [{ ...item, title: 'Confirmed', labels: returned }] })
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  await screen.findByText('Confirmed')
  await waitFor(() => {
    const expanded = triggers().filter(trigger => trigger.getAttribute('aria-expanded') === 'true')
    expect(expanded).toHaveLength(mode === 'missing' ? 0 : 1)
    if (mode === 'missing') expect(screen.queryAllByPlaceholderText(placeholder)).toHaveLength(0)
    else {
      expect(expanded[0]).toHaveTextContent(mode === 'more' ? '+1 labels' : 'Beta')
      expect(screen.getAllByRole('dialog')).toHaveLength(1)
      expect(screen.getByPlaceholderText(placeholder)).toHaveValue('bet')
      expect(screen.getByPlaceholderText(placeholder)).toHaveFocus()
    }
  })
  expect(reads).toHaveBeenCalledTimes(2)
  expect(update).not.toHaveBeenCalled()
})
