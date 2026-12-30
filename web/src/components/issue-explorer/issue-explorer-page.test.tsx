import { clearSessionCaches } from '@/lib/session-cache-registry'
import { createIssueChoices, IssueChoices } from '@/lib/issue-label-choices'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import { MemoryRouter } from 'react-router-dom'
import type { ReactNode } from 'react'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { VirtuosoMockContext } from 'react-virtuoso'
import { beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { toast } from '@/lib/toast'
import { MyIssuesPage } from '@/components/my-issues/my-issues-page'
import { TooltipProvider } from '@/components/ui/tooltip'
import { applyLabelStateRename, applyRealtimePatch } from '@/store/apply-realtime-patch'
import * as surface from './issue-explorer-surface'
import { MyIssuesFilterMenu } from '@/components/my-issues/my-issues-filter-menu'
import * as api from '@/lib/api'
import { clearPagedIssueListCache } from './paged-issue-list-cache'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { backlog, started, label, project, viewer, makeBootstrap, makeIssue } from '@/test/fixtures'
import type { BootstrapData, IssueLabel, RealtimeEvent, SavedView } from '@/types/flow'
import type { MyIssuesDisplayOptions } from '@/components/my-issues/my-issues-surface'
import * as issueList from '@/components/my-issues/my-issues-list'
import { getCommandContext } from '@/components/command/command-context'
import * as bulk from '@/components/my-issues/my-issues-bulk-action-bar'
import * as panels from './saved-view-panels'
import * as paged from './paged-issue-list'
import * as model from './issue-explorer-model'
import { IssueExplorerPage, type IssueExplorerPageProps } from './issue-explorer-page'

vi.mock('./issue-explorer-surface', () => ({
  IssueExplorerSurface: ({ children, displayOptions, onDisplayOptionsChange, onInsightsOpenChange, detailsOpen, onDetailsOpenChange }: { children: ReactNode; displayOptions: MyIssuesDisplayOptions; onDisplayOptionsChange: (display: MyIssuesDisplayOptions) => void; onInsightsOpenChange: (open: boolean) => void; detailsOpen: boolean; onDetailsOpenChange: (open: boolean) => void }) => <div><button onClick={() => onDisplayOptionsChange({ ...displayOptions, grouping: 'priority' })}>Group by priority</button><button onClick={() => onInsightsOpenChange(true)}>Open insights</button><button onClick={() => onInsightsOpenChange(false)}>Close insights</button><button aria-pressed={detailsOpen} onClick={() => onDetailsOpenChange(!detailsOpen)}>Toggle details</button>{children}</div>,
}))
vi.mock('@nivo/bar', () => ({ ResponsiveBar: () => <svg/> }))

function page(data: BootstrapData, props: Partial<IssueExplorerPageProps> = {}) {
  return <I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}><IssueExplorerPage data={data} scope={{ kind: 'workspace' }} view="all" viewHref={view => `#${view}`} onNavigateView={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()} {...props}/></VirtuosoMockContext.Provider></I18nProvider>
}

function dataWithGroups(first: number, second: number) {
  return makeBootstrap({ favorites: [], issues: Array.from({ length: first + second }, (_, index) => makeIssue({ id: `issue-${index}`, identifier: `TST-${index + 1}`, number: index + 1, sortOrder: index, title: `Issue ${index + 1}`, state: index < first ? backlog : started, priority: index < first ? 1 : 2 })) })
}

