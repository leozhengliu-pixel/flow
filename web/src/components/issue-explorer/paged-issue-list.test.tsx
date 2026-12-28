import { ApplicationStoreContext } from '@/store/application-store-contexts'
import * as board from './issue-board'
import { applyRealtimePatch, foreignIssueUpdates, linkRemoteIssues } from '@/store/apply-realtime-patch'
import { ApiError, cancelPendingReads } from '@/lib/api-client'
import { act, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { editorViewport } from '@/test/editor-viewport'
import { LOCALE_STORAGE_KEY } from '@/i18n/locale'
import { translateToChinese } from '@/i18n/translate'
import { backlog, completed, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, Issue } from '@/types/flow'
import { listIssueRecordGroups, listIssueRecords, type IssueQueryInput } from '@/lib/api'
import { useMyIssuesSelection } from '@/components/my-issues/use-my-issues-state'
import * as explorer from './issue-explorer-model'
import { issueToExplorerRow } from './issue-explorer-model'
import { PagedIssueList } from './paged-issue-list'
import { PagedIssueCache, nestedIssuePage, nestedPageLines } from './paged-issue-cache'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { clearPagedIssueListCache } from './paged-issue-list-cache'
import { ISSUE_QUERY_INVALIDATED } from './paged-issue-invalidation'
import { pagedGroupId } from './paged-issue-groups'

vi.mock('@/lib/api', () => ({ listIssueRecordGroups: vi.fn(), listIssueRecords: vi.fn() }))
const viewport = vi.hoisted(() => ({ cards: 10, realRows: false, draw: vi.fn(), row: vi.fn() }))
vi.mock('react-virtuoso', async () => {
  const React = await import('react')
  return {
    Virtuoso: ({ totalCount, itemContent }: { totalCount: number; itemContent: (index: number) => React.ReactNode }) => {
      const [, refresh] = React.useReducer(n => n + 1, 0)
      const [start, setStart] = React.useState(0)
      return <><button onClick={refresh}>Refresh board viewport</button><button onClick={() => setStart(start + 100)}>Next card viewport</button>{Array.from({ length: Math.min(totalCount - start, viewport.cards) }, (_, index) => <React.Fragment key={index}>{itemContent(start + index)}</React.Fragment>)}</>
    },
    GroupedVirtuoso: ({ computeItemKey, groupCounts, groupContent, itemContent, style, id }: { computeItemKey: (index: number) => React.Key; id?: string; groupCounts: number[]; groupContent: (index: number) => React.ReactNode; itemContent: (index: number, group: number) => React.ReactNode; style?: React.CSSProperties }) => {
    viewport.draw()
    const [start, setStart] = React.useState(0)
    let offset = 0
    return <div id={id} data-testid="paged-list" style={style}><button onClick={() => setStart(start + 100)}>Next page viewport</button><button onClick={() => setStart(95)}>Page boundary</button>{groupCounts.map((count, group) => {
      const base = offset; offset += count
      return <section key={group}>{groupContent(group)}{Array.from({ length: Math.max(0, Math.min(10, count - start)) }, (_, index) => <div key={viewport.realRows ? computeItemKey(base + start + index + group + 1) : index}>{itemContent(base + start + index, group)}</div>)}</section>
    })}</div>
  } }
})
vi.mock('@/components/my-issues/my-issues-list', async importOriginal => {
  const actual = await importOriginal<typeof import('@/components/my-issues/my-issues-list')>()
  return { ...actual, MyIssuesRow: (props: React.ComponentProps<typeof actual.MyIssuesRow> & { showSubIssueProgress?: boolean }) => {
    if (viewport.realRows) return <actual.MyIssuesRow {...props}/>
    viewport.row(props)
    const { issue, onOpen, nestedLines, showSubIssueProgress } = props
    return <button data-depth={nestedLines?.length ?? 0} data-parent={issue.parent?.title} data-progress={String(showSubIssueProgress ?? true)}
      onContextMenu={() => props.onContextAction?.(issue, 'status')} onClick={() => onOpen?.(issue)}>{issue.title}</button>
  } }
})

afterEach(() => clearPagedIssueListCache())

describe('server-backed issue groups', () => {
  beforeEach(() => vi.clearAllMocks())

  it.each([['labels', label.id], ['labels', ''], ['labelGroup', label.id], ['labelGroup', '']])('only reorders within the same %s column "%s"', async (groupBy, value) => {
    const labels = value ? [label] : []
    const first = makeIssue({ title: 'First', labels, sortOrder: 10 })
    const second = makeIssue({ id: 'second', title: 'Second', labels, sortOrder: 20 })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value, count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [first, second], hasMore: false, total: 2 })
    const move = vi.fn().mockResolvedValue(second)
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy, labelGroupId: label.groupId }} layout="board" onMoveIssueRecord={move} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const event = { dataTransfer: { setData: vi.fn() } }
    fireEvent.dragStart((await screen.findByText('Second')).closest('[data-board-card]')!, event)
    fireEvent.drop(screen.getByText('First').closest('[data-board-card]')!, event)
    expect(move).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: second.id }), { sortOrder: 9.5 })
  })

  it('redraws only the five cards using a renamed label across 300 mounted cards', async () => {
    const card = vi.spyOn(board, 'IssueBoardCard'), projectRow = vi.spyOn(explorer, 'issueToExplorerRow')
    const dependencies = vi.spyOn(explorer, 'explorerRowDependencies')
    const original = { ...label, groupId: undefined }, other = { ...original, id: 'other', name: 'Other' }
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, labels: [original, other] })
    const pages = data.states.map(state => Array.from({ length: 100 }, (_, i) => makeIssue({
      state, id: state.id + i, title: state.name + i, labels: state === backlog && i < 5 ? [original] : [other],
    })))
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: data.states.map(state => ({ value: state.id, count: 100 })) })
    vi.mocked(listIssueRecords).mockImplementation(async query => ({
      items: pages[data.states.findIndex(state => state.id === query?.groupValue)], hasMore: false, total: 100,
    }))
    const open = vi.fn()
    const view = (snapshot: BootstrapData, onOpen = vi.fn()) => <I18nProvider>
      <ApplicationStoreContext.Provider value={{ data: snapshot, account: null, session: null, userSettings: undefined, workspaceSettings: snapshot.workspaceSettings }}>
        <PagedIssueList data={snapshot} query={{ groupBy: 'status' }} layout="board" displayProperties={new Set(['labels'])}
          propertyOptions={explorer.explorerPropertyOptions(snapshot)} onOpenIssueRecord={onOpen}/>
      </ApplicationStoreContext.Provider>
    </I18nProvider>
    viewport.cards = 100
    try {
      const { container, rerender } = render(view(data))
      await waitFor(() => expect(container.querySelectorAll('[data-board-card]')).toHaveLength(300))
      expect(screen.getAllByText(label.name)).toHaveLength(5)
      card.mockClear()
      projectRow.mockClear()
      dependencies.mockClear()
      rerender(view({ ...data, labels: [{ ...original, name: 'Cerulean', color: '#007ba7' }, other] }, open))
      expect.soft(card.mock.calls.map(([props]) => props.issue.id)).toEqual(pages[0].slice(0, 5).map(issue => issue.id))
      expect.soft(projectRow.mock.calls.length).toBe(5)
      expect.soft(dependencies).toHaveBeenCalledTimes(1)
      expect(screen.queryAllByText('Cerulean')).toHaveLength(5)
      fireEvent.click(screen.getByText(pages[0][6].title))
      expect(open.mock.calls[0][0].id).toBe(pages[0][6].id)
      fireEvent.click(screen.getAllByText('Other')[0])
      expect(await screen.findByRole('option', { name: /Cerulean/ })).toBeVisible()
    } finally {
      dependencies.mockRestore()
      viewport.cards = 10
      card.mockRestore()
      projectRow.mockRestore()
    }
  })

  it('refreshes just the card with renamed labels, project and assignee without rereading the page', async () => {
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const items = [makeIssue({ subIssueIds: ['second'], project: { ...project, name: 'Fresh' }, cycleId: 'c', state: backlog }), makeIssue({ id: 'second', title: 'Other', creator: viewer, state: started, labels: [], assignee: undefined })]
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: items.length }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items, hasMore: false, total: items.length })
    const view = (snapshot: BootstrapData) => <I18nProvider>
      <PagedIssueList data={snapshot} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()}
        propertyOptions={explorer.explorerPropertyOptions(snapshot)} displayProperties={new Set(['labels', 'project', 'assignee', 'cycle', 'status'])}/>
    </I18nProvider>
    const card = vi.spyOn(board, 'IssueBoardCard')
    try {
      const { rerender } = render(view(data))
      const labels = [{ ...label, name: 'In flight' }]
      rerender(view({ ...data, labels }))
      await screen.findByText('Other')
      expect(screen.getByText('In flight')).toBeVisible()
      expect.soft(screen.queryByText('Fresh')).toBeInTheDocument()
      const state = { ...started, color: '#334455', name: 'Finished', type: 'completed' as const }
      const snapshot = { ...data, labels, states: [backlog, state, completed] }
      card.mockClear()
      rerender(view(snapshot))
      expect(card.mock.calls.map(([props]) => props.issue.id)).toEqual([items[0].id, 'second'])
      expect(card.mock.calls[0][0].issue).toMatchObject({ subIssues: [{ state }], subIssueProgress: { completed: 1 } })
      card.mockClear()
      rerender(view({ ...snapshot, states: [backlog, state, { ...completed, color: '#444444' }] }))
      expect(card).not.toHaveBeenCalled()
      rerender(view(data))
      card.mockClear()
      rerender(view({ ...data, labels: [{ ...label, name: 'Blueberry' }], projects: [{ ...project, name: 'Winter' }],
        users: [teammate, { ...viewer, displayName: 'Ari', avatarUrl: '/ari' }], cycles: [{ id: 'c', name: 'Autumn' }] as never,
        states: [{ ...backlog, name: 'Later' }, started, completed] }))
      expect(card.mock.calls.map(([props]) => props.issue.id)).toEqual([items[0].id])
      expect(card.mock.calls[0][0].issue).toMatchObject({ labels: [{ name: 'Blueberry' }], project: { name: 'Winter' }, assignee: { name: 'Ari', avatarUrl: '/ari' }, cycleName: 'Autumn', state: { name: 'Later' } })
      expect(listIssueRecordGroups).toHaveBeenCalledOnce()
      expect(listIssueRecords).toHaveBeenCalledOnce()
    } finally { card.mockRestore() }
  })

  it('keeps paged rows idle and dispatches the first menu action with the renamed assignee', async () => {
    const issue = makeIssue({ assignee: teammate })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], hasMore: false, total: 1 })
    const page = (snapshot: BootstrapData, open = vi.fn(), action = vi.fn()) =>
      <I18nProvider><PagedIssueList data={snapshot} query={{ groupBy: 'none' }} onOpenIssueRecord={open} onContextAction={action}/></I18nProvider>
    const view = render(page(data))
    await screen.findByText(issue.title)
    expect(viewport.row).toHaveBeenCalled()
    viewport.row.mockClear()
    view.rerender(page(data))
    expect.soft(viewport.row).not.toHaveBeenCalled()
    const renamed = { ...data, users: [{ ...teammate, displayName: 'Latest assignee' }] }
    view.rerender(page(renamed))
    const open = vi.fn(), action = vi.fn()
    view.rerender(page(renamed, open, action))
    fireEvent.contextMenu(screen.getByText(issue.title))
    expect(action).toHaveBeenCalledWith(expect.objectContaining({ assignee: expect.objectContaining({ name: 'Latest assignee' }) }), 'status')
    fireEvent.click(screen.getByText(issue.title))
    expect(open.mock.calls[0][0].id).toBe(issue.id)
  })

  it('refreshes the mounted list from directory changes and keeps the embedded fallback', async () => {
    const record = makeIssue({ project, projectMilestoneId: 'm', cycleId: 'c', assignee: teammate, delegate: teammate })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'all', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [record], hasMore: false, total: 1 })
    const view = (snapshot: BootstrapData) => <I18nProvider><PagedIssueList data={snapshot} query={{ groupBy: 'none' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const projectRow = vi.spyOn(explorer, 'issueToExplorerRow')
    try {
      const { rerender } = render(view(data))
      await screen.findByText(record.title)
      const renamed = { ...data, users: [{ ...teammate, displayName: 'Ari', avatarUrl: '/ari' }] }
      rerender(view(renamed))
      expect.soft(projectRow.mock.results.at(-1)?.value).toMatchObject({ assignee: { name: 'Ari' }, delegate: { name: 'Ari' }, creatorName: 'Ari', creatorAvatarUrl: '/ari' })
      rerender(view({ ...renamed, teams: [{ ...record.team, name: 'Cloud' }],
        projects: [{ ...project, name: 'Winter', icon: 'Moon', milestones: [{ id: 'm', name: 'Launch' }] as never }], states: [{ ...started, name: 'Active' }],
        labels: [{ ...label, name: 'Blueberry', color: '#334455' }], cycles: [{ id: 'c', name: 'Autumn' }] as never }))
      expect.soft(projectRow.mock.results.at(-1)?.value).toMatchObject({ teamName: 'Cloud', milestoneName: 'Launch', project: { name: 'Winter', icon: 'Moon' }, state: { name: 'Active' },
        labels: [{ name: 'Blueberry', color: '#334455' }], cycleName: 'Autumn' })
      rerender(view({ ...data, teams: [], projects: [], labels: [], users: [], states: [] }))
      expect(projectRow.mock.results.at(-1)?.value).toMatchObject({ teamName: record.team.name, project, labels: [label], assignee: { name: teammate.displayName }, state: started })
      expect(listIssueRecordGroups).toHaveBeenCalledOnce()
      expect(listIssueRecords).toHaveBeenCalledOnce()
    } finally { projectRow.mockRestore() }
  })

  it('updates a retained card across midnight on the next render', async () => {
    const issue = makeIssue({ state: backlog, dueDate: '2026-08-03', statusChangedAt: '2026-08-02T23:59:00' })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], total: 1, hasMore: false })
    const properties = new Set(['timeInStatus', 'dueDate'] as const)
    const view = () => <I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" displayProperties={properties} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-08-02T23:59:30'))
    try {
      const { rerender } = render(view())
      expect(await screen.findByText('0m')).toBeVisible()
      now.mockReturnValue(Date.parse('2026-08-03T00:00:30'))
      rerender(view())
      expect(screen.getByText('1m')).toBeVisible()
      expect(screen.getByText('Aug 3')).toBeVisible()
    } finally { now.mockRestore() }
  })

  it('uses current selection, drag target and delegate on a retained board', async () => {
    const agent = { ...teammate, id: 'agent', app: true, displayName: 'Agent' }
    const first = makeIssue({ state: backlog, delegate: agent, agentSessionState: 'active' })
    const second = makeIssue({ id: 'second', title: 'Second', state: started, sortOrder: 4 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, users: [viewer, teammate, agent] })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [backlog, started].map(state => ({ value: state.id, count: 1 })) })
    vi.mocked(listIssueRecords).mockImplementation(async query => ({ items: [query?.groupValue === backlog.id ? first : second], total: 1, hasMore: false }))
    const move = vi.fn().mockResolvedValue(undefined), select = vi.fn()
    const view = (snapshot: BootstrapData, selected = false) => <I18nProvider>
      <PagedIssueList data={snapshot} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()}
        selectedIds={new Set(selected ? [first.id] : [])} onSelectIssue={select} onMoveIssueRecord={move}
        displayProperties={new Set(selected ? ['id','assignee','status'] : ['assignee'])} propertyOptions={explorer.explorerPropertyOptions(snapshot)}/>
    </I18nProvider>
    const { rerender } = render(view(data))
    const source = (await screen.findByText(first.title)).closest('a')!
    const target = (await screen.findByText(second.title)).closest('a')!
    rerender(view({ ...data, users: [viewer, teammate, { ...agent, displayName: 'New agent' }] }, true))
    expect(source).toHaveTextContent(first.identifier)
    expect(source.querySelector('[data-delegated]')).toHaveTextContent('NA')
    fireEvent.keyDown(source, { key: 'Enter', shiftKey: true })
    expect(select).toHaveBeenCalledWith(first.id, false, true)
    const dataTransfer = { setData: vi.fn() }
    fireEvent.dragStart(source, { dataTransfer })
    expect(source).toHaveAttribute('aria-grabbed', 'true')
    fireEvent.dragOver(target, { dataTransfer })
    expect(target).toHaveAttribute('data-drop-before', 'false')
    fireEvent.drop(target, { dataTransfer })
    fireEvent.dragEnd(source)
    expect(source).toHaveAttribute('aria-grabbed', 'false')
    expect(move).toHaveBeenCalledWith({ ...first, isSummary: true, description: '', descriptionState: undefined, documentContent: undefined, reactions: {}, subscriberIds: [viewer.id] }, { stateId: started.id, sortOrder: 3.5 })
  })

  it.each([['s','Status','Ready'], ['a','Assignee','Ari'], ['l','Labels','Berry'], ['p','Priority','High']])('opens the current board menu with %s and ArrowRight', async (key, menu, option) => {
    const issue = makeIssue({ state: backlog, labels: [] })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], total: 1, hasMore: false })
    const view = (snapshot: BootstrapData) => <I18nProvider>
      <ApplicationStoreContext.Provider value={{ data: snapshot, account: null, session: null, userSettings: undefined, workspaceSettings: snapshot.workspaceSettings }}>
        <PagedIssueList data={snapshot} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()} propertyOptions={explorer.explorerPropertyOptions(snapshot)}/>
      </ApplicationStoreContext.Provider>
    </I18nProvider>
    const { rerender } = render(view(data))
    const card = (await screen.findByText(issue.title)).closest('a')!
    rerender(view({ ...data, users: [viewer, { ...teammate, displayName: 'Ari' }], labels: [{ ...label, groupId: undefined, name: 'Berry' }], states: [backlog, { ...started, name: 'Ready' }] }))
    fireEvent.contextMenu(card)
    const item = await screen.findByRole('menuitem', { name: new RegExp('^' + menu) })
    await userEvent.keyboard(key)
    await waitFor(() => expect(item).toHaveFocus())
    await userEvent.keyboard('{ArrowRight}')
    expect(await screen.findByText(option)).toBeVisible()
  })

  it('does not redraw retained board cards on viewport updates and still handles new selections', async () => {
    const card = vi.spyOn(board, 'IssueBoardCard')
    const issues = [makeIssue({ state: backlog }), makeIssue({ id: 'second', title: 'Second', state: backlog })]
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: issues, hasMore: false, total: 2 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const view = (selectedIds: Set<string>) => <I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" selectedIds={selectedIds} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    try {
      const { rerender } = render(view(new Set()))
      const second = (await screen.findByText('Second')).closest('[data-board-card]')
      expect(card).toHaveBeenCalled()
      card.mockClear()
      fireEvent.click(screen.getByText('Refresh board viewport'))
      expect(card).not.toHaveBeenCalled()
      rerender(view(new Set(['second'])))
      expect(second).toHaveAttribute('data-selected', 'true')
    } finally { card.mockRestore() }
  })

  it('rebuilds only the changed mounted model and shares empty nesting guides', async ({ onTestFinished }) => {
    vi.useFakeTimers({ toFake: ['Date'], now: new Date(2026, 7, 3, 12) })
    onTestFinished(() => { vi.useRealTimers() })
    const projectRow = vi.spyOn(explorer, 'issueToExplorerRow')
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const first = makeIssue({ version: 1 }), second = makeIssue({ id: 'other', title: 'Other', version: 1 })
    const page = [first, second]
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'all', count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: page, hasMore: false, total: 2 })
    const view = (snapshot: BootstrapData) => <I18nProvider><PagedIssueList data={snapshot} query={{ groupBy: 'none' }} nestedSubIssues onOpenIssueRecord={vi.fn()}/></I18nProvider>
    try {
      const { rerender } = render(view(data))
      expect(await screen.findByText(second.title)).toBeVisible()
      expect(projectRow.mock.calls.some(([issue]) => issue.id === second.id)).toBe(true)
      projectRow.mockClear()
      const edited = { ...first, title: 'Edited', version: 2 }
      const next = { ...data, issues: [edited] }
      rerender(view(next))
      expect(await screen.findByText('Edited')).toBeVisible()
      expect(projectRow.mock.calls.map(([issue]) => issue.id)).toEqual([first.id])
      expect(nestedPageLines(page).get(second.id)).toBe(nestedPageLines([edited, second]).get(second.id))
      projectRow.mockClear()
      rerender(view({ ...next, reviews: [{ issueIds: [second.id], status: 'merged' }] as never }))
      expect(projectRow.mock.results.map(result => result.value)).toContainEqual(expect.objectContaining({ id: second.id, pullRequestLifecycle: 'merged' }))
    } finally { projectRow.mockRestore() }
  })

  it('refreshes mounted progress and the child trail when a relative changes', async () => {
    const projectRow = vi.spyOn(explorer, 'issueToExplorerRow')
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const parent = makeIssue({ id: 'parent', subIssueIds: ['child'], version: 1 })
    const child = makeIssue({ id: 'child', title: 'Child', parentId: 'parent', version: 1 })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'all', count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [parent, child], hasMore: false, total: 2 })
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'none' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    try {
      const { rerender } = render(view([]))
      expect(await screen.findByText('Child')).toHaveAttribute('data-parent', parent.title)
      projectRow.mockClear()
      const closed = { ...child, state: completed, version: 2 }
      rerender(view([closed]))
      expect(projectRow.mock.results.map(result => result.value)).toContainEqual(expect.objectContaining({ id: parent.id, subIssueProgress: { completed: 1, total: 1 } }))
      rerender(view([closed, { ...parent, title: 'Renamed', version: 2 }]))
      expect(screen.getByText('Child')).toHaveAttribute('data-parent', 'Renamed')
    } finally { projectRow.mockRestore() }
  })

  it('removes applied and proposed labels from a mounted list as soon as deletion is acknowledged', async () => {
    const issue = makeIssue({ labels: [label], suggestedLabelIds: [label.id] })
    const data = makeBootstrap({ issues: [] }), records = vi.fn()
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], hasMore: false, total: 1 })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onLoadedIssuesChange={records} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await waitFor(() => expect(records).toHaveBeenLastCalledWith([expect.objectContaining({ id: issue.id, labels: [label], suggestedLabelIds: [label.id] })]))
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, labelIds: [label.id] } })) })
    expect(records).toHaveBeenLastCalledWith([expect.objectContaining({ id: issue.id, labels: [], suggestedLabelIds: [] })])
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
  })
  it('retains absent empty columns in the hidden panel on paged boards', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue()], hasMore: false, total: 1 })
    const data = makeBootstrap(), show = vi.fn()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" showEmptyGroups={false} emptyGroups={[{ id: started.id, label: started.name, state: started, issues: [] }]} onShowGroup={show} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const restore = await screen.findByRole('button', { name: /In Progress\s*0/i })
    await userEvent.click(restore)
    expect(show).toHaveBeenCalledWith(started.id)
    expect(screen.queryByRole('region', { name: 'Hidden columns' })).not.toBeInTheDocument()
  })
  it('refreshes a versioned page after a versionless archive arrives', async () => {
    const issue = makeIssue({ state: backlog, version: 5 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: backlog.id, count: 1 }] }).mockResolvedValue({ groups: [] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], hasMore: false, total: 1 })
    const view = (issues: typeof data.issues) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view([]))
    expect(await screen.findByText(issue.title)).toBeVisible()
    vi.useFakeTimers()
    try {
      rerender(view([makeIssue({ state: backlog, archivedAt: '2026-08-01T01:00:00Z' })]))
      await act(async () => { await vi.advanceTimersByTimeAsync(150) })
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
      expect(screen.queryByText(issue.title)).toBeNull()
    } finally { vi.useRealTimers() }
  })

  describe('remote issue reads', () => {
    beforeEach(() => { vi.useFakeTimers() })
    afterEach(() => { vi.useRealTimers() })
    const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const patch = (data: BootstrapData, issue: Issue, actorId = teammate.id) => {
      const result = applyRealtimePatch(data, { id: String(issue.version), type: 'issue.updated', actorId,
        aggregateId: issue.id, createdAt: issue.updatedAt, payload: { issue } })
      if (!result.handled) throw new Error('Missing issue patch')
      return result.data
    }

    it.each(['list', 'board'] as const)('bounds %s requests for 600 title edits across 20,000 issues', async layout => {
      let data = makeBootstrap({ issues: [], issueCollectionPaged: true })
      // A flat list with a separate nested total, or three visible board columns.
      const states = layout === 'list' ? [backlog] : data.states
      const groupBy = layout === 'list' ? 'none' : 'status'
      const value = (state: Issue['state']) => layout === 'list' ? 'all' : state.id
      const rounds: number[] = []
      const rows = states.map((state, i) => makeIssue({ id: String(i), state, version: 1 }))
      vi.mocked(listIssueRecordGroups).mockImplementation(async query => {
        if (query.nested || layout === 'board') rounds.push(Date.now())
        return { groups: states.map(state => ({ value: value(state), count: 1 })) }
      })
      vi.mocked(listIssueRecords).mockImplementation(async query => ({
        items: rows.filter(row => value(row.state) === query?.groupValue), total: -1, hasMore: false,
      }))
      const options = explorer.explorerPropertyOptions(data), properties = new Set(['id'] as const)
      const view = () => <I18nProvider><PagedIssueList data={data} query={{ groupBy }} layout={layout}
        propertyOptions={options} displayProperties={properties} nestedSubIssues onTotalChange={vi.fn()} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view())
      await advance()
      expect(listIssueRecords).toHaveBeenCalledTimes(states.length)
      vi.clearAllMocks()
      rounds.length = 0
      let seed = 12345
      const start = Date.now()
      for (let i = 0; i < 600; i++) {
        seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0
        const index = Math.floor(seed / 2 ** 32 * 20000)
        const issue = makeIssue({ id: String(index), title: 'Edit ' + i, state: data.states[index % 3],
          version: i + 2, isSummary: true, updatedAt: new Date().toISOString() })
        if (index < rows.length) rows[index] = issue
        data = patch(data, issue)
        rerender(view())
        await advance(1000)
        expect(rounds.length).toBeLessThanOrEqual(1 + Math.floor(i / 3))
      }
      for (let i = 0; i < 5; i++) await advance(1000)
      const groups = vi.mocked(listIssueRecordGroups).mock.calls.length, pages = vi.mocked(listIssueRecords).mock.calls.length
      expect(groups).toBe(rounds.length * (layout === 'list' ? 2 : 1))
      expect(pages).toBe(rounds.length * states.length)
      expect(groups + pages, JSON.stringify({ groups, pages })).toBeLessThanOrEqual(layout === 'list' ? 420 : 620)
      expect(rounds[0] - start).toBeLessThanOrEqual(1000)
      expect(rounds.at(-1)! - start).toBeGreaterThanOrEqual(599000)
      for (let i = 1; i < rounds.length; i++) {
        expect(rounds[i] - rounds[i - 1]).toBeGreaterThanOrEqual(3000)
        expect(rounds[i] - rounds[i - 1]).toBeLessThanOrEqual(5000)
      }
    })

    it.each(['archive', 'team move'])('checks totals when a previously unseen row leaves by %s', async kind => {
      const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
      const rows = Array.from({ length: 100 }, (_, i) => makeIssue({ id: 'kept-' + i, state: backlog }))
      let count = 101
      vi.mocked(listIssueRecordGroups).mockImplementation(async () => ({ groups: [{ value: backlog.id, count }] }))
      vi.mocked(listIssueRecords).mockImplementation(async () => ({ items: rows, hasMore: count > 100, total: -1 }))
      const total = vi.fn()
      const view = (snapshot: BootstrapData) => <I18nProvider><PagedIssueList data={snapshot}
        query={{ groupBy: 'status', teamId: rows[0].team.id }} onTotalChange={total} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view(data))
      await advance()
      expect(total).toHaveBeenLastCalledWith(101)
      count--
      rerender(view(patch(data, makeIssue(kind === 'archive' ? { archivedAt: new Date().toISOString() }
        : { team: { ...rows[0].team, id: 'other' } }))))
      await advance(80)
      expect(total).toHaveBeenLastCalledWith(100)
    })

    it.each(['sort', 'filter'] as const)('checks an updatedAt %s and a local edit in a mixed render', async kind => {
      const row = makeIssue({ state: backlog, version: 1 })
      let data = makeBootstrap({ issues: [], issueCollectionPaged: true })
      const query: IssueQueryInput = kind === 'sort' ? { sort: 'updatedAt' } : { filter: { field: 'updatedAt', operator: 'after', values: [row.createdAt] } }
      vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
      vi.mocked(listIssueRecords).mockResolvedValue({ items: [row], total: 1, hasMore: false })
      const view = () => <I18nProvider><PagedIssueList data={data} query={query} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view())
      await advance()
      const edit = (version: number, actor = teammate.id) => {
        data = patch(data, { ...row, title: 'Change ' + version, version, updatedAt: new Date(Date.now() + version).toISOString() }, actor)
      }
      edit(2)
      rerender(view())
      await advance(80)
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
      edit(3, viewer.id)
      edit(4)
      rerender(view())
      await advance(80)
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(3)
      expect(screen.getByText('Change 4')).toBeVisible()
      await advance(5000)
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(3)
    })

    it('matches a fresh grouped query after 150 seeded rounds of paired edits and removals', async () => {
      let seed = 71
      const pick = (n: number) => (seed = (Math.imul(1664525, seed) + 1013904223) >>> 0) % n
      const row = (id: number) => makeIssue({ id: String(id), title: 'Row ' + id, state: id % 2 ? started : backlog, version: 1 })
      const rows = Array.from({ length: 8 }, (_, i) => row(i))
      let data = makeBootstrap({ issues: [], issueCollectionPaged: true })
      const teamId = rows[0].team.id
      const query: IssueQueryInput = { groupBy: 'status', teamId, sort: 'updatedAt', direction: 'desc',
        filter: { field: 'relation:related', operator: 'isEmpty' } }
      const visible = () => rows.filter(item => !item.archivedAt && item.team.id === teamId && !item.relations.length)
        .sort((a, b) => b.updatedAt.localeCompare(a.updatedAt))
      const roots = (id?: string) => visible().filter(item => !item.parentId && item.state.id === id)
      const page = (id?: string) => {
        const items = roots(id)
        return { items, descendants: visible().filter(item => items.some(parent => parent.id === item.parentId)), total: -1, hasMore: false }
      }
      vi.mocked(listIssueRecordGroups).mockImplementation(async input => ({ groups: input.groupBy === 'none'
        ? [{ value: 'all', count: visible().length }]
        : [backlog, started].map(({ id }) => {
          const { items, descendants } = page(id)
          return { value: id, count: items.length + descendants.length }
        }) }))
      vi.mocked(listIssueRecords).mockImplementation(async input => page(input?.groupValue))
      const total = vi.fn()
      const view = (snapshot: BootstrapData, count = total) => <I18nProvider><PagedIssueList data={snapshot} query={query}
        nestedSubIssues onTotalChange={count} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const live = render(view(data))
      const contents = (container: HTMLElement) => Array.from(container.querySelectorAll('section'), section =>
        Array.from(section.querySelectorAll('[data-depth]'), node => [node.textContent, node.getAttribute('data-depth'), node.getAttribute('data-parent')]))
      await advance()
      const covered = new Set<number>()
      for (let round = 0; round < 150; round++) {
        for (let step = 0; step < 2; step++) {
          const index = 2 + pick(6), current = rows[index], kind = pick(7)
          covered.add(kind)
          const updatedAt = new Date(Date.now() + step).toISOString()
          if (kind === 0) {
            act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: {
              workspaceKey: data.workspace.urlKey, removedIssueIds: [current.id], issueId: current.id,
            } })) })
            data = { ...data, issues: data.issues.filter(item => item.id !== current.id) }
            rows[index] = row(100 + 2 * round + step)
          }
          const changes = [
            {}, { state: current.state === backlog ? started : backlog },
            { archivedAt: current.archivedAt ? undefined : updatedAt },
            { team: current.team.id === teamId ? rows[0].team : { ...current.team, id: 'other' } },
            { parentId: current.parentId ? undefined : rows[pick(2)].id },
            { relations: current.relations.length ? [] : [{ id: 'link', issueId: current.id, relatedIssueId: '0', type: 'related' as const }] },
            { title: 'Renamed ' + round + '-' + step },
          ][kind]
          rows[index] = { ...rows[index], ...changes, updatedAt, version: rows[index].version + 1 }
          data = patch(data, rows[index])
        }
        live.rerender(view(data))
        await advance(3000)
        const freshTotal = vi.fn()
        const fresh = render(view({ ...data, issues: [], viewer: { ...viewer, id: 'fresh' } }, freshTotal))
        await advance()
        expect(contents(live.container), 'round ' + round).toEqual(contents(fresh.container))
        expect(total.mock.lastCall).toEqual([visible().length])
        expect(total.mock.lastCall).toEqual(freshTotal.mock.lastCall)
        fresh.unmount()
        clearPagedIssueListCache('fresh')
      }
      expect(covered.size).toBe(7)
    })
  })

  it('shares the scheduled list refresh for estimate totals after two foreign edits', async () => {
    const loaded = vi.fn()
    let issue = makeIssue({ state: backlog, version: 1, estimate: 3 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: { 'team-1': { estimateType: 'fibonacci' } } } as never)
    vi.mocked(listIssueRecordGroups).mockImplementation(async () => ({ groups: [{ value: backlog.id, count: 1, estimatePoints: issue.estimate }] }))
    vi.mocked(listIssueRecords).mockImplementation(async () => ({ items: [issue], hasMore: false, total: 1 }))
    const view = (issues: typeof data.issues) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status', sort: 'priority' }} onLoadedIssuesChange={loaded} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view(data.issues))
    expect(await screen.findByLabelText('3 estimate points')).toBeVisible()
    const totals = () => vi.mocked(listIssueRecordGroups).mock.calls.filter(([query]) => 'aggregate' in query).length
    vi.useFakeTimers()
    try {
      let previous = data.issues
      for (const priority of [1, 2]) {
        issue = { ...issue, priority, version: issue.version + 1 }
        const next = [issue]
        linkRemoteIssues(previous, next)
        previous = next
        rerender(view(next))
      }
      issue = { ...issue, estimate: 5, version: 4 }
      loaded.mockClear()
      rerender(view([issue]))
      expect(loaded).not.toHaveBeenCalled()
      await act(async () => { await vi.advanceTimersByTimeAsync(150) })
      expect(totals()).toBe(2)
      expect(screen.getByLabelText('5 estimate points')).toBeVisible()
    } finally { vi.useRealTimers() }
  })

  it('keeps status points through ten foreign priority edits with one trailing read', async () => {
    let rows = Array.from({ length: 10 }, (_, i) => makeIssue({ id: `row-${i}`, title: `Row ${i}`, state: backlog, estimate: 3, version: 1 }))
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } } } as never)
    const requests = { groups: [] as number[], pages: [] as number[], points: [] as number[] }
    vi.useFakeTimers()
    const start = Date.now()
    try {
      vi.mocked(listIssueRecordGroups).mockImplementation(async query => {
        requests['aggregate' in query ? 'points' : 'groups'].push(Date.now() - start)
        return { groups: [{ value: backlog.id, count: rows.length, ...('aggregate' in query ? { estimatePoints: 30 } : {}) }] }
      })
      vi.mocked(listIssueRecords).mockImplementation(async () => {
        requests.pages.push(Date.now() - start)
        return { items: rows, hasMore: false, total: rows.length }
      })
      const view = () => <I18nProvider><PagedIssueList data={{ ...data, issues: rows }} query={{ groupBy: 'status', sort: 'priority' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view())
      const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
      await advance(0)
      expect(screen.getByText('Row 9')).toBeVisible()
      expect(screen.getByLabelText('30 estimate points')).toBeVisible()
      for (let i = 0; i < 10; i++) {
        const edit = { ...rows[i], priority: 1, priorityLabel: 'Urgent', version: 2 }
        const next = rows.map(row => row.id === edit.id ? edit : row)
        linkRemoteIssues(rows, next)
        rows = next
        rerender(view())
        for (let step = 0; step < 200; step++) await advance(1)
      }
      await advance(1079)
      expect(requests).toEqual({ groups: [0, 80], pages: [0, 80], points: [0] })
      await advance(1)
      expect(requests).toEqual({ groups: [0, 80, 3080], pages: [0, 80, 3080], points: [0] })
      expect(screen.getByLabelText('30 estimate points')).toBeVisible()
    } finally { vi.useRealTimers() }
  })

  describe('paged point refreshes', () => {
    beforeEach(() => { vi.useFakeTimers() })
    afterEach(() => { vi.useRealTimers() })
    const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const totals = () => vi.mocked(listIssueRecordGroups).mock.calls.filter(([query]) => query.aggregate === 'estimatePoints')
    const row = makeIssue({ title: 'Edited row', state: backlog, version: 1, estimate: 3 })
    const other = makeIssue({ id: 'other', title: 'Other row', state: backlog, version: 1, estimate: 5 })
    const foreign = (issue: Issue, changes: Partial<Issue>) => {
      const edit = { ...issue, ...changes, version: issue.version + 1 }
      foreignIssueUpdates.add(edit)
      return edit
    }
    async function mount(query: IssueQueryInput = {}, layout: 'list' | 'board' = 'list', visible = [row, other], known = visible) {
      const data = makeBootstrap({ issues: known, issueCollectionPaged: true, teamSettings: { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } } } as never)
      const server = { visible, points: visible.reduce((sum, issue) => sum + issue.estimate!, 0) }
      vi.mocked(listIssueRecordGroups).mockImplementation(async input => {
        const value = input.groupBy === 'priority' ? '2' : input.groupBy === 'none' ? 'all' : backlog.id
        return { groups: [{ value, count: server.visible.length, ...(input.aggregate ? { estimatePoints: server.points } : {}) }] }
      })
      vi.mocked(listIssueRecords).mockImplementation(async input => ({
        items: server.visible.filter(issue => !input?.nested || !issue.parentId),
        descendants: input?.nested ? server.visible.filter(issue => issue.parentId) : undefined,
        hasMore: false, total: server.visible.length,
      }))
      const view = (patch: Partial<BootstrapData>, active = query) => <I18nProvider><PagedIssueList data={{ ...data, ...patch }} query={{ groupBy: 'status', sort: 'priority', ...active }} layout={layout} nestedSubIssues={active.nested} displayProperties={new Set(['estimate'])} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view({}))
      await advance()
      if (query.groupBy !== 'none') expect(screen.getByLabelText(`${server.points} estimate points`)).toBeVisible()
      let previous = known
      return { data, server, update: (patch: Partial<BootstrapData>, active = query) => {
        const next = patch.issues ?? known
        if (next.some(issue => foreignIssueUpdates.has(issue)) && next.every(issue => previous.includes(issue) || foreignIssueUpdates.has(issue))) linkRemoteIssues(previous, next)
        previous = next
        rerender(view(patch, active))
      } }
    }

    it('removes an unsubscribed row from Subscribed sorted by priority', async () => {
      const subscribed = { ...row, subscriberIds: [viewer.id] }
      const { update, server } = await mount({ filter: { field: 'subscribers', values: [viewer.id] } }, 'list', [subscribed, other])
      expect(screen.getByText(row.title)).toBeVisible()
      server.visible = [other]
      update({ issues: [{ ...subscribed, subscriberIds: [], version: 2 }, other] })
      await advance(80)
      expect(screen.queryByText(row.title)).toBeNull()
      expect(screen.getByText(other.title)).toBeVisible()
      expect(listIssueRecords).toHaveBeenCalledTimes(2)
    })

    it('includes a following estimate edit in the scheduled full refresh', async () => {
      const { update, server } = await mount()
      const first = foreign(row, { priority: 1, estimate: 4 })
      server.points = 9
      server.visible = [first, other]
      update({ issues: server.visible })
      await advance(40)
      server.points = 12
      server.visible = [first, foreign(other, { estimate: 8 })]
      update({ issues: server.visible })
      await advance(100)
      expect(totals()).toHaveLength(2)
      expect(screen.getByLabelText('12 estimate points')).toBeVisible()
    })

    const archived = { archivedAt: '2026-08-03T00:00:00Z' }
    const priority = { field: 'priority', values: ['2'] }
    it.each<{ name: string; changes: Partial<Issue>; query?: IssueQueryInput; leaves?: boolean }>([
      { name: 'estimate', changes: { estimate: 8 } },
      { name: 'status', changes: { state: started }, leaves: true },
      { name: 'active group', changes: { priority: 1 }, query: { groupBy: 'priority' }, leaves: true },
      { name: 'team', changes: { team: { ...row.team, id: 'other-team' } }, leaves: true },
      { name: 'project', changes: { project } },
      { name: 'cycle', changes: { cycleId: 'cycle' } },
      { name: 'labels', changes: { labels: [] } },
      { name: 'access grants', changes: { permissions: [{ subjectType: 'user', subjectId: teammate.id }] } },
      { name: 'archive', changes: archived, leaves: true },
      { name: 'priority filter', changes: { priority: 1 }, query: { filter: { and: [{ or: [priority] }] } }, leaves: true },
      { name: 'negated filter', changes: { assignee: teammate }, query: { filter: { not: { field: 'assigneeId', values: [teammate.id] } } }, leaves: true },
      { name: 'search', changes: { title: 'New title', description: '' }, query: { q: 'row' }, leaves: true },
      { name: 'case filter', changes: { priority: 1 }, query: { groupBy: 'cases', groupCases: [{ value: backlog.id, filter: priority }] }, leaves: true },
      { name: 'server filter', changes: { priority: 1 }, query: { filter: { field: 'subscribers', values: [viewer.id] } } },
    ])('reads current points after a change to $name', async ({ changes, query, leaves }) => {
      const { update, server } = await mount(query)
      const edited = foreign(row, changes)
      server.visible = leaves ? [other] : [edited, other]
      server.points = leaves ? 5 : edited.estimate! + 5
      update({ issues: [edited, other] })
      await advance(80)
      expect(totals()).toHaveLength(2)
      expect(screen.getByLabelText(`${server.points} estimate points`)).toBeVisible()
    })

    it.each(['restore', 'enter filter', 'unknown row'])('reads current points on %s', async cause => {
      const previous = cause === 'restore' ? { ...row, ...archived } : { ...row, priority: 1 }
      const { update, server } = await mount({ filter: priority }, 'list', [other], cause === 'unknown row' ? [other] : [previous, other])
      server.points = 8
      server.visible = [row, other]
      update({ issues: [foreign(previous, { priority: row.priority, archivedAt: undefined }), other] })
      await advance(80)
      expect(totals()).toHaveLength(2)
      expect(screen.getByLabelText('8 estimate points')).toBeVisible()
    })

    it.each(['delete', 'force', 'access epoch', 'team settings', 'collection recovery'])('reloads points on %s', async cause => {
      const { update, server, data } = await mount()
      server.points = 5
      server.visible = [other]
      if (cause === 'team settings') update({ teamSettings: { 'team-1': { ...data.teamSettings['team-1'], estimateType: 'exponential' } } })
      else if (cause === 'access epoch') update({ sync: { schema: 2, authzEpoch: 'next', head: '', capabilities: [], collections: {}, revision: 1 } })
      else if (cause === 'collection recovery') update({ issueCollectionRevision: 2 })
      else act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, issueId: row.id, force: cause === 'force' } })) })
      await advance(80)
      expect(totals().length).toBeGreaterThan(1)
      expect(screen.getByLabelText('5 estimate points')).toBeVisible()
    })

    it.each(['list', 'board'] as const)('keeps a mixed edit through the trailing %s refresh', async layout => {
      const { update, server } = await mount({}, layout)
      const first = foreign(row, { priority: 1 })
      update({ issues: server.visible = [first, other] })
      await advance(200)
      expect(totals()).toHaveLength(1)
      const second = foreign(first, { priority: 2 }), estimated = foreign(other, { estimate: 8 })
      server.points = 11
      update({ issues: server.visible = [second, estimated] })
      await advance(200)
      update({ issues: server.visible = [foreign(second, { priority: 3 }), estimated] })
      await advance(2679)
      expect(totals()).toHaveLength(1)
      await advance(1)
      expect(totals()).toHaveLength(2)
      expect(screen.getByLabelText('11 estimate points')).toBeVisible()
    })

    it('recovers points when retrying a failed group read', async () => {
      const { data, server } = await mount()
      server.points = 13
      vi.mocked(listIssueRecordGroups).mockImplementationOnce(async query => {
        expect(query.aggregate).toBeUndefined()
        throw new ApiError('Unavailable', 400)
      })
      act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
      await advance()
      fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
      await advance()
      expect(screen.getByLabelText('13 estimate points')).toBeVisible()
    })

    it('keeps the newer total after an older response arrives', async () => {
      const { update, server } = await mount()
      let finish!: (result: Awaited<ReturnType<typeof listIssueRecordGroups>>) => void
      vi.mocked(listIssueRecordGroups).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
      const edit = foreign(row, { estimate: 5 })
      update({ issues: [edit, other] })
      await advance()
      expect(totals()).toHaveLength(2)
      server.points = 13
      update({ issues: [foreign(edit, { estimate: 8 }), other] })
      await advance()
      expect(screen.getByLabelText('13 estimate points')).toBeVisible()
      await act(async () => { finish({ groups: [{ value: backlog.id, count: 2, estimatePoints: 10 }] }) })
      expect(screen.getByLabelText('13 estimate points')).toBeVisible()
    })

    it('checks the last edit when an older page replaces the cached estimate', async () => {
      const { update, server } = await mount()
      let finish!: (result: Awaited<ReturnType<typeof listIssueRecords>>) => void
      vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
      const sorted = foreign(row, { priority: 1 })
      update({ issues: [sorted, other] })
      await advance(80)
      const estimated = foreign(sorted, { estimate: 8 })
      server.points = 13
      update({ issues: [estimated, other] })
      await advance()
      expect(screen.getByLabelText('13 estimate points')).toBeVisible()
      await act(async () => { finish({ items: [sorted, other], hasMore: false, total: 2 }) })
      server.points = 8
      update({ issues: [foreign(estimated, { estimate: 3 }), other] })
      await advance(1000)
      expect(screen.getByLabelText('8 estimate points')).toBeVisible()
    })

    it('checks nested parent membership after a child changes order', async () => {
      const child = { ...row, parentId: other.id }
      const { update, server } = await mount({ nested: true }, 'list', [other, child])
      expect(screen.getByText(child.title)).toHaveAttribute('data-depth', '1')
      const edit = foreign(child, { priority: 1 })
      update({ issues: server.visible = [other, edit] })
      await advance(200)
      expect(totals()).toHaveLength(1)
      update({ issues: server.visible = [other, foreign(edit, { parentId: undefined })] })
      await advance(2879)
      expect(totals()).toHaveLength(1)
      await advance(1)
      expect(totals()).toHaveLength(2)
      expect(screen.getByLabelText('8 estimate points')).toBeVisible()
    })

    it('requests points only after switching a flat list to groups', async () => {
      const { update } = await mount({ groupBy: 'none' })
      expect(screen.getByText(row.title)).toBeVisible()
      expect(totals()).toHaveLength(0)
      update({}, { groupBy: 'status' })
      await advance()
      expect(screen.getByLabelText('8 estimate points')).toBeVisible()
    })
  })

  it('refreshes confirmed points when only the page retains the pending estimate', async () => {
    const issue = makeIssue({ estimate: 5, state: backlog })
    let points = 3
    vi.mocked(listIssueRecordGroups).mockImplementation(async query => ({ groups: [{ value: backlog.id, count: 1, ...('aggregate' in query ? { estimatePoints: points } : {}) }] }))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [{ ...issue, pendingEstimate: true }], hasMore: false, total: 1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } } } as never)
    const view = (issues: typeof data.issues) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status', teamId: 'team-1' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view([]))
    expect(await screen.findByText(issue.title)).toBeVisible()
    expect(await screen.findByLabelText('3 estimate points')).toBeVisible()
    points = 5
    rerender(view([{ ...issue, version: issue.version + 1 }]))
    expect(await screen.findByLabelText('5 estimate points')).toBeVisible()
  })

  it('uses the server estimate totals for board columns rather than issue counts or the loaded cards', async () => {
    vi.mocked(listIssueRecordGroups).mockImplementation(async query => ({ groups: [{ value: 'state-backlog', count: 101, ...('aggregate' in query ? { estimatePoints: 501 } : {}) }] }))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ estimate: 5 })], hasMore: true, nextCursor: 'next', total: -1 })
    const data = makeBootstrap({ teamSettings: { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } } } as never)
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', teamId: 'team-1' }} layout="board" displayProperties={new Set(['estimate'])} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(await screen.findByLabelText('501 estimate points')).toHaveTextContent('501')
    expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
    expect(listIssueRecordGroups).toHaveBeenCalledWith({ groupBy: 'status', teamId: 'team-1', aggregate: 'estimatePoints' }, expect.any(AbortSignal), data.workspace.urlKey)
  })
  it('shows estimate totals in list headers without the Estimate property, from one request for every group', async () => {
    vi.mocked(listIssueRecordGroups).mockImplementation(async query => ({ groups: 'aggregate' in query
      ? [{ value: backlog.id, count: 2, estimatePoints: 8 }, { value: started.id, count: 1, estimatePoints: 0 }, { value: completed.id, count: 4 }]
      : [{ value: backlog.id, count: 2 }, { value: started.id, count: 1 }, { value: completed.id, count: 4 }] }))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [], hasMore: false, total: 0 })
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true, teamSettings: { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } } } as never)
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} displayProperties={new Set()} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(await screen.findByLabelText('8 estimate points')).toHaveTextContent('8')
    expect(screen.getByLabelText('0 estimate points')).toBeInTheDocument()
    // A group without issues of an estimating team keeps its plain count.
    const done = screen.getByText(completed.name).closest('header')!
    expect(done.querySelector('[data-my-issues-group-count="points"]')).toBeNull()
    expect(done).toHaveTextContent('4')
    expect(vi.mocked(listIssueRecordGroups).mock.calls.filter(([query]) => 'aggregate' in query)).toHaveLength(1)
  })
  it('checks a late first page against newer detail rows and accepts ties', async () => {
    const newer = makeIssue({ version: 3, title: 'New detail', state: backlog })
    const tie = makeIssue({ version: 2, title: 'Equal detail', id: 'tie', state: backlog })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    let finish!: (value: Awaited<ReturnType<typeof listIssueRecords>>) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view([]))
    rerender(view([newer, tie]))
    await act(async () => finish({ items: [{ ...newer, version: 2, title: 'Old page' }, { ...tie, title: 'Equal page' }], hasMore: false, total: 2 }))
    expect(screen.getByText('Equal page')).toBeVisible()
    expect(screen.getByText('New detail')).toBeVisible()
  })

  it('does not reopen a removed first preview while its page reloads', async () => {
    const issue = makeIssue({ state: backlog })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const open = vi.fn()
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], hasMore: false, total: 1 })
    const view = (id?: string) => <I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }}
      activeIssueId={id} keyboardPreview onOpenIssueRecord={open}/></I18nProvider>
    const { rerender } = render(view())
    await waitFor(() => expect(open).toHaveBeenCalledOnce())
    rerender(view(issue.id))
    open.mockClear()
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: [issue.id] } })) })
    rerender(view())
    expect(open).not.toHaveBeenCalled()
  })

  it('selects the newest row and excludes a removal during the group read', async () => {
    const issue = makeIssue({ version: 2, state: backlog })
    const gone = makeIssue({ id: 'gone', state: backlog })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const records = vi.fn(), select = vi.fn()
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    const page = { items: [issue, gone], hasMore: false, total: 2 }
    let finish!: (value: typeof page) => void
    vi.mocked(listIssueRecords).mockResolvedValueOnce(page).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onGroupCollapsedChange={vi.fn()}
      onSelectIssue={vi.fn()} onSelectIssues={select} onLoadedIssuesChange={records} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: [gone.id], issueIds: [gone.id] } })) })
    await act(async () => finish({ ...page, items: [{ ...issue, version: 1 }, gone] }))
    expect.soft(select).toHaveBeenCalledWith([issue.id])
    expect(records).toHaveBeenLastCalledWith([expect.objectContaining({ id: issue.id, version: 2 })])
  })

  it('reloads a group restored before its pending selection finishes', async () => {
    const row = makeIssue({ title: 'Backlog issue', state: backlog })
    const other = makeIssue({ id: 'other', title: 'Other issue', state: started })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }, { value: started.id, count: 1 }] })
    const page = { items: [row], hasMore: false, total: 1 }
    let finish!: (value: typeof page) => void
    let reads = 0
    vi.mocked(listIssueRecords).mockImplementation(async query => {
      if (query?.groupValue === started.id) return { ...page, items: [other] }
      if (++reads === 2) return new Promise(resolve => { finish = resolve })
      return reads === 1 ? page : { ...page, items: [{ ...row, title: 'Restored issue' }] }
    })
    const select = vi.fn()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onGroupCollapsedChange={vi.fn()}
      onSelectIssue={vi.fn()} onSelectIssues={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText(other.title)
    fireEvent.contextMenu(screen.getByText('Backlog').closest('header')!)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    const invalidate = (removedIssueIds?: string[]) => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: data.workspace.urlKey, issueIds: [row.id], removedIssueIds },
    }))
    vi.useFakeTimers()
    try {
      await act(async () => { invalidate([row.id]); invalidate(); finish(page) })
      expect(select).toHaveBeenCalledWith([])
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
      expect(screen.getByText(other.title)).toBeVisible()
      expect(reads).toBe(3)
      expect(screen.getByText('Restored issue')).toBeVisible()
    } finally { vi.useRealTimers() }
  })

  it('accepts a restored row on a selection page requested after the removal', async () => {
    const first = makeIssue({ id: 'first', state: backlog })
    const restored = makeIssue({ id: 'restored', state: backlog })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    const page = { items: [first], hasMore: true, nextCursor: 'next', total: 2 }
    let finish!: (value: typeof page) => void
    vi.mocked(listIssueRecords).mockResolvedValueOnce({ ...page, hasMore: false })
      .mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
      .mockResolvedValue({ items: [restored], hasMore: false, total: 2 })
    const select = vi.fn()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onGroupCollapsedChange={vi.fn()}
      onSelectIssue={vi.fn()} onSelectIssues={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    await act(async () => {
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: [restored.id] } }))
      finish(page)
    })
    expect(select).toHaveBeenCalledWith([first.id, restored.id])
  })

  it.each(['nested root', 'nested orphan', 'nested child', 'related parent', 'unknown estimate'])('checks the latest %s during group selection', async scenario => {
    const first = makeIssue({ id: 'first', state: backlog, estimate: 2, version: 1 })
    const second = { ...first, id: 'second' }
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const page = { items: [first, second], hasMore: false, total: 2 }
    let finish!: (value: typeof page) => void
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValueOnce(page).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const select = vi.fn()
    const query = { groupBy: 'status' as const, nested: scenario.startsWith('nested'), filter: { field: 'estimate', values: ['2', '3'] } }
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={query}
      onGroupCollapsedChange={vi.fn()} onSelectIssue={vi.fn()} onSelectIssues={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const put = vi.spyOn(PagedIssueCache.prototype, 'put')
    try {
      const list = render(view([]))
      fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
      await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
      const parentId = scenario === 'nested orphan' ? 'filtered-out' : scenario === 'nested child' ? second.id : undefined
      const moved = { ...first, version: 2, state: started, parentId }
      if (scenario === 'related parent') {
        const cache = put.mock.contexts[0] as PagedIssueCache
        cache.clear()
        cache.put(started.id, 0, { items: [makeIssue({ parentId: moved.id })], related: [moved], hasMore: false })
      } else list.rerender(view([query.nested ? moved : { ...first, estimate: 3, version: 2 }]))
      await act(async () => finish(page))
      expect(select).toHaveBeenCalledWith(scenario === 'unknown estimate' || scenario === 'nested child' ? [first.id, second.id] : [second.id])
    } finally { put.mockRestore() }
  })

  it('excludes a row that leaves the filter during group selection', async () => {
    const first = makeIssue({ id: 'first', state: backlog, priority: 1, version: 1 })
    const second = { ...first, id: 'second' }
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const page = { items: [first, second], hasMore: false, total: 2 }
    let finish!: (value: typeof page) => void
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValueOnce(page).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const select = vi.fn()
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }}
      query={{ groupBy: 'status', filter: { field: 'priority', values: ['1'] } }} onGroupCollapsedChange={vi.fn()}
      onSelectIssue={vi.fn()} onSelectIssues={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const list = render(view([]))
    fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    list.rerender(view([{ ...first, priority: 2, version: 2 }, { ...second, title: 'Still here', version: 2 }]))
    await act(async () => finish(page))
    expect(select).toHaveBeenCalledWith([second.id])
  })

  it('submits one selection update for distinct issues across group pages', async () => {
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 101 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => ({
      items: Array.from({ length: query?.cursor ? 2 : 100 }, (_, i) => makeIssue({ id: String(query?.cursor ? 99 + i : i), title: `Row ${query?.cursor ? 99 + i : i}`, state: backlog })),
      hasMore: !query?.cursor, nextCursor: query?.cursor ? undefined : 'last', total: -1,
    }))
    const callbacks = { onSelectIssue: vi.fn(), onSelectIssues: vi.fn() }
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} {...callbacks} onGroupCollapsedChange={vi.fn()} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    const updates = () => callbacks.onSelectIssue.mock.calls.length + callbacks.onSelectIssues.mock.calls.length
    await waitFor(() => expect(updates()).toBeGreaterThan(0))
    expect(updates()).toBe(1)
    expect([...callbacks.onSelectIssues.mock.calls[0][0]]).toEqual(Array.from({ length: 101 }, (_, i) => String(i)))
    fireEvent.click(screen.getByText('Next page viewport'))
    expect(screen.getByText('Row 100')).toBeVisible()
  })
  it('selects all cursor pages in a group, not just the loaded viewport', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 101 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => ({ items: Array.from({ length: query?.cursor ? 1 : 100 }, (_, index) => makeIssue({ id: `issue-${query?.cursor ? 100 : index}`, title: `Issue ${query?.cursor ? 100 : index}` })), hasMore: !query?.cursor, nextCursor: query?.cursor ? undefined : 'last-page', total: -1 }))
    const select = vi.fn(), records = vi.fn(), data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onGroupCollapsedChange={vi.fn()} onSelectIssue={select} onLoadedIssuesChange={records} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const header = (await screen.findByText('Backlog')).closest('header')!
    fireEvent.contextMenu(header)
    await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    await waitFor(() => expect(select).toHaveBeenCalledTimes(101))
    expect(select).toHaveBeenCalledWith('issue-100', true, false)
    expect(records).toHaveBeenLastCalledWith(expect.arrayContaining([expect.objectContaining({ id: 'issue-100' })]))
  })
  it.each([viewer.id, ''])('keeps a selection across a title edit until subscriber membership changes (%s)', async subscriber => {
    const row = makeIssue({ version: 1, state: backlog, subscriberIds: subscriber ? [viewer.id] : [] })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [row], hasMore: false, total: 1 })
    const select = vi.fn()
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }}
      query={{ groupBy: 'status', filter: { field: 'subscribers', values: [subscriber] } }}
      selectedIds={new Set([row.id])} onSelectIssue={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const page = render(view([]))
    await screen.findByText(row.title)
    const edited = { ...row, title: 'New title', version: 2 }
    page.rerender(view([edited]))
    expect(select).not.toHaveBeenCalled()
    page.rerender(view([{ ...edited, version: 3, subscriberIds: subscriber ? [] : [viewer.id] }]))
    expect(select).toHaveBeenCalledWith(row.id, false, false)
  })

  it('keeps the bulk selection owner when a page update prunes one issue', async () => {
    const items = ['a', 'b', 'c'].map(id => makeIssue({ id, title: id, version: 1, state: backlog }))
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 3 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items, hasMore: false, total: 3 })
    const groups = [{ id: backlog.id, label: backlog.name, issues: items.map(item => issueToExplorerRow(item, data.workspace.urlKey)) }]
    const { result } = renderHook(() => useMyIssuesSelection(groups, false))
    const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status' }}
      selectedIds={result.current.selectedIds} onSelectIssue={result.current.selectIssue} onPruneIssue={result.current.pruneIssue}
      onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const page = render(view([]))
    await screen.findByText('a')
    act(() => result.current.selectIssues(['a', 'b', 'c']))
    expect(result.current.selectedIssues.map(row => row.id)).toEqual(['a', 'b', 'c'])
    const { finishBulk } = result.current
    page.rerender(view([{ ...items[0], version: 2, archivedAt: '2026-08-01T01:00:00Z' }]))
    expect([...result.current.selectedIds]).toEqual(['b', 'c'])
    act(() => finishBulk())
    expect(result.current.selectedIds.size).toBe(0)
  })

  it.each([false, true])('checks a selected group row after cache eviction (filtered %s)', async filtered => {
    const row = makeIssue({ version: 1, state: backlog })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [row], hasMore: false, total: 1 })
    const select = vi.fn(), records = vi.fn(), data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const put = vi.spyOn(PagedIssueCache.prototype, 'put')
    try {
      const filter = filtered ? { field: 'dueDate', operator: 'isEmpty' } : undefined
      const view = (issues: typeof data.issues) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status', filter }}
        selectedIds={new Set([row.id])} onGroupCollapsedChange={vi.fn()} onSelectIssue={select} onLoadedIssuesChange={records} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view([]))
      fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
      await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
      await waitFor(() => expect(put).toHaveBeenCalledTimes(2))
      const cache = put.mock.contexts[0] as PagedIssueCache
      cache.clear()
      rerender(view([]))
      select.mockClear()
      rerender(view([{ ...row, version: 2 }]))
      expect(records).toHaveBeenLastCalledWith([expect.objectContaining({ id: row.id, version: 2 })])
      expect(select).not.toHaveBeenCalledWith(row.id, false, false)
      const moved = { ...row, version: 3, state: started }
      rerender(view([moved]))
      expect(select).not.toHaveBeenCalledWith(row.id, false, false)
      rerender(view([{ ...moved, version: 4, dueDate: '2027-01-01' }]))
      if (filtered) expect(select).toHaveBeenCalledWith(row.id, false, false)
      else expect(select).not.toHaveBeenCalledWith(row.id, false, false)
    } finally { put.mockRestore() }
  })

  it.each(['team', 'cycle'])('prunes a retained %s selection on an offscreen summary change', async scope => {
    const row = makeIssue({ state: backlog, cycleId: 'cycle-1', version: 1 })
    const query = scope === 'team' ? { teamId: row.team.id } : { filter: { field: 'cycle', operator: 'is', values: [row.cycleId!] } }
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const select = vi.fn()
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [row], hasMore: false, total: 1 })
    const put = vi.spyOn(PagedIssueCache.prototype, 'put')
    try {
      const view = (issues: Issue[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status', ...query }}
        selectedIds={new Set([row.id])} onGroupCollapsedChange={vi.fn()} onSelectIssue={select} onOpenIssueRecord={vi.fn()}/></I18nProvider>
      const { rerender } = render(view([]))
      fireEvent.contextMenu((await screen.findByText('Backlog')).closest('header')!)
      await userEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
      await waitFor(() => expect(select).toHaveBeenCalledWith(row.id, true, false))
      const cache = put.mock.contexts[0] as PagedIssueCache
      cache.clear()
      rerender(view([]))
      expect(select).not.toHaveBeenCalledWith(row.id, false, false)
      const change = scope === 'team' ? { team: { ...row.team, id: 'other' } } : { cycleId: 'other' }
      rerender(view([{ ...row, ...change, version: 2, isSummary: true }]))
      expect(select).toHaveBeenCalledWith(row.id, false, false)
    } finally { put.mockRestore() }
  })

  it('uses the shared hidden-column controls and complete counts on paged boards', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 240 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [], hasMore: false, total: 240 })
    const show = vi.fn(), data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" hiddenGroupIds={['state-backlog']} onShowGroup={show} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const restore = await screen.findByRole('button', { name: /Backlog\s*240/ })
    await userEvent.click(restore)
    expect(show).toHaveBeenCalledWith('state-backlog')
    expect(screen.getByRole('region', { name: 'Hidden columns' })).toBeInTheDocument()
  })
  it('uses complete group counts and fetches a separate cursor page as the viewport advances', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 10000000 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => ({ items: Array.from({ length: 100 }, (_, index) => makeIssue({ id: `issue-${query?.cursor ? index + 100 : index}`, title: `Issue ${query?.cursor ? index + 100 : index}` })), hasMore: true, nextCursor: query?.cursor ? 'page-3' : 'page-2', total: -1 }))
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    const onOpen = vi.fn(), onTotal = vi.fn()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={onOpen} onTotalChange={onTotal}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Issue 0' })
    expect(screen.getByText('Backlog').closest('header')).toHaveTextContent('10000000')
    expect(onTotal).toHaveBeenCalledWith(10000000)
    await userEvent.click(screen.getByRole('button', { name: 'Next page viewport' }))
    await screen.findByRole('button', { name: 'Issue 100' })
    expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ groupValue: 'state-backlog', cursor: 'page-2', limit: 100 }), expect.any(AbortSignal), expect.any(String))
    await userEvent.click(screen.getByRole('button', { name: 'Issue 100' }))
    expect(onOpen).toHaveBeenCalledWith(expect.objectContaining({ id: 'issue-100' }), expect.arrayContaining(['issue-100', 'issue-101']), expect.objectContaining({ index: 0 }))
  })

  it('keeps the second viewport when rows leave both pages before group counts return', async () => {
    const rows = Array.from({ length: 110 }, (_, i) => makeIssue({ id: String(i), title: `Row ${i}`, state: backlog }))
    vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: backlog.id, count: rows.length }] })
      .mockImplementationOnce(() => new Promise(() => {}))
    vi.mocked(listIssueRecords).mockResolvedValueOnce({ items: rows.slice(0, 100), hasMore: true, nextCursor: 'next', total: -1 })
      .mockResolvedValueOnce({ items: rows.slice(100), hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const loaded = vi.fn()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()} onLoadedIssuesChange={loaded}/></I18nProvider>)
    await screen.findByText('Row 0')
    fireEvent.click(screen.getByText('Next page viewport'))
    await screen.findByText('Row 100')
    const list = screen.getByTestId('paged-list')
    list.scrollTop = 4400
    const detail = { workspaceKey: data.workspace.urlKey, removedIssueIds: ['0', '103'] }
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail })) })
    await waitFor(() => expect(listIssueRecordGroups).toHaveBeenCalledTimes(2))
    expect(screen.queryByText('Row 103')).toBeNull()
    expect(screen.getByText('Row 101')).toBeVisible()
    expect(screen.getByTestId('paged-list').scrollTop).toBe(4400)
    expect(loaded.mock.lastCall?.[0]).toHaveLength(108)
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('sizes the identifier column to the longest loaded identifier', async () => {
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) { return { width: (this.textContent?.length ?? 0) * 8.4 } as DOMRect })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'issue-a', identifier: 'AIDP-7', title: 'Short' }), makeIssue({ id: 'issue-b', identifier: 'AIDP-17795', title: 'Long' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Long' })
    // Each identifier measures 8.4px a character here: the column fits the widest one.
    await waitFor(() => expect(screen.getByTestId('paged-list').style.getPropertyValue('--issue-identifier-width')).toBe(`${Math.floor(10 * 8.4)}px`))
    expect(viewport.draw).toHaveBeenCalledOnce()
  })

  it('keeps the loaded extent and revalidates only the page on screen when a refresh lands', async () => {
    const issues = (from: number, suffix = '') => Array.from({ length: 100 }, (_, index) => makeIssue({ id: `issue-${from + index}`, title: `Issue ${from + index}${suffix}` }))
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 300 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => query?.cursor
      ? { items: issues(100, query.limit === 100 && vi.mocked(listIssueRecords).mock.calls.length > 2 ? ' fresh' : ''), hasMore: true, nextCursor: 'page-3', total: -1 }
      : { items: issues(0), hasMore: true, nextCursor: 'page-2', total: -1 })
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    const render_ = (revision: number) => <I18nProvider><PagedIssueList data={{ ...data, issueCollectionRevision: revision }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(render_(0))
    await screen.findByRole('button', { name: 'Issue 0' })
    await userEvent.click(screen.getByRole('button', { name: 'Next page viewport' }))
    await screen.findByRole('button', { name: 'Issue 100' })
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
    // The group count refresh must not drop the second page (a drop scrolls the list back to the top).
    rerender(render_(1))
    await screen.findByRole('button', { name: 'Issue 100 fresh' })
    expect(screen.queryByRole('button', { name: 'Issue 100' })).not.toBeInTheDocument()
    expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
    // Only the visible second page was fetched again (by its own cursor); the first page stays cached until it is reached.
    expect(listIssueRecords).toHaveBeenCalledTimes(3)
    expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ groupValue: 'state-backlog', cursor: 'page-2' }), expect.any(AbortSignal), data.workspace.urlKey)
    expect(screen.getByText('Backlog').closest('header')).toHaveTextContent('300')
  })

  it('ignores an old group response after the query changes', async () => {
    let resolveOld!: (value: { groups: { value: string; count: number }[] }) => void
    vi.mocked(listIssueRecordGroups).mockImplementationOnce(() => new Promise(resolve => { resolveOld = resolve }))
      .mockResolvedValue({ groups: [{ value: 'state-started', count: 42 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ title: 'Current query result' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    const { rerender } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', teamId: 'a' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    rerender(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', teamId: 'b' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Current query result')
    resolveOld({ groups: [{ value: 'state-backlog', count: 999 }] })
    await waitFor(() => expect(screen.queryByText('Backlog')).not.toBeInTheDocument())
    expect(screen.getByText('In progress').closest('header')).toHaveTextContent('42')
  })

  it.each(['status', 'none'])('starts the first %s page before the group count returns', async groupBy => {
    let resolveGroups!: (value: { groups: { value: string; count: number }[] }) => void
    vi.mocked(listIssueRecordGroups).mockImplementation(() => new Promise(resolve => { resolveGroups = resolve }))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ title: 'Prefetched first row' })], hasMore: false, total: -1 })
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
    await act(async () => resolveGroups({ groups: [{ value: groupBy === 'none' ? 'all' : 'state-backlog', count: 1 }] }))
    await screen.findByText('Prefetched first row')
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
  })

  it('ignores unrelated team and assignee updates without clearing cached rows', async () => {
    const issue = makeIssue({ title: 'Current assigned issue' })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [issue], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const query = { groupBy: 'status', teamId: issue.team.id, filter: { field: 'assignee', values: [issue.assignee?.id ?? ''] } }
    const { rerender } = render(<I18nProvider><PagedIssueList data={data} query={query} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Current assigned issue')
    rerender(<I18nProvider><PagedIssueList data={{ ...data, issues: [makeIssue({ id: 'unrelated', team: { ...issue.team, id: 'other-team' } }), makeIssue({ id: 'other-person', assignee: { ...data.viewer, id: 'different-person' } })] }} query={query} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(listIssueRecordGroups).toHaveBeenCalledTimes(1)
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
    expect(screen.getByText('Current assigned issue')).toBeVisible()
  })

  it('recovers busy counts and visible pages without another invalidation', async () => {
    const groups = { groups: [{ value: backlog.id, count: 1 }] }
    vi.mocked(listIssueRecordGroups).mockResolvedValueOnce(groups).mockRejectedValueOnce(new ApiError('busy', 503)).mockResolvedValue(groups)
    const page = (title: string) => ({ items: [makeIssue({ title })], hasMore: false, total: 1 })
    vi.mocked(listIssueRecords).mockResolvedValueOnce(page('Original')).mockRejectedValueOnce(new ApiError('busy', 503)).mockResolvedValue(page('Updated'))
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Original')
    vi.useFakeTimers()
    try {
      act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } })) })
      for (const delay of [80, 1000]) {
        await act(async () => { await vi.advanceTimersByTimeAsync(delay) })
        expect(screen.getByText('Original')).toBeVisible()
        expect(screen.queryByText('busy')).not.toBeInTheDocument()
      }
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
      expect(screen.getByText('Updated')).toBeVisible()
      expect(listIssueRecords).toHaveBeenCalledTimes(3)
    } finally { vi.useRealTimers() }
  })

  it('keeps existing rows during a count refresh but clears them on permission invalidation', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ title: 'Existing row' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const { rerender } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Existing row')
    vi.mocked(listIssueRecordGroups).mockImplementation(() => new Promise(() => {}))
    rerender(<I18nProvider><PagedIssueList data={{ ...data, issueCollectionRevision: 1 }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(screen.getByText('Existing row')).toBeVisible()
    await act(async () => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })))
    expect(screen.queryByText('Existing row')).not.toBeInTheDocument()
  })

  it('coalesces a burst of relevant remote deletions into one background query', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ title: 'Remaining issue' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Remaining issue')
    act(() => { for (let i = 0; i < 20; i++) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, issueId: `deleted-${i}` } })) })
    expect(screen.getByText('Remaining issue')).toBeVisible()
    await waitFor(() => expect(listIssueRecordGroups).toHaveBeenCalledTimes(2))
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('finishes the first load while realtime writes keep arriving, then reloads once to show them', async () => {
    const first = makeIssue({ id: 'issue-first', title: 'First row' })
    const signals: AbortSignal[] = []
    let resolveFirst!: (value: { items: ReturnType<typeof makeIssue>[]; hasMore: boolean; total: number }) => void
    vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: backlog.id, count: 1 }] })
      .mockResolvedValue({ groups: [{ value: backlog.id, count: 4 }] })
    vi.mocked(listIssueRecords).mockImplementationOnce((_query, signal) => { signals.push(signal!); return new Promise(resolve => { resolveFirst = resolve }) })
      .mockImplementation(async (_query, signal) => { signals.push(signal!); return { items: [first, ...[0, 1, 2].map(index => makeIssue({ id: `issue-live-${index}`, title: `Live write ${index}` }))], hasMore: false, total: -1 } })
    const data = makeBootstrap({ issues: [], favorites: [], issueCollectionPaged: true })
    const view = (issues: ReturnType<typeof makeIssue>[]) => <I18nProvider><PagedIssueList data={{ ...data, issues }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view([]))
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
    vi.useFakeTimers()
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    try {
      // Three writers' issues arrive over realtime while the slow first page is still in flight.
      for (let index = 0; index < 3; index++) {
        rerender(view(Array.from({ length: index + 1 }, (_, item) => makeIssue({ id: `issue-live-${item}`, title: `Live write ${item}` }))))
        await advance(120)
      }
      expect(signals[0].aborted).toBe(false)
      expect(listIssueRecords).toHaveBeenCalledTimes(1)
      await act(async () => resolveFirst({ items: [first], hasMore: false, total: -1 }))
      expect(screen.getByRole('button', { name: 'First row' })).toBeVisible()
      // The writes that arrived meanwhile are applied by one follow-up refresh, which keeps the loaded rows on screen.
      await advance(80)
      expect(screen.getByRole('button', { name: 'Live write 2' })).toBeVisible()
      expect(screen.getByRole('button', { name: 'First row' })).toBeVisible()
      // The first page and one in-place re-fetch of it: nothing was started over.
      expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
      expect(listIssueRecords).toHaveBeenCalledTimes(2)
    } finally { vi.useRealTimers() }
  })

  it('still abandons a first load when permissions change during it', async () => {
    const signals: AbortSignal[] = []
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockImplementationOnce((_query, signal) => { signals.push(signal!); return new Promise(() => {}) })
      .mockResolvedValue({ items: [makeIssue({ title: 'Permitted row' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await act(async () => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })))
    expect(signals[0].aborted).toBe(true)
    expect(await screen.findByText('Permitted row')).toBeVisible()
  })

  it('restarts once for a forced realtime event announced on arrival and again when it is applied', async () => {
    const signals: AbortSignal[] = []
    const pending: ((value: { items: ReturnType<typeof makeIssue>[]; hasMore: boolean; total: number }) => void)[] = []
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
    vi.mocked(listIssueRecords).mockImplementation((_query, signal) => { signals.push(signal!); return new Promise(resolve => { pending.push(resolve) }) })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const loaded = vi.fn()
    render(<I18nProvider><PagedIssueList onLoadedIssuesChange={loaded} data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const force = (eventId: string) => act(async () => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true, eventId } })))
    await force('resync_1')
    expect(signals).toHaveLength(2)
    expect(signals[0].aborted).toBe(true)
    // The same resync, now applied: the load it started already reads after it.
    await force('resync_1')
    expect(signals).toHaveLength(2)
    expect(signals[1].aborted).toBe(false)
    await act(async () => pending[1]({ items: [makeIssue({ title: 'Row after resync' })], hasMore: false, total: -1 }))
    expect(await screen.findByText('Row after resync')).toBeVisible()
    // A different forced event still drops the rows and reloads.
    loaded.mockClear()
    await force('issue_permission_2')
    expect(loaded).toHaveBeenCalledExactlyOnceWith([])
    expect(screen.queryByText('Row after resync')).not.toBeInTheDocument()
    expect(signals).toHaveLength(3)
  })
})

