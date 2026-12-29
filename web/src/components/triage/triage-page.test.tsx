import { TriageHeaderActions } from './triage-actions'
import { ActivityTimeline } from '@/components/activity/activity-timeline'
import { editorViewport } from '@/test/editor-viewport'
import type { Comment } from '@/types/flow'
import { ApiError } from '@/lib/api-client'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import * as filters from '@/components/my-issues/my-issues-filter-menu'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import * as avatars from '@/components/ui/user-avatar'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { backlog, makeBootstrap, makeIssue, started, teammate } from '@/test/fixtures'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import type { BootstrapData, Issue, WorkflowState } from '@/types/flow'
import { TriagePage, type TriagePageProps } from './triage-page'
import { readTriageDisplay, TRIAGE_CHANGED_EVENT, triageDisplayKey, triageState, writeTriageDisplay } from './triage-model'

const api = vi.hoisted(() => ({
  listIssueRecords: vi.fn(),
  updateIssue: vi.fn(),
  createRelation: vi.fn(),
  createComment: vi.fn(),
}))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<object>()), ...api }))

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
const canceled = { id: 'state-canceled', name: 'Canceled', color: '#999', type: 'canceled', position: 3 } as WorkflowState
const day = 86_400_000

function triageIssue(number: number, overrides: Partial<Issue> = {}) {
  return makeIssue({
    id: `issue-${number}`, identifier: `TST-${number}`, number, title: `Triage issue ${number}`, state: backlog, triagedAt: undefined,
    creator: teammate, statusChangedAt: new Date(Date.now() - number * day).toISOString(), createdAt: new Date(Date.now() - number * day).toISOString(), ...overrides,
  })
}

function setup(issues: Issue[], overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    issues: [...issues, makeIssue({ id: 'accepted', identifier: 'TST-99', title: 'Already accepted', state: started })],
    states: [backlog, started, canceled],
    teamSettings: { 'team-1': { triageEnabled: true } } as never,
    favorites: [],
    teamMembers: [],
    ...overrides,
  })
}

function renderPage(props: Partial<TriagePageProps> & { data: BootstrapData }) {
  const team = props.data.teams[0]
  return render(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage team={team} renderIssue={issue => <div data-testid="issue-view">{issue.identifier} view</div>} {...props}/></TooltipProvider></I18nProvider></MemoryRouter>)
}