describe('complete issue grouping', () => {
  beforeEach(() => localStorage.clear())

  it('copies and updates a selected issue once across two label groups', async () => {
    const labels = [label, { ...label, id: 'another', name: 'Second' }]
    const item = makeIssue({ labels })
    const data = makeBootstrap({ labels, issues: [item], teamSettings: {} })
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    const update = vi.fn().mockResolvedValue([item])
    const writeText = vi.fn().mockResolvedValue(undefined)
    const descriptor = Object.getOwnPropertyDescriptor(navigator, 'clipboard')
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    onTestFinished(() => {
      bar.mockRestore()
      if (descriptor) Object.defineProperty(navigator, 'clipboard', descriptor)
      else Reflect.deleteProperty(navigator, 'clipboard')
    })
    render(page(data, { defaultDisplayOverrides: { grouping: 'label' }, onUpdateIssues: update }))
    const boxes = screen.getAllByRole('checkbox', { name: 'Select issue' })
    expect(boxes).toHaveLength(2)
    const props = () => bar.mock.lastCall![0]
    fireEvent.click(boxes[0])
    await act(async () => { props().onAction('copyId', props().selectedIssues) })
    expect.soft(writeText).toHaveBeenCalledExactlyOnceWith(item.identifier)
    fireEvent.click(boxes[1])
    await act(async () => { props().onAction('labels', props().selectedIssues, label.id) })
    expect(update).toHaveBeenCalledExactlyOnceWith([item.id], { removedLabelIds: [label.id] })
  })

  it('keeps rows across a hidden status minute and edits the incoming issue on first use', async () => {
    const item = makeIssue({ version: 1, statusChangedAt: '2026-08-03T12:00:30Z' })
    const data = makeBootstrap({ issues: [item], favorites: [], teamSettings: {} })
    const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-08-03T12:01:29Z'))
    const list = vi.spyOn(issueList, 'MyIssuesList')
    onTestFinished(() => { list.mockRestore(); now.mockRestore() })
    const incoming = { ...item, version: 2, title: 'Another editor' }
    const update = vi.fn().mockResolvedValue({ ...incoming, priority: 1, version: 3 })
    const view = (issue: typeof item) => page({ ...data, issues: [issue] }, {
      defaultDisplayOverrides: { grouping: 'none', properties: new Set(['priority']) }, onUpdateIssue: update,
    })
    const { rerender } = render(view(item))
    const current = () => list.mock.lastCall![0].groups.flatMap(group => group.issues)[0]
    const before = current()
    expect(before.id).toBe(item.id)
    now.mockReturnValue(Date.parse('2026-08-03T12:01:30Z'))
    rerender(view(item))
    expect.soft(new Set([before, current()]).size).toBe(1)
    rerender(view(incoming))
    expect(await screen.findByText(incoming.title)).toBeVisible()
    await userEvent.click(screen.getByRole('combobox', { name: 'High Priority' }))
    await userEvent.click(await screen.findByText('Urgent'))
    expect(update.mock.calls[0].slice(0, 2)).toEqual([item.id, expect.objectContaining({ priority: 1 })])
  })

  it.each(['property', 'ordering'])('reads elapsed minutes when enabling the status time %s', mode => {
    const item = makeIssue({ statusChangedAt: '2026-08-03T12:00:30Z' })
    const data = makeBootstrap({ issues: [item], favorites: [], teamSettings: {} })
    const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-08-03T12:01:29Z'))
    const list = vi.spyOn(issueList, 'MyIssuesList')
    const toolbar = vi.spyOn(surface, 'IssueExplorerSurface')
    onTestFinished(() => { list.mockRestore(); toolbar.mockRestore(); now.mockRestore() })
    render(page(data, { defaultDisplayOverrides: { grouping: 'none', properties: new Set(['priority']) } }))
    const { displayOptions, onDisplayOptionsChange } = toolbar.mock.lastCall![0]
    now.mockReturnValue(Date.parse('2026-08-03T12:01:30Z'))
    act(() => onDisplayOptionsChange(mode === 'property'
      ? { ...displayOptions, properties: new Set(['timeInStatus']) }
      : { ...displayOptions, ordering: 'timeInStatus' }))
    expect(list.mock.lastCall![0].groups.flatMap(group => group.issues)[0].timeInStatusMinutes).toBe(1)
    if (mode === 'property') expect(screen.getByLabelText('1m in status')).toBeVisible()
  })

  it('renders incoming row fields and elapsed time from loaded records', async () => {
    const item = makeIssue({ project, version: 1, statusChangedAt: '2026-08-03T12:00:30Z' })
    const records = vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items: [item], total: 1, hasMore: false })
    const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
    const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-08-03T12:01:29Z'))
    onTestFinished(() => { records.mockRestore(); groups.mockRestore(); now.mockRestore(); clearPagedIssueListCache() })
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const properties = new Set(['status', 'timeInStatus', 'labels', 'project'] as const)
    const view = (issues: BootstrapData['issues'], directory = data) => <I18nProvider>
      <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>
        <paged.PagedIssueList data={{ ...directory, issues }} query={{ groupBy: 'none' }} displayProperties={properties} onOpenIssueRecord={vi.fn()}/>
      </VirtuosoMockContext.Provider>
    </I18nProvider>
    const { rerender } = render(view([]))
    expect(await screen.findByLabelText('0m in status')).toBeVisible()
    now.mockReturnValue(Date.parse('2026-08-03T12:01:30Z'))
    rerender(view([]))
    expect(screen.getByLabelText('1m in status')).toBeVisible()
    const edited = { ...item, version: 2, title: 'Edited', state: backlog,
      labels: [{ ...label, name: 'Renamed label' }], project: { ...project, name: 'Renamed project' } }
    rerender(view([edited], { ...data, labels: [], projects: [] }))
    expect(screen.getByText('Edited')).toBeVisible()
    expect(screen.getByLabelText('Change status. Current status is Backlog')).toBeVisible()
    expect(screen.getByText('Renamed label')).toBeVisible()
    expect(screen.getByText('Renamed project')).toBeVisible()
    const directory = { ...data, labels: [{ ...label, name: 'Blueberry' }], projects: [{ ...project, name: 'Winter drive' }] }
    rerender(view([edited], directory))
    expect(screen.getByText('Blueberry')).toBeVisible()
    expect(screen.getByText('Winter drive')).toBeVisible()
    rerender(view([{ ...edited, title: 'Later reply', version: 3 }], directory))
    expect(screen.getByText('Later reply')).toBeVisible()
    expect(screen.getByText('Blueberry')).toBeVisible()
    expect(screen.getByText('Winter drive')).toBeVisible()
  })

  it.each([false, true])('defers list counts and requests group summaries only for compact layouts (desktop %s)', desktop => {
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
    const counts = vi.spyOn(model, 'explorerPropertyOptions')
    const toolbar = vi.spyOn(surface, 'IssueExplorerSurface')
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    onTestFinished(() => { list.mockRestore(); counts.mockRestore(); toolbar.mockRestore(); bar.mockRestore(); vi.unstubAllGlobals() })
    vi.stubGlobal('matchMedia', vi.fn((query: string) => ({ matches: desktop && query === DESKTOP_LAYOUT_QUERY, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const { rerender } = render(page(data))
    counts.mockClear()
    rerender(page({ ...data, issues: [makeIssue({ title: 'Incoming' })] }))
    expect(counts).not.toHaveBeenCalled()
    const selected = expect.objectContaining({ id: started.id, count: 1 })
    expect(toolbar.mock.calls.at(-1)![0].filterOptions!('status')).toContainEqual(selected)
    expect(bar.mock.calls.at(-1)![0].actionOptions!('status')).toContainEqual(selected)
    expect(counts).toHaveBeenCalledTimes(1)
    expect(Boolean(list.mock.lastCall![0].onGroupSummariesChange)).toBe(!desktop)
  })

  it('draws the waiting toolbar once and uses the incoming issue on the first priority edit', async () => {
    const item = makeIssue({ version: 1, priority: 2 })
    const incoming = { ...item, title: 'Incoming edit', version: 2 }
    const records = vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items: [item], total: 1, hasMore: false })
    const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
    const toolbar = vi.spyOn(surface, 'IssueExplorerSurface')
    onTestFinished(() => { records.mockRestore(); groups.mockRestore(); toolbar.mockRestore(); clearPagedIssueListCache() })
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const update = vi.fn().mockResolvedValue({ ...incoming, priority: 1, version: 3 })
    const view = (issues: BootstrapData['issues']) => page({ ...data, issues }, {
      defaultDisplayOverrides: { grouping: 'none' }, onUpdateIssue: update,
    })
    const { rerender } = render(view([]))
    expect.soft(toolbar).toHaveBeenCalledTimes(1)
    await screen.findByText(item.title)
    rerender(view([incoming]))
    expect(await screen.findByText(incoming.title)).toBeVisible()
    const user = userEvent.setup()
    await user.click(screen.getByRole('combobox', { name: 'High Priority' }))
    await user.click(await screen.findByText('Urgent'))
    expect(update.mock.calls[0].slice(0, 2)).toEqual([item.id, expect.objectContaining({ priority: 1 })])
  })

  it('redraws the edited title alone with loaded pages and an initially empty detail collection', async () => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 7, 3, 12) })
    onTestFinished(() => { vi.useRealTimers() })
    const items = [makeIssue({ version: 1 }), makeIssue({ version: 1, id: 'other', identifier: 'TST-2', title: 'Unchanged' })]
    const records = vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items, total: 2, hasMore: false })
    const groups = vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 2 }] })
    const projectRow = model.issueToExplorerRow
    const reads = new Set<string>()
    const spy = vi.spyOn(model, 'issueToExplorerRow').mockImplementation((...args) => {
      const row = projectRow(...args)
      return { ...row, get title() { reads.add(row.id); return row.title } }
    })
    onTestFinished(() => { records.mockRestore(); groups.mockRestore(); spy.mockRestore(); clearPagedIssueListCache() })
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const view = (issues: BootstrapData['issues']) => page({ ...data, issues }, { defaultDisplayOverrides: { grouping: 'none', nestedSubIssues: true } })
    const { rerender } = render(view([]))
    expect(await screen.findByText('Unchanged')).toBeVisible()
    expect(reads).toEqual(new Set(items.map(issue => issue.id)))
    reads.clear()
    rerender(view([{ ...items[0], version: 2, title: 'Incoming' }]))
    expect(await screen.findByText('Incoming')).toBeVisible()
    expect(reads).toEqual(new Set([items[0].id]))
  })

  it.each(['filter', 'bulk'])('keeps picker choices while foreign status counts change with the %s menu open and closed', async menu => {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    onTestFinished(() => { vi.unstubAllGlobals() })
    const data = { ...dataWithGroups(0, 2), teamSettings: {}, labels: [{ ...label, issueCount: 2 }] }
    const list = vi.spyOn(issueList, 'MyIssuesList')
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    const filter = vi.spyOn(surface, 'IssueExplorerSurface').mockImplementation(({ children, filterOptions }) => <>
      <MyIssuesFilterMenu open={menu === 'filter' && open} trigger={<button>Filter</button>} availableFields={['status']}
        options={filterOptions} onOpenChange={vi.fn()} onToggle={vi.fn()}/>
      {children}
    </>)
    onTestFinished(() => { list.mockRestore(); bar.mockRestore(); filter.mockRestore() })
    let open = false
    const { rerender } = render(page(data))
    const choices = () => list.mock.calls.at(-1)![0].propertyOptions!
    const initial = choices()
    const check = (count: number) => {
      const expected = [expect.objectContaining({ id: started.id, count: 2 - count }), expect.objectContaining({ id: backlog.id, count })]
      expect(filter.mock.calls.at(-1)![0].filterOptions!('status')).toEqual(expect.arrayContaining(expected))
      expect(bar.mock.calls.at(-1)![0].actionOptions!('status')).toEqual(expect.arrayContaining(expected))
    }
    const incoming = (current: BootstrapData, index: number) => {
      const issue = { ...data.issues[index], state: backlog, version: 2 }
      const patch = applyRealtimePatch(current, { type: 'issue.updated', id: String(index + 1), actorId: 'other', createdAt: issue.updatedAt, payload: { issue } })
      if (!patch.handled) throw Error('Expected issue patch')
      return patch.data
    }
    check(0)
    const first = incoming(data, 0)
    rerender(page(first))
    check(1)
    open = true
    rerender(page(first))
    if (menu === 'filter') {
      fireEvent.mouseMove(screen.getByRole('option', { name: /^Status/ }))
      expect(await screen.findByRole('option', { name: /^Backlog/ })).toHaveTextContent('1')
    } else {
      fireEvent.click(screen.getAllByRole('checkbox', { name: 'Select issue' })[0])
      fireEvent.click(screen.getByLabelText('Open command menu'))
      fireEvent.click(await screen.findByRole('option', { name: /Change status/ }))
      expect(await screen.findByRole('option', { name: /Backlog/ })).toBeVisible()
    }
    rerender(page(incoming(first, 1)))
    check(2)
    const option = await screen.findByRole('option', { name: /Backlog/ })
    if (menu === 'filter') expect(option).toHaveTextContent('2')
    else expect(option).toBeVisible()
    expect(choices() === initial).toBe(true)
    for (const values of Object.values(choices())) for (const choice of values) expect(choice).not.toHaveProperty('count')
  })

  it.each([
    ['person joins', /Assign to/, /New member/],
    ['label deleted', /Change labels/, /Retired/],
    ['cycle added', /Change cycle/, /Next sprint/],
  ] as const)('updates an open picker when a %s', async (change, trigger, choice) => {
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    const retired = { ...label, id: 'old', name: 'Retired', groupId: undefined }
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], labels: [label, retired], favorites: [], teamSettings: {} })
    const row = model.issueToExplorerRow(makeIssue({ cycleId: 'current' }), data.workspace.urlKey)
    const properties = new Set(['labels', 'cycle', 'assignee'] as const)
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(({ propertyOptions }) =>
      <issueList.MyIssuesRow issue={row} displayProperties={properties} propertyOptions={propertyOptions}/>)
    onTestFinished(() => { list.mockRestore(); vi.unstubAllGlobals() })
    const { rerender } = render(page(data))
    const button = screen.getByLabelText(trigger)
    await userEvent.setup().click(button)
    const option = () => screen.queryByRole('option', { name: choice })
    expect(Boolean(option())).toBe(change === 'label deleted')
    const patch = change === 'person joins' ? { users: [...data.users, { ...viewer, id: 'joined', displayName: 'New member' }] }
      : change === 'label deleted' ? { labels: [label] }
      : { cycles: [{ id: 'next', name: 'Next sprint', teamId: row.teamId }] as BootstrapData['cycles'] }
    rerender(page({ ...data, ...patch }))
    expect(button).toBeInTheDocument()
    expect(button).toHaveAttribute('aria-expanded', 'true')
    expect(Boolean(option())).toBe(change !== 'label deleted')
  })

  it('redraws a stable row with fresh directory options and agent permissions', () => {
    const data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const item = makeIssue({ project })
    const row = model.issueToExplorerRow(item, data.workspace.urlKey, [], data)
    let reads = 0
    const watched = { ...row, get title() { reads++; return row.title } }
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(({ propertyOptions }) =>
      <issueList.MyIssuesRow issue={watched} propertyOptions={propertyOptions}/>)
    onTestFinished(() => list.mockRestore())
    const options = () => list.mock.calls.at(-1)![0].propertyOptions!
    const { rerender } = render(page(data))
    expect(reads).toBeGreaterThan(0)
    let current = data
    const update = (patch: Partial<BootstrapData>) => {
      reads = 0
      current = { ...current, ...patch }
      rerender(page(current))
      expect(reads).toBeGreaterThan(0)
      return options()
    }
    expect(update({ labels: [{ ...label, name: 'Renamed' }] }).labels[0].label).toBe('Renamed')
    expect(update({ labels: [{ ...label, name: 'Renamed', color: '#123456' }] }).labels[0].color).toBe('#123456')
    expect(update({ users: [{ ...viewer, displayName: 'New name' }] }).assignee[1].label).toBe('New name')
    expect(update({ users: [{ ...viewer, active: false }] }).assignee.map(option => option.id)).not.toContain(viewer.id)
    expect(update({ projects: [{ ...project, name: 'New project' }] }).project[1].label).toBe('New project')
    expect(update({ states: [{ ...started, name: 'Working' }] }).status[0].label).toBe('Working')
    const agent = { ...viewer, id: 'agent', app: true, appScopes: ['app:assignable'] }
    const allowed = update({ users: [viewer, agent], workspaceSettings: { ...data.workspaceSettings, preventGuestAgents: true } })
    expect(allowed.assignee.map(option => option.id)).toContain(agent.id)
    expect(update({ viewerRole: 'guest' }).assignee.map(option => option.id)).not.toContain(agent.id)
  })

  it.each(['workspace', 'assigned'])('keeps a realtime rename through a delayed add-label reply in the %s list', async scope => {
    const list = vi.spyOn(issueList, 'MyIssuesList')
    const requests = vi.spyOn(globalThis, 'fetch')
    const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
    onTestFinished(() => { list.mockRestore(); requests.mockRestore(); panel.mockRestore() })
    const props = () => list.mock.lastCall![0]
    const row = () => props().groups.flatMap(group => group.issues)[0]
    const berry = { ...label, name: 'Berry', groupId: undefined }
    const item = makeIssue({ version: 1, labels: [] })
    const data = makeBootstrap({ issues: [item], labels: [berry], teamSettings: {}, issueSlas: [], slaRules: [] })
    const saved = { ...item, state: { ...item.state }, version: 2, updatedAt: '2026-12-22T16:00:00Z', labels: [{ ...berry }] }
    const store = createIssueChoices()
    let finish!: () => void
    const onUpdateIssue = vi.fn(async (id: string, input: Parameters<typeof store.begin>[1]) => {
      const choice = store.begin([id], input)
      await new Promise<void>(resolve => { finish = resolve })
      model.noteIssueReply(saved, data)
      choice.settle([id])
      choice.finish()
      return saved
    })
    const view = (snapshot: BootstrapData) => <IssueChoices.Provider value={{ store, directory: snapshot, write: vi.fn() }}>
      {scope === 'workspace' ? page(snapshot, { onUpdateIssue }) :
        <MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={snapshot} onOpenIssue={vi.fn()} onDeleteIssues={vi.fn()}
          onUpdateIssue={onUpdateIssue} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>}
    </IssueChoices.Provider>
    const { rerender } = render(view(data))
    await act(async () => { props().onPropertyChange!(row(), 'labels', berry.id) })
    expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(item.id, { addedLabelIds: [berry.id] })
    expect(store.preview(row(), data)).toEqual([berry])
    expect(screen.getByLabelText('Change labels. Berry selected')).toBeVisible()
    const rename: RealtimeEvent & { payload: { label: IssueLabel } } = {
      type: 'label.updated', id: 'rename', actorId: 'other', createdAt: saved.updatedAt,
      aggregateId: berry.id, payload: { label: { ...berry, name: 'Blueberry' } },
    }
    const state = { ...started, name: 'Implementing', color: '#123456' }
    const checkState = () => {
      expect.soft(row().state).toMatchObject(state)
      if (scope === 'workspace') expect.soft(panel.mock.lastCall![0].allRows[0].state).toMatchObject(state)
    }
    const statusRename: RealtimeEvent & { payload: { state: typeof state } } = {
      ...rename, type: 'workflow_state.updated', aggregateId: state.id, payload: { state },
    }
    const renamed = applyLabelStateRename(applyLabelStateRename(data, rename), statusRename)
    rerender(view(renamed))
    if (scope === 'workspace') fireEvent.click(screen.getByRole('button', { name: 'Open insights' }))
    checkState()
    expect(screen.getByLabelText('Change labels. Blueberry selected')).toBeVisible()
    await act(async () => {
      finish()
      await onUpdateIssue.mock.results[0].value
      rerender(view({ ...renamed, issues: [saved] }))
    })
    expect.soft(row()).toMatchObject({ version: 2, labels: [{ id: berry.id, name: 'Blueberry' }] })
    checkState()
    expect(screen.queryByLabelText('Change labels. Blueberry selected')).toBeVisible()
    fireEvent.click(screen.getByLabelText('Change status. Current status is Implementing'))
    expect(await screen.findByRole('option', { name: /Implementing/ })).toBeVisible()
    expect(requests).not.toHaveBeenCalled()
  })

  it.each(['workspace', 'assigned'])('stops queued priority changes after sign-out in the %s list', async scope => {
    const list = vi.spyOn(issueList, 'MyIssuesList')
    onTestFinished(() => { list.mockRestore() })
    const item = makeIssue({ assignee: viewer, priority: 2 })
    const data = makeBootstrap({ issues: [item], teamSettings: {}, issueSlas: [], slaRules: [] })
    let finish!: () => void
    const onUpdateIssue = vi.fn().mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ ...item, priority: 1 })
    })).mockResolvedValue({ ...item, priority: 3 })
    const view = render(scope === 'workspace' ? page(data, { onUpdateIssue }) :
      <MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={data} onOpenIssue={vi.fn()} onDeleteIssues={vi.fn()}
        onUpdateIssue={onUpdateIssue} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>)
    const change = (priority: string) => {
      const props = list.mock.lastCall![0]
      props.onPropertyChange!(props.groups.flatMap(group => group.issues)[0], 'priority', priority)
    }
    await act(async () => change('1'))
    await act(async () => change('3'))
    expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(item.id, { priority: 1 })
    view.unmount()
    clearSessionCaches(viewer.id)
    await act(async () => finish())
    expect(onUpdateIssue).toHaveBeenCalledOnce()
  })

  it.each(['before', 'after'])('drops a restored override when a newer row arrives %s the second failure', async timing => {
    const list = vi.spyOn(issueList, 'MyIssuesList')
    onTestFinished(() => { list.mockRestore() })
    const props = () => list.mock.calls.at(-1)![0]
    const row = () => props().groups.flatMap(group => group.issues)[0]
    const data = { ...dataWithGroups(0, 1), teamSettings: {} }
    data.issues[0].version = 1
    let reject!: (error: Error) => void
    const onUpdateIssue = vi.fn().mockImplementationOnce(() => new Promise((_, fail) => { reject = fail })).mockRejectedValue(new Error('Second failure'))
    const view = render(page(data, { onUpdateIssue }))
    act(() => { props().onSelectIssue!(row().id, true, false) })
    await act(async () => { props().onPropertyChange!(row(), 'priority', '1') })
    expect(row().priority).toBe(1)
    act(() => { props().onPropertyChange!(row(), 'priority', '3') })
    const confirmed = { ...data.issues[0], version: 2, priority: 4, updatedAt: '2026-12-22T16:00:00Z' }
    const refresh = () => view.rerender(page({ ...data, issues: [confirmed] }, { onUpdateIssue }))
    if (timing === 'before') refresh()
    await act(async () => { reject(new Error('First failure')) })
    expect(onUpdateIssue).toHaveBeenCalledTimes(2)
    if (timing === 'after') refresh()
    expect(getCommandContext()).toMatchObject({ source: 'selection', issues: [{ id: confirmed.id, version: 2 }] })
    expect(row()).toMatchObject({ priority: 4, version: 2 })
  })

  it('makes no full row passes when checking one windowed issue', async () => {
    const build = vi.spyOn(model, 'buildExplorerIssueGroups')
    try {
      const { container } = render(page({ ...dataWithGroups(100, 0), teamSettings: {} }, { windowedList: true, defaultDisplayOverrides: { grouping: 'status', ordering: 'dueDate' } }))
      const checkbox = (await screen.findAllByRole('checkbox', { name: 'Select issue' }))[0]
      const groups = build.mock.results.at(-1)!.value as ReturnType<typeof model.buildExplorerIssueGroups>
      const rows = groups.flatMap(group => group.issues)
      expect(rows).toHaveLength(100)
      const tail = rows[99]
      expect(container.querySelector(`[data-issue-row-id="${tail.id}"]`)).toBeNull()
      // Entry keys, identifier samples, selection and estimate totals all reach the last row on a full pass.
      const reads = { id: 0, identifier: 0, teamId: 0 }
      for (const key of ['id', 'identifier', 'teamId'] as const) {
        const value = tail[key]
        Object.defineProperty(tail, key, { get() { reads[key]++; return value } })
      }
      build.mockClear()
      fireEvent.click(checkbox)
      expect(build).not.toHaveBeenCalled()
      expect(checkbox).toHaveAttribute('aria-checked', 'true')
      expect(reads).toEqual({ id: 0, identifier: 0, teamId: 0 })
    } finally { build.mockRestore() }
  })

  it('skips hidden groups between the ends of a Shift selection', () => {
    const data = dataWithGroups(1, 2)
    data.issues[2].priority = 3
    render(page({ ...data, teamSettings: {} }, { defaultDisplayOverrides: { grouping: 'priority', hiddenGroupIds: ['priority-2'] } }))
    const boxes = screen.getAllByRole('checkbox', { name: 'Select issue' })
    expect(boxes).toHaveLength(2)
    fireEvent.click(boxes[0])
    fireEvent.click(boxes[1], { shiftKey: true })
    const context = getCommandContext()
    expect(context?.kind === 'issues' && context.issues.map(issue => issue.id).sort()).toEqual(['issue-0', 'issue-2'])
  })

  it('keeps prior selections and anchors Shift at the last group row', async () => {
    render(page({ ...dataWithGroups(3, 3), teamSettings: {} }))
    const boxes = screen.getAllByRole('checkbox', { name: 'Select issue' })
    const checked = () => boxes.map(box => box.getAttribute('aria-checked') === 'true')
    fireEvent.click(boxes[5])
    fireEvent.contextMenu(boxes[0].closest('section')!.querySelector('header')!)
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    expect(checked()).toEqual([true, true, true, false, false, true])
    fireEvent.click(boxes[5], { shiftKey: true })
    expect(checked()).toEqual([true, true, false, false, false, false])
  })

  it('shows the desktop backlog introduction and creates in the scoped backlog', () => {
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    const data = makeBootstrap({ issues: [], favorites: [], teamMembers: [] }), onCreateIssue = vi.fn()
    const first = render(page(data, { scope: { kind: 'team', team: data.teams[0] }, view: 'backlog', onCreateIssue }))
    expect(screen.getByText('Backlog issues')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Create new issue' }))
    expect(onCreateIssue).toHaveBeenCalledWith({ teamId: data.teams[0].id, stateId: backlog.id })
    first.unmount()
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    render(page(data, { scope: { kind: 'team', team: data.teams[0] }, view: 'backlog' }))
    expect(screen.queryByText('Backlog issues')).not.toBeInTheDocument()
    vi.unstubAllGlobals()
  })

  it('follows the team default the server confirms after mounting from cached data', () => {
    const cached = { ...dataWithGroups(0, 3), teamMembers: [] }, team = cached.teams[0]
    const view = render(page(cached, { scope: { kind: 'team', team } }))
    expect(screen.queryByRole('list', { name: 'Issue board' })).not.toBeInTheDocument()
    const confirmed = { ...cached, teamSettings: { ...cached.teamSettings, [team.id]: { ...cached.teamSettings?.[team.id], teamId: team.id, issueViewDefaults: { all: { layout: 'board' } } } } } as BootstrapData
    view.rerender(page(confirmed, { scope: { kind: 'team', team } }))
    expect(screen.getByRole('list', { name: 'Issue board' })).toBeInTheDocument()
  })

  it('follows the layout of a saved view the server changed after mounting from cached data', () => {
    const data = dataWithGroups(0, 3)
    const cached = { id: 'saved', name: 'Saved', resource: 'issues', scope: 'personal', view: 'all', filters: [], display: {} } as unknown as SavedView
    const view = render(page(data, { savedView: cached }))
    expect(screen.queryByRole('list', { name: 'Issue board' })).not.toBeInTheDocument()
    view.rerender(page(data, { savedView: { ...cached, display: { layout: 'board' } } as unknown as SavedView }))
    expect(screen.getByRole('list', { name: 'Issue board' })).toBeInTheDocument()
  })

  it('counts only issues in the current display and clears persisted team filters from the empty state', async () => {
    const data = dataWithGroups(0, 3)
    const key = `${data.workspace.urlKey}:issue-explorer:workspace:all:filters`
    localStorage.setItem(key, JSON.stringify([{ id: 'none', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '4', valueLabel: 'Low' }]))
    render(page(data))
    expect(screen.getByText('No issues matching the filters')).toBeInTheDocument()
    expect(screen.getByText('3 issues')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: 'Clear Filters' }))
    await screen.findByText('Issue 1')
    expect(JSON.parse(localStorage.getItem(key)!)).toEqual([])
    expect(screen.queryByText('hidden by filters')).not.toBeInTheDocument()
  })

  it('refreshes a saved breakdown for 600 foreign patches at fixed deadlines and ignores page loads', async () => {
    vi.useFakeTimers({ now: new Date(2026, 7, 3, 12) })
    vi.stubGlobal('matchMedia', vi.fn((query: string) => ({ matches: query === DESKTOP_LAYOUT_QUERY, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
    const issue = makeIssue({ assignee: undefined, version: 1 })
    let data = makeBootstrap({ issueCollectionPaged: true, issues: [], favorites: [], teamSettings: {} })
    const savedView = { id: 'saved', name: 'Saved', resource: 'issues', scope: 'personal', view: 'all', filters: [], display: {} } as unknown as SavedView
    const reads: number[] = []
    const groups = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => {
      reads.push(Date.now())
      return { groups: [{ value: data.issues[0]?.assignee?.id ?? '', count: 1 }] }
    })
    onTestFinished(() => { vi.useRealTimers(); vi.unstubAllGlobals(); groups.mockRestore(); list.mockRestore() })
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const { rerender } = render(page(data, { savedView }))
    await advance(0)
    expect(screen.getByRole('button', { name: 'No assignee 1' })).toBeVisible()
    data = { ...data, issues: [issue] }
    rerender(page(data, { savedView }))
    await advance(11000)
    expect(reads).toHaveLength(1)
    reads.length = 0
    const start = Date.now()
    const edit = (i: number) => {
      const edited = { ...issue, version: i + 2, title: 'Edit ' + i, assignee: i % 2 ? viewer : undefined }
      const patch = applyRealtimePatch(data, { type: 'issue.updated', id: String(i), actorId: 'other',
        aggregateId: issue.id, createdAt: edited.updatedAt, payload: { issue: edited } })
      if (!patch.handled) throw Error('Expected issue patch')
      data = patch.data
      rerender(page(data, { savedView }))
    }
    for (let i = 0; i < 600; i++) {
      edit(i)
      await advance(100)
    }
    await advance(11000)
    expect(reads.map(time => time - start)).toEqual([10000, 20000, 30000, 40000, 50000, 60000])
    expect(screen.getByRole('button', { name: 'Viewer 1' })).toBeVisible()
    edit(600)
    await advance(1100)
    expect(screen.getByRole('button', { name: 'No assignee 1' })).toBeVisible()
    reads.length = 0
    edit(601)
    await advance(1000)
    fireEvent(window, new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: ['gone'] } }))
    await advance(100)
    await advance(1000)
    expect(reads).toHaveLength(1)
    expect(screen.getByRole('button', { name: 'Viewer 1' })).toBeVisible()
  })

  it('defaults saved details open only on desktop and remembers an explicit close independently from team details', () => {
    vi.stubGlobal('matchMedia', vi.fn((query: string) => ({ matches: query === DESKTOP_LAYOUT_QUERY, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    const data = dataWithGroups(0, 3)
    const savedView = { id: 'saved', name: 'Saved', resource: 'issues', scope: 'personal', view: 'all', filters: [], display: {} } as unknown as SavedView
    localStorage.setItem(`${data.workspace.urlKey}:issue-explorer:workspace:details`, 'false')
    const first = render(page(data, { savedView }))
    expect(screen.getByRole('button', { name: 'Toggle details' })).toHaveAttribute('aria-pressed', 'true')
    fireEvent.click(screen.getByRole('button', { name: 'Toggle details' }))
    first.unmount()
    const second = render(page(data, { savedView }))
    expect(screen.getByRole('button', { name: 'Toggle details' })).toHaveAttribute('aria-pressed', 'false')
    expect(localStorage.getItem(`${data.workspace.urlKey}:issue-explorer:view:saved:desktop:details`)).toBe('false')
    second.unmount()
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() })))
    render(page(data, { savedView: { ...savedView, id: 'new' } }))
    expect(screen.getByRole('button', { name: 'Toggle details' })).toHaveAttribute('aria-pressed', 'false')
    vi.unstubAllGlobals()
  })

  it.each(['unchanged', 'selected', 'reselected'] as const)('finishes a bulk edit after one selected row leaves the list (%s)', async choice => {
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    onTestFinished(() => bar.mockRestore())
    const data = { ...dataWithGroups(0, 4), teamSettings: {} }
    let finish!: () => void
    const onUpdateIssues = vi.fn(() => new Promise<typeof data.issues>(resolve => {
      finish = () => resolve(data.issues.slice(0, 3))
    }))
    const view = render(page(data, { onUpdateIssues }))
    const boxes = () => screen.getAllByRole('checkbox', { name: 'Select issue' })
    for (const box of boxes().slice(0, 3)) fireEvent.click(box)
    const props = () => bar.mock.lastCall![0]
    expect(props().selectedIssues).toHaveLength(3)
    act(() => props().onAction('priority', props().selectedIssues, '1'))
    if (choice === 'selected') fireEvent.click(boxes()[3])
    view.rerender(page({ ...data, issues: data.issues.slice(1) }, { onUpdateIssues }))
    if (choice === 'reselected') {
      fireEvent.click(boxes()[0])
      fireEvent.click(boxes()[0])
    }
    const ids = () => props().selectedIssues.map(row => row.id)
    const remaining = choice === 'selected' ? ['issue-1', 'issue-2', 'issue-3'] : ['issue-1', 'issue-2']
    expect(ids()).toEqual(remaining)
    await act(async () => finish())
    expect(ids()).toEqual(choice === 'unchanged' ? [] : remaining)
  })

  it.each(['Escape', 'button'])('clears the current issue selection with %s', control => {
    render(page({ ...dataWithGroups(0, 2), teamSettings: {} }))
    for (const box of screen.getAllByRole('checkbox', { name: 'Select issue' })) fireEvent.click(box)
    const clear = screen.getByRole('button', { name: 'Clear selected' })
    if (control === 'Escape') fireEvent.keyDown(document.body, { key: 'Escape' })
    else fireEvent.click(clear)
    expect(clear).not.toBeInTheDocument()
  })

  it('keeps the same selection for retry when a second bulk edit is refused', async () => {
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    onTestFinished(() => bar.mockRestore())
    const data = { ...dataWithGroups(0, 2), teamSettings: {} }
    let succeed!: () => void, refuse!: () => void
    const onUpdateIssues = vi.fn()
      .mockImplementationOnce(() => new Promise(resolve => { succeed = () => resolve(data.issues) }))
      .mockImplementationOnce(() => new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
    render(page(data, { onUpdateIssues }))
    for (const box of screen.getAllByRole('checkbox', { name: 'Select issue' })) fireEvent.click(box)
    const props = () => bar.mock.lastCall![0]
    const selected = props().selectedIssues
    expect(selected).toHaveLength(2)
    for (const priority of ['1', '3']) act(() => props().onAction('priority', selected, priority))
    expect(onUpdateIssues).toHaveBeenCalledTimes(2)
    await act(async () => succeed())
    await act(async () => refuse())
    expect(props().selectedIssues).toEqual(selected)
  })

  it.each(['priority', 'estimate'] as const)('keeps the second selection while two bulk %s edits overlap', async action => {
    const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    onTestFinished(() => { panel.mockRestore(); bar.mockRestore() })
    const data = dataWithGroups(0, 2)
    data.teamSettings = { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } as BootstrapData['teamSettings'][string] }
    const finish: (() => void)[] = []
    const onUpdateIssues = vi.fn((ids: string[]) => new Promise<typeof data.issues>(resolve => {
      finish.push(() => resolve(data.issues.filter(issue => ids.includes(issue.id))))
    }))
    render(page(data, { onUpdateIssues }))
    if (action === 'estimate') {
      fireEvent.click(screen.getByRole('button', { name: 'Open insights' }))
      act(() => panel.mock.lastCall![0].onDrillChange!(data.issues.map(issue => model.issueToExplorerRow(issue, data.workspace.urlKey))))
    }
    const props = () => bar.mock.lastCall![0]
    const submit = () => act(() => { props().onAction(action, props().selectedIssues, '1') })
    const [first, second] = screen.getAllByRole('checkbox', { name: 'Select issue' })
    fireEvent.click(first)
    submit()
    fireEvent.click(first)
    fireEvent.click(second)
    submit()
    expect(finish).toHaveLength(2)
    const selection = props().selectedIssues
    expect(selection).toHaveLength(1)
    await act(async () => finish[0]())
    expect(props().selectedIssues).toEqual(selection)
    await act(async () => finish[1]())
    expect(props().selectedIssues).toEqual([])
  })

  it.each(['success', 'conflict', 'disabled'])('sets estimates for selected drill rows outside the list (%s)', async outcome => {
    const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    const error = vi.spyOn(toast, 'error').mockReturnValue('error')
    onTestFinished(() => { panel.mockRestore(); list.mockRestore(); bar.mockRestore(); error.mockRestore() })
    const first = makeIssue({ version: 3 })
    const second = makeIssue({ id: 'other', title: 'Insights only', version: 5,
      team: outcome === 'success' ? first.team : { ...first.team, id: 'team-2', key: 'TWO' } })
    const data = makeBootstrap({ issues: [first], favorites: [], issueCollectionPaged: true, teams: outcome === 'success' ? [first.team] : [first.team, second.team],
      teamSettings: {
        'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } as BootstrapData['teamSettings'][string],
        'team-2': { teamId: 'team-2', estimateType: outcome === 'disabled' ? 'notUsed' : 'exponential' } as BootstrapData['teamSettings'][string],
      } })
    const issues = [first, second]
    const onUpdateIssues = vi.fn(async (ids: string[]) => {
      if (outcome === 'conflict' && ids.includes(second.id)) throw new Error('Conflict')
      return issues.filter(issue => ids.includes(issue.id))
    })
    render(page(data, { onUpdateIssues }))
    fireEvent.click(screen.getByRole('button', { name: 'Open insights' }))
    act(() => panel.mock.calls.at(-1)![0].onDrillChange!(issues.map(issue => model.issueToExplorerRow(issue, data.workspace.urlKey))))
    for (const checkbox of screen.getAllByRole('checkbox', { name: 'Select issue' })) fireEvent.click(checkbox)
    const props = () => bar.mock.calls.at(-1)![0]
    expect(props().selectedIssues).toHaveLength(2)
    await act(async () => { props().onAction('estimate', props().selectedIssues, '3') })
    const ids = onUpdateIssues.mock.calls.flatMap(([ids]) => ids)
    expect(ids.sort()).toEqual(outcome === 'disabled' ? [first.id] : [first.id, second.id].sort())
    expect(onUpdateIssues).toHaveBeenCalledWith(expect.arrayContaining([first.id]), { estimate: 3 },
      expect.arrayContaining(issues.map(({ id, version }) => expect.objectContaining({ id, version }))))
    if (outcome === 'success') expect(error).not.toHaveBeenCalled()
    else expect(error).toHaveBeenCalledWith('Could not update estimates (1 failed)')
    expect(props().selectedIssues.map(row => row.id)).toEqual(outcome === 'success' ? [] : [second.id])
  })

  it('retries a drill selection with the refreshed version', async () => {
    const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
    const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
    const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
    onTestFinished(() => { panel.mockRestore(); list.mockRestore(); bar.mockRestore() })
    const data = makeBootstrap({ issues: [], favorites: [], teamSettings: {}, issueCollectionPaged: true })
    const issue = makeIssue({ version: 3, state: started })
    const onUpdateIssues = vi.fn().mockRejectedValue(new Error('Conflict'))
    const view = render(page(data, { onUpdateIssues }))
    fireEvent.click(screen.getByRole('button', { name: 'Open insights' }))
    act(() => panel.mock.calls.at(-1)![0].onDrillChange!([model.issueToExplorerRow(issue, data.workspace.urlKey)]))
    fireEvent.click(screen.getByRole('checkbox', { name: 'Select issue' }))
    const submit = () => act(async () => {
      const props = bar.mock.calls.at(-1)![0]
      props.onAction('priority', props.selectedIssues, '1')
    })
    await submit()
    expect(onUpdateIssues).toHaveBeenLastCalledWith([issue.id], { priority: 1 }, [expect.objectContaining({ id: issue.id, version: 3 })])
    view.rerender(page({ ...data, issues: [{ ...issue, version: 4, title: 'Updated drill row' }] }, { onUpdateIssues }))
    expect(screen.getByText('Updated drill row')).toBeInTheDocument()
    await submit()
    expect(onUpdateIssues).toHaveBeenLastCalledWith([issue.id], { priority: 1 }, [expect.objectContaining({ id: issue.id, version: 4 })])
  })

  it('opens workspace insights without a saved view and restores the list after closing a drill', async () => {
    const { container } = render(page(dataWithGroups(2, 3)))
    fireEvent.click(screen.getByRole('button', { name: 'Open insights' }))
    const panel = screen.getByRole('complementary', { name: 'View insights' })
    expect(panel.querySelector('[aria-live="polite"]')).toHaveTextContent('5 issues')
    const table = within(panel).getByRole('table', { name: 'Insights table' })
    const row = within(table).getAllByRole('row')[1]
    fireEvent.click(within(row).getAllByRole('button')[0])
    await waitFor(() => expect(container.querySelectorAll('a[href*="/issue/"]').length).toBe(2))
    expect(panel.querySelector('[aria-live="polite"]')).toHaveTextContent('2 issues in Backlog')
    fireEvent.click(screen.getByRole('button', { name: 'Close insights' }))
    await waitFor(() => expect(container.querySelectorAll('a[href*="/issue/"]').length).toBe(5))
  })

  it('shows full counts and later groups without loading more pages', async () => {
    const { container } = render(page(dataWithGroups(160, 230)))
    // Status groups run started, unstarted, backlog when the view stores no group order.
    await waitFor(() => expect(screen.getByText('In progress').closest('header')).toHaveTextContent('230'))
    fireEvent.click(screen.getByRole('button', { name: 'Collapse group' }))
    await waitFor(() => expect(screen.getByText('Backlog').closest('header')).toHaveTextContent('160'))
    expect(container.querySelectorAll('a[href*="/issue/"]').length).toBeLessThan(80)
    fireEvent.click(screen.getByRole('button', { name: 'Group by priority' }))
    // Priority groups follow the reference app order: Urgent before High.
    await waitFor(() => expect(screen.getByText('Urgent').closest('header')).toHaveTextContent('160'))
    fireEvent.click(within(screen.getByText('Urgent').closest('header')!).getByRole('button', { name: 'Collapse group' }))
    await waitFor(() => expect(screen.getByText('High').closest('header')).toHaveTextContent('230'))
  })

  it('keeps the same complete collection for team scopes and saved views', async () => {
    const data = dataWithGroups(140, 210)
    data.issues.push(makeIssue({ id: 'foreign', team: { ...data.teams[0], id: 'other-team' } }), makeIssue({ id: 'archived', archivedAt: '2026-09-01' }))
    const savedView = { id: 'saved', name: 'Active work', resource: 'issues', scope: 'team', teamId: data.teams[0].id, view: 'active', filters: [], display: {} } as unknown as SavedView
    render(page(data, { scope: { kind: 'team', team: data.teams[0] }, view: 'active', savedView }))
    await waitFor(() => expect(screen.getByText('In progress').closest('header')).toHaveTextContent('210'))
    expect(screen.queryByText('Backlog')).not.toBeInTheDocument()
  })

  it('keeps ten thousand issues counted while only mounting viewport rows and reflects sync updates', async () => {
    const data = dataWithGroups(10000, 0)
    const { container, rerender } = render(page(data))
    await waitFor(() => expect(screen.getByText('Backlog').closest('header')).toHaveTextContent('10000'))
    const mounted = container.querySelectorAll('a[href*="/issue/"]').length
    expect(mounted).toBeGreaterThan(0)
    expect(mounted).toBeLessThan(80)
    rerender(page({ ...data, issues: data.issues.slice(1) }))
    await waitFor(() => expect(screen.getByText('Backlog').closest('header')).toHaveTextContent('9999'))
  })

  it('split layout previews the first issue and follows j/k', async () => {
    vi.stubGlobal('matchMedia', vi.fn(() => ({ matches: true, addEventListener: vi.fn(), removeEventListener: vi.fn(), addListener: vi.fn(), removeListener: vi.fn() })))
    const data = dataWithGroups(2, 1)
    localStorage.setItem(`${data.workspace.urlKey}:issue-explorer:workspace:all:display`, JSON.stringify({ layout: 'split', grouping: 'none', completedWindow: 'all' }))
    const preview = vi.fn((issue: { identifier: string }) => <div>Preview {issue.identifier}</div>)
    render(page(data, { renderIssuePreview: preview as never }))
    await waitFor(() => expect(preview).toHaveBeenCalled())
    const first = (preview.mock.calls.at(-1)![0] as { identifier: string }).identifier
    fireEvent.keyDown(document.body, { key: 'j' })
    await waitFor(() => expect((preview.mock.calls.at(-1)![0] as { identifier: string }).identifier).not.toBe(first))
    vi.unstubAllGlobals()
  })
})