describe('server-backed issue list loading states', () => {
  beforeEach(() => vi.clearAllMocks())
  it('shows the loader caret immediately while the first page is empty', () => {
    vi.mocked(listIssueRecordGroups).mockImplementation(() => new Promise(() => {}))
    vi.mocked(listIssueRecords).mockImplementation(() => new Promise(() => {}))
    const { container } = render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [], issueCollectionPaged: true })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const caret = screen.getByRole('status', { name: 'Loading issues' })
    expect(caret).toHaveClass('flow-loading-caret', 'is-positioned')
    expect(caret).toHaveStyle({ animationDelay: '0ms' })
    expect(container).toHaveTextContent('')
    expect(container.querySelector('.flow-loading-frame')).toHaveAttribute('aria-busy', 'true')
  })

  it('keeps the previous result, inert, while the next query loads', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ title: 'Previous view row' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const { rerender } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', teamId: 'a' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Previous view row')
    let resolveGroups!: (value: { groups: { value: string; count: number }[] }) => void
    vi.mocked(listIssueRecordGroups).mockImplementation(() => new Promise(resolve => { resolveGroups = resolve }))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'next', title: 'Next view row' })], hasMore: false, total: -1 })
    rerender(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', teamId: 'b' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const previous = screen.getByText('Previous view row')
    expect(previous.closest('.flow-loading-content')).toHaveClass('is-loading')
    expect(previous.closest('.flow-loading-content')).toHaveAttribute('inert')
    expect(screen.getByRole('status', { name: 'Loading issues' })).toHaveClass('flow-loading-caret', 'is-positioned')
    expect(screen.getByRole('status', { name: 'Loading issues' })).not.toHaveAttribute('style')
    await act(async () => resolveGroups({ groups: [{ value: 'state-backlog', count: 1 }] }))
    await screen.findByText('Next view row')
    expect(screen.queryByText('Previous view row')).not.toBeInTheDocument()
    expect(screen.queryByRole('status', { name: 'Loading issues' })).not.toBeInTheDocument()
    expect(screen.getByText('Next view row').closest('.flow-loading-content')).not.toHaveAttribute('inert')
  })

  it('shows the list-footer caret instead of a text button for a page still loading', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 150 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => query?.cursor ? new Promise(() => {}) : ({ items: Array.from({ length: 100 }, (_, index) => makeIssue({ id: `issue-${index}`, title: `Issue ${index}` })), hasMore: true, nextCursor: 'page-2', total: -1 }))
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [], issueCollectionPaged: true })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Issue 0' })
    await userEvent.click(screen.getByRole('button', { name: 'Next page viewport' }))
    const caret = await screen.findByRole('status', { name: 'Loading issues' })
    expect(caret.parentElement).toHaveClass('flow-loading-footer')
    expect(caret).toHaveStyle({ animationDelay: '350ms' })
    expect(screen.queryByRole('button', { name: /Load issues/ })).not.toBeInTheDocument()
    expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ cursor: 'page-2' }), expect.any(AbortSignal), expect.any(String))
  })

  it('shows another viewer none of the rows cached for the previous one, and none after logout', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'private', title: 'Viewer A private row' })], hasMore: false, total: -1 })
    const viewerA = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const viewerB = { ...viewerA, viewer: { ...viewerA.viewer, id: 'viewer-b' } }
    const view = (data: typeof viewerA) => <I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const first = render(view(viewerA))
    await screen.findByText('Viewer A private row')
    first.unmount()
    // The same viewer coming back sees the warm rows at once.
    const again = render(view(viewerA))
    expect(screen.getByText('Viewer A private row')).toBeInTheDocument()
    again.unmount()
    // Another viewer in the same tab starts empty and loads its own rows.
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'shared', title: 'Viewer B row' })], hasMore: false, total: -1 })
    const second = render(view(viewerB))
    expect(screen.queryByText('Viewer A private row')).not.toBeInTheDocument()
    await screen.findByText('Viewer B row')
    second.unmount()
    // Logout clears the cache: the viewer who comes back has to ask the server again.
    clearNavigationCache()
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'fresh', title: 'Fresh row' })], hasMore: false, total: -1 })
    render(view(viewerA))
    expect(screen.queryByText('Viewer A private row')).not.toBeInTheDocument()
    await screen.findByText('Fresh row')
  })

  it('drops cached lists nobody is showing when permissions force an invalidation', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'lost', title: 'Row the viewer may lose' })], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const first = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByText('Row the viewer may lose')
    first.unmount()
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [], hasMore: false, total: -1 })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [] })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(screen.queryByText('Row the viewer may lose')).not.toBeInTheDocument()
  })
})

