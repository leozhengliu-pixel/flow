import * as filterMenus from '@/components/my-issues/my-issues-filter-menu'
import { ProjectLeadPicker } from '@/components/projects-page/project-lead-picker'
import { loadStyleRules, testLocalizedStyle } from '@/test/localized-styles'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ComponentProps } from 'react'
import { expect, it, onTestFinished, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import * as bulk from '@/components/my-issues/my-issues-bulk-action-bar'
import * as paged from '@/components/issue-explorer/paged-issue-list'
import { MyIssuesRow } from '@/components/my-issues/my-issues-list'
import * as model from '@/components/issue-explorer/issue-explorer-model'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ProjectDetailPage } from './project-detail-page'
import { ProjectIssueFilterBar, ProjectIssueFilterMenu, ProjectIssues } from './project-issues'

vi.mock('@/components/issue-explorer/paged-issue-list', () => ({ PagedIssueList: () => <div data-testid="paged-issue-list"/> }))

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

it('keeps the chosen layout when labels change on a routed project view', async () => {
  const data = makeBootstrap({ issues: [makeIssue({ project })] })
  const view: NonNullable<ComponentProps<typeof ProjectDetailPage>['savedView']> = {
    id: 'saved', name: 'Saved', description: '', view: 'all', createdAt: project.createdAt, updatedAt: project.updatedAt,
    resource: 'issues', projectId: project.id, scope: 'personal', filters: [], display: { layout: 'list' },
  }
  const props = {
    ...data, project: { ...project, createdAt: '2026-09-27T00:00:00Z' }, issueData: data, tab: 'issues',
    projectUpdates: [], activities: [], integrationConnections: [], onTabChange: vi.fn(), onUpdate: vi.fn(),
  } as unknown as ComponentProps<typeof ProjectDetailPage>
  const page = (saved: typeof view, labels = data.labels) => <I18nProvider><TooltipProvider>
    <ProjectDetailPage {...props} labels={labels} savedViews={[saved]} savedView={saved}/>
  </TooltipProvider></I18nProvider>
  const { rerender } = render(page(view))
  await userEvent.click(screen.getByRole('button', { name: 'Display options' }))
  const board = screen.getByRole('tab', { name: 'Board' })
  expect(board).toHaveAttribute('aria-selected', 'false')
  await userEvent.click(board)
  expect(board).toHaveAttribute('aria-selected', 'true')
  const labels = [...data.labels, { ...data.labels[0], id: 'another', name: 'Another' }]
  rerender(page(view, labels))
  expect(board).toHaveAttribute('aria-selected', 'true')
  const changed = { ...view, display: { layout: 'list', grouping: 'priority' } }
  rerender(page(changed, labels))
  expect(board).toHaveAttribute('aria-selected', 'false')
  await userEvent.click(board)
  expect(board).toHaveAttribute('aria-selected', 'true')
  rerender(page({ ...changed, id: 'another-view' }, labels))
  expect(board).toHaveAttribute('aria-selected', 'false')
})

it('offers unused workflow states and persists cycle changes from a project card', async () => {
  const user = userEvent.setup()
  const issue = makeIssue({ cycleId: 'cycle-1' })
  const data = makeBootstrap({ issues: [issue] })
  const onUpdateIssue = vi.fn().mockResolvedValue(undefined), onOpenIssue = vi.fn()
  const props = {
    ...data, project: { ...project, teamIds: [issue.team.id] }, projectIssues: [issue],
    workflowStates: [issue.state, { ...issue.state, id: 'unused-state', name: 'Unused status', position: 5 }],
    cycles: [{ id: 'cycle-1', name: 'Iteration 1', teamId: issue.team.id }],
    display: createIssueDisplayOptions({ layout: 'board', grouping: 'status', properties: new Set(['id', 'status', 'cycle']) }),
    filters: [], onUpdateIssue, onOpenIssue, onFiltersChange: vi.fn(),
  } as unknown as ComponentProps<typeof ProjectIssues>
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  await user.click(screen.getByRole('combobox', { name: /Change status/ }))
  await user.click(screen.getByRole('option', { name: /Unused status/ }))
  await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledWith(issue.id, { stateId: 'unused-state' }))
  await user.click(screen.getByRole('combobox', { name: /Change cycle/ }))
  await user.click(screen.getByRole('option', { name: 'No cycle' }))
  await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledWith(issue.id, { cycleId: '' }))
  expect(onOpenIssue).not.toHaveBeenCalled()
})

