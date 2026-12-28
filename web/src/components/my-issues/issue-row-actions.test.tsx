import { MemoryRouter } from 'react-router-dom'
import userEvent from '@testing-library/user-event'
import { controlAnimationFrames } from '@/test/animation-frames'
import { afterEach, describe, expect, it, onTestFinished, vi } from 'vitest'
import { StrictMode } from 'react'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import * as api from '@/lib/api'
import { reportIssueUpdateError } from '@/lib/issue-update-errors'
import { toast } from '@/lib/toast'
import type { TeamSettings, UserSettings } from '@/types/flow'
import { backlog, makeBootstrap, makeIssue, started } from '@/test/fixtures'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { IssueRowActionsProvider } from './issue-row-actions'
import { VirtuosoMockContext } from 'react-virtuoso'
import { PagedIssueList } from '@/components/issue-explorer/paged-issue-list'
import { clearPagedIssueListCache } from '@/components/issue-explorer/paged-issue-list-cache'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { MyIssuesList } from './my-issues-list'
const layout=vi.hoisted(()=>({desktop:false}))
vi.mock('@/hooks/use-desktop-layout',()=>({useDesktopLayout:()=>layout.desktop}))

afterEach(() => { layout.desktop = false })

describe('row context menu', () => {
  it('offers estimates when the row inherits its scale', async () => {
    const issue = makeIssue()
    const data = makeBootstrap({ issues: [issue], teamSettings: {
      [issue.team.id]: { estimateType: 'notUsed', inheritIssueEstimation: true, parentTeamId: 'parent' } as TeamSettings,
      parent: { estimateType: 'fibonacci', estimateAllowZero: true } as TeamSettings,
    } })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    expect(await screen.findByRole('menuitem', { name: /^Estimate/ })).toBeInTheDocument()
  })

  it.each(['static', 'none', 'labels', 'board', 'removed', ' ', '{Enter}', 's', 'p', 'menu'] as const)('keeps actions on the focused issue across page changes (%s)', async mode => {
    layout.desktop = true
    const issue = makeIssue()
    const target = { ...issue.team, id: 'target', name: 'Destination', key: 'DST' }
    const privateTeam = { ...issue.team, id: 'private', name: 'Private', private: true }
    const data = makeBootstrap({ issues: [issue], teams: [issue.team, target, privateTeam] })
    const onUpdateIssue = vi.fn().mockResolvedValue(issue)
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    const overlap = [' ', '{Enter}', 's', 'p', 'menu'].includes(mode), open = vi.fn()
    const other = makeIssue({ id: 'other', identifier: 'TST-2' })
    let repeat = issue
    const items = overlap ? [issue, other] : [issue], values = mode === 'labels' ? ['label-1', 'other'] : ['all']
    onTestFinished(() => { vi.restoreAllMocks(); clearPagedIssueListCache() })
    vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => ({ groups: values.map(value => ({ value, count: overlap ? 3 : items.length })) }))
    vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => query?.cursor ? { items: [repeat], total: 3, hasMore: false }
      : { items: [...items], total: overlap ? 3 : items.length, hasMore: overlap, nextCursor: overlap ? 'next' : undefined })
    render(<StrictMode><I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 480, itemHeight: 44 }}><IssueRowActionsProvider value={{ data, onUpdateIssue }}>
      {mode === 'static' ? <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/>
        : <PagedIssueList data={data} query={{ groupBy: mode === 'labels' ? 'labels' : 'none' }} layout={mode === 'board' ? 'board' : 'list'} onOpenIssueRecord={open} onPropertyChange={open}/>}
    </IssueRowActionsProvider></VirtuosoMockContext.Provider></I18nProvider></StrictMode>)
    const links = () => screen.getAllByRole('link', { name: new RegExp(row.identifier) })
    const link = await waitFor(() => { expect(links()).toHaveLength(overlap ? 2 : values.length); return links().at(-1)! })
    const headers = [...document.querySelectorAll('header')]
    link.focus()
    if (overlap) {
      if (['menu', 's', 'p'].includes(mode)) { fireEvent.contextMenu(link); await screen.findByRole('menu') }
      repeat = other
      fireEvent(window, new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } }))
      await waitFor(() => expect(document.querySelectorAll('[data-issue-row-id="other"]')).toHaveLength(2))
      if (mode !== 'menu') await userEvent.keyboard(mode)
      expect(open).not.toHaveBeenCalled()
      expect(onUpdateIssue).not.toHaveBeenCalled()
      expect(screen.queryByRole('menu')).toBeNull()
      return void expect(link).not.toBeInTheDocument()
    }
    if (mode !== 'static') {
      items.unshift(makeIssue({ id: 'above', identifier: 'TST-0', title: 'Inserted' }))
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } }))
      await waitFor(() => expect(screen.getAllByText('Inserted')).toHaveLength(values.length))
    }
    if (mode === 'board') { expect(links()[0]).toHaveFocus(); return }
    fireEvent.keyDown(document.activeElement!, { key: 'M', code: 'KeyM', ctrlKey: true, shiftKey: true })
    if (mode === 'removed') {
      items.pop()
      fireEvent(window, new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: [issue.id] } }))
      expect(link).not.toBeInTheDocument()
      expect(screen.queryByRole('menu')).toBeNull()
      await waitFor(() => expect(document.activeElement).toHaveAttribute('data-row-focus-fallback'))
      return expect(onUpdateIssue).not.toHaveBeenCalled()
    }
    const search = await screen.findByPlaceholderText('Move to team…')
    expect(screen.queryByText('Private TST')).not.toBeInTheDocument()
    fireEvent.change(search, { target: { value: 'DST' } })
    fireEvent.keyDown(search, { key: 'ArrowDown' })
    fireEvent.keyDown(search, { key: 'Enter' })
    await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(issue.id, { teamId: target.id }))
    expect(link).toHaveAttribute('data-issue-row-id', issue.id)
    if (mode === 'labels') expect(headers.filter(header => header.isConnected)).toHaveLength(2)
  })

  it.each(['blur', 'outside'])('releases an abandoned status read on %s and reads again on focus', async exit => {
    onTestFinished(() => { vi.restoreAllMocks() })
    const read = vi.spyOn(api, 'fetchIssueHistory').mockReturnValueOnce(new Promise(() => {})).mockResolvedValue({ comments: [], activities: [] })
    const issue = issueToExplorerRow(makeIssue({ id: 'abandoned-' + exit }), 'workspace')
    render(<I18nProvider><TooltipProvider delayDuration={0}><MyIssuesList
      groups={[{ id: 'all', label: 'All', issues: [issue] }]}
    /><button>Outside</button></TooltipProvider></I18nProvider>)
    const status = screen.getByLabelText(/Current status is/)
    act(() => status.focus())
    await waitFor(() => expect(read).toHaveBeenCalledTimes(1))
    if (exit === 'outside') {
      await userEvent.click(status)
      expect(await screen.findByRole('dialog')).toBeInTheDocument()
      await userEvent.click(screen.getByText('Outside'))
      await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())
    } else act(() => status.blur())
    await waitFor(() => expect(screen.queryByRole('tooltip')).toBeNull())
    await waitFor(() => expect(read.mock.calls[0][1]?.aborted).toBe(true))
    act(() => status.focus())
    await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
    expect(read.mock.calls[1][1]?.aborted).toBe(false)
  })

  it('keeps the first status press quiet and previews on the next keyboard visit', async () => {
    onTestFinished(() => { vi.restoreAllMocks() })
    const read = vi.spyOn(api, 'fetchIssueHistory').mockResolvedValue({ comments: [], activities: [] })
    const issue = issueToExplorerRow(makeIssue({ id: 'first-status-press' }), 'workspace')
    render(<I18nProvider><MyIssuesList groups={[{ id: 'all', label: 'All', issues: [issue] }]}/></I18nProvider>)
    const status = screen.getByLabelText(/Current status is/)
    fireEvent.pointerDown(status, { pointerType: 'mouse' })
    act(() => status.focus())
    expect(read).not.toHaveBeenCalled()
    fireEvent.pointerCancel(status)
    await userEvent.tab()
    await userEvent.tab({ shift: true })
    expect(status).toHaveFocus()
    expect(screen.getByRole('tooltip')).toBeVisible()
    expect(read).toHaveBeenCalledTimes(1)
  })

  it.each(['pointercancel', 'window blur'])('restores keyboard status previews after %s', async exit => {
    onTestFinished(() => { vi.restoreAllMocks() })
    const read = vi.spyOn(api, 'fetchIssueHistory').mockReturnValueOnce(new Promise(() => {})).mockResolvedValue({ comments: [], activities: [] })
    const issue = issueToExplorerRow(makeIssue({ id: 'status-press-' + exit }), 'workspace')
    render(<I18nProvider><TooltipProvider delayDuration={0}><MyIssuesList
      groups={[{ id: 'all', label: 'All', issues: [issue] }]}
    /><button>Outside</button></TooltipProvider></I18nProvider>)
    const user = userEvent.setup()
    const status = screen.getByLabelText(/Current status is/)
    await user.hover(status)
    await waitFor(() => expect(read).toHaveBeenCalledTimes(1))
    fireEvent.pointerDown(status, { pointerType: 'mouse' })
    act(() => status.focus())
    expect(screen.queryByRole('tooltip')).toBeNull()
    if (exit === 'pointercancel') fireEvent.pointerCancel(status)
    else fireEvent.blur(window)
    await user.unhover(status)
    await waitFor(() => expect(read.mock.calls[0][1]?.aborted).toBe(true))
    for (let visit = 0; visit < 2; visit++) {
      await user.tab()
      expect(status).not.toHaveFocus()
      await user.tab({ shift: true })
      expect(status).toHaveFocus()
      expect(screen.getByRole('tooltip')).toBeVisible()
      expect(read).toHaveBeenCalledTimes(2)
      expect(read.mock.calls[1][1]?.aborted).toBe(false)
    }
  })

  it.each([false, true])('shares the pending status preview when the same row regains focus (search focused: %s)', async search => {
    onTestFinished(() => { vi.restoreAllMocks() })
    let finish!: () => void
    const read = vi.spyOn(api, 'fetchIssueHistory').mockImplementation(() => new Promise(resolve => {
      finish = () => resolve({ comments: [], activities: [] })
    }))
    const nextFrame = controlAnimationFrames()
    const user = userEvent.setup()
    const issue = issueToExplorerRow(makeIssue({ id: 'pending-status-' + search, version: 5 }), 'workspace')
    render(<I18nProvider><TooltipProvider delayDuration={0}><MyIssuesList
      groups={[{ id: 'all', label: 'All', issues: [issue] }]}
    /></TooltipProvider></I18nProvider>)
    const status = screen.getByLabelText(/Current status is/)
    await user.hover(status)
    await waitFor(() => expect(read).toHaveBeenCalledTimes(1))
    await user.click(status)
    expect(await screen.findByRole('dialog')).toBeInTheDocument()
    await waitFor(() => expect(screen.queryByRole('tooltip')).toBeNull())
    if (search) {
      nextFrame()
      expect(screen.getByPlaceholderText('Change status...')).toHaveFocus()
    } else expect(status).toHaveFocus()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(status).toHaveFocus())
    expect(await screen.findByRole('tooltip', {}, { timeout: 5000 })).toBeInTheDocument()
    expect(read).toHaveBeenCalledTimes(1)
    expect(read.mock.calls[0][1]?.aborted).toBe(false)
    await act(async () => finish())
  })

  it('keeps status history during a revision read and replaces it on success or refusal', async () => {
    onTestFinished(() => { vi.restoreAllMocks() })
    const data = makeBootstrap()
    const page = (stateBefore: string) => ({ comments: [], activities: [{
      id: 'change', type: 'state', actor: data.viewer, createdAt: '2026-08-02T00:00:00Z',
      metadata: { stateBefore, state: started.name },
    }] })
    let answer!: (name: string) => void
    let refuse!: () => void
    const read = vi.spyOn(api, 'fetchIssueHistory').mockImplementation(() => new Promise((resolve, reject) => {
      answer = name => resolve(page(name))
      refuse = () => reject(Object.assign(new Error('Forbidden'), { status: 403 }))
    }))
    const view = (version: number, state = started) => <I18nProvider>
      <WorkspaceStoreProvider data={{ ...data }} session={null} account={null}>
        <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [issueToExplorerRow(makeIssue({ id: 'status-refresh', version, state }), 'workspace')] }]}/>
      </WorkspaceStoreProvider>
    </I18nProvider>
    const { rerender } = render(view(1))
    const status = screen.getByLabelText(/Current status is/)
    act(() => status.focus())
    await act(async () => answer('First'))
    expect(screen.getByRole('tooltip')).toHaveTextContent('First1d')
    rerender(view(2))
    expect(read).toHaveBeenCalledTimes(2)
    expect(status).toHaveFocus()
    expect(screen.getByRole('tooltip')).toHaveTextContent('First1d')
    await act(async () => answer('Second'))
    expect(screen.getByRole('tooltip')).toHaveTextContent('Second1d')
    expect(screen.queryByText('First')).toBeNull()
    rerender(view(1))
    expect(screen.getByRole('tooltip')).toHaveTextContent('First1d')
    rerender(view(2))
    expect(screen.getByRole('tooltip')).toHaveTextContent('Second1d')
    expect(read).toHaveBeenCalledTimes(2)
    rerender(view(3))
    await act(async () => refuse())
    expect(screen.queryByText('Second')).toBeNull()
    rerender(view(4))
    for (const change of [
      () => { data.viewer = { ...data.viewer, id: 'next' } },
      () => { data.workspace = { ...data.workspace, id: 'next' } },
      () => { data.sync = { schema: 2, head: '1', authzEpoch: '2', capabilities: [], collections: {}, revision: 1 } },
      () => { act(() => clearSessionCaches(data.viewer.id, data.workspace.urlKey)) },
    ]) {
      await act(async () => answer('Prior'))
      expect(screen.getByRole('tooltip')).toHaveTextContent('Prior1d')
      const count = read.mock.calls.length
      change()
      rerender(view(4))
      expect(screen.queryByText('Prior')).toBeNull()
      expect(read).toHaveBeenCalledTimes(count)
      const trigger = screen.getByLabelText(/Current status is/)
      act(() => trigger.blur())
      act(() => trigger.focus())
      expect(read).toHaveBeenCalledTimes(count + 1)
    }
    await act(async () => answer('Prior'))
    expect(screen.getByRole('tooltip')).toHaveTextContent('Prior1d')
    rerender(view(4, backlog))
    expect(screen.queryByText('Prior')).toBeNull()
    expect(read).toHaveBeenCalledTimes(9)
  })

  it('cancels a pending preview across access changes while the menu owns focus', async () => {
    onTestFinished(() => { vi.restoreAllMocks() })
    const read = vi.spyOn(api, 'fetchIssueHistory').mockReturnValue(new Promise(() => {}))
    const data = makeBootstrap()
    const row = issueToExplorerRow(makeIssue({ id: 'access-refresh' }), 'workspace')
    render(<I18nProvider><WorkspaceStoreProvider data={data} session={null} account={null}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]}/>
    </WorkspaceStoreProvider></I18nProvider>)
    const status = screen.getByLabelText(/Current status is/)
    act(() => status.focus())
    await userEvent.click(status)
    const input = await screen.findByPlaceholderText('Change status...')
    await waitFor(() => expect(input).toHaveFocus())
    expect(read.mock.calls[0][1]?.aborted).toBe(false)
    act(() => clearSessionCaches(data.viewer.id, data.workspace.urlKey))
    expect(read.mock.calls[0][1]?.aborted).toBe(true)
    expect(input).toHaveFocus()
    expect(read).toHaveBeenCalledTimes(1)
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
    expect(read.mock.calls[1][1]?.aborted).toBe(false)
  })

  it('reloads status history for a new revision and ignores an aborted reply', async () => {
    onTestFinished(() => { vi.restoreAllMocks() })
    let finish!: () => void
    const page = { comments: [], activities: [] }
    const read = vi.spyOn(api, 'fetchIssueHistory').mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(page) })).mockResolvedValue(page)
    const view = (version: number) => <I18nProvider><MyIssuesList groups={[{ id: 'all', label: 'All', issues: [issueToExplorerRow(makeIssue({ version }), 'workspace')] }]}/></I18nProvider>
    const { rerender } = render(view(1))
    for (const count of [1, 2]) {
      await userEvent.hover(screen.getByLabelText(/Current status is/))
      await waitFor(() => expect(read).toHaveBeenCalledTimes(count))
      if (count === 1) { rerender(<></>); await act(async () => finish()); rerender(view(1)) }
    }
    rerender(view(2))
    await waitFor(() => expect(read).toHaveBeenCalledTimes(3))
  })

  it('fetches issue detail for a local store summary even when the list is complete', async () => {
    layout.desktop = true
    const issue = makeIssue({ isSummary: true, description: '' })
    const data = makeBootstrap({ issues: [issue], issueCollectionPaged: false })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    const fetchRecord = vi.spyOn(api, 'fetchIssueRecord').mockResolvedValue({ ...issue, isSummary: false, description: 'Full description' })
    try {
      render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
        <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/>
      </IssueRowActionsProvider></I18nProvider>)
      fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
      await waitFor(() => expect(fetchRecord).toHaveBeenCalledExactlyOnceWith(issue.id, expect.any(AbortSignal), data.workspace.urlKey))
    } finally { fetchRecord.mockRestore() }
  })

  it.each([false,true])('keeps subscription and relation removal after the standard actions: %s', async desktop => {
    layout.desktop=desktop
    const issue = makeIssue({ assignee: undefined, parentId: 'parent', subscriberIds: [] })
    const otherTeam = { ...issue.team, id: 'team-2', key: 'NEXT', name: 'Next team' }
    const data = makeBootstrap({ issues: [issue], teams: [issue.team, otherTeam] })
    const onUpdateIssue = vi.fn(async () => data.issues[0])
    const onConvertIssue = vi.fn(async () => undefined)
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue, onConvertIssue }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    expect(await screen.findByText(/^(Subscribe|Unsubscribe)$/)).toBeInTheDocument()
    for (const label of ['More properties', 'Mark as', 'Copy', 'Convert to', 'Make a copy…', 'Move', 'Open in', 'Favorite', 'Remind me', 'Delete']) expect(await screen.findByText(label)).toBeInTheDocument()
    for (const label of ['Assign to me', 'Archive', 'Relations']) expect(screen.queryByText(label)).not.toBeInTheDocument()
    const labels = screen.getAllByRole('menuitem').map(item => item.querySelector('span:not([aria-hidden])')?.textContent)
    expect(labels.slice(labels.indexOf('Mark as'))).toEqual(['Mark as', 'Remove', 'Copy', 'Convert to', 'Make a copy…', 'Move', 'Open in', 'Favorite', 'Subscribe', 'Remind me', 'Delete'])
    fireEvent.click(screen.getByText(/^(Subscribe|Unsubscribe)$/))
    expect(onUpdateIssue).toHaveBeenCalledWith(row.id, { addedSubscriberIds: [data.viewer.id] })
  })

  it('does not offer to remove a sub-issue that the viewer cannot edit, and says why a removal is refused', async () => {
    layout.desktop = true
    const issue = makeIssue()
    const own = makeIssue({ id: 'own', identifier: 'TST-91' })
    const other = makeIssue({ id: 'other', identifier: 'OTH-92', team: { ...issue.team, id: 'other-team' }, creator: { ...issue.creator!, id: 'somebody' } })
    const inherited = { ...other, id: 'inherited', identifier: 'OTH-93', parentId: 'not-loaded' }
    issue.relations = [own, other, inherited].map(item => ({ id: `to-${item.id}`, type: 'parent_of', issueId: issue.id, relatedIssueId: item.id }))
    const data = makeBootstrap({ issues: [issue, own, other, inherited], viewerRole: 'member' })
    data.teamMembers = [{ teamId: issue.team.id, userId: data.viewer.id } as (typeof data.teamMembers)[number]]
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    const remove = vi.spyOn(api, 'deleteRelation').mockRejectedValue(new Error('Refused by the server'))
    const refused = vi.spyOn(toast, 'error')
    try {
      render(<I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue: vi.fn() }}>
        <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()} onContextAction={vi.fn()}/>
      </IssueRowActionsProvider></I18nProvider>)
      fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
      const menu = await screen.findByText('Remove')
      fireEvent.keyDown(menu.closest('[role=menuitem]')!, { key: 'ArrowRight' })
      const item = await screen.findByText('Parent of TST-91')
      expect(screen.getByText('Parent of OTH-93')).toBeInTheDocument()
      expect(screen.queryByText('Parent of OTH-92')).not.toBeInTheDocument()
      fireEvent.click(item)
      await waitFor(() => expect(refused).toHaveBeenCalledWith('Could not remove relation', { description: 'Refused by the server' }))
    } finally { remove.mockRestore(); refused.mockRestore() }
  })
})

