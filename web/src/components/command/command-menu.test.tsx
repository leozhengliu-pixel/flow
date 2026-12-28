import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from 'vitest'

import * as dialogs from '@/components/ui/action-dialog-service'
import { Dialog, DialogContent, DialogTitle } from '@/components/ui/dialog'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, project, teammate, viewer } from '@/test/fixtures'
import type { AgentSession, Issue, IssueUpdateInput, User } from '@/types/flow'
import { setViewerCanInvite } from '@/lib/invite-navigation'
import { CommandMenu } from './command-menu'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { MyIssuesBulkActionBar } from '@/components/my-issues/my-issues-bulk-action-bar'
import { getCommandContext, resetCommandContext, useRegisterCommandContext, type CommandContext } from './command-context'

const api = vi.hoisted(() => ({
  fetchIssueRecord: vi.fn(),
  searchWorkspace: vi.fn(),
  listIssueRecords: vi.fn(),
}))
vi.mock('@/lib/api', async importOriginal => ({ ...await importOriginal<typeof import('@/lib/api')>(), ...api }))

const first = makeIssue()
const second = makeIssue({ id: 'issue-2', identifier: 'TST-2', number: 2, title: 'Second issue', labels: [] })
const data = makeBootstrap({ issues: [first, second] })

function Register({ context }: { context?: CommandContext }) {
  useRegisterCommandContext(context)
  return null
}

function setup(context?: CommandContext, agent: { sessions?: AgentSession[] } = {}, bootstrap = data, navigate?: (path: string) => void) {
  const onDeleteIssues = vi.fn().mockResolvedValue(undefined)
  const onAskAgent = vi.fn()
  const onAskAgentQuery = vi.fn()
  const onOpenAgentSession = vi.fn()
  const onUpdateIssue = vi.fn(async (id: string, input: IssueUpdateInput) => ({ ...(id === second.id ? second : first), ...input }) as Issue)
  const onUpdateIssues = vi.fn(async (ids: string[], input: IssueUpdateInput) => ids.map(id => ({ ...(id === second.id ? second : first), ...input }) as Issue))
  const onOpenChange = vi.fn()
  const onOpenResult = vi.fn()
  const noop = vi.fn()
  function Harness() {
    const [open, setOpen] = useState(true)
    return <>
      <Register context={context}/>
      <CommandMenu open={open} onOpenChange={value => { onOpenChange(value); setOpen(value) }} data={bootstrap} onUpdateIssue={onUpdateIssue} onUpdateIssues={onUpdateIssues} onDeleteIssues={onDeleteIssues}
        documentHost={navigate ? { reload: async () => undefined, navigate } : undefined}
        onCreateIssue={noop} onCreateIssueTemplate={noop} onCreateProject={noop} onCreateView={noop} onCreateInitiative={noop} onSearchWorkspace={noop}
        onNavigateInbox={noop} onNavigateMyIssues={noop} onNavigateProjects={noop} onNavigateInitiatives={noop} onNavigateViews={noop} onNavigateMembers={noop}
        onNavigateCustomers={noop} onNavigateAgent={noop} onOpenResult={onOpenResult}
        onAskAgent={onAskAgent} onAskAgentQuery={onAskAgentQuery} agentSessions={agent.sessions} onOpenAgentSession={onOpenAgentSession}/>
    </>
  }
  render(<MemoryRouter><I18nProvider><Harness/></I18nProvider></MemoryRouter>)
  return { onDeleteIssues, onUpdateIssue, onUpdateIssues, onOpenChange, onOpenResult, onAskAgent, onAskAgentQuery, onOpenAgentSession, user: userEvent.setup() }
}

const input = () => document.querySelector<HTMLInputElement>('[cmdk-input]')!

