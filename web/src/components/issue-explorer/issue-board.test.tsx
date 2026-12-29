import { groupDescriptors } from './issue-grouping'
import { Profiler } from 'react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { MyIssuesList, type MyIssuesRowData, type MyIssuesRowPropertyOptions } from '@/components/my-issues/my-issues-list'
import { ApplicationStoreContext, type ApplicationStoreValue } from '@/store/application-store-contexts'
import { IssueBoard, IssueBoardGroupHeader } from './issue-board'
import { IssueRowActionsProvider } from '@/components/my-issues/issue-row-actions'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { editorViewport } from '@/test/editor-viewport'
import { issueToExplorerRow } from './issue-explorer-model'
import type { TeamSettings } from '@/types/flow'

const row: MyIssuesRowData = {
  id: 'issue-1', identifier: 'FLOW-1', title: 'Inspect card behavior', teamId: 'team-1', href: '/workspace/issue/FLOW-1/inspect-card-behavior',
  priority: 2, state: { id: 'started', name: 'In progress', type: 'started', color: '#f2c94c' },
  cycleId: 'cycle-1', cycleName: 'Iteration 1', createdAt: '2026-09-01T12:00:00Z', updatedAt: '2026-09-02T12:00:00Z',
}
const options: MyIssuesRowPropertyOptions = {
  status: [
    { id: 'started', label: 'In progress', teamId: 'team-1', kind: 'status', stateType: 'started', color: '#f2c94c' },
    { id: 'backlog', label: 'Backlog', teamId: 'team-1', kind: 'status', stateType: 'backlog', color: '#888888' },
    { id: 'foreign', label: 'Other team status', teamId: 'team-2', kind: 'status', stateType: 'started', color: '#888888' },
  ],
  priority: [], assignee: [], dueDate: [], labels: [], project: [],
  cycle: [{ id: '', label: 'No cycle', kind: 'cycle' }, { id: 'cycle-1', label: 'Iteration 1', kind: 'cycle', teamId: 'team-1' }],
}
function setup(selected = false, properties = new Set<'status' | 'id' | 'cycle' | 'updated'>(['status', 'id'])) {
  const actions = { onOpenIssue: vi.fn(), onSelectIssue: vi.fn(), onMove: vi.fn(), onPropertyChange: vi.fn().mockResolvedValue(undefined) }
  render(<I18nProvider><IssueBoard {...actions} groups={[{ id: 'started', label: 'In progress', issues: [row] }, { id: 'backlog', label: 'Backlog', issues: [] }]} selectedIds={new Set(selected ? [row.id] : [])} properties={properties} propertyOptions={options}/></I18nProvider>)
  return { ...actions, card: screen.getByRole('link', { name: 'FLOW-1 Inspect card behavior' }) }
}