it.each(['refresh', 'idle', 'status shown'])('updates milestone colour at local midnight (%s)', mode => {
  localStorage.clear()
  vi.useFakeTimers({ now: new Date('2026-08-03T23:58:00') })
  onTestFinished(() => { vi.useRealTimers() })
  const item = makeIssue({ project, projectMilestoneId: 'm', state: backlog, statusChangedAt: new Date('2026-08-03T23:50:00').toISOString() })
  const milestone = { id: 'm', projectId: project.id, name: 'Launch', description: '', targetDate: '2026-08-03', createdAt: item.createdAt, updatedAt: item.updatedAt }
  const data = makeBootstrap({ issues: [item], favorites: [], teamSettings: {}, projects: [{ ...project, milestones: [milestone] }] })
  const properties = new Set(['milestone', ...mode === 'status shown' ? ['timeInStatus'] as const : []] as const)
  const view = () => page({ ...data, issues: [item] }, { defaultDisplayOverrides: { grouping: 'none', properties } })
  const { container, rerender } = render(view())
  const icon = () => container.querySelector('.milestone-progress-icon.is-progress')
  expect(icon()).toBeInTheDocument()
  expect(icon()).not.toHaveClass('is-overdue')
  if (mode === 'idle') {
    act(() => vi.advanceTimersByTime(120000))
  } else {
    vi.setSystemTime(new Date('2026-08-04T00:01:00'))
    rerender(view())
  }
  expect(icon()).toHaveClass('is-overdue')
})
