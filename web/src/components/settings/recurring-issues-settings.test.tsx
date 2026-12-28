import { controlAnimationFrames } from '@/test/animation-frames'
import { ApiError } from '@/lib/api-client'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { toDateInput } from '@/lib/recurrence'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { backlog, makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import type { BootstrapData, Issue } from '@/types/flow'

const api = vi.hoisted(() => ({
  listRecurringIssues: vi.fn(),
  createRecurringIssue: vi.fn(),
  updateIssue: vi.fn(),
  fetchIssueRecord: vi.fn(),
}))
vi.mock('@/lib/api', async (importOriginal) => ({ ...(await importOriginal<typeof import('@/lib/api')>()), ...api }))

import { RecurringIssuesSettingsPage } from './recurring-issues-settings'
import { TeamWorkflowSettings } from './team-workflow-settings'

const team = makeIssue().team
function bootstrap(overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    viewerRole: 'admin',
    teamMembers: [{ teamId: team.id, userId: viewer.id, role: 'member' }],
    teamSettings: { [team.id]: { teamId: team.id, timezone: 'Etc/UTC', triageEnabled: true, templatePermission: 'allMembers', defaultStateId: 'state-started' } },
    issueCollectionRevision: 1,
    ...overrides,
  } as Partial<BootstrapData>)
}
function renderPage(data: BootstrapData, props: Partial<React.ComponentProps<typeof RecurringIssuesSettingsPage>> = {}) {
  const onNavigateSubPath = vi.fn()
  const page = (current: BootstrapData) => <MemoryRouter><I18nProvider><RecurringIssuesSettingsPage data={current} team={team} onBack={vi.fn()} onNavigateSubPath={onNavigateSubPath} onReload={vi.fn().mockResolvedValue(undefined)} {...props}/></I18nProvider></MemoryRouter>
  const view = render(page(data))
  return { ...view, onNavigateSubPath, refresh: (next: BootstrapData) => view.rerender(page(next)) }
}
const plusDays = (days: number) => { const date = new Date(); return toDateInput(new Date(date.getFullYear(), date.getMonth(), date.getDate() + days)) }