describe('issue board cards', () => {
  beforeEach(() => localStorage.clear())

  it.each(['board', 'list'])('ticks only visible time in status badges with one clock and no card redraw in the %s', layout => {
    vi.useFakeTimers()
    const show = editorViewport()
    const interval = vi.spyOn(window, 'setInterval'), hidden = vi.spyOn(document, 'hidden', 'get')
    function setHidden(value: boolean) { hidden.mockReturnValue(value); fireEvent(document, new Event('visibilitychange')) }
    try {
      const statusChangedAt = new Date().toISOString()
      const title = vi.fn(() => row.title), redraw = vi.fn()
      const issues = [1, 2, 3].map(id => ({
        ...issueToExplorerRow(makeIssue({ id: String(id), identifier: `TST-${id}`, statusChangedAt }), 'workspace'),
        get title() { return title() },
      }))
      const groups = [{ id: 'started', label: 'In progress', issues }]
      const { unmount, container } = render(<I18nProvider><Profiler id="clock" onRender={redraw}>
        {layout === 'list' ? <MyIssuesList groups={groups} displayProperties={new Set(['timeInStatus'])}/> :
          <IssueBoard groups={groups} properties={new Set(['timeInStatus'])}
            selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/>}
      </Profiler></I18nProvider>)
      const cards = layout === 'list' ? Array.from(container.querySelectorAll('[data-issue-row-id]')) : screen.getAllByRole('link', { name: /Inspect card behavior/ })
      expect(screen.getAllByText('0m')).toHaveLength(3)
      expect.soft(vi.getTimerCount()).toBe(0)
      show(cards.slice(0, 2))
      title.mockClear()
      act(() => { vi.advanceTimersByTime(60_000) })
      expect(title).not.toHaveBeenCalled()
      expect(cards[0]).toHaveTextContent('1m')
      expect(cards[1]).toHaveTextContent('1m')
      expect(cards[2]).toHaveTextContent('0m')
      show([cards[2]])
      expect(cards[2]).toHaveTextContent('1m')
      act(() => { vi.advanceTimersByTime(60_000) })
      expect(cards[0]).toHaveTextContent('1m')
      expect(cards[2]).toHaveTextContent('2m')
      expect(title).not.toHaveBeenCalled()
      expect(interval.mock.calls.filter(([, ms]) => ms === 60_000)).toHaveLength(1)
      setHidden(true)
      expect.soft(vi.getTimerCount()).toBe(0)
      act(() => { vi.advanceTimersByTime(60_000) })
      expect(cards[2]).toHaveTextContent('2m')
      setHidden(false)
      expect.soft(cards[2]).toHaveTextContent('3m')
      act(() => { vi.advanceTimersByTime(57 * 60_000) })
      expect(cards[2]).toHaveTextContent('1h')
      redraw.mockClear()
      act(() => { vi.advanceTimersByTime(60_000) })
      expect.soft(redraw).not.toHaveBeenCalled()
      show([])
      expect.soft(vi.getTimerCount()).toBe(0)
      unmount()
      expect(vi.getTimerCount()).toBe(0)
    } finally {
      hidden.mockRestore()
      interval.mockRestore()
      vi.unstubAllGlobals()
      vi.useRealTimers()
    }
  })

  it('keeps a visible card through a viewport update and follows the latest open handler', async () => {
    const title = vi.fn(() => row.title)
    const items = Array.from({ length: 60 }, (_, i) => ({
      ...row, id: String(i), identifier: `FLOW-${i}`, get title() { return i === 4 ? title() : row.title },
    }))
    const board = (open: () => void) => <I18nProvider>
      <VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 120 }}>
        <IssueBoard groups={[{ id: 'started', label: 'In progress', issues: items }]} properties={new Set(['id'])} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={open} onSelectIssue={vi.fn()} propertyOptions={options}/>
      </VirtuosoMockContext.Provider>
    </I18nProvider>
    const first = vi.fn(), next = vi.fn()
    const { container, rerender } = render(board(first))
    const card = await screen.findByRole('link', { name: 'FLOW-4 Inspect card behavior' })
    const list = container.querySelector<HTMLElement>('[data-virtuoso-scroller]')!
    Object.defineProperties(list, { scrollHeight: { value: 7200 }, offsetHeight: { value: 480 } })
    title.mockClear()
    fireEvent.scroll(list, { target: { scrollTop: 480 } })
    await waitFor(() => expect(container.querySelector('[data-item-index="0"]')).toBeNull())
    expect(card).toBeInTheDocument()
    expect(title).not.toHaveBeenCalled()
    rerender(board(next))
    fireEvent.click(card)
    expect(first).not.toHaveBeenCalled()
    expect(next).toHaveBeenCalledWith(items[4])
  })

  it('keeps empty columns in the hidden panel and reveals them on request', async () => {
    render(<I18nProvider><IssueBoard groups={[{ id: 'started', label: 'In progress', issues: [row] }, { id: 'backlog', label: 'Backlog', issues: [] }]} showEmptyGroups={false} properties={new Set()} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/></I18nProvider>)
    const panel = screen.getByRole('region', { name: 'Hidden columns' })
    await userEvent.click(within(panel).getByRole('button', { name: /Backlog\s*0/ }))
    expect(screen.queryByRole('region', { name: 'Hidden columns' })).not.toBeInTheDocument()
    expect(screen.getByRole('listitem', { name: 'Backlog' })).toBeInTheDocument()
  })

  it('keeps the owning team on the board header status so a custom gray stays configured', () => {
    const state = { id: 'custom', teamId: 'team-1', name: 'Ready', type: 'unstarted' as const, color: '#6B6F76', position: 0 }
    const { container } = render(<I18nProvider><IssueBoardGroupHeader group={{ id: state.id, label: state.name, state, stateType: state.type, issues: [] }}/></I18nProvider>)
    expect(container.querySelector('[stroke="#6B6F76"]')).not.toBeNull()
    expect(container.querySelector('[stroke="#bec2c8"]')).toBeNull()
  })

  it('displays a stored zero on a standalone card', () => {
    render(<I18nProvider><IssueBoard groups={[{ id: 'started', label: 'In progress', issues: [{ ...row, estimate: 0 }] }]} properties={new Set(['estimate'])} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/></I18nProvider>)
    expect(screen.getByLabelText('Estimate 0')).toBeInTheDocument()
  })

  it.each([true, false])('summarizes real estimate points only for teams using estimates (%s)', enabled => {
    const data = makeBootstrap({ teamSettings: { 'team-1': { teamId: 'team-1', estimateType: enabled ? 'fibonacci' : 'notUsed' } as TeamSettings } })
    const issues = [{ ...row, estimate: 5 }, { ...row, id: 'two', estimate: 3 }, { ...row, id: 'three' }]
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}><IssueBoard groups={[{ id: 'started', label: 'In progress', issues }]} properties={new Set(['estimate'])} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/></IssueRowActionsProvider></I18nProvider>)
    expect(screen.getByRole('button', { name: /^3 issues/ })).toHaveTextContent('3')
    if (enabled) expect(screen.getByLabelText('9 estimate points')).toHaveTextContent('9')
    else expect(document.querySelector('[data-board-column-count] svg')).toBeNull()
  })

  it('collapses hidden columns and restores a column through the supplied display action', async () => {
    const user = userEvent.setup(), onShowGroup = vi.fn()
    render(<I18nProvider><IssueBoard groups={[{ id: 'backlog', label: 'Backlog', issues: [], totalCount: 23 }]} hiddenGroupIds={['backlog']} properties={new Set()} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onShowGroup={onShowGroup}/></I18nProvider>)
    const panel = screen.getByRole('region', { name: 'Hidden columns' })
    expect(within(panel).getByRole('button', { name: /Backlog\s*23/ })).toBeVisible()
    expect(screen.queryByRole('listitem', { name: 'Backlog' })).not.toBeInTheDocument()
    await user.click(within(panel).getByRole('button', { name: 'Collapse group' }))
    expect(within(panel).queryByRole('button', { name: /Backlog\s*23/ })).not.toBeInTheDocument()
    await user.click(within(panel).getByRole('button', { name: 'Expand group' }))
    await user.click(within(panel).getByRole('button', { name: /Backlog\s*23/ }))
    expect(onShowGroup).toHaveBeenCalledWith('backlog')
  })

  it('restores the column key rather than the compound swimlane key', async () => {
    const onShowGroup = vi.fn()
    render(<I18nProvider><IssueBoard groups={[{ id: 'backlog::p1', label: 'Alpha', parentGroupId: 'backlog', parentLabel: 'Backlog', issues: [] }]} hiddenGroupIds={['backlog']} properties={new Set()} selectedIds={new Set()} onMove={vi.fn()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onShowGroup={onShowGroup}/></I18nProvider>)
    await userEvent.click(screen.getByRole('button', { name: /Backlog\s*0/ }))
    expect(onShowGroup).toHaveBeenCalledWith('backlog')
  })

  it('selects every issue in a swimlane and collapses or expands all rows', async () => {
    const user = userEvent.setup()
    const other = { ...row, id: 'issue-2', identifier: 'FLOW-2', title: 'Second' }
    const onSelectIssue = vi.fn()
    const groups = [
      { id: 'started::p1', label: 'Alpha', parentGroupId: 'started', parentLabel: 'In progress', issues: [row] },
      { id: 'backlog::p1', label: 'Alpha', parentGroupId: 'backlog', parentLabel: 'Backlog', issues: [other] },
      { id: 'started::p2', label: 'Beta', parentGroupId: 'started', parentLabel: 'In progress', issues: [] },
    ]
    render(<I18nProvider><IssueBoard groups={groups} selectedIds={new Set()} properties={new Set(['id'])} propertyOptions={options} onOpenIssue={vi.fn()} onSelectIssue={onSelectIssue} onMove={vi.fn()}/></I18nProvider>)
    await user.click(screen.getAllByRole('button', { name: 'Row options' })[0])
    await user.click(screen.getByRole('menuitem', { name: 'Select all in row' }))
    expect(onSelectIssue.mock.calls.map(call => call[0])).toEqual(['issue-1', 'issue-2'])
    await user.click(screen.getAllByRole('button', { name: 'Row options' })[0])
    await user.click(screen.getByRole('menuitem', { name: 'Collapse all rows' }))
    expect(screen.getAllByRole('button', { name: 'Expand row' })).toHaveLength(2)
    await user.click(screen.getAllByRole('button', { name: 'Row options' })[1])
    await user.click(screen.getByRole('menuitem', { name: 'Expand all rows' }))
    expect(screen.getAllByRole('button', { name: 'Collapse row' })).toHaveLength(2)
  })

  it.each([false, true])('keeps the status picker visible when hovered (selected: %s)', async selected => {
    const user = userEvent.setup(); const { card } = setup(selected)
    await user.hover(card)
    expect(screen.getByRole('combobox', { name: 'Change status. Current status is In progress' })).toBeVisible()
    expect(screen.queryByRole('checkbox', { name: 'Select issue' })).not.toBeInTheDocument()
    expect(card).toHaveAttribute('data-selected', String(selected))
  })

  it('changes status using the shared picker without opening or selecting the card', async () => {
    const user = userEvent.setup(); const actions = setup()
    await user.click(screen.getByRole('combobox', { name: 'Change status. Current status is In progress' }))
    expect(screen.queryByRole('option', { name: /Other team status/ })).not.toBeInTheDocument()
    await user.click(screen.getByRole('option', { name: /Backlog/ }))
    await waitFor(() => expect(actions.onPropertyChange).toHaveBeenCalledWith(row, 'status', 'backlog'))
    expect(actions.onOpenIssue).not.toHaveBeenCalled()
    expect(actions.onSelectIssue).not.toHaveBeenCalled()
  })

  it("offers a sub-team inheriting its parent's workflow the parent's statuses, not its own copies", async () => {
    const user = userEvent.setup()
    const state = (id: string, name: string, type: string, teamId: string) => ({ id, name, type, teamId, color: '#888888', position: 0 })
    const data = {
      states: [state('started', 'In progress', 'started', 'team-1'), state('backlog', 'Backlog', 'backlog', 'team-1'), state('foreign', 'Other team status', 'started', 'team-2')],
      teamSettings: { 'team-1': { inheritWorkflowStatuses: true, parentTeamId: 'team-2' } },
    }
    const store = { data, session: null, account: null, userSettings: undefined, workspaceSettings: undefined } as unknown as ApplicationStoreValue
    render(<ApplicationStoreContext.Provider value={store}><I18nProvider><IssueBoard onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()} onPropertyChange={vi.fn()} groups={[{ id: 'started', label: 'In progress', issues: [row] }]} selectedIds={new Set()} properties={new Set(['status'])} propertyOptions={options}/></I18nProvider></ApplicationStoreContext.Provider>)
    await user.click(screen.getByRole('combobox', { name: 'Change status. Current status is In progress' }))
    expect(screen.getByRole('option', { name: /Other team status/ })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Backlog/ })).not.toBeInTheDocument()
  })

  it('uses Shift-click for multiselection and ordinary clicks for navigation', () => {
    const actions = setup()
    fireEvent.click(actions.card, { shiftKey: true })
    expect(actions.onSelectIssue).toHaveBeenCalledWith(row.id, true, true)
    expect(actions.onOpenIssue).not.toHaveBeenCalled()
    fireEvent.click(actions.card)
    expect(actions.onOpenIssue).toHaveBeenCalledWith(row)
    expect(actions.card).toHaveAttribute('href', row.href)
  })

  it('supports keyboard selection without taking over picker keyboard events', () => {
    const actions = setup()
    fireEvent.keyDown(actions.card, { key: 'Enter', shiftKey: true })
    expect(actions.onSelectIssue).toHaveBeenCalledWith(row.id, true, true)
    fireEvent.keyDown(screen.getByRole('combobox', { name: 'Change status. Current status is In progress' }), { key: 'Enter' })
    expect(actions.onOpenIssue).not.toHaveBeenCalled()
  })

  it('does not initiate a drag from a property control', () => {
    const { card } = setup()
    fireEvent.pointerDown(screen.getByRole('combobox', { name: 'Change status. Current status is In progress' }))
    const dataTransfer = { setData: vi.fn(), effectAllowed: '' }
    expect(fireEvent.dragStart(card, { dataTransfer })).toBe(false)
    expect(dataTransfer.setData).not.toHaveBeenCalled()
  })

  it('uses the dragged column for an issue shown under two labels', () => {
    const onMove = vi.fn()
    const first = { ...row, id: 'other', title: 'Other card' }
    const groups = [{ id: 'label-a', label: 'A', issues: [row] }, { id: 'label-b', label: 'B', issues: [first, row] }]
    render(<I18nProvider><IssueBoard groups={groups} properties={new Set(['id'])} selectedIds={new Set()} onMove={onMove} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/></I18nProvider>)
    const cards = within(screen.getByRole('listitem', { name: 'B' })).getAllByRole('link')
    const event = { dataTransfer: { setData: vi.fn() } }
    fireEvent.dragStart(within(screen.getByRole('listitem', { name: 'A' })).getByRole('link'), event)
    fireEvent.drop(cards[1], event)
    expect(onMove).not.toHaveBeenCalled()
    fireEvent.dragStart(cards[1], event)
    fireEvent.drop(cards[0], event)
    expect(onMove).toHaveBeenCalledExactlyOnceWith(row, 'label-b', 'label-b', 0)
  })

  it('keeps a drop between rows in one label column an order change', () => {
    const onMove = vi.fn()
    const groups = [
      { id: 'label-a::one', label: 'One', parentGroupId: 'label-a', parentLabel: 'A', issues: [row] },
      { id: 'label-a::two', label: 'Two', parentGroupId: 'label-a', parentLabel: 'A', issues: [{ ...row, id: 'other', title: 'Other card' }] },
    ]
    render(<I18nProvider><IssueBoard groups={groups} properties={new Set(['id'])} selectedIds={new Set()} onMove={onMove} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()}/></I18nProvider>)
    const event = { dataTransfer: { setData: vi.fn() } }
    fireEvent.dragStart(screen.getByRole('link', { name: /Inspect card/ }), event)
    fireEvent.drop(screen.getByRole('link', { name: /Other card/ }), event)
    expect(onMove).toHaveBeenCalledExactlyOnceWith(row, 'label-a::two', 'label-a::two', 0)
  })

  it('retains cross-column drag-and-drop', () => {
    const actions = setup(); const dataTransfer = { setData: vi.fn(), effectAllowed: '' }
    fireEvent.pointerDown(actions.card)
    fireEvent.dragStart(actions.card, { dataTransfer })
    const target = screen.getByRole('listitem', { name: 'Backlog' }).querySelector('[data-over]')!
    fireEvent.drop(target, { dataTransfer })
    expect(actions.onMove).toHaveBeenCalledWith(row, 'started', 'backlog', 0)
  })

  it('renders and changes the cycle, and honors the updated-date display option', async () => {
    const user = userEvent.setup(); const actions = setup(false, new Set(['status', 'cycle', 'updated']))
    expect(screen.getByText(/Updated/)).toBeVisible()
    await user.click(screen.getByRole('combobox', { name: 'Change cycle. Current cycle is Iteration 1' }))
    await user.click(screen.getByRole('option', { name: 'No cycle' }))
    await waitFor(() => expect(actions.onPropertyChange).toHaveBeenCalledWith(row, 'cycle', ''))
    expect(actions.onOpenIssue).not.toHaveBeenCalled()
  })
})