describe('nested sub-issues in server-backed lists', () => {
  beforeEach(() => vi.clearAllMocks())
  const hierarchy = () => [
    makeIssue({ id: 'child-a', title: 'Child A', parentId: 'parent' }),
    makeIssue({ id: 'other', title: 'Other' }),
    makeIssue({ id: 'parent', title: 'Parent' }),
    makeIssue({ id: 'child-b', title: 'Child B', parentId: 'parent' }),
    makeIssue({ id: 'grandchild', title: 'Grandchild', parentId: 'child-b' }),
  ]
  const rows = () => screen.getAllByRole('button').filter(button => button.hasAttribute('data-depth')).map(button => `${button.textContent}:${button.getAttribute('data-depth')}`)
  const groupHeader = (name: string) => screen.getByText(name).closest('header')

  it('asks the server for nested groups and shows each sub-issue under its parent, whatever its own status', async () => {
    // The server leaves Child A (In progress) out of its own group and returns it with its parent's page.
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 5 }, { value: 'state-started', count: 1 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => {
      const items = query?.filter?.field === 'id' ? [makeIssue({ id: 'filtered-out', title: 'Parent outside the filter' })]
        : query?.groupValue === 'state-started' ? [makeIssue({ id: 'orphan', title: 'Orphan', parentId: 'filtered-out' })]
        : [makeIssue({ id: 'other', title: 'Other', state: backlog }), makeIssue({ id: 'parent', title: 'Parent', state: backlog })]
      const descendants = query?.groupValue === 'state-backlog' ? [hierarchy()[0], hierarchy()[3], hierarchy()[4]] : undefined
      return { items, descendants, hasMore: false, total: -1 }
    })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} groupOrder="asc" nestedSubIssues onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Grandchild' })
    expect(listIssueRecordGroups).toHaveBeenCalledWith(expect.objectContaining({ nested: true }), expect.any(AbortSignal), data.workspace.urlKey)
    expect(listIssueRecords).toHaveBeenCalledWith(expect.objectContaining({ nested: true, groupValue: 'state-backlog' }), expect.any(AbortSignal), data.workspace.urlKey)
    expect(await screen.findByRole('button', { name: 'Orphan' })).toHaveAttribute('data-parent', 'Parent outside the filter')
    // A sub-issue whose parent is not in the list stays a top-level row of its own group.
    expect(rows()).toEqual(['Other:0', 'Parent:0', 'Child A:1', 'Child B:1', 'Grandchild:2', 'Orphan:0'])
    // Group headers count the nested rows under their parent's group, like the full list.
    expect(groupHeader('Backlog')).toHaveTextContent('5')
    expect(groupHeader('In progress')).toHaveTextContent('1')
    // Parent progress remains available alongside the nested hierarchy.
    expect(screen.getByRole('button', { name: 'Parent' })).toHaveAttribute('data-progress', 'true')
  })

  it('shows a parent on a later page with its sub-issues, even one that sorts first in another status', async () => {
    const fillers = Array.from({ length: 100 }, (_, index) => makeIssue({ id: `filler-${index}`, title: `Filler ${index}`, state: backlog }))
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 103 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => query?.cursor
      ? { items: [makeIssue({ id: 'late-parent', title: 'Late parent', state: backlog })], descendants: [makeIssue({ id: 'late-child', title: 'Late child', parentId: 'late-parent', state: started }), makeIssue({ id: 'late-grandchild', title: 'Late grandchild', parentId: 'late-child', state: completed })], hasMore: false, total: -1 }
      : { items: fillers, hasMore: true, nextCursor: 'page-2', total: -1 })
    const onOpen = vi.fn()
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [], issueCollectionPaged: true })} query={{ groupBy: 'status' }} nestedSubIssues onOpenIssueRecord={onOpen}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Filler 0' })
    await userEvent.click(screen.getByRole('button', { name: 'Next page viewport' }))
    await screen.findByRole('button', { name: 'Late grandchild' })
    expect(listIssueRecords).toHaveBeenLastCalledWith(expect.objectContaining({ nested: true, cursor: 'page-2' }), expect.any(AbortSignal), expect.any(String))
    expect(rows()).toEqual(['Late parent:0', 'Late child:1', 'Late grandchild:2'])
    // Opening a nested row keeps the list order for previous / next.
    await userEvent.click(screen.getByRole('button', { name: 'Late child' }))
    expect(onOpen).toHaveBeenCalledWith(expect.objectContaining({ id: 'late-child' }), expect.arrayContaining(['late-parent', 'late-child', 'late-grandchild']), expect.objectContaining({ index: 1 }))
  })

  it('re-queries when a loaded sub-issue moves to another parent', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 2 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ id: 'parent', title: 'Parent', state: backlog })], descendants: [hierarchy()[0]], hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const { rerender } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} nestedSubIssues onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Child A' })
    rerender(<I18nProvider><PagedIssueList data={{ ...data, issues: [{ ...hierarchy()[0], parentId: 'another-parent' }] }} query={{ groupBy: 'status' }} nestedSubIssues onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await waitFor(() => expect(listIssueRecordGroups).toHaveBeenCalledTimes(2))
  })

  it('keeps the server order and no guides when nesting is off, and the board never nests', async () => {
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'state-backlog', count: 5 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: hierarchy(), hasMore: false, total: -1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
    const { unmount } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Grandchild' })
    expect(rows()).toEqual(['Child A:0', 'Other:0', 'Parent:0', 'Child B:0', 'Grandchild:0'])
    expect(screen.getByRole('button', { name: 'Parent' })).toHaveAttribute('data-progress', 'true')
    expect(vi.mocked(listIssueRecords).mock.calls.every(([query]) => !query?.nested)).toBe(true)
    unmount()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" nestedSubIssues onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await waitFor(() => expect(listIssueRecordGroups).toHaveBeenCalledTimes(2))
    expect(vi.mocked(listIssueRecordGroups).mock.calls.every(([query]) => !query?.nested)).toBe(true)
  })

  it('uses authorized issue status metadata instead of raw state IDs on list and board layouts', async () => {
    const missingId = 'workflow-state-without-catalog-entry'
    const missingState = { id: missingId, name: 'Ready for review', type: 'started' as const, color: '#f2c94c', position: 4 }
    const sharedIssue = makeIssue({ id: 'issue-shared', title: 'Shared review issue', state: missingState })
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: missingId, count: 1 }] })
    vi.mocked(listIssueRecords).mockResolvedValue({ items: [sharedIssue], hasMore: false, total: 1 })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, states: [backlog, completed] })
    const onCollapse = vi.fn()
    const { unmount } = render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onGroupCollapsedChange={onCollapse} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    expect(await screen.findByRole('button', { name: 'Shared review issue' })).toBeInTheDocument()
    const listHeader = screen.getByText('Ready for review').closest('header')!
    expect(listHeader).toHaveTextContent('1')
    expect(screen.queryByText(missingId)).not.toBeInTheDocument()
    // Collapse state preserves the original group key.
    await userEvent.click(listHeader.querySelector('button[aria-label="Collapse group"]')!)
    expect(onCollapse).toHaveBeenCalledWith(missingId, true)
    unmount()
    clearPagedIssueListCache()
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const boardTitle = await screen.findByText('Ready for review')
    expect(boardTitle.closest('header')).toHaveTextContent('1')
    expect(screen.queryByText(missingId)).not.toBeInTheDocument()
  })

  it('uses a neutral localized label for an uncataloged workflow state until its page loads', async () => {
    const missingId = 'workflow-state-without-catalog-entry'
    vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }, { value: missingId, count: 2 }] })
    vi.mocked(listIssueRecords).mockImplementation(async query => {
      if (query?.groupValue === missingId) return new Promise(() => undefined)
      return { items: [makeIssue({ id: 'issue-backlog', title: 'Backlog item', state: backlog })], hasMore: false, total: 1 }
    })
    const data = makeBootstrap({ issues: [], issueCollectionPaged: true, states: [backlog] })
    render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await screen.findByRole('button', { name: 'Backlog item' })
    expect(screen.queryByText(missingId)).not.toBeInTheDocument()
    expect(screen.getByText('Status').closest('header')).toHaveTextContent('2')
  })

  describe.each(['list', 'board'] as const)('%s groups with incomplete catalogs', layout => {
    const sharedLabel = { ...label, id: 'label_shared', name: 'Shared label' }
    const sharedIssue = makeIssue({
      team: { ...makeIssue().team, id: 'team_shared', name: 'Shared team' },
      project: { id: 'project_shared', name: 'Shared project', color: '#5e6ad2' },
      assignee: { ...viewer, id: 'usr_assignee', displayName: 'Shared assignee' },
      creator: { ...teammate, id: 'usr_creator', displayName: 'Shared creator' },
      labels: [sharedLabel], cycleId: 'cycle_shared', projectMilestoneId: 'milestone_shared',
    })

    it.each([
      ['team', 'team_shared', 'Shared team'],
      ['project', 'project_shared', 'Shared project'],
      ['assignee', 'usr_assignee', 'Shared assignee'],
      ['creator', 'usr_creator', 'Shared creator'],
      ['label', sharedLabel.id, sharedLabel.name],
      ['labels', sharedLabel.id, sharedLabel.name],
      ['labelGroup', sharedLabel.id, sharedLabel.name],
      ['cycle', 'cycle_shared', 'Cycle'],
      ['milestone', 'milestone_shared', 'Milestone'],
      ['customer', 'customer_shared', 'Customer'],
    ])('names a %s group without its catalog entry', async (groupBy, value, name) => {
      vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value, count: 1 }] })
      vi.mocked(listIssueRecords).mockResolvedValue({ items: [sharedIssue], hasMore: false, total: 1 })
      const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teams: [], projects: [], users: [viewer], labels: [], customers: [] })
      const collapse = vi.fn(), create = vi.fn()
      const query = { groupBy, labelGroupId: groupBy === 'labelGroup' ? sharedLabel.groupId : undefined }
      render(<I18nProvider><PagedIssueList data={data} query={query} layout={layout} onGroupCollapsedChange={collapse} onCreateIssue={create} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
      const title = await screen.findByText(name)
      const header = title.closest('header')!
      expect(header).toHaveTextContent('1')
      expect(screen.queryByText(value)).not.toBeInTheDocument()
      expect(listIssueRecords).toHaveBeenCalledWith(expect.objectContaining({ groupBy, groupValue: value }), expect.any(AbortSignal), data.workspace.urlKey)
      if (layout === 'list') {
        fireEvent.click(within(header).getByRole('button', { name: 'Collapse group' }))
        expect(collapse).toHaveBeenCalledWith(pagedGroupId(groupBy, value), true)
      } else {
        expect(screen.getByRole('listitem', { name })).toContainElement(title)
        fireEvent.click(within(header).getByRole('button', { name: 'Add new issue' }))
        expect(create).toHaveBeenCalledWith(expect.objectContaining({ id: pagedGroupId(groupBy, value), totalCount: 1 }))
      }
    })

    it('looks for matching labels in other loaded pages and localizes the fallback for a pending page', async () => {
      const missingId = 'label_not_loaded'
      vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: label.id, count: 1 }, { value: sharedLabel.id, count: 3 }, { value: missingId, count: 2 }] })
      vi.mocked(listIssueRecords).mockImplementation(async query => {
        if (query?.groupValue !== label.id) return new Promise(() => undefined)
        return { items: [{ ...sharedIssue, labels: [{ ...label, name: 'Older label name' }, sharedLabel] }], hasMore: false, total: 1 }
      })
      const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
      localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
      try {
        render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'labels' }} layout={layout} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
        const catalogHeader = (await screen.findByText(label.name)).closest('header')!
        expect(within(catalogHeader).getByText('Type')).toBeInTheDocument()
        expect(screen.getByText(sharedLabel.name).closest('header')).toHaveTextContent('3')
        expect(screen.getByText(translateToChinese('Label')).closest('header')).toHaveTextContent('2')
        expect(screen.queryByText(missingId)).not.toBeInTheDocument()
      } finally {
        localStorage.removeItem(LOCALE_STORAGE_KEY)
      }
    })
  })
})

