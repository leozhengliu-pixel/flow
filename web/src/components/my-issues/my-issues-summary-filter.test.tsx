import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, onTestFinished, vi } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as dialogs from '@/components/ui/action-dialog-service'
import * as panels from '@/components/issue-explorer/saved-view-panels'
import * as paged from '@/components/issue-explorer/paged-issue-list'
import { MyIssuesRow } from './my-issues-list'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import * as model from '@/components/issue-explorer/issue-explorer-model'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import * as bulk from './my-issues-bulk-action-bar'
import * as surface from './my-issues-surface'
import { toast } from '@/lib/toast'
import { label, makeBootstrap, makeIssue } from '@/test/fixtures'
import { MyIssuesPage } from './my-issues-page'
import { myIssuesMembership } from './use-my-issues-controller'

vi.mock('@/hooks/use-phone-layout', () => ({ usePhoneLayout: () => true }))

it('keeps the team status choices of a mounted My issues row across page edits', () => {
  localStorage.clear()
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teamSettings: {}, issueSlas: [], slaRules: [] })
  const row = issueToExplorerRow(makeIssue(), data.workspace.urlKey)
  let reads = 0
  const watched = { ...row, get title() { reads++; return row.title } }
  const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(({ propertyOptions }) =>
    <MyIssuesRow issue={watched} propertyOptions={propertyOptions}/>)
  onTestFinished(() => list.mockRestore())
  const view = (next: typeof data) => <MemoryRouter><I18nProvider><TooltipProvider>
    <ApplicationStoreContext.Provider value={{ data: next, session: null, account: null, userSettings: undefined, workspaceSettings: next.workspaceSettings }}>
      <MyIssuesPage data={next} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/>
    </ApplicationStoreContext.Provider>
  </TooltipProvider></I18nProvider></MemoryRouter>
  const { rerender } = render(view(data))
  const props = () => list.mock.calls.at(-1)![0]
  const other = makeIssue({ id: 'other' })
  act(() => props().onLoadedIssuesChange!([makeIssue(), other]))
  expect(reads).toBeGreaterThan(0)
  const initial = props().propertyOptions!.status
  reads = 0
  const edited = { ...other, title: 'Updated' }
  rerender(view({ ...data, issues: [edited] }))
  act(() => props().onLoadedIssuesChange!([makeIssue(), edited]))
  expect(props().propertyOptions!.status).toBe(initial)
  expect(reads).toBe(0)
  rerender(view({ ...data, states: [{ ...other.state, name: 'New status' }] }))
  expect(reads).toBeGreaterThan(0)
  expect(props().propertyOptions!.status[0].label).toBe('New status')
})

it('removes a just confirmed label in an Assigned drill before the next page arrives', async () => {
  localStorage.clear()
  const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
  const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
  const toolbar = vi.spyOn(surface, 'MyIssuesSurface')
  onTestFinished(() => { panel.mockRestore(); list.mockRestore(); toolbar.mockRestore() })
  const alpha = { ...label, id: 'alpha', name: 'Alpha', groupId: undefined }
  const beta = { ...alpha, id: 'beta', name: 'Beta' }
  const issue = makeIssue({ version: 1, labels: [beta] })
  const saved = { ...issue, version: 2, labels: [alpha, beta] }
  const data = makeBootstrap({ issueCollectionPaged: true, labels: [alpha, beta] })
  const update = vi.fn().mockResolvedValue(saved)
  const view = (issues: typeof data.issues) => <MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={{ ...data, issues }} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={update} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>
  const { rerender } = render(view([]))
  act(() => toolbar.mock.calls.at(-1)![0].onInsightsOpenChange!(true))
  act(() => panel.mock.calls.at(-1)![0].onDrillChange!([issueToExplorerRow(issue, data.workspace.urlKey)]))
  fireEvent.click(screen.getByLabelText(/Change labels.*Beta/))
  const toggle = async () => fireEvent.click(await screen.findByRole('option', { name: /Alpha/ }))
  await toggle()
  rerender(view([saved]))
  await toggle()
  expect(update.mock.calls).toEqual([[issue.id, { addedLabelIds: ['alpha'] }], [issue.id, { removedLabelIds: ['alpha'] }]])
})