it('names card priority, cycle and linked pull requests in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  render(<I18nProvider><IssueBoard groups={[{ id: 'started', label: row.state.name, state: row.state, issues: [{ ...row, pullRequestCount: 1 }] }]}
    properties={new Set(['priority', 'cycle', 'pullRequests'])} propertyOptions={options} selectedIds={new Set()}
    onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()} onPropertyChange={vi.fn()}/></I18nProvider>)
  expect.soft(screen.queryByText('进行中')).toBeInTheDocument()
  expect.soft(screen.queryByRole('combobox', { name: '高优先级' })).toBeInTheDocument()
  expect.soft(screen.queryByLabelText('更改周期。当前周期为 Iteration 1')).toBeInTheDocument()
  expect(screen.queryByTitle('关联的拉取请求')).toHaveAttribute('aria-label', '关联的拉取请求')
})

it('keeps the same progress icon when a review column is hidden', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const state = { ...row.state, name: 'Review' }
  const board = (hiddenGroupIds: string[]) => <I18nProvider><IssueBoard hiddenGroupIds={hiddenGroupIds}
    groups={[{ id: state.id, label: state.name, state, stateType: state.type, issues: [row] }]}
    properties={new Set()} selectedIds={new Set()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()}/></I18nProvider>
  const { container, rerender } = render(board([]))
  const progress = container.querySelector('[data-board-column] .status-glyph circle:last-of-type')!.getAttribute('stroke-dashoffset')
  expect(Number(progress)).toBeCloseTo(Math.PI * .97)
  rerender(board([state.id]))
  expect(container.querySelector('[data-board-hidden-status] .status-glyph circle:last-of-type')).toHaveAttribute('stroke-dashoffset', progress)
})