it.each([false, true])('shows empty project board columns only when "Show empty columns" is on (%s)', showEmptyGroups => {
  const issue = makeIssue()
  const data = makeBootstrap({ issues: [issue] })
  const props = {
    ...data, project: { ...project, teamIds: [issue.team.id] }, projectIssues: [issue],
    workflowStates: [issue.state, { ...issue.state, id: 'unused-state', name: 'Unused status', position: 5 }],
    display: createIssueDisplayOptions({ layout: 'board', grouping: 'status', showEmptyGroups, properties: new Set(['id', 'status']) }),
    filters: [], onUpdateIssue: vi.fn(), onOpenIssue: vi.fn(), onFiltersChange: vi.fn(), onDisplayChange: vi.fn(),
  } as unknown as ComponentProps<typeof ProjectIssues>
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  expect(screen.queryByRole('listitem', { name: 'Unused status' }) !== null).toBe(showEmptyGroups)
  expect(screen.queryByRole('region', { name: 'Hidden columns' }) !== null).toBe(!showEmptyGroups)
})

it('reuses the issue explorer filter fields and swaps project fields for milestone', async () => {
  const user = userEvent.setup()
  const onChange = vi.fn()
  const data = makeBootstrap()
  render(<I18nProvider><ProjectIssueFilterMenu issueData={data} issues={data.issues} filters={[]} onChange={onChange}/></I18nProvider>)
  await user.click(screen.getByRole('button', { name: 'Add filter' }))
  expect(screen.getByRole('option', { name: 'Creator' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Project milestone' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Cycle' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Customers' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Dates' })).toBeInTheDocument()
  fireEvent.mouseMove(screen.getByRole('option', { name: 'Customers' }))
  expect(await screen.findByRole('option', { name: 'Customer name' })).toBeInTheDocument()
  expect(screen.getByRole('option', { name: 'Customer status' })).toBeInTheDocument()
  expect(screen.queryByRole('option', { name: 'Project' })).not.toBeInTheDocument()
  expect(screen.queryByRole('option', { name: 'Project properties' })).not.toBeInTheDocument()
  expect(screen.queryByRole('option', { name: 'Initiative' })).not.toBeInTheDocument()
  fireEvent.mouseMove(screen.getByRole('option', { name: 'Creator' }))
  await user.click(await screen.findByRole('option', { name: /^Viewer/ }))
  expect(onChange).toHaveBeenCalledWith(expect.arrayContaining([expect.objectContaining({ field: 'creator', value: 'user-1' })]))
})

function emptyStateProps(overrides: Partial<ComponentProps<typeof ProjectIssues>> = {}) {
  const data = makeBootstrap({ issues: [] })
  return {
    ...data, project, projectIssues: [], workflowStates: [], cycles: [],
    display: createIssueDisplayOptions({ layout: 'list', grouping: 'status' }),
    filters: [], onUpdateIssue: vi.fn(), onOpenIssue: vi.fn(), onFiltersChange: vi.fn(), onCreateIssue: vi.fn(),
    ...overrides,
  } as unknown as ComponentProps<typeof ProjectIssues>
}

it('shows the project intro empty state with a primary create button when the project has no issues', async () => {
  const user = userEvent.setup()
  const props = emptyStateProps()
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  expect(screen.getByText('Add issues to the project')).toBeInTheDocument()
  expect(screen.getByText('Start building your project by creating an issue.')).toBeInTheDocument()
  expect(screen.getByText('You can also add teams, team members, and project dates in the project sidebar.')).toBeInTheDocument()
  expect(screen.queryByText('No matching issues')).not.toBeInTheDocument()
  const button = screen.getByRole('button', { name: /Create new issue/ })
  expect(button.querySelector('kbd')).toHaveTextContent('C')
  await user.click(button)
  expect(props.onCreateIssue).toHaveBeenCalledWith(project.id)
})

it('keeps the filter empty state when filters hide existing project issues', () => {
  const issue = makeIssue({ state: { ...makeIssue().state, type: 'completed' } })
  const props = emptyStateProps({
    projectIssues: [issue],
    display: createIssueDisplayOptions({ layout: 'list', grouping: 'status', completedWindow: 'none' }),
  } as Partial<ComponentProps<typeof ProjectIssues>>)
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  expect(screen.getByText('No matching issues')).toBeInTheDocument()
  expect(screen.queryByText('Add issues to the project')).not.toBeInTheDocument()
})