describe('context-aware command menu', () => {
  beforeEach(() => {
    localStorage.setItem('flow:locale', 'en-US')
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    api.searchWorkspace.mockResolvedValue({ results: [] })
    api.listIssueRecords.mockResolvedValue({ items: [] })
  })
  afterEach(() => { resetCommandContext(); vi.unstubAllGlobals(); vi.clearAllMocks() })

  it('takes focus above a dialog and returns it when dismissed', async () => {
    render(<Dialog open><DialogContent><DialogTitle>Labels</DialogTitle><button>Back to actions</button></DialogContent></Dialog>)
    const back = screen.getByRole('button', { name: 'Back to actions' })
    back.focus()
    const { user } = setup()
    expect(input()).toHaveFocus()
    await user.keyboard('zz')
    expect(input()).toHaveValue('zz')
    await user.keyboard('{Escape}')
    await waitFor(() => expect(back).toHaveFocus())
  })

  it.each([
    ['Add labels…', 'Remove all labels'],
    ['Move to project…', 'No project'],
    ['Assign to…', 'No assignee'],
  ])('waits for deliberate navigation to %s clearing choices', async (page, clearing) => {
    const { user, onUpdateIssue, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: [first, second] })
    await user.click(screen.getByRole('option', { name: new RegExp(page) }))
    await user.type(input(), clearing)
    const clear = screen.getByRole('option', { name: new RegExp(clearing) })
    expect(clear).not.toHaveAttribute('aria-selected', 'true')
    await user.keyboard('{Enter}')
    expect(onUpdateIssue).not.toHaveBeenCalled()
    expect(onUpdateIssues).not.toHaveBeenCalled()
    await user.keyboard('{Home}')
    expect(clear).toHaveAttribute('aria-selected', 'true')
    await user.keyboard('{Escape}')
    await user.click(screen.getByRole('option', { name: new RegExp(page) }))
    const reopened = screen.getByRole('option', { name: new RegExp(clearing) })
    expect(reopened).not.toHaveAttribute('aria-selected', 'true')
    await user.hover(reopened)
    expect(reopened).toHaveAttribute('aria-selected', 'true')
    await user.keyboard('{Enter}')
    await waitFor(() => expect(onUpdateIssue.mock.calls.length + onUpdateIssues.mock.calls.length).toBeGreaterThan(0))
  })

  it('selects only the searched label in a keyboard-opened command subgroup', async () => {
    const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: [first, second] })
    await user.click(screen.getByRole('option', { name: /Add labels…/ }))
    await user.hover(screen.getByRole('option', { name: /Type/ }))
    await user.keyboard('{Enter}')
    expect(input()).toHaveAttribute('placeholder', 'Type')
    await user.keyboard('Feature{Enter}')
    await waitFor(() => expect(onUpdateIssues).toHaveBeenCalledExactlyOnceWith([first.id, second.id], { addedLabelIds: ['label-1'] }))
  })

  it('uses the paged label selection for a shared removal across teams', async () => {
    const shared = { ...first.labels[0], groupId: undefined }
    const selection = [first, second].map((issue, i) => ({ ...issue, labels: [shared], team: { ...issue.team, id: 'team-' + i } }))
    const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: selection }, {}, {
      ...data, issueCollectionPaged: true, issues: [], labels: [shared, { ...shared, id: 'private', scope: 'team-0', name: 'Team zero' }],
    })
    await user.click(screen.getByRole('option', { name: /Add labels…/ }))
    expect(screen.queryByRole('option', { name: /Team zero/ })).toBeNull()
    await user.click(screen.getByRole('option', { name: /Feature/ }))
    expect(onUpdateIssues).toHaveBeenCalledExactlyOnceWith([first.id, second.id], { removedLabelIds: [shared.id] })
  })

  it('shows only global actions without a context', () => {
    setup()
    expect(screen.queryByLabelText('Command context')).not.toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Change status/ })).not.toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Create new issue…C/ })).toBeInTheDocument()
  })

  it('opens a searchable issue picker, includes server-only results, and navigates on selection', async () => {
    const remote = makeIssue({ id: 'remote', identifier: 'TST-99', title: 'Server-only issue' })
    api.listIssueRecords.mockResolvedValue({ items: [remote] })
    const { user, onOpenResult, onOpenChange } = setup()
    const command = screen.getByRole('option', { name: /Open issue…/ })
    expect([...command.querySelectorAll('kbd')].map(key => key.textContent)).toEqual(['O', 'I'])
    await user.click(command)
    expect(screen.getByLabelText('Command context')).toHaveTextContent('Open issue…')
    await user.type(input(), 'TST-99')
    await user.click(await screen.findByRole('option', { name: /Server-only issue/ }))
    expect(api.listIssueRecords).toHaveBeenCalledWith(expect.objectContaining({ q: 'TST-99' }), expect.any(AbortSignal), data.workspace.urlKey)
    expect(onOpenResult).toHaveBeenCalledWith(expect.objectContaining({ type: 'issue', id: remote.id, identifier: 'TST-99' }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('returns from the issue picker to root commands with Escape or an empty Backspace', async () => {
    const { user } = setup()
    await user.click(screen.getByRole('option', { name: /Open issue…/ }))
    await user.click(input())
    await user.keyboard('{Escape}')
    expect(screen.queryByLabelText('Command context')).not.toBeInTheDocument()
    await user.click(screen.getByRole('option', { name: /Open issue…/ }))
    await user.click(input())
    await user.keyboard('{Backspace}')
    expect(screen.queryByLabelText('Command context')).not.toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Open issue…/ })).toBeVisible()
  })

  it('opens a project picker, searches server-only projects and navigates to the chosen project', async () => {
    const navigate = vi.fn()
    api.searchWorkspace.mockResolvedValue({ results: [{ type: 'project', id: 'remote-project', slugId: 'remote-project', title: 'Remote project', score: 1 }] })
    const { user } = setup(undefined, {}, data, navigate)
    await user.click(screen.getByRole('option', { name: /Open project…/ }))
    expect(screen.getByLabelText('Command context')).toHaveTextContent('Open project…')
    await user.type(input(), 'Remote')
    await user.click(await screen.findByRole('option', { name: 'Remote project' }))
    expect(api.searchWorkspace).toHaveBeenCalledWith('Remote', ['project'], 50, expect.any(AbortSignal))
    expect(navigate).toHaveBeenCalledWith('/workspace/project/remote-project/overview')
  })

  it('shows the open issue as a context chip and lists issue actions first', () => {
    setup({ kind: 'issues', source: 'detail', issues: [first] })
    expect(screen.getByLabelText('Command context')).toHaveTextContent('TST-1 Test issue')
    const options = screen.getAllByRole('option')
    expect(options[0]).toHaveTextContent('Change status…')
    expect(options.map(option => option.textContent)).toEqual(expect.arrayContaining([
      expect.stringContaining('Assign to…'), expect.stringContaining('Copy git branch name'), expect.stringContaining('Mark as duplicate…'), expect.stringContaining('Create new issue'),
    ]))
  })

  it('uses the shared status names in issue commands', async () => {
    localStorage.setItem('flow:locale', 'zh-CN')
    onTestFinished(() => localStorage.removeItem('flow:locale'))
    const states = [...data.states, { ...data.states[1], id: 'custom', name: 'Review' }]
    const { user } = setup({ kind: 'issues', source: 'detail', issues: [first], onUpdate: vi.fn() }, {}, { ...data, states })
    await user.click(screen.getByRole('option', { name: /更改状态/ }))
    expect(screen.queryByRole('option', { name: /Review/ })).toBeInTheDocument()
    for (const query of ['Backlog', '待规划']) {
      await user.clear(input())
      await user.type(input(), query)
      expect(screen.queryByRole('option', { name: /待规划/ })).toBeInTheDocument()
    }
  })

  it('opens a nested status page and applies the picked state through the surface handler', async () => {
    const onUpdate = vi.fn().mockResolvedValue(undefined)
    const { user, onUpdateIssue, onOpenChange } = setup({ kind: 'issues', source: 'detail', issues: [first], onUpdate })
    await user.click(screen.getByRole('option', { name: /Change status…/ }))
    expect(screen.getByLabelText('Command context')).toHaveTextContent('Change status…')
    expect(input()).toHaveValue('')
    const done = screen.getByRole('option', { name: /Done/ })
    expect(within(screen.getByRole('option', { name: /In progress/ })).getByLabelText('Current')).toBeInTheDocument()
    await user.click(done)
    expect(onUpdate).toHaveBeenCalledWith({ stateId: 'state-completed' })
    expect(onUpdateIssue).not.toHaveBeenCalled()
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('applies a change to every selected issue with the bulk update', async () => {
    const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: [{ id: first.id, identifier: first.identifier, title: first.title }, { id: second.id, identifier: second.identifier, title: second.title }] })
    expect(screen.getByLabelText('Command context')).toHaveTextContent('2 issues')
    await user.click(screen.getByRole('option', { name: /Change priority…/ }))
    await user.click(screen.getByRole('option', { name: /Urgent/ }))
    expect(onUpdateIssues).toHaveBeenCalledWith(['issue-1', 'issue-2'], { priority: 1 })
  })

  it.each(['cycle', 'list', 'repeated'])('deletes through the global command with one selection confirmation (%s)', async page => {
    const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
    onTestFinished(() => { confirm.mockRestore() })
    const rows = [first, second].map((issue, index) => issueToExplorerRow({ ...issue, version: index + 3 }, 'workspace'))
    const onAction = vi.fn()
    render(<I18nProvider><MyIssuesBulkActionBar selectedIssues={page === 'repeated' ? [...rows, rows[0]] : rows}
      destructiveActions={page === 'cycle' ? ['archive'] : ['archive', 'delete']} onClear={vi.fn()} onAction={onAction}/></I18nProvider>)
    expect(screen.getByLabelText('2 selected issues')).toBeVisible()
    const { user, onDeleteIssues } = setup(getCommandContext())
    expect(screen.getByRole('option', { name: /^Archive/ })).toBeVisible()
    await user.click(screen.getByRole('option', { name: /^Delete/ }))
    expect(onDeleteIssues).toHaveBeenCalledExactlyOnceWith(['issue-1', 'issue-2'], { 'issue-1': 3, 'issue-2': 4 })
    expect(onAction).not.toHaveBeenCalled()
    expect(confirm).toHaveBeenCalledExactlyOnceWith('Delete 2 issues?', expect.objectContaining({ description: expect.stringContaining('Recently deleted') }))
  })

  it('keeps the displayed selection versions when the command menu has newer details', async () => {
    const issues = [{ ...first, version: 3 }, { ...second, version: 8 }]
    render(<I18nProvider><MyIssuesBulkActionBar selectedIssues={issues.map(issue => issueToExplorerRow(issue, 'workspace'))} onClear={vi.fn()} onAction={vi.fn()}/></I18nProvider>)
    const { user, onUpdateIssues } = setup(getCommandContext(), {}, { ...data, issueCollectionPaged: true, issues: [{ ...first, version: 4 }, second] })
    await user.click(screen.getByRole('option', { name: /Change priority…/ }))
    await user.click(screen.getByRole('option', { name: /Urgent/ }))
    expect(onUpdateIssues).toHaveBeenCalledWith(['issue-1', 'issue-2'], { priority: 1 }, [
      expect.objectContaining({ id: first.id, version: 3 }), expect.objectContaining({ id: second.id, version: 8 }),
    ])
  })

  it('passes the paged selection shown in the command menu to the bulk update', async () => {
    const issues = [{ ...first, version: 3 }, { ...second, version: 8 }]
    const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues }, {}, { ...data, issueCollectionPaged: true, issues: [] })
    await user.click(screen.getByRole('option', { name: /Change priority…/ }))
    await user.click(screen.getByRole('option', { name: /Urgent/ }))
    expect(onUpdateIssues).toHaveBeenCalledWith(['issue-1', 'issue-2'], { priority: 1 }, issues)
  })

  describe('status page across team workflows', () => {
    const team = (id: string) => ({ id, key: id.toUpperCase(), name: id, color: '#5e6ad2' })
    const ready = { id: 'custom-ready', name: 'Ready', color: '#888', type: 'unstarted', position: 0, teamId: 'custom' }
    const doing = { id: 'custom-doing', name: 'In progress', color: '#888', type: 'started', position: 1, teamId: 'custom' }
    const customIssue = makeIssue({ id: 'issue-c', identifier: 'CUS-1', title: 'Custom issue', team: team('custom') as never, state: ready as never })
    const childIssue = makeIssue({ id: 'issue-k', identifier: 'CHD-1', title: 'Child issue', team: team('child') as never, state: ready as never })
    const workflows = makeBootstrap({
      issues: [first, customIssue, childIssue], teams: [first.team, team('custom'), team('child')] as never,
      states: [...data.states, ready, doing] as never,
      teamSettings: { child: { inheritWorkflowStatuses: true, parentTeamId: 'custom' } } as never,
    })
    const labels = () => screen.getAllByRole('option').map(option => option.querySelector('.command-option-label')?.textContent)

    it("offers a sub-team inheriting its parent's workflow the parent's statuses, shared with the parent", async () => {
      const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: [customIssue, childIssue] }, {}, workflows)
      await user.click(screen.getByRole('option', { name: /Change status…/ }))
      expect(labels()).toEqual(['Ready', 'In progress'])
      await user.click(screen.getByRole('option', { name: /In progress/ }))
      await waitFor(() => expect(onUpdateIssues).toHaveBeenCalledWith(['issue-c', 'issue-k'], { stateId: 'custom-doing' }))
    })

    it('sends each team of a mixed selection its own equivalent status', async () => {
      const { user, onUpdateIssues } = setup({ kind: 'issues', source: 'selection', issues: [first, customIssue] }, {}, workflows)
      await user.click(screen.getByRole('option', { name: /Change status…/ }))
      expect(labels()).toEqual(['Backlog', 'In progress', 'Done'])
      await user.click(screen.getByRole('option', { name: /In progress/ }))
      await waitFor(() => expect(onUpdateIssues).toHaveBeenCalledTimes(2))
      expect(onUpdateIssues).toHaveBeenCalledWith([first.id], { stateId: 'state-started' })
      expect(onUpdateIssues).toHaveBeenCalledWith(['issue-c'], { stateId: 'custom-doing' })
    })
  })

  it.each(['labels', 'subscribers'])('waits for the whole paged selection and retries missing issues for %s', async action => {
    const a = { ...first, subscriberIds: [] }
    const b = { ...second, labels: [{ ...first.labels[0], groupId: undefined, id: 'other' }], subscriberIds: [teammate.id] }
    const refs = [a, b].map(({ id, identifier, title }) => ({ id, identifier, title }))
    let fail!: (error: Error) => void
    const pending = new Promise<Issue>((_, reject) => { fail = reject })
    api.fetchIssueRecord.mockImplementation((id: string) => id === a.id ? Promise.resolve(a) : pending)
    const { user, onUpdateIssue, onUpdateIssues, onOpenChange } = setup({ kind: 'issues', source: 'selection', issues: refs }, {}, { ...data, issueCollectionPaged: true, issues: [] })
    await waitFor(() => expect(api.fetchIssueRecord).toHaveBeenCalledTimes(2))
    if (action === 'labels') {
      await user.click(screen.getByRole('option', { name: /Add labels…/ }))
      const group = screen.queryByRole('option', { name: /Type/ })
      if (group) {
        await user.click(group)
        await user.click(screen.getByRole('option', { name: /Feature/ }))
      }
    } else await user.click(screen.getByRole('option', { name: /Subscribe/ }))
    expect(onUpdateIssue).not.toHaveBeenCalled()
    expect(onUpdateIssues).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
    expect(screen.getByText('Loading…')).toBeVisible()
    await act(async () => fail(new Error('Unavailable')))
    api.fetchIssueRecord.mockImplementation(async (id: string) => id === a.id ? a : b)
    await user.click(await screen.findByText('Retry'))
    if (action === 'labels') {
      await user.click(await screen.findByRole('option', { name: /Type/ }))
      await user.click(screen.getByRole('option', { name: /Feature/ }))
      expect(onUpdateIssues).toHaveBeenCalledExactlyOnceWith([a.id, b.id], { addedLabelIds: ['label-1'] })
      expect(onUpdateIssue).not.toHaveBeenCalled()
    } else {
      await user.click(await screen.findByRole('option', { name: /Subscribe/ }))
      expect(onUpdateIssues).toHaveBeenCalledExactlyOnceWith([a.id, b.id], { addedSubscriberIds: [viewer.id] })
      expect(onUpdateIssue).not.toHaveBeenCalled()
    }
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('lists a label group as one row (mixed, naming its label) whose step sets the label on every selected issue', async () => {
    const { user, onUpdateIssues, onOpenChange } = setup({ kind: 'issues', source: 'selection', issues: [first, second] })
    await user.click(screen.getByRole('option', { name: /Add labels…/ }))
    const group = screen.getByRole('option', { name: /Type/ })
    expect(group).toHaveAttribute('aria-checked', 'mixed')
    expect(group.querySelector('[data-checked="mixed"]')).not.toBeNull()
    expect(group.querySelector('.label-command-detail')).toHaveTextContent('Feature')
    await user.click(group)
    expect(input()).toHaveAttribute('placeholder', 'Type')
    await user.click(screen.getByRole('option', { name: /Feature/ }))
    await waitFor(() => expect(onUpdateIssues).toHaveBeenCalledExactlyOnceWith([first.id, second.id], { addedLabelIds: ['label-1'] }))
    // Choosing a label of a group closes the menu, like the labels picker.
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('assign page: No assignee 0, people, agents continuing the numbers, number keys select, invite under "New user"', async () => {
    const flow = { id: 'app_flow', name: 'Flow', displayName: 'Flow', email: '', active: true, app: true, appScopes: ['app:assignable'], appTeamIds: [first.team.id] } as User
    const { user, onUpdateIssue } = setup({ kind: 'issues', source: 'detail', issues: [first] }, {}, makeBootstrap({ issues: [first, second], users: [viewer, teammate, flow] }))
    await user.click(screen.getByRole('option', { name: /Assign to…/ }))
    expect(input()).toHaveAttribute('placeholder', 'Assign to…')
    const rows = screen.getAllByRole('option')
    expect(rows.map(row => row.querySelector('.command-option-label')?.textContent)).toEqual(['No assignee', viewer.displayName, teammate.displayName, 'Flow', 'Invite and assign…'])
    expect(rows.map(row => row.querySelector('.command-option-shortcut')?.textContent ?? '')).toEqual(['0', '1', '2', '3', ''])
    expect(screen.getByText('New user')).toBeInTheDocument()
    expect(document.querySelector('[data-agent-badge]')).toBeNull()
    await user.click(input())
    await user.keyboard('3')
    await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledWith(first.id, { delegateId: 'app_flow' }))
  })

  it('assign page: no "Invite and assign…" for people who cannot invite (the reference app member view)', async () => {
    setViewerCanInvite(false)
    onTestFinished(() => setViewerCanInvite(true))
    const { user } = setup({ kind: 'issues', source: 'detail', issues: [first] })
    await user.click(screen.getByRole('option', { name: /Assign to…/ }))
    expect(screen.queryByRole('option', { name: /Invite and assign…/ })).toBeNull()
    expect(screen.queryByText('New user')).toBeNull()
  })

  it('follows the workspace "who can" settings for template commands and lists "View workspace admins"', async () => {
    const restricted = makeBootstrap({ viewerRole: 'member', issues: [first, second] })
    restricted.workspaceSettings = { ...restricted.workspaceSettings, templatePermission: 'admins' }
    const { user } = setup(undefined, {}, restricted)
    await user.type(input(), 'template')
    expect(screen.queryByRole('option', { name: /Create new issue template/ })).toBeNull()
    await user.clear(input())
    await user.type(input(), 'admins')
    expect(screen.getByRole('option', { name: /View workspace admins/ })).toBeInTheDocument()
  })

  it('goes back to the root page with Backspace on an empty query', async () => {
    const { user } = setup({ kind: 'issues', source: 'detail', issues: [first] })
    await user.click(screen.getByRole('option', { name: /Assign to…/ }))
    expect(screen.getByRole('option', { name: /Teammate/ })).toBeInTheDocument()
    await user.type(input(), 'te')
    await user.keyboard('{Backspace}{Backspace}')
    expect(screen.getByRole('option', { name: /Teammate/ })).toBeInTheDocument()
    await user.keyboard('{Backspace}')
    expect(screen.queryByRole('option', { name: /Teammate/ })).not.toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Change status…/ })).toBeInTheDocument()
    expect(screen.getByLabelText('Command context')).not.toHaveTextContent('Assign to…')
  })

  it('filters actions by the query and still shows search results', async () => {
    api.searchWorkspace.mockResolvedValue({ results: [{ id: 'issue-9', type: 'issue', identifier: 'TST-9', title: 'Copy editing pass' }] })
    const { user } = setup({ kind: 'issues', source: 'detail', issues: [first] })
    await user.type(input(), 'copy')
    expect(screen.getByRole('option', { name: /Copy issue ID/ })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Change status…/ })).not.toBeInTheDocument()
    expect(await screen.findByRole('option', { name: /Copy editing pass/ })).toBeInTheDocument()
    expect(api.searchWorkspace).toHaveBeenCalledWith('copy', [], 12, expect.any(AbortSignal))
  })

  it('keeps the search group registered while replacing results and clearing the query', async () => {
    const result = { id: 'issue-9', type: 'issue', identifier: 'TST-9', title: 'Copy editing pass' }
    let resolveSearch!: (value: { results: typeof result[] }) => void
    const pendingSearch = new Promise<{ results: typeof result[] }>(resolve => { resolveSearch = resolve })
    api.searchWorkspace.mockImplementation((query: string) => query === 'copy edit' ? pendingSearch : Promise.resolve({ results: [result] }))
    const { user, onOpenChange } = setup({ kind: 'issues', source: 'detail', issues: [first] })
    await user.type(input(), 'copy')
    const firstResult = await screen.findByRole('option', { name: /Copy editing pass/ })
    const group = firstResult.closest('[cmdk-group]')!
    await user.type(input(), ' edit')
    await waitFor(() => expect(api.searchWorkspace).toHaveBeenLastCalledWith('copy edit', [], 12, expect.any(AbortSignal)))
    expect(group).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Copy editing pass/ })).not.toBeInTheDocument()
    resolveSearch({ results: [result] })
    const updated = await screen.findByRole('option', { name: /Copy editing pass/ })
    expect(updated.closest('[cmdk-group]')).toBe(group)
    await user.clear(input())
    expect(group).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /Copy editing pass/ })).not.toBeInTheDocument()
    api.searchWorkspace.mockResolvedValue({ results: [result] })
    await user.type(input(), 'copy')
    await screen.findByRole('option', { name: /Copy editing pass/ })
    await user.keyboard('{End}{Enter}')
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('prefers the list selection over an open issue', () => {
    setup({ kind: 'issues', source: 'detail', issues: [first] })
    render(<Register context={{ kind: 'issues', source: 'selection', issues: [first, second] }}/>)
    expect(screen.getByLabelText('Command context')).toHaveTextContent('2 issues')
  })

  it('offers project actions on a project page', async () => {
    const onUpdate = vi.fn().mockResolvedValue(project)
    const { user } = setup({ kind: 'project', project, onUpdate })
    expect(screen.getByLabelText('Command context')).toHaveTextContent('Project one')
    await user.click(screen.getByRole('option', { name: /Change project lead…/ }))
    await user.click(screen.getByRole('option', { name: /Teammate/ }))
    expect(onUpdate).toHaveBeenCalledWith({ leadId: 'user-2' })
  })
  it('draws the agent entry with the agent cursor glyph, not a generic bot icon', () => {
    setup()
    const row = screen.getByRole('option', { name: /Go to Agent/ })
    expect(row.querySelector('svg[data-agent-glyph="agentPointer"]')).toBeInTheDocument()
    expect(row.querySelector('.lucide-bot')).toBeNull()
  })
  it('offers "Ask Flow" with the ⌘J shortcut and opens the floating chat', async () => {
    const { user, onAskAgent, onOpenChange } = setup()
    const row = screen.getByRole('option', { name: /Ask Flow/ })
    expect(row.querySelector('svg[data-agent-glyph="agentPointer"]')).toBeInTheDocument()
    expect([...row.querySelectorAll('kbd')].map(key => key.textContent)).toEqual(['⌘', 'J'])
    await user.click(row)
    expect(onAskAgent).toHaveBeenCalledTimes(1)
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('keeps Tab in the command query during composition', async () => {
    const { user, onAskAgentQuery, onOpenChange } = setup()
    await user.type(input(), '進捗')
    fireEvent.keyDown(input(), { key: 'Tab', keyCode: 229, isComposing: true })
    expect(onAskAgentQuery).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
    await user.keyboard('{Tab}')
    expect(onAskAgentQuery).toHaveBeenCalledExactlyOnceWith('進捗')
  })

  it('Tab with a typed question hands it to the chat once and closes the menu', async () => {
    const { user, onAskAgent, onAskAgentQuery, onOpenChange } = setup()
    await user.type(input(), '  What is the status of this issue?  ')
    await user.keyboard('{Tab}')
    expect(onAskAgentQuery).toHaveBeenCalledTimes(1)
    expect(onAskAgentQuery).toHaveBeenCalledWith('What is the status of this issue?')
    expect(onAskAgent).not.toHaveBeenCalled()
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('Tab with an empty box just opens the floating chat, and so does the Ask Flow hint', async () => {
    const { user, onAskAgent, onAskAgentQuery } = setup()
    await user.click(input())
    await user.keyboard('{Tab}')
    expect(onAskAgent).toHaveBeenCalledTimes(1)
    expect(onAskAgentQuery).not.toHaveBeenCalled()
  })

  it('clicking the Ask Flow hint sends the typed question like Tab', async () => {
    const { user, onAskAgentQuery } = setup()
    await user.type(input(), 'summarise this')
    await user.click(screen.getByRole('button', { name: /Ask Flow/ }))
    expect(onAskAgentQuery).toHaveBeenCalledTimes(1)
    expect(onAskAgentQuery).toHaveBeenCalledWith('summarise this')
  })

  it('groups chats from the short spring day under Yesterday', async () => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date(2026, 2, 9, 12))
    onTestFinished(() => { vi.useRealTimers() })
    const updatedAt = new Date(2026, 2, 8, 15).toISOString()
    const sessions = [{ id: 'spring', slugId: 'march', title: 'March notes', updatedAt, createdAt: updatedAt, messages: [] } as unknown as AgentSession]
    const { user } = setup(undefined, { sessions })
    await user.click(screen.getByRole('option', { name: /Open past agent chat…/ }))
    expect(screen.getByText('March notes')).toBeInTheDocument()
    expect(screen.getByText('Yesterday')).toBeInTheDocument()
  })

  it('lists past agent chats on "Open past agent chat…", filters them and opens the chosen one', async () => {
    // Chats are dated hours ago and grouped by day: pin the clock to midday so they don't cross midnight.
    vi.useFakeTimers({ toFake: ['Date'] }); vi.setSystemTime(new Date(2026, 9, 9, 12))
    onTestFinished(() => { vi.useRealTimers() })
    const now = Date.now()
    const chat = (id: string, title: string, ageMs: number, extra: Partial<AgentSession> = {}) => ({ id, slugId: `${id}-slug`, userId: 'user-1', title, favorite: false, location: 'page', issueIds: [], skillIds: [], messages: [], createdAt: new Date(now - ageMs).toISOString(), updatedAt: new Date(now - ageMs).toISOString(), ...extra }) as AgentSession
    const sessions = [
      chat('old', 'Quarterly planning', 10 * 86_400_000),
      chat('new', 'Compare Test status', 3_600_000, { lastReadAt: new Date(now - 7_200_000).toISOString() }),
    ]
    const { user, onOpenAgentSession } = setup(undefined, { sessions })
    await user.click(screen.getByRole('option', { name: /Open past agent chat…/ }))
    expect(input()).toHaveAttribute('placeholder', 'Open past agent chat…')
    const rows = screen.getAllByRole('option')
    expect(rows.map(row => row.textContent)).toEqual([expect.stringContaining('Compare Test status'), expect.stringContaining('Quarterly planning')])
    expect(rows[0].querySelector('.command-chat-dot')).toHaveAttribute('data-unread', 'true')
    expect(rows[1].querySelector('.command-chat-dot')).not.toHaveAttribute('data-unread')
    expect(screen.getByText('Today')).toBeInTheDocument()
    await user.type(input(), 'quarter')
    expect(screen.queryByRole('option', { name: /Compare Test status/ })).not.toBeInTheDocument()
    await user.click(screen.getByRole('option', { name: /Quarterly planning/ }))
    expect(onOpenAgentSession).toHaveBeenCalledWith(sessions[0])
  })

  it('goes back from the past chat list to the root commands with Backspace', async () => {
    const { user } = setup(undefined, { sessions: [] })
    await user.click(screen.getByRole('option', { name: /Open past agent chat…/ }))
    await user.type(input(), '{Backspace}')
    expect(screen.getByRole('option', { name: /Go to Agent/ })).toBeInTheDocument()
  })
})