it.each([
  ['Copy', 'Copy git branch name', 'copied'],
  ['Copy', 'Copy as prompt', 'copied'],
  ['Copy', 'Copy as prompt', 'copied before failed edit'],
  ['Open in', 'Custom link', 'copied'],
  ['Open in', 'Custom link', 'denied'],
  ['Open in', 'Custom link', 'unavailable'],
])('honors the start preference from the row menu for %s / %s with clipboard %s', async (menu, action, clipboard) => {
  layout.desktop = true
  userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  const launch = vi.spyOn(window, 'open').mockReturnValue(null)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  try {
    const issue = makeIssue({ state: backlog })
    const data = makeBootstrap({ issues: [issue] })
    const branch = action === 'Copy git branch name'
    data.userSettings = { [data.viewer.id]: {
      gitBranchMoveStarted: branch, codingToolMoveStarted: !branch,
      enabledCodingTools: ['customUrl'], customDeepLinkUrlTemplate: 'https://example.test/?q={{prompt}}',
    } as UserSettings }
    const onUpdateIssue = vi.fn().mockResolvedValue(issue)
    if (clipboard === 'copied before failed edit') onUpdateIssue.mockImplementationOnce(async () => {
      const failure = new Error('Conflict')
      reportIssueUpdateError(failure, 'Issue changed in another session')
      throw failure
    })
    const row = issueToExplorerRow(issue, data.workspace.urlKey, data.issues, data)
    render(<MemoryRouter><I18nProvider><IssueRowActionsProvider value={{ data, onUpdateIssue }}>
      <MyIssuesList groups={[{ id: 'all', label: 'All', issues: [row] }]} onPropertyChange={vi.fn()}/>
    </IssueRowActionsProvider></I18nProvider></MemoryRouter>)
    fireEvent.contextMenu(screen.getByRole('link', { name: new RegExp(row.identifier) }))
    fireEvent.keyDown((await screen.findByText(menu)).closest('[role=menuitem]')!, { key: 'ArrowRight' })
    const item = await screen.findByText(action)
    if (clipboard === 'denied') copy.mockRejectedValueOnce(new Error('Clipboard denied'))
    const original = Object.getOwnPropertyDescriptor(navigator, 'clipboard')!
    if (clipboard === 'unavailable') Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    try { await act(async () => { fireEvent.click(item) }) }
    finally { Object.defineProperty(navigator, 'clipboard', original) }
    if (menu === 'Open in') expect(launch).toHaveBeenCalledOnce()
    if (clipboard !== 'unavailable') expect(copy).toHaveBeenCalledOnce()
    if (clipboard === 'denied' || clipboard === 'unavailable') {
      expect(onUpdateIssue).not.toHaveBeenCalled()
      return
    }
    await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledExactlyOnceWith(issue.id, { stateId: started.id }))
    if (clipboard === 'copied before failed edit') {
      expect(success).toHaveBeenCalledExactlyOnceWith('Prompt copied')
      expect(error).toHaveBeenCalledExactlyOnceWith('Issue changed in another session')
    }
  } finally { copy.mockRestore(); launch.mockRestore(); error.mockRestore(); success.mockRestore() }
})