describe('nestedIssuePage', () => {
  it('puts every descendant right after its parent, in the page order, once', () => {
    const page = nestedIssuePage({ items: [makeIssue({ id: 'a' }), makeIssue({ id: 'b' })], descendants: [makeIssue({ id: 'b2', parentId: 'b' }), makeIssue({ id: 'a1', parentId: 'a' }), makeIssue({ id: 'b1', parentId: 'b' }), makeIssue({ id: 'b21', parentId: 'b2' }), makeIssue({ id: 'a1', parentId: 'a' })], hasMore: false })
    expect(page.items.map(issue => issue.id)).toEqual(['a', 'a1', 'b', 'b2', 'b21', 'b1'])
    expect(nestedPageLines(page.items).get('b21')).toEqual([false, true])
    expect(nestedPageLines(page.items).get('b1')).toEqual([true])
    const cache = new PagedIssueCache()
    cache.put('g', 0, page)
    expect(cache.start('g', 1)).toBe(6)
  })
})

it.each(['automatic', 'manual', 'hidden', 'first page'])('reports the third list failure and recovers once (%s)', async mode => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  const groups = { groups: [{ value: backlog.id, count: 1 }] }
  const page = { items: [makeIssue({ title: 'Recovered row' })], hasMore: false, total: 1 }
  const counts = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue(groups)
  const rows = vi.mocked(listIssueRecords).mockReset().mockResolvedValue(page)
  const read = mode === 'first page' ? rows : counts
  read.mockRejectedValue(new ApiError('busy', 503))
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await advance(2249)
    expect(read).toHaveBeenCalledTimes(2)
    expect(screen.queryByText('Could not load issues')).toBeNull()
    if (mode === 'hidden') {
      const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
      await advance(60_000)
      expect(read).toHaveBeenCalledTimes(2)
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
    }
    await advance(mode === 'hidden' ? 1000 : 1)
    expect(read).toHaveBeenCalledTimes(3)
    expect(screen.getByText('Could not load issues')).toBeVisible()
    const retry = screen.getByRole('button', { name: 'Try again' })
    counts.mockResolvedValue(groups)
    rows.mockResolvedValue(page)
    if (mode === 'manual') fireEvent.click(retry)
    await advance(mode === 'manual' ? 0 : 30_000)
    expect(screen.getByText('Recovered row')).toBeVisible()
    expect(screen.queryByText('Could not load issues')).toBeNull()
    await advance(60_000)
    expect(read).toHaveBeenCalledTimes(4)
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it.each(['counts', 'page'])('clears rows when a busy %s refresh ends in a refusal', async stage => {
  const counts = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  const rows = vi.mocked(listIssueRecords).mockReset().mockResolvedValue({ items: [makeIssue({ title: 'Original row' })], hasMore: false, total: 1 })
  const read = stage === 'counts' ? counts : rows
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
  render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
  await screen.findByText('Original row')
  vi.useFakeTimers()
  try {
    read.mockRejectedValue(new ApiError('busy', 503))
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } })) })
    await act(async () => { await vi.advanceTimersByTimeAsync(80) })
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
    expect(read).toHaveBeenCalledTimes(2)
    expect(screen.getByText('Original row')).toBeVisible()
    expect(screen.queryByRole('alert')).toBeNull()
    read.mockRejectedValue(new ApiError('refused', 403))
    visibility.mockReturnValue('visible')
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
    expect(screen.queryByText('Original row')).toBeNull()
    expect(read).toHaveBeenCalledTimes(3)
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it('pauses a stale page with Retry-After while hidden', async () => {
  const api = await vi.importActual<typeof import('@/lib/api')>('@/lib/api')
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
  vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  vi.mocked(listIssueRecords).mockReset().mockResolvedValueOnce({ items: [makeIssue({ title: 'Existing row' })], hasMore: false, total: 1 }).mockImplementation(api.listIssueRecords)
  render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
  await screen.findByText('Existing row')
  const read = vi.fn(async () => Response.json({ error: 'busy' }, { status: 503, headers: { 'Retry-After': '1' } }))
  vi.stubGlobal('fetch', read)
  vi.useFakeTimers()
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } })) })
    await advance(80)
    expect(read).toHaveBeenCalledTimes(1)
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    await advance(60_000)
    expect(read).toHaveBeenCalledTimes(1)
    visibility.mockReturnValue('visible')
    vi.spyOn(Math, 'random').mockReturnValue(0.5)
    document.dispatchEvent(new Event('visibilitychange'))
    await advance(1000)
    expect(read).toHaveBeenCalledTimes(2)
  } finally { vi.restoreAllMocks(); vi.unstubAllGlobals(); vi.useRealTimers() }
})