it('shows the project intro in paged mode only when the project summary reports zero issues', () => {
  const paged = makeBootstrap({ issues: [], issueCollectionPaged: true })
  const { rerender } = render(<I18nProvider><ProjectIssues {...emptyStateProps({ issueData: paged, issueSummary: { total: 0 } } as unknown as Partial<ComponentProps<typeof ProjectIssues>>)}/></I18nProvider>)
  expect(screen.getByText('Add issues to the project')).toBeInTheDocument()
  expect(screen.queryByTestId('paged-issue-list')).not.toBeInTheDocument()
  rerender(<I18nProvider><ProjectIssues {...emptyStateProps({ issueData: paged, issueSummary: { total: 3 } } as unknown as Partial<ComponentProps<typeof ProjectIssues>>)}/></I18nProvider>)
  expect(screen.queryByText('Add issues to the project')).not.toBeInTheDocument()
  expect(screen.getByTestId('paged-issue-list')).toBeInTheDocument()
  rerender(<I18nProvider><ProjectIssues {...emptyStateProps({ issueData: paged } as Partial<ComponentProps<typeof ProjectIssues>>)}/></I18nProvider>)
  expect(screen.queryByText('Add issues to the project')).not.toBeInTheDocument()
})

it('keeps mounted project pickers on an edit and offers the workflow when a team joins', async () => {
  const issue = makeIssue({ team: { ...makeIssue().team, id: 'added' } })
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
  const row = issueToExplorerRow(issue, data.workspace.urlKey)
  let reads = 0
  const watched = { ...row, get title() { reads++; return row.title } }
  const list = vi.spyOn(paged, 'PagedIssueList').mockImplementation(({ propertyOptions }) =>
    <MyIssuesRow issue={watched} propertyOptions={propertyOptions}/>)
  onTestFinished(() => list.mockRestore())
  const props = emptyStateProps({ issueData: data, workflowStates: [...data.states, { ...issue.state, id: 'new', teamId: 'added', name: 'New workflow' }] })
  const view = (next = props) => <I18nProvider><ProjectIssues {...next}/></I18nProvider>
  const { rerender } = render(view())
  expect(reads).toBeGreaterThan(0)
  reads = 0
  rerender(view({ ...props, issues: [makeIssue()] }))
  expect(reads).toBe(0)
  await userEvent.setup().click(screen.getByRole('combobox', { name: /Change status/ }))
  expect(screen.queryByRole('option', { name: /New workflow/ })).toBeNull()
  rerender(view({ ...props, project: { ...project, teamIds: [...project.teamIds, 'added'] } }))
  expect(await screen.findByRole('option', { name: /New workflow/ })).toBeVisible()
})

it('refreshes project assignee choices when guest agent permissions change', () => {
  const list = vi.spyOn(paged, 'PagedIssueList')
  onTestFinished(() => list.mockRestore())
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
  const agent = { ...data.viewer, id: 'agent', app: true, appScopes: ['app:assignable'] }
  const props = emptyStateProps({ users: [data.viewer, agent] })
  const view = (preventGuestAgents: boolean) => <I18nProvider><ProjectIssues {...props} issueData={{
    ...data, viewerRole: 'guest', workspaceSettings: { ...data.workspaceSettings, preventGuestAgents },
  }}/></I18nProvider>
  const assignees = () => list.mock.calls.at(-1)![0].propertyOptions!.assignee.map(option => option.id)
  const { rerender } = render(view(false))
  expect(assignees()).toContain(agent.id)
  rerender(view(true))
  expect(assignees()).not.toContain(agent.id)
})

it('builds filter and bulk options only for a visible consumer', async () => {
  const build = vi.spyOn(model, 'explorerPropertyOptions')
  onTestFinished(() => build.mockRestore())
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
  const props = emptyStateProps({ issueData: data })
  const view = (issueData: typeof data) => <I18nProvider>
    <ProjectIssueFilterMenu issueData={issueData} issues={issueData.issues} filters={[]} onChange={vi.fn()}/>
    <ProjectIssueFilterBar issueData={issueData} issues={issueData.issues} filters={[]} onChange={vi.fn()}/>
    <ProjectIssues {...props} issueData={issueData}/>
  </I18nProvider>
  const { rerender } = render(view(data))
  rerender(view({ ...data, issues: [makeIssue()] }))
  expect(build).not.toHaveBeenCalled()
  await userEvent.setup().click(screen.getByRole('button', { name: 'Add filter' }))
  expect(build).toHaveBeenCalledTimes(1)
  expect(screen.getByRole('option', { name: 'Status' })).toBeVisible()
})