describe('recurring issues settings', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
    for (const mock of Object.values(api)) mock.mockReset()
  })
  afterEach(() => { vi.unstubAllGlobals(); window.history.replaceState(null, '', '/') })

  it('lists the team\'s schedules from the API, never from the paged client cache', async () => {
    const cached = makeIssue({ id: 'cached', identifier: 'TST-9', title: 'Only in the client cache', recurrence: 'FREQ=WEEKLY', dueDate: plusDays(3) })
    const served = makeIssue({ id: 'served', identifier: 'TST-2', title: 'Weekly sync notes', recurrence: 'FREQ=WEEKLY', dueDate: '2026-10-09', icon: 'Calendar', subIssueCount: 2 })
    api.listRecurringIssues.mockResolvedValue({ issues: [served] })
    renderPage(bootstrap({ issues: [cached], issueCollectionPaged: true } as Partial<BootstrapData>))
    expect(await screen.findByText('Weekly sync notes')).toBeInTheDocument()
    expect(api.listRecurringIssues).toHaveBeenCalledWith(team.id, expect.any(AbortSignal))
    expect(screen.queryByText('Only in the client cache')).not.toBeInTheDocument()
    const row = screen.getByText('Weekly sync notes').closest('.recurring-issue-row') as HTMLElement
    expect(within(row).getByText('TST-2')).toBeInTheDocument()
    expect(within(row).getByText(/Repeats every week/)).toBeInTheDocument()
    expect(within(row).getByText(/Next due Oct 16/)).toBeInTheDocument()
    expect(within(row).getByText(/2 sub-issues/)).toBeInTheDocument()
    expect(within(row).getByText(/Due Oct 9/)).toBeInTheDocument()
  })

  it('shows the reference app\'s header, empty card and New recurring issue action', async () => {
    api.listRecurringIssues.mockResolvedValue({ issues: [] })
    const user = userEvent.setup()
    const { onNavigateSubPath } = renderPage(bootstrap())
    expect(screen.getByRole('heading', { name: 'Recurring issues' })).toBeInTheDocument()
    expect(screen.getByText(/A new instance is created after each due date passes/)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Docs/ })).toHaveAttribute('target', '_blank')
    expect(await screen.findByText('No recurring issues')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'New recurring issue' }))
    expect(onNavigateSubPath).toHaveBeenCalledWith('new')
  })

  it('stops a schedule from the row menu', async () => {
    const issue = makeIssue({ id: 'served', title: 'Rotate keys', recurrence: 'FREQ=MONTHLY', dueDate: '2026-10-09' })
    // The refetch after stopping no longer lists the issue.
    api.listRecurringIssues.mockResolvedValueOnce({ issues: [issue] }).mockResolvedValue({ issues: [] })
    api.updateIssue.mockResolvedValue({ ...issue, recurrence: undefined })
    const user = userEvent.setup()
    renderPage(bootstrap())
    await screen.findByText('Rotate keys')
    await user.click(screen.getByRole('button', { name: `Recurring issue actions ${issue.identifier}` }))
    expect(await screen.findByRole('menuitem', { name: 'Edit schedule' })).toBeInTheDocument()
    await user.click(screen.getByRole('menuitem', { name: 'Stop recurring' }))
    expect(api.updateIssue).toHaveBeenCalledWith('served', { recurrence: '' })
    await waitFor(() => expect(screen.queryByText('Rotate keys')).not.toBeInTheDocument())
  })

  it('offers a new schedule read in place of an empty state on failure', async () => {
    api.listRecurringIssues.mockRejectedValueOnce(new ApiError('failed', 403)).mockResolvedValue({ issues: [] })
    renderPage(bootstrap({ issues: [] }))
    const error = await screen.findByRole('alert')
    expect(screen.queryByText('No recurring issues')).toBeNull()
    fireEvent.click(within(error).getByRole('button', { name: 'Try again' }))
    expect(await screen.findByText('No recurring issues')).toBeVisible()
    expect(api.listRecurringIssues).toHaveBeenCalledTimes(2)
  })

  it('reports the third schedule failure, recovers and clears a refused schedule', async () => {
    vi.useFakeTimers()
    vi.spyOn(Math, 'random').mockReturnValue(0.5)
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    try {
      const data = bootstrap({ issues: [] })
      api.listRecurringIssues.mockRejectedValue(new ApiError('busy', 503))
      renderPage(data)
      await advance(2250)
      expect(screen.getByRole('alert')).toHaveTextContent('busy')
      api.listRecurringIssues.mockResolvedValue({ issues: [makeIssue({ title: 'Weekly sync', recurrence: 'FREQ=WEEKLY', dueDate: plusDays(3) })] })
      await advance(30_000)
      expect(screen.getByText('Weekly sync')).toBeVisible()
      expect(screen.queryByRole('alert')).toBeNull()
      api.listRecurringIssues.mockRejectedValueOnce(new ApiError('busy', 503)).mockRejectedValue(new ApiError('refused', 404))
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } }))
      await advance(150)
      await advance(60_000)
      expect(screen.queryByText('Weekly sync')).toBeNull()
      expect(api.listRecurringIssues).toHaveBeenCalledTimes(6)
    } finally { vi.restoreAllMocks(); vi.useRealTimers() }
  })

  it.each(['row', 'actions', 'blurred', 'moved', 'removed', 'reset', 'epoch', 'viewer'])('restores the confirmed schedule after a forced reload (%s)', async mode => {
    const data = bootstrap({ issues: [] })
    const item = makeIssue({ title: 'Weekly sync', recurrence: 'FREQ=WEEKLY', dueDate: plusDays(3) })
    let finish!: () => void
    api.listRecurringIssues.mockResolvedValueOnce({ issues: [item] }).mockImplementationOnce(() =>
      new Promise(resolve => { finish = () => resolve({ issues: [{ ...item, title: 'Returned', id: mode === 'removed' ? 'other' : item.id }] }) }))
    const { refresh } = renderPage(data)
    const control = (title: string) => {
      const row = screen.getByText(title).closest<HTMLElement>('.recurring-issue-row')!
      return mode === 'actions' || mode === 'epoch' ? within(row).getByRole('button') : row
    }
    await screen.findByText(item.title)
    const old = control(item.title)
    old.focus()
    expect(old).toHaveFocus()
    if (mode === 'reset') act(() => clearSessionCaches(data.viewer.id, data.workspace.urlKey))
    else if (mode === 'viewer') refresh({ ...data, viewer: { ...viewer, id: 'other' } })
    else if (mode === 'epoch') refresh({ ...data, sync: { schema: 2, authzEpoch: 'next', head: '1', capabilities: [], collections: {}, revision: 0 } })
    else act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    expect(old).not.toBeInTheDocument()
    const other = screen.getByRole('button', { name: 'New recurring issue' })
    if (mode === 'moved' || mode === 'blurred') {
      other.focus()
      expect(other).toHaveFocus()
      if (mode === 'blurred') other.blur()
    }
    const flush = ['row', 'actions', 'reset', 'epoch'].includes(mode) ? undefined : controlAnimationFrames()
    await act(async () => finish())
    if (flush) {
      await screen.findByText('Returned')
      flush()
      expect(mode === 'moved' ? other : document.body).toHaveFocus()
    } else await waitFor(() => expect(control('Returned')).toHaveFocus())
    expect(api.listRecurringIssues).toHaveBeenCalledTimes(2)
  })

  it.each(['restore', 'moved', 'refused'])('checks schedule focus after a prolonged retry (%s)', async mode => {
    const data = bootstrap({ issues: [] })
    const issue = makeIssue({ title: 'Weekly sync', recurrence: 'FREQ=WEEKLY', dueDate: plusDays(3) })
    api.listRecurringIssues.mockResolvedValueOnce({ issues: [issue] }).mockRejectedValue(new ApiError('busy', 503))
    renderPage(data)
    const actions = () => screen.getByRole('button', { name: `Recurring issue actions ${issue.identifier}` })
    await screen.findByText(issue.title)
    actions().focus()
    expect(actions()).toHaveFocus()
    vi.useFakeTimers()
    vi.spyOn(Math, 'random').mockReturnValue(0.5)
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const reload = () => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    try {
      reload()
      await advance(2250)
      expect(screen.getByRole('alert')).toHaveTextContent('busy')
      expect(api.listRecurringIssues).toHaveBeenCalledTimes(4)
      if (mode === 'moved') {
        const other = screen.getByRole('button', { name: 'New recurring issue' })
        other.focus()
        expect(other).toHaveFocus()
        other.blur()
      }
      if (mode === 'refused') api.listRecurringIssues.mockRejectedValueOnce(new ApiError('refused', 403))
      api.listRecurringIssues.mockResolvedValue({ issues: [issue] })
      await advance(30_000)
      if (mode === 'refused') {
        expect(screen.getByRole('alert')).toHaveTextContent('refused')
        reload()
        await advance(0)
      }
      await advance(16)
      expect(actions()).toBeVisible()
      expect(mode === 'restore' ? actions() : document.body).toHaveFocus()
      expect(api.listRecurringIssues).toHaveBeenCalledTimes(mode === 'refused' ? 6 : 5)
    } finally { vi.restoreAllMocks(); vi.useRealTimers() }
  })

  it('retries a busy recurring issue refresh', async () => {
    const data = bootstrap({ issues: [] })
    const issue = makeIssue({ title: 'Weekly sync', recurrence: 'FREQ=WEEKLY', dueDate: plusDays(3) })
    api.listRecurringIssues.mockResolvedValueOnce({ issues: [issue] }).mockRejectedValueOnce(new ApiError('busy', 503)).mockResolvedValue({ issues: [] })
    renderPage(data)
    await screen.findByText('Weekly sync')
    vi.useFakeTimers()
    try {
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } }))
      await act(async () => { await vi.advanceTimersByTimeAsync(150) })
      expect(screen.getByText('Weekly sync')).toBeVisible()
      await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
      expect(screen.getByText('No recurring issues')).toBeVisible()
    } finally { vi.useRealTimers() }
  })

  it('refetches when realtime issue changes reach this team\'s recurring issues', async () => {
    api.listRecurringIssues.mockResolvedValue({ issues: [] })
    const data = bootstrap()
    const view = renderPage(data)
    await waitFor(() => expect(api.listRecurringIssues).toHaveBeenCalledTimes(1))
    const created = makeIssue({ id: 'new-instance', recurrence: 'FREQ=WEEKLY', recurrenceSeriesId: 'series', dueDate: plusDays(7) })
    view.rerender(<MemoryRouter><I18nProvider><RecurringIssuesSettingsPage data={{ ...data, issues: [...data.issues, created] }} team={team} onBack={vi.fn()} onNavigateSubPath={vi.fn()} onReload={vi.fn()}/></I18nProvider></MemoryRouter>)
    await waitFor(() => expect(api.listRecurringIssues).toHaveBeenCalledTimes(2))
    window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: data.workspace.urlKey, force: true } }))
    await waitFor(() => expect(api.listRecurringIssues).toHaveBeenCalledTimes(3))
  })

  it('creates the first instance with its schedule, first due date and sub-issues', async () => {
    api.createRecurringIssue.mockResolvedValue({ issue: makeIssue(), subIssues: [] })
    const user = userEvent.setup({ delay: null })
    const { onNavigateSubPath } = renderPage(bootstrap(), { subPath: 'new' })
    expect(screen.getByRole('heading', { name: 'New recurring issue' })).toBeInTheDocument()
    expect(screen.getByText(/Create the first instance of your recurring issue below/)).toBeInTheDocument()
    expect(screen.getByRole('combobox', { name: 'Change status' })).toHaveTextContent('Triage')
    expect(screen.getByLabelText('First due')).toHaveValue(plusDays(7))
    expect(screen.getByRole('button', { name: 'Create' })).toBeDisabled()
    await user.type(screen.getByRole('textbox', { name: 'Issue title' }), 'Weekly report')
    fireEvent.change(screen.getByLabelText('First due'), { target: { value: plusDays(10) } })
    await user.click(screen.getByRole('combobox', { name: 'Repeat interval' }))
    await user.click(await screen.findByRole('option', { name: '2' }))
    await user.click(screen.getByRole('combobox', { name: 'Repeat unit' }))
    await user.click(await screen.findByRole('option', { name: 'months' }))
    await user.click(screen.getByRole('button', { name: 'Sub-issues' }))
    const composer = screen.getByText('Create sub-issue').closest('section') as HTMLElement
    expect(within(composer).queryByRole('combobox', { name: 'Change team' })).not.toBeInTheDocument()
    await user.type(within(composer).getByRole('textbox', { name: 'Issue title' }), 'Collect numbers')
    await user.click(within(composer).getByRole('button', { name: 'Add sub-issue' }))
    expect(screen.getByText('Collect numbers')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Create' }))
    expect(api.createRecurringIssue).toHaveBeenCalledWith(team.id, {
      title: 'Weekly report',
      description: '',
      stateId: backlog.id,
      priority: 0,
      labelIds: [],
      dueDate: plusDays(10),
      recurrence: 'FREQ=MONTHLY;INTERVAL=2',
      subIssues: [{ title: 'Collect numbers', priority: 0, labelIds: [] }],
    })
    await waitFor(() => expect(onNavigateSubPath).toHaveBeenCalledWith(undefined))
  }, 15000)

  it('offers sub-issues only the labels the recurring issue\'s team can use', async () => {
    const otherTeam = { ...team, id: 'team-ops', key: 'OPS', name: 'Ops' }
    const data = bootstrap({
      teams: [team, otherTeam],
      labels: [
        { id: 'label-workspace', name: 'Bug', color: '#eb5757', resourceType: 'issue' },
        { id: 'label-own', name: 'OwnTeamOnly', color: '#5e6ad2', resourceType: 'issue', scope: team.id },
        { id: 'label-ops', name: 'OpsOnly', color: '#4cb782', resourceType: 'issue', scope: otherTeam.id },
      ],
      labelGroups: [],
    } as Partial<BootstrapData>)
    const user = userEvent.setup({ delay: null })
    renderPage(data, { subPath: 'new' })
    await user.click(screen.getByRole('button', { name: 'Sub-issues' }))
    const composer = screen.getByText('Create sub-issue').closest('section') as HTMLElement
    await user.click(within(composer).getByRole('combobox', { name: 'Change labels' }))
    expect(await screen.findByRole('option', { name: /OwnTeamOnly/ })).toBeInTheDocument()
    expect(screen.getByRole('option', { name: /Bug/ })).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /OpsOnly/ })).not.toBeInTheDocument()
  }, 15000)

  it('converts an existing issue (?fromIssue=) by saving its schedule and first due date onto it', async () => {
    const source = makeIssue({ id: 'source', title: 'Pay invoices', dueDate: plusDays(5), priority: 3 })
    api.updateIssue.mockResolvedValue({ ...source, recurrence: 'FREQ=WEEKLY' })
    window.history.replaceState(null, '', '/workspace/settings/teams/TST/recurring-issues/new?fromIssue=source')
    const user = userEvent.setup()
    renderPage(bootstrap({ issues: [source] }))
    expect(screen.getByRole('heading', { name: 'Make recurring' })).toBeInTheDocument()
    expect(screen.getByRole('textbox', { name: 'Issue title' })).toHaveValue('Pay invoices')
    expect(screen.getByLabelText('First due')).toHaveValue(plusDays(5))
    expect(screen.queryByRole('button', { name: 'Sub-issues' })).not.toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(api.updateIssue).toHaveBeenCalledWith('source', expect.objectContaining({ title: 'Pay invoices', priority: 3, recurrence: 'FREQ=WEEKLY', dueDate: plusDays(5) }))
    expect(api.createRecurringIssue).not.toHaveBeenCalled()
    await waitFor(() => expect(window.location.search).toBe(''))
  })

  it('routes team settings recurring-issues/new to the full page', async () => {
    api.listRecurringIssues.mockResolvedValue({ issues: [] as Issue[] })
    render(<MemoryRouter><I18nProvider><TeamWorkflowSettings data={bootstrap()} team={team} section="recurring-issues" subPath="new" onNavigate={vi.fn()} onReload={vi.fn()}/></I18nProvider></MemoryRouter>)
    expect(screen.getByRole('heading', { name: 'New recurring issue' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Recurring issues/ })).toBeInTheDocument()
  })
})