it('stops retrying busy groups when the separate total is refused', async () => {
  const busy = new ApiError('busy', 503)
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockRejectedValueOnce(busy).mockRejectedValueOnce(busy)
    .mockImplementation(async query => { throw query?.groupBy === 'none' ? new ApiError('refused', 403) : busy })
  vi.useFakeTimers()
  try {
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'labels' }} onOpenIssueRecord={vi.fn()} onTotalChange={vi.fn()}/></I18nProvider>)
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
    expect(read).toHaveBeenCalledTimes(4)
    expect(screen.getByText('Could not load issues')).toBeVisible()
  } finally { vi.useRealTimers() }
})

it('clears the previous viewer immediately when the new list is busy', async () => {
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  vi.mocked(listIssueRecords).mockReset().mockResolvedValue({ items: [makeIssue({ title: 'Old viewer row' })], hasMore: false, total: 1 })
  const data = makeBootstrap({ issues: [] })
  const list = (id: string) => <I18nProvider><PagedIssueList data={{ ...data, viewer: { ...data.viewer, id } }} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
  const { rerender } = render(list('one'))
  await screen.findByText('Old viewer row')
  read.mockRejectedValue(new ApiError('busy', 503))
  rerender(list('two'))
  expect(screen.queryByText('Old viewer row')).toBeNull()
})