it('keeps the same selection after a second project bulk edit is refused', async () => {
  const bar = vi.spyOn(bulk, 'MyIssuesBulkActionBar')
  onTestFinished(() => bar.mockRestore())
  const issue = makeIssue({ project })
  const data = makeBootstrap({ issues: [issue] })
  let succeed!: () => void, refuse!: () => void
  const onUpdateIssue = vi.fn()
    .mockImplementationOnce(() => new Promise(resolve => { succeed = () => resolve(issue) }))
    .mockImplementationOnce(() => new Promise((_, reject) => { refuse = () => reject(new Error('Refused')) }))
  const props = emptyStateProps({ issueData: data, projectIssues: [issue], workflowStates: [issue.state], onUpdateIssue })
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select issue' }))
  const current = () => bar.mock.lastCall![0]
  for (const value of ['1', '3']) await act(async () => current().onAction('priority', current().selectedIssues, value))
  expect(onUpdateIssue).toHaveBeenCalledTimes(2)
  await act(async () => succeed())
  await act(async () => refuse())
  expect(current().selectedIssues.map(row => row.id)).toEqual([issue.id])
})

testLocalizedStyle('project header and issue toolbar', t => {
  const data = makeBootstrap()
  const props = {
    ...data, project: { ...project, createdAt: '2026-09-27T00:00:00Z' }, issueData: data, tab: 'issues', savedViews: [], projectUpdates: [],
    activities: [], integrationConnections: [], onTabChange: vi.fn(), onUpdate: vi.fn(),
  } as unknown as ComponentProps<typeof ProjectDetailPage>
  render(<I18nProvider><TooltipProvider><ProjectDetailPage {...props}/></TooltipProvider></I18nProvider>)
  loadStyleRules('components/project-detail/project-detail-page', '.project-detail-page__top >')
  const header = document.querySelector('.project-detail-page__header')!
  for (const [name, margin] of [['Add to favorites', '6px'], ['Project actions', '2px'], ['Copy page URL', 'auto'], ['Setup project notifications', '4px']]) {
    const action = header.querySelector('[aria-label="' + t(name) + '"]')!
    expect(getComputedStyle(action).marginLeft).toBe(margin)
  }
  for (const name of ['Add filter', 'Display options']) {
    const button = screen.getByRole('button', { name: t(name) })
    expect(getComputedStyle(button).width).toBe('32px')
    expect(getComputedStyle(button.querySelector('svg')!).width).toBe('14px')
  }
})

testLocalizedStyle('project lead icon', t => {
  render(<I18nProvider><div className="project-overview__properties">
    <ProjectLeadPicker users={[]} onChange={vi.fn()}/>
  </div></I18nProvider>)
  loadStyleRules('components/project-detail/project-detail-page', '.project-overview__properties .mini-property-trigger')
  const lead = screen.getByLabelText(t('Change Lead. Current value is none'))
  expect(getComputedStyle(lead.querySelector('svg')!).color).toBe('var(--phone-icon-fg)')
})

it('reuses the closed project filter and opens with the current scope, choices and filter count', async () => {
  const draws = vi.spyOn(filterMenus, 'MyIssuesFilterMenu')
  onTestFinished(() => draws.mockRestore())
  const user = userEvent.setup()
  const change = vi.fn()
  const filter = { id: 'priority', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '2', valueLabel: 'High' } as const
  const page = (name: string, active = false) => {
    const data = makeBootstrap()
    data.users = [{ ...data.viewer, displayName: name }]
    return <I18nProvider><ProjectIssueFilterMenu issueData={data} issues={data.issues} projectId={name}
      filters={active ? [filter] : []} onChange={name === 'Current' ? change : vi.fn()}/></I18nProvider>
  }
  const view = render(page('First'))
  const trigger = screen.getByLabelText('Add filter')
  expect(draws).toHaveBeenCalled()
  draws.mockClear()
  view.rerender(page('Next'))
  expect.soft(draws.mock.calls.length).toBe(0)
  view.rerender(page('Next', true))
  expect(trigger).toHaveAttribute('data-active', 'true')
  expect(trigger).toHaveTextContent('1')
  view.rerender(page('Current', true))
  await user.pointer({ keys: '[TouchA]', target: trigger })
  expect(draws.mock.lastCall?.[0].issueCountScope?.query.projectId).toBe('Current')
  fireEvent.mouseMove(screen.getByRole('option', { name: 'Creator' }))
  await user.click(await screen.findByRole('option', { name: /^Current/ }))
  expect(change).toHaveBeenCalledWith([filter, expect.objectContaining({ field: 'creator', value: 'user-1' })])
})