it('preserves custom workflow names across columns and swimlanes in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const state = { ...row.state, name: 'Review' }
  const custom = { id: state.id, label: state.name, state, stateType: state.type, issues: [row] }
  const props = { selectedIds: new Set<string>(), onOpenIssue: vi.fn(), onSelectIssue: vi.fn(), onMove: vi.fn() }
  const { container, rerender } = render(<I18nProvider><IssueBoard {...props} properties={new Set()} groups={[custom,
    { ...custom, id: 'other', state: { ...state, name: 'Done' }, label: 'Done' },
    { ...custom, id: 'default', state: { ...state, name: 'In Progress' }, label: 'In Progress' },
  ]}/></I18nProvider>)
  expect.soft(screen.getAllByRole('listitem').map(item => item.querySelector('[data-board-column-title]')?.textContent)).toEqual(['Review', 'Done', '进行中'])
  expect.soft(screen.getAllByRole('listitem')[0]).toHaveAccessibleName('Review')
  rerender(<I18nProvider><IssueBoard {...props} properties={new Set()} groups={[custom]} hiddenGroupIds={[state.id]}/></I18nProvider>)
  expect.soft(container.querySelector('[data-board-hidden-status]')).toHaveTextContent('Review')
  rerender(<I18nProvider><IssueBoard {...props} properties={new Set()} groups={[{ ...custom, id: 'col::row', parentGroupId: 'col', parentLabel: 'Review', parentGroup: custom }]}/></I18nProvider>)
  expect.soft(screen.getByRole('listitem')).toHaveAccessibleName('Review')
  expect.soft(screen.getByRole('region')).toHaveAccessibleName('Review')
  expect(screen.getByRole('group', { name: 'Review' })).toHaveAttribute('data-board-cell')
})