it('retries a failed first page alongside busy counts without replaying the failure', async () => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  const busy = new ApiError('busy', 503)
  const counts = vi.mocked(listIssueRecordGroups).mockReset().mockRejectedValueOnce(busy).mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  const rows = vi.mocked(listIssueRecords).mockReset().mockRejectedValueOnce(busy).mockResolvedValue({ items: [makeIssue({ title: 'Second attempt' })], hasMore: false, total: 1 })
  try {
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await act(async () => { await vi.advanceTimersByTimeAsync(750) })
    expect(counts).toHaveBeenCalledTimes(2)
    expect(rows).toHaveBeenCalledTimes(2)
    expect(screen.getByText('Second attempt')).toBeVisible()
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it('keeps a completed first page while its parent read retries', async () => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  let attempts = 0
  const rows = vi.mocked(listIssueRecords).mockReset().mockImplementation(async query => {
    if (query?.archived !== 'all') return { items: [makeIssue({ title: 'Child row', parentId: 'parent' })], hasMore: false, total: 1 }
    if (++attempts === 1) throw new ApiError('busy', 503)
    return { items: [makeIssue({ id: 'parent' })], hasMore: false, total: 1 }
  })
  try {
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await act(async () => { await vi.advanceTimersByTimeAsync(750) })
    expect(screen.getByText('Child row')).toBeVisible()
    expect(attempts).toBe(2)
    expect(rows).toHaveBeenCalledTimes(3)
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it.each(['none', 'counts', 'rows'])('loads counts and rows while hidden and waits only on failure (busy %s)', async busy => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const counts = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: backlog.id, count: 1 }] })
  const rows = vi.mocked(listIssueRecords).mockReset().mockResolvedValue({ items: [makeIssue({ title: 'Background issue' })], hasMore: false, total: 1 })
  if (busy !== 'none') (busy === 'counts' ? counts : rows).mockRejectedValueOnce(new ApiError('busy', 503))
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await advance(60_000)
    expect(counts).toHaveBeenCalledOnce()
    expect(rows).toHaveBeenCalledOnce()
    if (busy !== 'none') {
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(2000)
      expect(counts).toHaveBeenCalledTimes(busy === 'counts' ? 2 : 1)
      expect(rows).toHaveBeenCalledTimes(busy === 'rows' ? 2 : 1)
    }
    expect(screen.getByText('Background issue')).toBeVisible()
  } finally { visibility.mockRestore(); vi.useRealTimers() }
})