describe('TriagePage', () => {
  beforeEach(() => {
    globalThis.ResizeObserver = TestResizeObserver as unknown as typeof ResizeObserver
    stubEditorEnvironment()
    localStorage.clear()
    vi.clearAllMocks()
    api.updateIssue.mockImplementation(async (id: string, input: object) => makeIssue({ id, ...input }))
    api.createRelation.mockResolvedValue({})
    api.createComment.mockResolvedValue({})
    api.listIssueRecords.mockReset().mockResolvedValue({ items: [], hasMore: false, total: 0 })
  })
  afterEach(() => { localStorage.clear(); vi.unstubAllGlobals(); vi.restoreAllMocks(); vi.useRealTimers() })

  it.each(['ContextMenu', 'F10'])('restores the triage link after a first %s menu', async key => {
    const issue = triageIssue(1)
    const onSelectIssue = vi.fn()
    renderPage({ data: setup([issue]), onSelectIssue })
    const link = screen.getByText(issue.title).closest('a')!
    act(() => link.focus())
    if (fireEvent.keyDown(link, { key, shiftKey: key === 'F10' })) fireEvent.contextMenu(link)
    expect(screen.getByRole('menu')).toHaveTextContent('Accept')
    await userEvent.keyboard('{Escape}')
    await waitFor(() => expect(link).toHaveFocus())
    expect(screen.queryByRole('menu')).toBeNull()
    expect(onSelectIssue).not.toHaveBeenCalled()
  })

  it('keeps closed triage controls idle and shows a new favorite on first interaction', async () => {
    const menu = vi.spyOn(filters, 'MyIssuesFilterMenu')
    try {
      const data = setup([triageIssue(1)])
      const page = (next: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider><TriagePage data={next} team={next.teams[0]}/></TooltipProvider></I18nProvider></MemoryRouter>
      const view = render(page(data))
      expect(menu).toHaveBeenCalled()
      menu.mockClear()
      view.rerender(page({ ...data, issues: [data.issues[0], makeIssue({ title: 'Other change', state: started })] }))
      expect.soft(menu).not.toHaveBeenCalled()
      view.rerender(page({ ...data, issues: [triageIssue(1, { title: 'Updated in triage' })],
        favorites: [{ userId: data.viewer.id, resourceType: 'triage', resourceId: data.teams[0].id } as BootstrapData['favorites'][number]] }))
      expect(screen.getByLabelText('Remove from favorites')).toBeVisible()
      fireEvent.contextMenu(screen.getByText('Updated in triage').closest('a')!)
      fireEvent.click(await screen.findByRole('menuitem', { name: /Decline/ }))
      expect(await screen.findByText('TST-1 · Updated in triage')).toBeVisible()
    } finally { menu.mockRestore() }
  })

  it('scrolls on first appearance and selection changes, once per selected ID', () => {
    const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
    const data = setup([])
    const first = triageIssue(1), second = triageIssue(2)
    const select = vi.fn()
    const page = (rows: Issue[], id = first.identifier) => <MemoryRouter><I18nProvider><TooltipProvider>
      <TriagePage team={data.teams[0]} data={{ ...data, issues: rows }} selectedIdentifier={id} onSelectIssue={select}/>
    </TooltipProvider></I18nProvider></MemoryRouter>
    const { rerender } = render(page([]))
    expect(scroll).not.toHaveBeenCalled()
    rerender(page([first, second]))
    expect(scroll.mock.contexts).toEqual([screen.getAllByRole('listitem')[0]])
    scroll.mockClear()
    const edit = { ...first, description: 'Edited elsewhere', version: first.version + 1 }
    rerender(page([edit, second]))
    expect(scroll).not.toHaveBeenCalled()
    rerender(page([edit, second], second.identifier))
    expect(scroll.mock.contexts).toEqual([screen.getAllByRole('listitem')[1]])
  })

  it('redraws only the new selection through a queue refresh and removal', () => {
    const draws = vi.spyOn(avatars, 'UserAvatar')
    const issues = Array.from({ length: 20 }, (_, i) => triageIssue(i + 1))
    const data = setup(issues)
    const page = (rows: Issue[]) => <MemoryRouter><I18nProvider><TooltipProvider>
      <TriagePage data={{ ...data, issues: rows }} team={data.teams[0]}/>
    </TooltipProvider></I18nProvider></MemoryRouter>
    const { rerender } = render(page(issues))
    expect(draws).toHaveBeenCalledTimes(20)
    draws.mockClear()
    const first = screen.getAllByRole('listitem')[0]
    act(() => first.focus())
    fireEvent.click(first)
    expect(first).toHaveAttribute('aria-current', 'page')
    expect(draws).toHaveBeenCalledTimes(1)
    draws.mockClear()
    rerender(page(structuredClone(issues.slice(1))))
    expect(screen.getAllByRole('listitem')[0]).toHaveAttribute('aria-current', 'page')
    expect(draws).toHaveBeenCalledTimes(1)
    expect(screen.getAllByRole('listitem')[0]).toHaveFocus()
  })

  it('redraws only the renamed creator’s row in a queue of 500', () => {
    const draws = vi.spyOn(avatars, 'UserAvatar')
    const { viewer } = makeBootstrap()
    const data = setup(Array.from({ length: 500 }, (_, i) => triageIssue(i + 1, { creator: i ? viewer : teammate })))
    const { rerender, container } = renderPage({ data })
    expect(draws).toHaveBeenCalledTimes(500)
    draws.mockClear()
    const users = [viewer, { ...teammate, displayName: 'Fresh name', avatarUrl: '/fresh.png' }]
    rerender(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage data={{ ...data, users }} team={data.teams[0]}/></TooltipProvider></I18nProvider></MemoryRouter>)
    const row = container.querySelector('.flow-triage-row__avatar-slot')!.closest('a')!
    expect.soft(draws).toHaveBeenCalledTimes(1)
    expect.soft(row).toHaveTextContent('Fresh name')
    expect(row.querySelector('img')).toHaveAttribute('src', '/fresh.png')
  })

  it('uses a remote edit and the latest selection order on first interaction', async () => {
    const first = triageIssue(1), second = triageIssue(2)
    const data = setup([first, second])
    const { rerender } = renderPage({ data })
    const edited = { ...first, title: 'New title', creator: { ...teammate, displayName: 'New name', avatarUrl: '/new.png' } }
    const latest = { ...second, version: 42, description: 'Updated elsewhere' }
    const onSelectIssue = vi.fn()
    rerender(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage team={data.teams[0]} data={{ ...data, issues: [edited, latest, triageIssue(3)] }} onSelectIssue={onSelectIssue}/></TooltipProvider></I18nProvider></MemoryRouter>)
    fireEvent.click(screen.getByText(second.title))
    expect(onSelectIssue).toHaveBeenCalledWith(latest, { replace: false, sequence: [first.id, second.id, 'issue-3'] })
    const row = screen.getByText('New title').closest('a')!
    expect(row).toHaveAttribute('href', '/workspace/issue/TST-1/new-title')
    expect(within(row).getByText('New name')).toBeVisible()
    expect(row.querySelector('img')).toHaveAttribute('src', '/new.png')
    fireEvent.contextMenu(row)
    fireEvent.click(await screen.findByRole('menuitem', { name: /Decline/ }))
    expect(await screen.findByText('TST-1 · New title')).toBeVisible()
  })

  it('updates the added label while idle and computes snooze dates when the submenu opens', async () => {
    vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
    renderPage({ data: setup([triageIssue(1, { statusChangedAt: new Date().toISOString() })]) })
    const row = screen.getByRole('listitem')
    fireEvent.pointerEnter(row)
    act(() => vi.advanceTimersByTime(60_000))
    expect(within(row).getByText('1m ago')).toBeVisible()
    fireEvent.contextMenu(row)
    vi.setSystemTime(Date.now() + day)
    fireEvent.click(await screen.findByRole('menuitem', { name: /Snooze/ }))
    fireEvent.click(await screen.findByRole('menuitem', { name: /An hour from now/ }))
    expect(api.updateIssue).toHaveBeenCalledWith('issue-1', { snoozedUntil: new Date(Date.now() + 3_600_000).toISOString() })
  })

  it('keeps Accept open and lets the user cancel it before retrying a failed queue read', async () => {
    const first = triageIssue(1)
    const data = setup([], { issueCollectionPaged: true })
    api.listIssueRecords.mockResolvedValue({ items: [first] })
    renderPage({ data, selectedIdentifier: first.identifier, onSelectIssue: vi.fn(),
      detail: <TriageHeaderActions issue={first} data={data} onDone={vi.fn()}/> })
    await screen.findByText(first.title)
    const user = userEvent.setup()
    await user.keyboard('1')
    const dialog = await screen.findByRole('dialog', { name: /Accept issue/ })
    api.listIssueRecords.mockRejectedValueOnce(new ApiError('Unavailable', 500))
    await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    expect(dialog).toBeVisible()
    await user.click(within(dialog).getByRole('button', { name: 'Cancel' }))
    expect(dialog).not.toBeInTheDocument()
    await user.click(await within(screen.getByRole('list', { name: 'Triage issues' })).findByRole('button', { name: 'Try again' }))
    await screen.findByText(first.title)
    expect(api.listIssueRecords).toHaveBeenCalledTimes(3)
    expect(api.updateIssue).not.toHaveBeenCalled()
  })

  it('preserves an unsent comment edit, menu and scroll through a queue retry', async () => {
    const first = triageIssue(1)
    const data = setup([], { issueCollectionPaged: true })
    const show = editorViewport()
    const user = userEvent.setup()
    const save = vi.fn().mockResolvedValue(undefined)
    const comment = { id: '250', body: 'Original', version: 1, user: data.viewer, createdAt: '2026-09-02T00:00:00Z', reactions: {} } as Comment
    const detail = <div data-testid="scroller"><ActivityTimeline events={[]} comments={[comment]} viewerId={data.viewer.id}
      onReply={vi.fn()} onEdit={save} onDelete={vi.fn()} onReaction={vi.fn()}/></div>
    api.listIssueRecords.mockResolvedValue({ items: [first] })
    const select = vi.fn()
    const page = (next: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider>
      <TriagePage team={next.teams[0]} data={next} selectedIdentifier={first.identifier} onSelectIssue={select} detail={detail}/>
    </TooltipProvider></I18nProvider></MemoryRouter>
    const scroll = vi.spyOn(Element.prototype, 'scrollIntoView')
    const { rerender } = render(page(data))
    const pane = await screen.findByTestId('scroller')
    show([document.getElementById('comment-250')!])
    const options = screen.getByRole('button', { name: 'Comment options' })
    await user.click(options)
    await user.click(await screen.findByRole('menuitem', { name: 'Edit comment' }))
    const box = await screen.findByRole('textbox')
    await user.click(box)
    await user.keyboard('unsent')
    const submit = screen.getByLabelText('Submit comment')
    await user.click(options)
    const menu = await screen.findByRole('menu')
    pane.scrollTop = 331
    scroll.mockClear()
    const force = () => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    api.listIssueRecords.mockRejectedValueOnce(new ApiError('Unavailable', 500))
    force()
    expect(pane).toBeInTheDocument()
    expect(pane.closest('[inert]')).toBeNull()
    expect(save).not.toHaveBeenCalled()
    await within(screen.getByRole('list', { name: 'Triage issues', hidden: true })).findByText('Try again')
    expect(menu).toBeInTheDocument()
    await user.keyboard('{Escape}')
    await user.click(await within(screen.getByRole('list', { name: 'Triage issues' })).findByRole('button', { name: 'Try again' }))
    await screen.findByText(first.title)
    expect(pane.closest('[inert]')).toBeNull()
    expect(pane.scrollTop).toBe(331)
    expect(box).toHaveTextContent('unsent')
    expect(scroll.mock.contexts.filter(el => el instanceof Element && el.hasAttribute('data-triage-row'))).toHaveLength(0)
    expect(select).not.toHaveBeenCalled()
    expect(save).not.toHaveBeenCalled()
    await user.click(box)
    force()
    expect(box).toHaveFocus()
    await screen.findByText(first.title)
    await user.keyboard('j')
    expect(box).toHaveTextContent('j')
    expect(select).not.toHaveBeenCalled()
    await user.click(submit)
    await waitFor(() => expect(save).toHaveBeenCalledOnce())
    force()
    rerender(page({ ...data, viewer: teammate }))
    expect(pane).not.toBeInTheDocument()
  })

  it('keeps the selection through a resync and advances only after confirmed removal', async () => {
    const data = setup([], { issueCollectionPaged: true })
    const first = triageIssue(1), second = triageIssue(2), third = triageIssue(3)
    const select = vi.fn()
    const page = (id: string, next = data) => <MemoryRouter><I18nProvider><TooltipProvider>
      <TriagePage team={next.teams[0]} data={next} selectedIdentifier={id} onSelectIssue={select} detail={<div>Current detail</div>}/>
    </TooltipProvider></I18nProvider></MemoryRouter>
    const force = () => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    api.listIssueRecords.mockResolvedValueOnce({ items: [first, second, third] })
    const { rerender } = render(page(second.identifier))
    await screen.findByText(second.title)
    expect(screen.getByText('Current detail')).toBeVisible()
    let finish!: (value: unknown) => void
    api.listIssueRecords.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    force()
    expect.soft(select).not.toHaveBeenCalled()
    expect(screen.getByText('Current detail').closest('[inert]')).toBeNull()
    finish({ items: [first, { ...second, title: 'Updated title' }, third] })
    await screen.findByText('Updated title')
    expect(screen.getByText('Current detail')).toBeVisible()
    expect(select).not.toHaveBeenCalled()
    api.listIssueRecords.mockRejectedValueOnce(new ApiError('Unavailable', 500))
    force()
    await within(screen.getByRole('list', { name: 'Triage issues' })).findByRole('button', { name: 'Try again' })
    expect(select).not.toHaveBeenCalled()
    const edited = { ...third, title: 'Next title' }
    api.listIssueRecords.mockResolvedValueOnce({ items: [first, edited] })
    force()
    await screen.findByText(edited.title)
    await waitFor(() => expect(select).toHaveBeenCalledExactlyOnceWith(edited, { replace: true, sequence: [first.id, third.id] }))
    rerender(page(third.identifier))
    select.mockClear()
    api.listIssueRecords.mockRejectedValueOnce(new ApiError('Forbidden', 403))
    force()
    await screen.findByRole('button', { name: 'Try again' })
    await waitFor(() => expect(select).toHaveBeenCalledExactlyOnceWith(null, { replace: true, sequence: [] }))
    expect(screen.queryByText('Current detail')).toBeNull()
    api.listIssueRecords.mockResolvedValueOnce({ items: [first] })
    rerender(page(third.identifier, { ...data, viewer: teammate }))
    await screen.findByText(first.title)
    expect(screen.queryByText('Current detail')).toBeNull()
  })

  it('shows the queue alert and retry in the phone layout without dropping the route', async () => {
    const first = triageIssue(1)
    const select = vi.fn()
    const data = setup([], { issueCollectionPaged: true })
    api.listIssueRecords.mockResolvedValueOnce({ items: [first] })
      .mockRejectedValueOnce(new ApiError('Read failed', 500))
      .mockResolvedValueOnce({ items: [first] })
    renderPage({ data, selectedIdentifier: first.identifier, onSelectIssue: select, detail: <div>Issue details</div> })
    const detail = await screen.findByText('Issue details')
    const page = detail.closest('[data-triage-selected]')!
    expect(page).toHaveAttribute('data-triage-selected', 'true')
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
    // Styles show these only where the narrow layout hides the list.
    const notice = page.querySelector<HTMLElement>('.flow-triage-refresh')!
    expect(within(notice).getByRole('status')).toHaveTextContent('Loading triage')
    const alert = await within(notice).findByRole('alert')
    expect(notice.closest('[data-split-view-list]')).toBeNull()
    expect(page).toHaveAttribute('data-triage-selected', 'true')
    expect(select).not.toHaveBeenCalled()
    fireEvent.click(within(alert).getByRole('button', { name: 'Try again' }))
    await screen.findByText(first.title)
    expect(page).toHaveAttribute('data-triage-selected', 'true')
    expect(detail).toBeInTheDocument()
    expect(select).not.toHaveBeenCalled()
    expect(api.listIssueRecords).toHaveBeenCalledTimes(3)
  })

  it.each(['absent', 'refused'])('replaces an initially %s triage route only after the answer', async reason => {
    const data = setup([], { issueCollectionPaged: true })
    const select = vi.fn()
    const other = triageIssue(2)
    if (reason === 'refused') api.listIssueRecords.mockRejectedValueOnce(new ApiError('Denied', 403))
    else api.listIssueRecords.mockResolvedValueOnce({ items: [other] })
    renderPage({ data, selectedIdentifier: 'TST-1', onSelectIssue: select, detail: <div>Missing detail</div> })
    expect(select).not.toHaveBeenCalled()
    await screen.findByText(reason === 'refused' ? 'Try again' : other.title)
    expect(screen.queryByText('Missing detail')).toBeNull()
    await waitFor(() => expect(select).toHaveBeenCalledExactlyOnceWith(null, { replace: true, sequence: reason === 'refused' ? [] : [other.id] }))
  })

  it('offers a retry instead of an empty queue after a failed read', async () => {
    api.listIssueRecords.mockRejectedValueOnce(new Error('failed')).mockResolvedValue({ items: [triageIssue(1)], hasMore: false })
    renderPage({ data: setup([], { issueCollectionPaged: true }) })
    const retry = await screen.findByRole('button', { name: 'Try again' })
    fireEvent.click(retry)
    expect(await screen.findByText('Triage issue 1')).toBeVisible()
    expect(api.listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('renders the reference app two-line rows: title and identifier, creator and when it was added', () => {
    renderPage({ data: setup([triageIssue(1, { dueDate: '2026-12-01' }), triageIssue(2)]) })
    const rows = screen.getAllByRole('listitem')
    expect(document.querySelector('.flow-triage-list__team svg')).toBeInTheDocument()
    expect(rows).toHaveLength(2)
    expect(within(rows[0]).getByText('Triage issue 1')).toBeInTheDocument()
    expect(within(rows[0]).getByText('TST-1')).toBeInTheDocument()
    expect(within(rows[0]).getByText('Teammate')).toBeInTheDocument()
    expect(within(rows[0]).getByText('1d ago')).toBeInTheDocument()
    expect(within(rows[0]).getByText('Dec 1')).toBeInTheDocument()
    expect(rows[0]).toHaveAttribute('href', '/workspace/issue/TST-1/triage-issue-1')
    // No group header, no count in the header, and the accepted issue is not listed.
    expect(screen.queryByText('Already accepted')).toBeNull()
    expect(screen.getByRole('heading', { name: 'Triage' }).parentElement?.textContent).toBe('Triage')
    expect(screen.getByText('2 issues to triage')).toBeInTheDocument()
  })

  it('opens workspace navigation from the phone header', () => {
    const open = vi.fn()
    window.addEventListener('flow:open-sidebar', open)
    renderPage({ data: setup([triageIssue(1)]) })
    fireEvent.click(screen.getByRole('button', { name: 'Open sidebar' }))
    expect(open).toHaveBeenCalledOnce()
    expect(document.querySelector('.flow-triage-page')).toHaveAttribute('data-triage-selected', 'false')
    window.removeEventListener('flow:open-sidebar', open)
  })

  it('persists display options per team and user and orders by them', async () => {
    const user = userEvent.setup()
    const data = setup([triageIssue(1, { priority: 4 }), triageIssue(2, { priority: 1 }), triageIssue(3, { priority: 0 })])
    renderPage({ data })
    const titles = () => screen.getAllByRole('listitem').map(row => within(row).getAllByText(/^Triage issue/)[0].textContent)
    expect(titles()).toEqual(['Triage issue 1', 'Triage issue 2', 'Triage issue 3'])
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    const menu = await screen.findByRole('dialog', { name: 'Display options' })
    await user.click(within(menu).getByRole('button', { name: 'Newest first' }))
    expect(titles()).toEqual(['Triage issue 3', 'Triage issue 2', 'Triage issue 1'])
    await user.click(within(menu).getByRole('button', { name: 'ID' }))
    expect(screen.queryByText('TST-1')).toBeNull()
    const key = triageDisplayKey(data.workspace.id, data.viewer.id, 'team-1')
    expect(readTriageDisplay(key)).toMatchObject({ newestFirst: false, properties: ['dueDate'] })
    await user.click(within(menu).getByRole('combobox', { name: 'Ordering' }))
    await user.click(await screen.findByRole('option', { name: 'Priority' }))
    // Oldest first reverses the natural (urgent first) priority order.
    expect(titles()).toEqual(['Triage issue 3', 'Triage issue 1', 'Triage issue 2'])
    expect(readTriageDisplay(key).ordering).toBe('priority')
  })

  it('hides snoozed issues until Show snoozed is on', async () => {
    const user = userEvent.setup()
    renderPage({ data: setup([triageIssue(1), triageIssue(2, { snoozedUntil: new Date(Date.now() + day).toISOString() })]) })
    expect(screen.getAllByRole('listitem')).toHaveLength(1)
    await user.click(screen.getByRole('button', { name: 'Display options' }))
    await user.click(await screen.findByRole('checkbox', { name: 'Show snoozed' }))
    expect(screen.getAllByRole('listitem')).toHaveLength(2)
  })

  it('clears a visible snooze at the queue deadline before the next minute tick', () => {
    vi.useFakeTimers()
    const data = setup([triageIssue(1, { snoozedUntil: new Date(Date.now() + 5_000).toISOString() }), triageIssue(2)])
    const key = triageDisplayKey(data.workspace.id, data.viewer.id, 'team-1')
    writeTriageDisplay(key, { ...readTriageDisplay(key), showSnoozed: true })
    const draws = vi.spyOn(avatars, 'UserAvatar')
    renderPage({ data })
    expect(document.querySelector('.flow-triage-row__snoozed')).toBeVisible()
    draws.mockClear()
    act(() => vi.advanceTimersByTime(5_000))
    expect(document.querySelector('.flow-triage-row__snoozed')).toBeNull()
    expect(screen.getByText('2 issues to triage')).toBeVisible()
    expect(draws).toHaveBeenCalledTimes(1)
  })

  it('moves with J/K (selecting the first issue first) and returns with Escape', async () => {
    const onSelectIssue = vi.fn()
    const data = setup([triageIssue(1), triageIssue(2)])
    const { rerender } = renderPage({ data, onSelectIssue })
    fireEvent.keyDown(document.body, { key: 'j' })
    expect(onSelectIssue).toHaveBeenLastCalledWith(expect.objectContaining({ id: 'issue-1' }), { replace: false, sequence: ['issue-1', 'issue-2'] })
    rerender(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage data={data} team={data.teams[0]} onSelectIssue={onSelectIssue} selectedIdentifier="TST-1" detail={<div data-testid="issue-view">detail</div>}/></TooltipProvider></I18nProvider></MemoryRouter>)
    expect(screen.getByTestId('issue-view')).toBeInTheDocument()
    expect(screen.getAllByRole('listitem')[0]).toHaveAttribute('aria-current', 'page')
    fireEvent.keyDown(document.body, { key: 'ArrowDown' })
    expect(onSelectIssue).toHaveBeenLastCalledWith(expect.objectContaining({ id: 'issue-2' }), expect.objectContaining({ replace: true }))
    rerender(<MemoryRouter><I18nProvider><TooltipProvider><TriagePage data={data} team={data.teams[0]} onSelectIssue={onSelectIssue} selectedIdentifier="TST-2" detail={<div data-testid="issue-view">detail</div>}/></TooltipProvider></I18nProvider></MemoryRouter>)
    fireEvent.keyDown(document.body, { key: 'k' })
    expect(onSelectIssue).toHaveBeenLastCalledWith(expect.objectContaining({ id: 'issue-1' }), expect.objectContaining({ replace: true }))
    fireEvent.keyDown(document.body, { key: 'Escape' })
    expect(onSelectIssue).toHaveBeenLastCalledWith(null, expect.anything())
  })

  it.each([
    ['accept', { state: started, triagedAt: new Date().toISOString() }],
    ['decline', { state: canceled }],
    ['duplicate', { state: canceled, triagedAt: new Date().toISOString() }],
    ['snooze', { snoozedUntil: new Date(Date.now() + day).toISOString() }],
  ] as const)('selects the next issue once the selected one leaves triage on %s', (_, change) => {
    const onSelectIssue = vi.fn()
    const first = triageIssue(1), second = triageIssue(2)
    const data = setup([first, second])
    const view = (next: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider><TriagePage data={next} team={next.teams[0]} onSelectIssue={onSelectIssue} selectedIdentifier="TST-1" detail={<div/>}/></TooltipProvider></I18nProvider></MemoryRouter>
    const { rerender } = render(view(data))
    const edited = { ...second, title: 'Edited while accepting' }
    rerender(view({ ...data, issues: [{ ...first, ...change }, edited] }))
    expect(onSelectIssue).toHaveBeenLastCalledWith(edited, { replace: true, sequence: [second.id] })
  })

  it.each(['selected', 'unselected', 'external', 'clone', 'snooze', 'exit first', 'return before reply'])('announces one change when an issue leaves Triage (%s)', async (mode) => {
    const first = triageIssue(1), second = triageIssue(2)
    const data = setup([first, second])
    const updated = mode === 'snooze' ? { ...first, snoozedUntil: new Date(Date.now() + day).toISOString() }
      : { ...(mode === 'unselected' ? second : first), state: started }
    const reload = vi.fn(), select = vi.fn(), changed = vi.fn()
    const page = (snapshot: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider>
      <TriagePage data={snapshot} team={data.teams[0]} onReload={reload} onSelectIssue={select} selectedIdentifier={first.identifier} detail={<div/>}/>
    </TooltipProvider></I18nProvider></MemoryRouter>
    const { rerender } = render(page(data))
    window.addEventListener(TRIAGE_CHANGED_EVENT, changed)
    try {
      if (mode !== 'external') {
        let finish!: (result: Issue) => void
        api.updateIssue.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
        fireEvent.contextMenu(screen.getByText(updated.title).closest('a')!)
        if (mode === 'snooze') {
          await userEvent.setup().click(await screen.findByRole('menuitem', { name: /Snooze/ }))
          fireEvent.click(await screen.findByRole('menuitem', { name: /An hour from now/ }))
        } else {
          fireEvent.click(await screen.findByRole('menuitem', { name: /Accept/ }))
          fireEvent.click(await screen.findByRole('button', { name: 'Accept' }))
        }
        await waitFor(() => expect(api.updateIssue).toHaveBeenCalledOnce())
        if (mode === 'exit first' || mode === 'return before reply') {
          rerender(page({ ...data, issues: [updated, second] }))
          expect(changed).toHaveBeenCalledOnce()
          if (mode === 'return before reply') rerender(page(data))
        }
        await act(async () => finish(updated))
        await waitFor(() => expect(reload).toHaveBeenCalledWith(updated))
        expect(api.updateIssue).toHaveBeenCalledOnce()
        expect(reload).toHaveBeenCalledOnce()
      }
      if (mode === 'return before reply') {
        expect(changed).toHaveBeenCalledOnce()
        rerender(page({ ...data, issues: [second] }))
        expect(changed).toHaveBeenCalledTimes(2)
        expect(select).toHaveBeenCalledTimes(2)
        return
      }
      if (mode === 'clone') rerender(page({ ...data, issues: [{ ...first }, second] }))
      rerender(page({ ...data, issues: data.issues.map(issue => issue.id === updated.id ? updated : issue) }))
      if (mode === 'unselected') expect(select).not.toHaveBeenCalled()
      else expect(select.mock.calls).toEqual([[second, { replace: true, sequence: [second.id] }]])
      expect(changed).toHaveBeenCalledOnce()
      if (mode !== 'unselected') {
        rerender(page(data))
        rerender(page({ ...data, issues: [second] }))
        expect(changed).toHaveBeenCalledTimes(2)
      }
    } finally { window.removeEventListener(TRIAGE_CHANGED_EVENT, changed) }
  })

  it.each(['keydown', 'keyup'])('focuses Accept on the first Menu key (%s) after selecting a row by mouse', async phase => {
    const user = userEvent.setup()
    renderPage({ data: setup([triageIssue(1)]), onSelectIssue: vi.fn() })
    const row = screen.getByRole('listitem')
    await user.click(row)
    expect(row).toHaveFocus()
    fireEvent.keyDown(row, { key: 'ContextMenu' })
    if (phase === 'keyup') fireEvent.keyUp(row, { key: 'ContextMenu' })
    fireEvent.contextMenu(row)
    expect(await screen.findByRole('menuitem', { name: /Accept/ })).toHaveFocus()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(row).toHaveFocus())
  })

  it('keeps pointer focus on the menu after a cancelled Menu key', async () => {
    const user = userEvent.setup()
    renderPage({ data: setup([triageIssue(1)]), onSelectIssue: vi.fn() })
    const row = screen.getByRole('listitem')
    await user.click(row)
    fireEvent.keyDown(row, { key: 'ContextMenu' })
    fireEvent.keyUp(row, { key: 'ContextMenu' })
    await user.pointer({ target: row, keys: '[MouseRight]' })
    expect(await screen.findByRole('menu')).toHaveFocus()
    await user.keyboard('{Escape}')
    await waitFor(() => expect(row).toHaveFocus())
  })

  it('offers Accept / Decline / Mark as duplicate / Snooze / Copy URL in the row menu', async () => {
    const user = userEvent.setup()
    const onReload = vi.fn()
    renderPage({ data: setup([triageIssue(1)]), onReload })
    fireEvent.contextMenu(screen.getByRole('listitem'))
    const menu = await screen.findByRole('menu')
    expect(within(menu).getAllByRole('menuitem').map(item => item.textContent)).toEqual(['Accept…1', 'Decline…2', 'Mark as duplicate…3', 'SnoozeH', 'Copy URL⌘⇧,'])
    await user.click(within(menu).getByRole('menuitem', { name: /Decline/ }))
    const dialog = await screen.findByRole('dialog', { name: 'Decline issue…' })
    expect(within(dialog).getByText('TST-1 · Triage issue 1')).toBeInTheDocument()
    await user.type(within(dialog).getByRole('textbox', { name: 'Comment for declining issue' }), 'Not for us')
    await user.click(within(dialog).getByRole('button', { name: 'Decline' }))
    await waitFor(() => expect(api.updateIssue).toHaveBeenCalledWith('issue-1', { stateId: canceled.id, expectedVersion: undefined }))
    expect(api.createComment).toHaveBeenCalledWith('issue-1', 'Not for us')
    await waitFor(() => expect(onReload).toHaveBeenCalled())
  })

  it('snoozes from the row menu presets', async () => {
    const user = userEvent.setup()
    renderPage({ data: setup([triageIssue(1)]) })
    fireEvent.contextMenu(screen.getByRole('listitem'))
    await user.click(await screen.findByRole('menuitem', { name: /Snooze/ }))
    const preset = await screen.findByRole('menuitem', { name: /An hour from now/ })
    expect(screen.getByRole('menuitem', { name: /Custom…/ })).toBeInTheDocument()
    fireEvent.click(preset)
    await waitFor(() => expect(api.updateIssue).toHaveBeenCalledWith('issue-1', { snoozedUntil: expect.any(String) }))
    const until = Date.parse(api.updateIssue.mock.calls[0][1].snoozedUntil)
    expect(until - Date.now()).toBeGreaterThan(55 * 60_000)
  })

  it('opens the create dialog from the empty state', async () => {
    const user = userEvent.setup()
    const onCreateIssue = vi.fn()
    renderPage({ data: setup([]), onCreateIssue })
    expect(screen.getByText('No issues to triage')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Create triage issue' }))
    expect(onCreateIssue).toHaveBeenCalled()
  })

  it('files created issues in the team triage status', () => {
    const teamBacklog = { ...backlog, id: 'team-backlog', teamId: 'team-1' } as WorkflowState
    expect(triageState({ states: [started, teamBacklog] }, 'team-1')?.id).toBe('team-backlog')
    expect(triageState({ states: [started, backlog, teamBacklog] }, 'team-1', 'team-backlog')?.id).toBe('team-backlog')
    expect(triageState({ states: [started] }, 'team-1')).toBeUndefined()
  })

  it('shows the triage-disabled state instead of listing backlog issues', async () => {
    const user = userEvent.setup()
    const onNavigate = vi.fn()
    renderPage({ data: setup([triageIssue(1)], { teamSettings: { 'team-1': { triageEnabled: false } } as never }), onNavigate })
    expect(screen.getByText('Triage is turned off')).toBeInTheDocument()
    expect(screen.queryByRole('listitem')).toBeNull()
    await user.click(screen.getByRole('button', { name: 'Go to triage settings' }))
    expect(onNavigate).toHaveBeenCalledWith('/workspace/settings/teams/TST/triage')
    expect(api.listIssueRecords).not.toHaveBeenCalled()
  })

  it('loads triage from the server with a skeleton in paged workspaces', async () => {
    let resolve: (value: unknown) => void = () => undefined
    api.listIssueRecords.mockReturnValue(new Promise(done => { resolve = done }))
    renderPage({ data: setup([], { issueCollectionPaged: true } as never) })
    expect(screen.getByRole('status', { name: 'Loading triage' })).toBeInTheDocument()
    expect(api.listIssueRecords.mock.calls[0][0]).toMatchObject({ teamId: 'team-1', archived: 'false', filter: { and: [{ field: 'status', operator: 'in', values: ['backlog'] }, { field: 'triagedAt', operator: 'isEmpty' }] } })
    resolve({ items: [triageIssue(5)], hasMore: false, total: 1 })
    expect(await screen.findByText('Triage issue 5')).toBeInTheDocument()
    expect(screen.queryByRole('status', { name: 'Loading triage' })).toBeNull()
  })

  it('opens Add filter with F, without a Status filter', async () => {
    renderPage({ data: setup([triageIssue(1)]) })
    fireEvent.keyDown(document.body, { key: 'f' })
    expect(await screen.findByPlaceholderText(/Add Filter/i)).toBeInTheDocument()
    expect(screen.queryByRole('option', { name: /^Status/ })).toBeNull()
    expect(screen.getByRole('option', { name: /Priority/ })).toBeInTheDocument()
  })
})