it.for(['open', 'merged'] as const)('uses linked wording for open and mixed pull requests starting with %s', (status, { onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const issue = makeIssue()
  const reviews = [status, 'open'].map((value, id) => ({ id: String(id), status: value, issueIds: [issue.id] }))
  const item = issueToExplorerRow(issue, 'workspace', [issue], makeBootstrap({ reviews: reviews as never }))
  render(<I18nProvider><IssueBoard groups={[{ id: 'all', label: 'All issues', issues: [item] }]}
    properties={new Set(['pullRequests'])} selectedIds={new Set()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()}/></I18nProvider>)
  expect(screen.queryByTitle('2 个关联的拉取请求')).toHaveAttribute('aria-label', '2 个关联的拉取请求')
})

it('names local priority columns in Chinese when visible and hidden', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const [group] = groupDescriptors({ ...row, priority: 1 }, 'priority')
  const board = (hiddenGroupIds: string[]) => <I18nProvider><IssueBoard groups={[{ ...group, issues: [row] }]} hiddenGroupIds={hiddenGroupIds}
    properties={new Set()} selectedIds={new Set()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()}/></I18nProvider>
  const { container, rerender } = render(board([]))
  expect.soft(screen.getByRole('listitem')).toHaveAccessibleName('紧急')
  rerender(board([group.id]))
  expect(container.querySelector('[data-board-hidden-status]')).toHaveTextContent('紧急')
})