it.each(['success', 'conflict', 'disabled', 'moved'])('estimates an Insights selection outside loaded pages (%s)', async outcome => {
  localStorage.clear()
  const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
  const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
  const toolbar = vi.spyOn(surface, 'MyIssuesSurface')
  const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
  const error = vi.spyOn(toast, 'error').mockReturnValue('error')
  onTestFinished(() => { panel.mockRestore(); list.mockRestore(); toolbar.mockRestore(); bar.mockRestore(); error.mockRestore() })
  const first = makeIssue({ version: 3 })
  const second = makeIssue({ id: 'other', title: 'Insights only', version: 5, team: { ...first.team, id: 'team-2', key: 'TWO' } })
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true, teams: [first.team, second.team] })
  data.teamSettings = {
    'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } as typeof data.teamSettings[string],
    'team-2': { teamId: 'team-2', estimateType: outcome === 'disabled' ? 'notUsed' : 'exponential' } as typeof data.teamSettings[string],
  }
  const issues = [first, second]
  const update = vi.fn(async (ids: string[]) => {
    if (outcome === 'conflict' && ids.includes(second.id) || outcome === 'moved' && ids.includes(first.id)) throw new Error('Conflict')
    return issues.filter(issue => ids.includes(issue.id))
  })
  const view = (issues: typeof data.issues) => <MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={{ ...data, issues }} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={update}/></TooltipProvider></I18nProvider></MemoryRouter>
  const { rerender } = render(view([]))
  act(() => toolbar.mock.calls.at(-1)![0].onInsightsOpenChange!(true))
  act(() => panel.mock.calls.at(-1)![0].onDrillChange!(issues.map(issue => issueToExplorerRow(issue, data.workspace.urlKey))))
  for (const checkbox of screen.getAllByRole('checkbox', { name: 'Select issue' })) fireEvent.click(checkbox)
  const props = () => bar.mock.calls.at(-1)![0]
  expect(props().selectedIssues).toHaveLength(2)
  await act(async () => { props().onAction('estimate', props().selectedIssues, '3') })
  expect(update.mock.calls.flatMap(([ids]) => ids).sort()).toEqual(outcome === 'disabled' ? [first.id] : [first.id, second.id].sort())
  expect(update).toHaveBeenCalledWith([first.id], { estimate: 3 },
    expect.arrayContaining(issues.map(({ id, version }) => expect.objectContaining({ id, version }))))
  if (outcome === 'success') expect(error).not.toHaveBeenCalled()
  else expect(error).toHaveBeenCalledWith('Could not update estimates (1 failed)')
  expect(props().selectedIssues.map(row => row.id)).toEqual(outcome === 'success' ? [] : [outcome === 'moved' ? first.id : second.id])
  if (outcome === 'moved') {
    rerender(view([{ ...first, team: second.team, version: 4 }]))
    await act(async () => { props().onAction('estimate', props().selectedIssues, '3') })
    expect(update).toHaveBeenLastCalledWith([first.id], { estimate: 3 }, [{ id: first.id, version: 3 }])
  }
  if (outcome === 'conflict') {
    rerender(view([{ ...second, version: 6 }]))
    await act(async () => { props().onAction('estimate', props().selectedIssues, '3') })
    expect(update).toHaveBeenLastCalledWith([second.id], expect.anything(), [expect.objectContaining({ id: second.id, version: 6 })])
  }
})

it('counts private-team shares outside the viewer\'s teams alongside direct shares', () => {
  const data = makeBootstrap({ teamMembers: [] })
  const [team] = data.teams
  data.teams = [team, { ...team, id: 'private-team', private: true }, { ...team, id: 'joined-team', private: true }]
  data.teamMembers = [{ teamId: 'joined-team', userId: data.viewer.id, role: 'member', joinedAt: '2026-08-01T00:00:00Z' }]
  expect(myIssuesMembership('shared', data)).toEqual({ or: [
    { field: 'sharedWith', values: [data.viewer.id] },
    { and: [{ field: 'team', values: ['private-team'] }, { field: 'sharedWith', operator: 'isNotEmpty' }] },
  ] })
})

it.each([['team-1', 'team'], ['2', 'priority']])('recovers a saved summary value %s without changing valid priority filters', (value, field) => {
  localStorage.clear()
  localStorage.setItem('workspace:my-issues:assigned:filters', JSON.stringify([{ id: 'old-summary', field: 'priority', fieldLabel: 'Priority', operator: 'is', value, valueLabel: 'Old summary' }]))
  const data = makeBootstrap({ issueSlas: [] })
  render(<MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={data} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>)
  expect(screen.getByRole('link', { name: /TST-1 Test issue/ })).toBeInTheDocument()
  expect(JSON.parse(localStorage.getItem('workspace:my-issues:assigned:filters')!)[0].field).toBe(field)
})