it('translates shared issue errors directly, including the session refusal', async () => {
  localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
  document.body.setAttribute('data-i18n-ignore', '')
  try {
    vi.mocked(listIssueRecordGroups).mockRejectedValueOnce(new ApiError('Unauthorized', 401))
    render(<I18nProvider><PagedIssueList data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    const alert = await screen.findByRole('alert')
    expect(alert).toHaveTextContent('无法加载事项')
    expect(alert).toHaveTextContent('未授权')
    expect(within(alert).getByRole('button', { name: '重试' })).toBeVisible()
  } finally {
    document.body.removeAttribute('data-i18n-ignore')
    localStorage.removeItem(LOCALE_STORAGE_KEY)
  }
})

it.each(['next page', 'other group', 'board', 'session end'])('recovers a missing issue page in place (%s)', async mode => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const next = mode === 'next page'
  const first = Array.from({ length: next ? 100 : 1 }, (_, index) => makeIssue({ id: String(index), title: 'Original ' + index }))
  const groups = next ? [{ value: backlog.id, count: 101 }] : [{ value: backlog.id, count: 1 }, { value: started.id, count: 1 }]
  vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups })
  const rows = vi.mocked(listIssueRecords).mockReset()
    .mockResolvedValueOnce({ items: first, hasMore: next, nextCursor: next ? 'second' : undefined, total: -1 })
    .mockRejectedValue(new ApiError('busy', 503))
  try {
    render(<I18nProvider><PagedIssueList layout={mode === 'board' ? 'board' : 'list'} data={makeBootstrap({ issues: [] })} query={{ groupBy: 'status' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
    await advance(0)
    expect(screen.getByText('Original 0')).toBeVisible()
    if (next) fireEvent.click(screen.getByText('Next page viewport'))
    await advance(0)
    expect(rows).toHaveBeenCalledTimes(2)
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    await advance(60_000)
    expect(rows).toHaveBeenCalledTimes(2)
    if (mode === 'session end') cancelPendingReads()
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    if (mode === 'session end') {
      await advance(60_000)
      expect(rows.mock.calls[1][1]?.aborted).toBe(true)
      expect(rows).toHaveBeenCalledTimes(2)
      expect(screen.queryByRole('alert')).toBeNull()
      return
    }
    await advance(2499)
    expect(rows).toHaveBeenCalledTimes(3)
    expect(screen.queryByRole('alert')).toBeNull()
    await advance(1)
    expect(screen.getByRole('alert')).toHaveTextContent('Could not load issues')
    expect(screen.queryByRole('status', { name: 'Loading issues' })).toBeNull()
    rows.mockResolvedValue({ items: [makeIssue({ id: 'new', title: 'Recovered issue' })], hasMore: false, total: -1 })
    if (next) fireEvent.click(screen.getByRole('button', { name: 'Try again' }))
    await advance(next ? 0 : 30_000)
    expect(screen.getByText('Recovered issue')).toBeVisible()
    expect(screen.queryByRole('alert')).toBeNull()
    if (!next) expect(screen.getByText('Original 0')).toBeVisible()
    await advance(60_000)
    expect(rows).toHaveBeenCalledTimes(5)
    expect(rows.mock.calls.slice(1).every(([query]) => next ? query?.cursor === 'second' : query?.groupValue === started.id)).toBe(true)
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it('resolves milestone headings without flattening the catalog per group', async () => {
  const groups = ['one', 'two', 'missing'].map(value => ({ value, count: 1 }))
  const milestones = ['one', 'two', 'one'].map((id, index) => ({ id, projectId: project.id, name: 'Stage ' + index, description: '', createdAt: '', updatedAt: '' }))
  const data = makeBootstrap({ projects: [{ ...project, milestones }] })
  const scans = vi.spyOn(data.projects, 'flatMap')
  vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups })
  vi.mocked(listIssueRecords).mockResolvedValue({ items: [], hasMore: false, total: 1 })
  render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'milestone' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
  expect(await screen.findByText('Stage 0')).toBeVisible()
  expect(screen.getByText('Stage 1')).toBeVisible()
  expect(screen.queryByText('Stage 2')).toBeNull()
  expect(screen.getByText('Milestone')).toBeVisible()
  expect(scans).not.toHaveBeenCalled()
})

describe('manual order across page boundaries', () => {
  let testSignal: AbortSignal
  let pendingAct: Promise<void> | undefined
  beforeEach(({ signal }) => {
    testSignal = signal
    vi.clearAllMocks()
    vi.useFakeTimers()
  })
  afterEach(async () => {
    try { await pendingAct } finally {
      viewport.realRows = false
      viewport.cards = 10
      vi.useRealTimers()
    }
  })
  // A timeout aborts the test while React may still be flushing a timer. Share
  // one promise with teardown and stop before the next edit or timer step.
  async function flush(step: () => Promise<void>) {
    pendingAct = Promise.resolve(act(step))
    try { await pendingAct } finally { pendingAct = undefined }
    testSignal.throwIfAborted()
  }
  const advance = (ms = 0) => flush(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const cursors = () => vi.mocked(listIssueRecords).mock.calls.map(([query]) => query?.cursor)
  function mount(layout: 'list' | 'board', count = 101, nested = false, selectedIds?: Set<string>, onTotalChange?: (count: number) => void) {
    const rows = Array.from({ length: count }, (_, i) => makeIssue({ id: String(i), title: 'Row ' + i, state: backlog, version: 1, sortOrder: i }))
    const server = { rows, count }
    vi.mocked(listIssueRecordGroups).mockImplementation(async () => ({ groups: [{ value: backlog.id, count: server.count }] }))
    vi.mocked(listIssueRecords).mockImplementation(async query => {
      const after = server.rows.filter(row => query?.cursor === undefined || row.sortOrder > Number(query.cursor))
      return { items: after.slice(0, 100), total: -1, hasMore: after.length > 100, nextCursor: after.length > 100 ? String(after[99].sortOrder) : undefined }
    })
    let data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: {} })
    const prune = vi.fn()
    const menu = viewport.realRows ? { onContextAction: vi.fn(), displayProperties: new Set(['id'] as const) } : {}
    const view = () => <I18nProvider><PagedIssueList data={data} layout={layout} nestedSubIssues={nested}
      {...menu} selectedIds={selectedIds} onSelectIssue={vi.fn()} onPruneIssue={prune} onTotalChange={onTotalChange}
      query={{ groupBy: 'status', sort: 'sortOrder', direction: 'asc' }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view())
    const next = () => fireEvent.click(screen.getByText(layout === 'list' ? 'Next page viewport' : 'Next card viewport'))
    const revise = (local = false) => {
      data = { ...data, issueCollectionRevision: (data.issueCollectionRevision ?? 0) + 1,
        issues: local ? data.issues.filter(row => row.id !== '100') : data.issues }
      rerender(view())
    }
    const edit = (issue: Issue, actorId = teammate.id, batch = false) => {
      const event = { id: String(issue.version), actorId, aggregateId: issue.id, createdAt: issue.updatedAt }
      const patch = applyRealtimePatch(data, batch
        ? { ...event, type: 'issue.batch_updated', payload: { issueIds: [issue.id], issues: [issue] } }
        : { ...event, type: 'issue.updated', payload: { issue } })
      if (!patch.handled) throw Error('Expected an issue patch')
      data = patch.data
      rerender(view())
    }
    const move = (order = -1) => {
      const rows = server.rows
      const moved = { ...rows[100], version: 2, sortOrder: order }
      server.rows = [moved, ...rows.slice(0, 100), ...rows.slice(101)]
      edit(moved)
    }
    return { server, edit, move, next, prune, revise }
  }

  const announce = (id: string, removal = false) => act(() => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: {
      workspaceKey: 'workspace', issueIds: [id], removedIssueIds: removal ? [id] : undefined,
    } }))
  })
  // Flush React at each timer boundary, including the start and end of each read.
  const tick = async (ms: number) => {
    const end = Date.now() + ms
    setTimeout(() => {}, ms)
    while (Date.now() < end) await flush(async () => { await vi.advanceTimersToNextTimerAsync() })
  }

  describe.each(['list', 'board'] as const)('%s group totals', layout => {
    function mountForChanges(onTotalChange?: (count: number) => void) {
      // Only the first card stays under observation across the 600 changes.
      viewport.cards = 1
      return mount(layout, 4700, false, undefined, onTotalChange)
    }

    it.each([1, 10, 40].flatMap(page => ['edit', 'removal', 'revision', 'removal with revision'].map(mode => ({ page, mode }))))(
      'bounds reads on page $page for 600 foreign changes ($mode)', async ({ page, mode }) => {
        const total = vi.fn()
        const { next, server, revise } = mountForChanges(total)
        await advance()
        for (let i = 1; i < page; i++) { next(); await advance() }
        const first = 'Row ' + (page - 1) * 100
        expect(screen.getByText(first)).toBeVisible()
        const start = Date.now(), times: number[] = []
        const reads = vi.mocked(listIssueRecordGroups).mockClear().mockImplementation(async () => {
          times.push(Date.now() - start)
          const count = server.count
          await new Promise(resolve => setTimeout(resolve, 500))
          return { groups: [{ value: backlog.id, count }] }
        })
        for (let i = 0; i < 600; i++) {
          if (i) await tick(350)
          server.count--
          if (mode !== 'revision') announce(String(server.count), mode.startsWith('removal'))
          if (mode.endsWith('revision')) revise()
        }
        const during = reads.mock.calls.length
        await tick(10000)
        expect(times[0]).toBe(80)
        expect(reads.mock.calls.length).toBeLessThanOrEqual(90)
        expect(reads).toHaveBeenCalledTimes(during + 1)
        expect(times.at(-1)! - 599 * 350).toBeLessThanOrEqual(5080)
        expect(total.mock.calls.filter(([count]) => count === 4100)).toHaveLength(1)
        expect(total).toHaveBeenLastCalledWith(4100)
        expect(screen.getByText(first)).toBeVisible()
      }, 60_000)

    it.each([1, 10, 40].flatMap(page => [false, true].map(batch => ({ page, batch }))))(
      'shares reads on page $page for 600 confirmed changes (batch $batch)', async ({ page, batch }) => {
        const { next, server, edit } = mountForChanges()
        await advance()
        for (let i = 1; i < page; i++) { next(); await advance() }
        await tick(6000)
        expect(listIssueRecordGroups).toHaveBeenCalledTimes(1)
        expect(listIssueRecords).toHaveBeenCalledTimes(page)
        const index = (page - 1) * 100
        expect(screen.getByText('Row ' + index)).toBeVisible()
        const read = vi.mocked(listIssueRecords).getMockImplementation()!
        const pages = vi.mocked(listIssueRecords).mockClear().mockImplementation(async (...args) => {
          const result = read(...args)
          await new Promise(resolve => setTimeout(resolve, 500))
          return result
        })
        const groups = vi.mocked(listIssueRecordGroups).mockClear().mockImplementation(async () => {
          await new Promise(resolve => setTimeout(resolve, 500))
          return { groups: [{ value: backlog.id, count: server.count }] }
        })
        for (let i = 0; i < 600; i++) {
          if (i) await tick(350)
          const issue = { ...server.rows[index], sortOrder: index + (i + 1) / 1000, version: i + 2 }
          server.rows[index] = issue
          edit(issue, teammate.id, batch)
        }
        const during = groups.mock.calls.length
        await tick(10000)
        expect(groups.mock.calls.length).toBeLessThanOrEqual(43)
        expect(groups).toHaveBeenCalledTimes(during + 1)
        expect(pages).toHaveBeenCalledTimes(groups.mock.calls.length)
        expect(screen.getByText('Row ' + index)).toBeVisible()
      }, 60_000)

    it('shares one read for an edit and its revision, then recovers after two failures', async () => {
      const total = vi.fn()
      const { revise, server } = mount(layout, 101, false, undefined, total)
      await advance()
      const reads = vi.mocked(listIssueRecordGroups).mockClear()
      announce('other')
      revise()
      await tick(80)
      expect(reads).toHaveBeenCalledTimes(1)
      await tick(5000)
      expect(reads).toHaveBeenCalledTimes(1)
      for (let i = 0; i < 2; i++) {
        reads.mockRejectedValueOnce(new ApiError('Unavailable', 500))
        announce('other')
        await tick(3500)
        expect(reads).toHaveBeenCalledTimes(i + 2)
      }
      server.count = 99
      announce('100', true)
      await tick(80)
      expect(total).toHaveBeenLastCalledWith(99)
    })

    it.each(['edit', 'batch', 'deletion'])('keeps a local %s immediate during a burst', async kind => {
      const { server, edit, revise } = mount(layout)
      await advance()
      const reads = vi.mocked(listIssueRecordGroups).mockClear()
      announce('first')
      await tick(350)
      announce('second', true)
      await tick(350)
      expect(reads).toHaveBeenCalledTimes(1)
      if (kind !== 'deletion') edit({ ...server.rows[0], sortOrder: -1, version: 2 }, viewer.id, kind === 'batch')
      else revise(true)
      await tick(80)
      expect(reads).toHaveBeenCalledTimes(2)
      await tick(6000)
      expect(reads).toHaveBeenCalledTimes(2)
    })

    it('refills the first gap promptly and shares later refills during a burst', async () => {
      const { server } = mount(layout, 200)
      await advance()
      const reads = vi.mocked(listIssueRecordGroups).mockClear()
      announce('other')
      await tick(350)
      for (let i = 0; i < 6; i++) {
        server.count--
        announce(server.rows.shift()!.id, true)
        expect(screen.queryByText('Row ' + i)).toBeNull()
        await tick(350)
        expect(reads).toHaveBeenCalledTimes(2)
      }
      await tick(6000)
      expect(reads).toHaveBeenCalledTimes(3)
      expect(screen.getByText('Row 6')).toBeVisible()
    })

    it('shares the pending read with an incomplete edit of a selected row', async () => {
      const { server, edit } = mount(layout, 101, false, new Set(['0']))
      await advance()
      const reads = vi.mocked(listIssueRecordGroups).mockClear()
      announce('other')
      await tick(350)
      edit({ ...server.rows[0], isSummary: true, version: 2 })
      await tick(350)
      expect(reads).toHaveBeenCalledTimes(1)
      await tick(6000)
      expect(reads).toHaveBeenCalledTimes(2)
    })

    it('ignores a late group reply and retires queued changes after a forced reload', async () => {
      const total = vi.fn()
      const { server } = mount(layout, 101, false, undefined, total)
      await advance()
      let finish!: () => void
      const reads = vi.mocked(listIssueRecordGroups).mockClear().mockImplementationOnce(() =>
        new Promise(resolve => { finish = () => resolve({ groups: [{ value: backlog.id, count: 100 }] }) }))
      announce('100', true)
      await tick(350)
      announce('99', true)
      server.count = 99
      await flush(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } })) })
      expect(total).toHaveBeenLastCalledWith(99)
      await flush(async () => finish())
      await tick(6000)
      expect(total).toHaveBeenLastCalledWith(99)
      expect(reads).toHaveBeenCalledTimes(2)
    })
  })

  it.each(['list', 'board'] as const)('keeps the last %s viewport after a remote move', async layout => {
    const { next, move } = mount(layout)
    await advance()
    expect(screen.getByText('Row 0')).toBeVisible()
    next()
    await advance()
    const scroller = layout === 'list' ? screen.getByTestId('paged-list') : screen.getByText('Row 100').closest('[data-virtualized]')!
    scroller.scrollTop = 4400
    expect(screen.getByText('Row 100')).toBeVisible()
    move()
    await advance(7000)
    expect(listIssueRecordGroups).toHaveBeenCalledTimes(2)
    expect.soft(cursors()).toEqual([undefined, '99', '99', undefined, '98'])
    expect(screen.queryByText('Row 99')).toBeInTheDocument()
    expect(scroller).toBeInTheDocument()
    expect(scroller.scrollTop).toBe(4400)
    for (const order of [-2, -3]) {
      const before = cursors().length
      move(order)
      await advance(7000)
      expect.soft(screen.queryByText('Row ' + (100 + order))).toBeInTheDocument()
      expect.soft(cursors().slice(before)).toEqual([String(100 + order), undefined, String(99 + order)])
      expect(scroller.scrollTop).toBe(4400)
    }
  })

  it.each(['list', 'board'] as const)('bounds %s reads for opening, ten scrolls and twenty remote title edits', async layout => {
    const { next, edit, server } = mount(layout, 1050)
    const reads = () => [vi.mocked(listIssueRecordGroups).mock.calls.length, cursors().length]
    await advance()
    expect(reads()).toEqual([1, 1])
    for (let i = 1; i <= 10; i++) {
      next()
      await advance()
      expect(screen.getByText('Row ' + i * 100)).toBeVisible()
    }
    expect(reads()).toEqual([1, 11])
    for (let i = 1; i <= 20; i++) {
      edit({ ...server.rows[1000], title: 'Edit ' + i, version: i + 1 })
      await advance(100)
    }
    await advance(7000)
    expect(screen.getByText('Edit 20')).toBeVisible()
    expect(reads()).toEqual([1, 11])
  })

  it.each([0, 500])('keeps a checked row and its menu across the page boundary with a %i ms predecessor', async delay => {
    viewport.realRows = true
    const { next, move, prune } = mount('list', 110, false, new Set(['99']))
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    const row = screen.getByText('Row 99').closest('a')!
    fireEvent.contextMenu(row)
    const menu = screen.getByRole('menu')
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    vi.mocked(listIssueRecords).mockImplementation(async (...args) => {
      const cursor = args[0]?.cursor
      await new Promise(resolve => setTimeout(resolve, cursor === '98' ? 500 : cursor ? 250 : delay))
      return read(...args)
    })
    move()
    await advance(80)
    await advance(300)
    expect.soft(row).toBeInTheDocument()
    await advance(1500)
    expect(prune.mock.calls).toEqual([])
    expect(screen.getByText('Row 99').closest('a')).toBe(row)
    expect(within(row).getByRole('checkbox', { hidden: true })).toBeChecked()
    expect(menu).toBeInTheDocument()
  })

  it.each([0, 500, 'retry'] as const)('keeps a checked row and its menu moving back to page one (predecessor %s)', async delay => {
    viewport.realRows = true
    const { next, edit, server, prune } = mount('list', 210, false, new Set(['100']))
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    const row = screen.getByText('Row 100').closest('a')!
    fireEvent.contextMenu(row)
    const menu = screen.getByRole('menu')
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    let retry = delay === 'retry'
    vi.mocked(listIssueRecords).mockImplementation(async (...args) => {
      const cursor = args[0]?.cursor
      if (!cursor && retry) { retry = false; throw new ApiError('Busy', 503) }
      await new Promise(resolve => setTimeout(resolve, cursor ? 100 : delay === 'retry' ? 0 : delay))
      return read(...args)
    })
    const moved = { ...server.rows[100], version: 2, sortOrder: 98.5 }
    server.rows.splice(100, 1)
    server.rows.splice(99, 0, moved)
    edit(moved)
    await advance(80)
    await advance(300)
    expect.soft(row).toBeInTheDocument()
    await tick(1500)
    expect(screen.getByText('Row 100').compareDocumentPosition(screen.getByText('Row 99'))).toBe(Node.DOCUMENT_POSITION_FOLLOWING)
    expect(prune.mock.calls).toEqual([])
    expect(screen.getByText('Row 100').closest('a')).toBe(row)
    expect(within(row).getByRole('checkbox', { hidden: true })).toBeChecked()
    expect(menu).toBeInTheDocument()
  })

  it('publishes an unchanged page of IDs while the preceding page retries', async () => {
    const { next, server, revise } = mount('list', 210)
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    expect(screen.getByText('Row 100')).toBeVisible()
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    vi.mocked(listIssueRecords).mockClear().mockImplementation(async (...args) => {
      if (!args[0]?.cursor) throw new ApiError('Busy', 503)
      return read(...args)
    })
    server.rows[100] = { ...server.rows[100], title: 'Updated row', version: 2 }
    revise()
    await tick(300000)
    expect(cursors().filter(cursor => !cursor).length).toBeGreaterThan(1)
    expect(cursors().filter(Boolean)).toEqual(['99'])
    expect(screen.queryByText('Updated row')).toBeInTheDocument()
  })

  it('prunes an explicit removal while the adjacent page is pending', async () => {
    const { next, move, prune } = mount('list', 110, false, new Set(['99']))
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    vi.mocked(listIssueRecords).mockImplementation(async (...args) => {
      const page = read(...args)
      if (args[0]?.cursor === '98') await new Promise(resolve => setTimeout(resolve, 500))
      return page
    })
    move()
    await advance(80)
    expect(cursors().at(-1)).toBe('98')
    expect(prune).not.toHaveBeenCalled()
    act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: 'workspace', removedIssueIds: ['99'] },
    })))
    expect(prune.mock.calls).toEqual([['99']])
    await advance(500)
    expect(screen.queryByText('Row 99')).toBeNull()
  })

  it('keeps a visible selection across a cursor change and prunes missing and removed rows', async () => {
    const { next, move, prune, server } = mount('list', 110, false, new Set(['102', '103']))
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    expect(screen.getByText('Row 102')).toBeVisible()
    move()
    server.rows[103] = makeIssue({ id: 'replacement', title: 'Replacement', state: backlog, sortOrder: 103 })
    await advance(7000)
    expect(screen.getByText('Row 102')).toBeVisible()
    expect(screen.getByText('Replacement')).toBeVisible()
    expect.soft(prune.mock.calls).toEqual([['103']])
    prune.mockClear()
    act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: 'workspace', removedIssueIds: ['102'] },
    })))
    expect(prune.mock.calls).toEqual([['102']])
    expect(screen.queryByText('Row 102')).toBeNull()
  })

  it('reads the next page again when it finished before its cursor changed', async () => {
    const { next, move } = mount('list', 210)
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    let release!: () => void
    vi.mocked(listIssueRecords).mockImplementation(async (...args) => {
      if (args[0]?.cursor !== '99') await new Promise<void>(resolve => { release = resolve })
      return read(...args)
    })
    move()
    await advance(7000)
    expect(screen.getByText('Row 101')).toBeVisible()
    release()
    await advance()
    expect(cursors()).toEqual([undefined, '99', undefined, '99', '98'])
    expect.soft(screen.queryByText('Row 101')).toBeInTheDocument()
    release()
    await advance()
    expect(screen.getByText('Row 99')).toBeVisible()
  })

  it('drops a late reply after an equal-length page changes the next cursor', async () => {
    const { next, move } = mount('list', 110)
    await advance()
    next()
    await advance()
    fireEvent.click(screen.getByText('Page boundary'))
    expect(screen.getByText('Row 100')).toBeVisible()
    const read = vi.mocked(listIssueRecords).getMockImplementation()!
    let release!: () => void
    vi.mocked(listIssueRecords).mockImplementation(async (...args) => {
      if (args[0]?.cursor === '99') {
        await new Promise<void>(resolve => { release = resolve })
        return { items: [makeIssue({ title: 'Obsolete' })], total: -1, hasMore: false }
      }
      return read(...args)
    })
    move()
    await advance(7000)
    release()
    await advance()
    expect(screen.queryByText('Obsolete')).toBeNull()
    expect(screen.queryByText('Row 99')).toBeInTheDocument()
    expect(cursors().at(-1)).toBe('98')
  })

  it.each([false, true])('bounds retries for a persistent count mismatch (nested %s)', async nested => {
    const { server, next } = mount('list', 105, nested)
    await advance()
    next()
    await advance()
    server.rows = server.rows.slice(0, 103)
    act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace' } })))
    await advance(7000)
    expect(screen.getByText('Row 102')).toBeVisible()
    expect(cursors()).toEqual(nested ? [undefined, '99', '99'] : [undefined, '99', '99', undefined, '99'])
    for (const count of [105, 106]) {
      const before = cursors().length
      server.count = count
      act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace' } })))
      await advance(7000)
      expect(cursors().slice(before)).toEqual(nested || count === 105 ? ['99'] : ['99', undefined, '99'])
    }
  })
})