it('names two open pull requests in English', () => {
  const issue = makeIssue()
  const reviews = ['a', 'b'].map(id => ({ id, status: 'open', issueIds: [issue.id] }))
  const item = issueToExplorerRow(issue, 'workspace', [issue], makeBootstrap({ reviews: reviews as never }))
  render(<I18nProvider><IssueBoard groups={[{ id: 'all', label: 'All issues', issues: [item] }]}
    properties={new Set(['pullRequests'])} selectedIds={new Set()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()}/></I18nProvider>)
  expect(screen.queryByTitle('2 pull requests')).toHaveAccessibleName('2 pull requests')
})

it('uses singular labels for one issue and one point on the board', () => {
  render(<I18nProvider><IssueBoardGroupHeader group={{ id: 'all', label: 'All issues', issues: [row] }} estimateSum={1}/></I18nProvider>)
  expect(document.querySelector('[data-board-column-count]')).toHaveAccessibleName('1 issue, 1 estimate point')
})

it('uses the workflow name in the board status picker and its accessible name', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  const issue = { ...row, state: { ...row.state, name: 'Review' } }
  const status = [{ ...options.status[0], label: 'Review' }, options.status[1]]
  render(<I18nProvider><IssueBoard groups={[{ id: 'all', label: 'All issues', issues: [issue] }]} properties={new Set(['status'])}
    propertyOptions={{ ...options, status }} selectedIds={new Set()} onOpenIssue={vi.fn()} onSelectIssue={vi.fn()} onMove={vi.fn()}/></I18nProvider>)
  const control = screen.getByRole('combobox')
  expect.soft(control).toHaveAccessibleName('更改状态。当前状态为Review')
  await userEvent.click(control)
  expect.soft(screen.queryByRole('option', { name: /Review/ })).toBeVisible()
  expect(screen.queryByRole('option', { name: /待规划/ })).toBeVisible()
})