it('persists a team filter from Teams summary and keeps the matching issue after remount', async () => {
  localStorage.clear()
  const data = makeBootstrap({ issueSlas: [] })
  const persist = vi.fn().mockResolvedValue(undefined)
  const page = <MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={data} onPersistFilters={persist} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>
  const user = userEvent.setup()
  const { unmount } = render(page)
  await user.click(screen.getByRole('button', { name: 'Open details' }))
  await user.click(screen.getByRole('tab', { name: 'Teams' }))
  await user.click(within(screen.getByRole('tabpanel', { name: 'Teams summary' })).getByRole('button'))
  await waitFor(() => expect(JSON.parse(localStorage.getItem('workspace:my-issues:assigned:filters') ?? '[]')).toEqual([expect.objectContaining({ field: 'team', fieldLabel: 'Team', value: 'team-1' })]))
  expect(screen.queryByText('No teams used')).not.toBeInTheDocument()
  unmount()
  render(page)
  expect(screen.getByRole('link', { name: /TST-1 Test issue/ })).toBeInTheDocument()
})

it('projects only the changed My issues page record and defers menu counts', () => {
  localStorage.clear()
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true, issueSlas: [], teamSettings: {} })
  let reads = 0
  const unchanged = { ...makeIssue(), get description() { reads++; return 'Unedited' } }
  const other = makeIssue({ id: 'other' })
  const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(() => <></>)
  const counts = vi.spyOn(model, 'explorerPropertyOptions')
  const toolbar = vi.spyOn(surface, 'MyIssuesSurface')
  onTestFinished(() => { list.mockRestore(); counts.mockRestore(); toolbar.mockRestore() })
  const view = (next: typeof data) => <MemoryRouter><I18nProvider><TooltipProvider>
    <MyIssuesPage data={next} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/>
  </TooltipProvider></I18nProvider></MemoryRouter>
  const { rerender } = render(view(data))
  const load = (item: typeof other) => act(() => { list.mock.calls.at(-1)![0].onLoadedIssuesChange!([unchanged, item]) })
  load(other)
  expect(reads).toBeGreaterThan(0)
  counts.mockClear()
  reads = 0
  const updated = { ...other, title: 'Edited', state: data.states[0] }
  rerender(view({ ...data, issues: [updated] }))
  load(updated)
  expect.soft(reads).toBe(0)
  expect.soft(counts).not.toHaveBeenCalled()
  const options = toolbar.mock.calls.at(-1)![0].filterOptions!
  expect(options('status')?.find(option => option.id === updated.state.id)?.count).toBe(1)
  expect(options('dates')?.length).toBeGreaterThan(0)
  expect(counts).toHaveBeenCalledTimes(1)
  rerender(view({ ...data, states: [...data.states] }))
  expect(reads).toBe(0)
  rerender(view({ ...data, states: data.states.map(state => ({ ...state, name: `${state.name} renamed` })) }))
  expect(reads).toBeGreaterThan(0)
})

it('keeps delete pending until the server confirms it', async () => {
  localStorage.clear()
  const data = makeBootstrap({ issueSlas: [] })
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
  onTestFinished(() => { confirm.mockRestore(); bar.mockRestore() })
  let finish!: () => void
  const remove = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
  render(<MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={data} onDeleteIssues={remove} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>)
  fireEvent.click(screen.getAllByRole('checkbox', { name: 'Select issue' })[0])
  const props = () => bar.mock.calls.at(-1)![0]
  const start = () => props().onAction('delete', props().selectedIssues)
  await act(async () => { start() })
  expect(remove).toHaveBeenCalledOnce()
  expect.soft(screen.getByRole('button', { name: 'Open command menu' })).toBeDisabled()
  await act(async () => { await model.deleteIssueSelection(props().selectedIssues, vi.fn().mockResolvedValue(null)) })
  expect.soft(confirm).toHaveBeenCalledOnce()
  await act(async () => finish())
  expect(props().selectedIssues).toHaveLength(0)
})

it('uses local calendar dates for My issues bulk actions late in the evening', () => {
  vi.setSystemTime(new Date(2026, 11, 23, 20))
  const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
  onTestFinished(() => { bar.mockRestore(); vi.useRealTimers() })
  const data = makeBootstrap({ issueSlas: [] })
  render(<MemoryRouter><I18nProvider><TooltipProvider><MyIssuesPage data={data} onDeleteIssues={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()}/></TooltipProvider></I18nProvider></MemoryRouter>)
  const choices = bar.mock.lastCall![0].actionOptions
  expect(typeof choices === 'function' && choices('dueDate')?.map(option => option.id)).toEqual(['', '2026-12-23', '2026-12-24', '2026-12-30'])
})