describe('live page boundaries', () => {
  beforeEach(() => { vi.clearAllMocks(); vi.useFakeTimers() })
  afterEach(() => vi.useRealTimers())

  it.each([
    ['updatedAt', 100, 100], ['priority', 100, 100], ['sortOrder', 100, 100],
    ['updatedAt', 100, 500], ['sortOrder', 500, 100], ['sortOrder', 1100, 100], ['steady', 100, 100],
  ] as const)('keeps ten rows during sixty %s edits with page delays %i and %i', async (mode, first, second) => {
    const sort = mode === 'steady' ? 'sortOrder' : mode
    const direction = sort === 'updatedAt' ? 'desc' : 'asc'
    const time = (i: number) => new Date(Date.UTC(2026, 7, 10) + 1000 * i).toISOString()
    const rows = Array.from({ length: 200 }, (_, i) => makeIssue({
      id: String(i).padStart(3, '0'), title: 'Row ' + i, state: backlog, version: 1, sortOrder: i, priority: 3, updatedAt: time(-i),
    }))
    const key = (row: Issue) => [sort === 'updatedAt' ? -Date.parse(row.updatedAt) : row[sort], row.id] as const
    const compare = (a: ReturnType<typeof key>, b: ReturnType<typeof key>) =>
      a[0] - b[0] || (direction === 'asc' ? 1 : -1) * a[1].localeCompare(b[1])
    const delay = (ms: number) => new Promise(resolve => setTimeout(resolve, ms))
    vi.mocked(listIssueRecordGroups).mockImplementation(async () => {
      await delay(100)
      return { groups: [{ value: backlog.id, count: rows.length }] }
    })
    vi.mocked(listIssueRecords).mockImplementation(async query => {
      const cursor = query?.cursor && JSON.parse(query.cursor)
      const after = rows.filter(row => !cursor || compare(key(row), cursor) > 0).sort((a, b) => compare(key(a), key(b)))
      await delay(cursor ? second : first)
      return { items: after.slice(0, 100), total: -1, hasMore: after.length > 100, nextCursor: after.length > 100 ? JSON.stringify(key(after[99])) : undefined }
    })
    let data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: {} })
    const view = () => <I18nProvider><PagedIssueList data={data} query={{ groupBy: 'status', sort, direction }} onOpenIssueRecord={vi.fn()}/></I18nProvider>
    const { rerender } = render(view())
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const visible = () => Array.from(document.querySelectorAll('[data-depth]'), row => row.textContent)
    const titles = (start: number) => Array.from({ length: 10 }, (_, i) => 'Row ' + (start + i))
    const reads = () => [vi.mocked(listIssueRecordGroups).mock.calls.length, vi.mocked(listIssueRecords).mock.calls.length]
    await advance(first)
    fireEvent.click(screen.getByText('Next page viewport'))
    await advance(second)
    fireEvent.click(screen.getByText('Page boundary'))
    expect(visible()).toEqual(titles(95))
    expect(reads()).toEqual([1, 2])
    let minRows = 10
    const sample = async (ms: number) => {
      await advance(ms)
      minRows = Math.min(minRows, visible().length)
    }
    for (let i = 0; i < 60; i++) {
      const j = 199 - i
      const issue = rows[j] = {
        ...rows[j], updatedAt: time(i + 1), version: 2,
        ...(mode === 'priority' ? { priority: 1 as const } : mode === 'sortOrder' ? { sortOrder: -i - 1 } : {}),
      }
      const patch = applyRealtimePatch(data, { type: 'issue.updated', id: 'edit' + i, actorId: teammate.id, aggregateId: issue.id, createdAt: issue.updatedAt, payload: { issue } })
      if (!patch.handled) throw Error('Expected a remote edit')
      data = patch.data
      rerender(view())
      for (const ms of [80, 100, 100, 100, 100, 100, 100, 100, 220]) await sample(ms)
    }
    const end = reads()
    for (let i = 0; i < 70; i++) await sample(100)
    expect(end[0]).toBeLessThanOrEqual(13)
    expect(end[1]).toBeLessThanOrEqual(38)
    if (mode === 'steady') expect(reads()).toEqual([1, 2])
    expect(visible()).toEqual(titles(mode === 'steady' ? 95 : 35))
    expect(minRows).toBe(10)
  })
})

it('ignores drops onto a second copy and an existing label, then reorders in the column', async () => {
  const alpha = { ...label, id: 'a', name: 'Alpha', groupId: undefined }
  const beta = { ...alpha, id: 'b', name: 'Beta' }
  const shared = makeIssue({ title: 'Shared', labels: [alpha, beta], sortOrder: 10 })
  const other = makeIssue({ id: 'other', title: 'Other issue', labels: [beta], sortOrder: 9.75 })
  vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: 'a', count: 1 }, { value: 'b', count: 2 }] })
  vi.mocked(listIssueRecords).mockImplementation(async query => ({
    items: query?.groupValue === 'a' ? [shared] : [other, shared], hasMore: false, total: 3,
  }))
  const move = vi.fn().mockResolvedValue(shared)
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true, labels: [alpha, beta] })
  render(<I18nProvider><PagedIssueList data={data} query={{ groupBy: 'labels', sort: 'sortOrder' }} layout="board" onMoveIssueRecord={move} onOpenIssueRecord={vi.fn()}/></I18nProvider>)
  await waitFor(() => expect(screen.getAllByText('Shared')).toHaveLength(2))
  const [source, copy] = screen.getAllByText('Shared').map(el => el.closest('[data-board-card]')!)
  const target = screen.getByText('Other issue').closest('[data-board-card]')!
  const drop = (from: Element, to: Element) => {
    const event = { dataTransfer: { setData: vi.fn() } }
    fireEvent.dragStart(from, event)
    fireEvent.dragOver(to, event)
    fireEvent.drop(to, event)
    fireEvent.dragEnd(from, event)
  }
  drop(source, copy)
  drop(source, target)
  expect.soft(move).not.toHaveBeenCalled()
  drop(copy, target)
  expect(move).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: shared.id }), { sortOrder: 9.25 })
})

it('names a custom column before and after it enters the viewport', async ({ onTestFinished }) => {
  localStorage.setItem(LOCALE_STORAGE_KEY, 'zh-CN')
  const show = editorViewport()
  onTestFinished(() => { localStorage.removeItem(LOCALE_STORAGE_KEY); vi.unstubAllGlobals() })
  const state = { ...started, name: 'Review' }
  vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: state.id, count: 1 }] })
  vi.mocked(listIssueRecords).mockResolvedValue({ items: [makeIssue({ state })], hasMore: false, total: 1 })
  render(<I18nProvider><PagedIssueList data={makeBootstrap({ states: [state] })} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()}/></I18nProvider>)
  const column = await screen.findByRole('listitem')
  expect.soft(column).toHaveAccessibleName('Review')
  show([column])
  expect(column.querySelector('[data-board-column-title]')).toHaveTextContent('Review')
  expect(column).toHaveAccessibleName('Review')
})
