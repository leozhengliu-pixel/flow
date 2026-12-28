import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { desktopInboxLink } from '@/hooks/use-desktop-notifications'
import { parseAppRoute } from '@/lib/app-routes'
import { act, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { fetchInboxNotifications, fetchPulseCapabilities, fetchPulseSummary, listIssueRecords, updateInboxNotification } from '@/lib/api'
import { INBOX_ACTIVITY_EVENT, inboxUnread, useInboxUnread } from '@/lib/inbox-unread'
import { mergeIssueRecords } from '@/lib/issue-detail-cache'
import { RealtimeEventQueue } from '@/lib/realtime-event-queue'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, IssueQueryPage, Notification, NotificationList } from '@/types/flow'

import { InboxNotificationList } from './notification-list'
import { InboxNotificationRow, type InboxNotificationRowData } from './notification-row'
import { InboxAppPage } from './inbox-app-page'
import { usePagedInbox } from './use-paged-inbox'

vi.mock('./notification-row', { spy: true })
vi.mock('@/lib/api', async original => ({
  ...await original<typeof import('@/lib/api')>(),
  fetchInboxNotifications: vi.fn(),
  listIssueRecords: vi.fn(),
  updateInboxNotification: vi.fn(),
  batchNotifications: vi.fn(async () => ({ updated: 0 })),
  fetchPulseSummary: vi.fn(),
  fetchPulseCapabilities: vi.fn(),
  updateUserSettings: vi.fn(),
}))
vi.mock('@/lib/toast', () => ({ toast: { success: vi.fn(), error: vi.fn() } }))
vi.mock('@/components/detail/detail-pane', () => ({ DetailPane: ({ issue, descriptionFallback }: { issue: { title: string; isSummary?: boolean }; descriptionFallback?: React.ReactNode }) => <div data-testid="issue-detail">{issue.isSummary ? descriptionFallback ?? 'Loading issue' : issue.title}</div> }))

const flowActor = { id: 'flow', name: 'Flow', displayName: 'Flow', email: '', active: true } as unknown as Notification['actor']

function notification(overrides: Partial<Notification>): Notification {
  return {
    id: 'n-1', recipientId: viewer.id, type: 'assignment', sourceType: 'issue', sourceId: 'issue-9', actor: teammate,
    category: 'assignments', groupKey: 'n-1', occurrenceCount: 1, latestActorIds: [], favorite: false,
    createdAt: '2026-10-01T06:00:00.000Z', updatedAt: '2026-10-01T06:00:00.000Z',
    ...overrides,
  } as Notification
}

const assignment = notification({ id: 'n-issue', issueId: 'issue-9' })
const dailyPulse = notification({
  id: 'pulse-1', type: 'pulseSummary', category: 'pulse', sourceType: 'pulse', sourceId: '2026-10-01T06:00:00Z', actor: flowActor,
  title: 'Daily Pulse', text: 'Update from Apollo', payload: { schedule: 'daily', updateIds: ['update-1'] },
  createdAt: '2026-10-01T07:00:00.000Z', updatedAt: '2026-10-01T07:00:00.000Z',
})
const pagedIssue = makeIssue({ id: 'issue-9', identifier: 'TST-9', title: 'Paged issue', isSummary: true })

function list(notifications: Notification[], extra: Partial<NotificationList> = {}): NotificationList {
  return { notifications, unreadCount: notifications.filter(item => !item.readAt).length, ...extra }
}

function pagedData(overrides: Partial<BootstrapData> = {}) {
  // The paged bootstrap ships no notifications and only a window of issues.
  return makeBootstrap({ issueCollectionPaged: true, issues: [], notifications: [], reviews: [], comments: {}, userSettings: {}, ...overrides } as Partial<BootstrapData>)
}

function renderInbox(data: BootstrapData, onLoadIssueContext = vi.fn(async () => undefined), pending = false) {
  const noop = vi.fn(async () => undefined)
  const element = (nextData: BootstrapData, nextPending = pending) => (
    <I18nProvider><TooltipProvider>
      <InboxAppPage data={nextData} pending={nextPending} onReload={noop} onOpenIssue={vi.fn()} onDeleteRelation={noop} onCreateSubIssue={noop} onReactIssue={noop} onCreateComment={noop} onEditComment={noop} onDeleteComment={noop} onReactComment={noop} onUploadAttachment={noop} onDeleteAttachment={noop} onLoadIssueContext={onLoadIssueContext}/>
    </TooltipProvider></I18nProvider>
  )
  const view = render(element(data))
  return { ...view, rerenderInbox: (nextData: BootstrapData, nextPending = pending) => view.rerender(element(nextData, nextPending)), onLoadIssueContext }
}

const row = (text: string) => screen.getAllByRole('link').find(item => item.textContent?.includes(text))!

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.clearAllMocks()
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  window.history.replaceState(null, '', '/workspace/inbox')
  inboxUnread.set(0, '')
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([dailyPulse, assignment], { nextCursor: 'cursor-1', hasMore: true }))
  vi.mocked(listIssueRecords).mockResolvedValue({ items: [pagedIssue], hasMore: false, total: 1 } as Awaited<ReturnType<typeof listIssueRecords>>)
  vi.mocked(fetchPulseSummary).mockResolvedValue({ title: 'Daily Pulse', generatedAt: '2026-10-01T06:00:00.000Z', text: '', ai: false, sections: [] })
  vi.mocked(fetchPulseCapabilities).mockResolvedValue({ aiSummaries: false, audio: false })
})
afterEach(() => {
  vi.unstubAllGlobals()
  window.history.replaceState(null, '', '/')
})

describe('paged inbox', () => {
  it('draws only rows changing selection across five arrows and five context replies', async () => {
    const draws = vi.mocked(InboxNotificationRow)
    const issues = Array.from({ length: 50 }, (_, i) => makeIssue({
      id: 'issue-' + i, identifier: 'TST-' + i, title: 'Inbox issue ' + i, isSummary: true,
    }))
    const notices = issues.map(({ id }) => notification({ id: 'notice-' + id, issueId: id, sourceId: id, readAt: assignment.updatedAt }))
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list(notices))
    vi.mocked(listIssueRecords).mockResolvedValue({ items: issues, hasMore: false, total: 50 } as IssueQueryPage)
    const { rerenderInbox, onLoadIssueContext } = renderInbox(pagedData())
    await screen.findByText('Inbox issue 0')
    const links = screen.getAllByRole('link')
    expect(links).toHaveLength(50)
    links[0].focus()
    const loaded = []
    for (let i = 0; i <= 5; i++) {
      await act(async () => { fireEvent.keyDown(document.activeElement!, { key: i ? 'ArrowDown' : 'Enter' }) })
      expect(links[i]).toHaveFocus()
      expect(links[i]).toHaveAttribute('aria-current', 'page')
      expect(onLoadIssueContext).toHaveBeenLastCalledWith(issues[i].id)
      loaded.push({ ...issues[i], isSummary: false, state: { ...issues[i].state } })
      rerenderInbox(pagedData({ issues: [...loaded] }))
      expect(screen.getByTestId('issue-detail')).toHaveTextContent(issues[i].title)
      if (!i) {
        expect(draws).toHaveBeenCalled()
        draws.mockClear()
      }
    }
    expect(onLoadIssueContext).toHaveBeenCalledTimes(6)
    expect(draws.mock.calls.length).toBeLessThanOrEqual(12)
  })

  const reaction = notification({ type: 'documentCommentReaction', sourceType: 'document', payload: { emoji: '👍' } })
  it.each([
    ['title', { title: 'New title' }, {}, '.flow-inbox-row__title', 'New title'],
    ['identifier', { identifier: 'ABC-42' }, {}, '.flow-inbox-row__identifier', 'ABC-42'],
    ['status', { state: { ...pagedIssue.state, name: 'Review' } }, {}, '[title="Review"]', ''],
    ['status color', { state: { ...pagedIssue.state, color: '#404040' } }, {}, 'circle[stroke="#404040"]', ''],
    ['status type', { state: { ...pagedIssue.state, type: 'completed' } }, {}, '.status-glyph__mark', ''],
    ['actor', {}, { actor: { ...teammate, displayName: 'New Person' } }, '[aria-label="New Person"]', 'NP'],
    ['picture', {}, { actor: { ...teammate, avatarUrl: '/new.png' } }, 'img[src="/new.png"]', ''],
    ['read', {}, { readAt: assignment.updatedAt }, '[data-read="true"]', ''],
    ['timestamp', {}, { updatedAt: '2099-01-01T00:00:00Z' }, 'time[title="2099-01-01T00:00:00Z"]', '1m'],
    ['kind', {}, { type: 'mention' }, '.flow-inbox-row__body', 'mentioned you'],
    ['reaction', {}, { payload: { emoji: '🎉' } }, '.flow-inbox-row__body', '🎉'],
    ['count', {}, { occurrenceCount: 3 }, '.flow-inbox-row__body', '3 updates'],
    ['snooze', {}, { snoozedUntil: '2099-01-01T00:00:00Z' }, '.flow-inbox-row', ''],
  ] as const)('updates the same notification immediately on a live %s change', (field, issue, change, selector, text) => {
    const original = field === 'reaction' ? reaction : assignment
    const data = pagedData({ issueCollectionPaged: false, issues: [pagedIssue], notifications: [original] })
    const { container, rerenderInbox } = renderInbox(data)
    const link = screen.getByRole('link')
    if (text) expect(container.querySelector(selector)?.textContent ?? '').not.toContain(text)
    else if (field !== 'snooze') expect(container.querySelector(selector)).toBeNull()
    rerenderInbox({ ...data, issues: [{ ...pagedIssue, ...issue }], notifications: [{ ...original, ...change }] })
    if (field === 'snooze') expect(link).not.toBeInTheDocument()
    else {
      expect(link).toBeInTheDocument()
      const updated = container.querySelector(selector)
      expect(updated).toBeInTheDocument()
      if (text) expect(updated).toHaveTextContent(text)
    }
  })

  it('keeps optional actions current and updates review details and pending state', () => {
    const draws = vi.mocked(InboxNotificationRow)
    const review: InboxNotificationRowData = {
      id: 'review', kind: 'review', title: 'Review', identifier: 'R-1', reviewStatus: 'open',
      actor: 'Person', actorInitials: 'P', body: '', timestamp: assignment.updatedAt, timeLabel: '1h', read: true,
    }
    const actions = { onOpen: vi.fn(), onDelete: vi.fn(), onReadChange: vi.fn(), onSnooze: vi.fn() }
    const optional = () => ({ onCopyIdentifier: vi.fn(), onCopyLink: vi.fn(), onPulseFrequencyChange: vi.fn() })
    const latest = optional()
    const { rerender } = render(<InboxNotificationList notifications={[review]} {...actions} {...optional()}/>)
    const props = draws.mock.lastCall![0]
    draws.mockClear()
    rerender(<InboxNotificationList notifications={[review]} {...actions} {...latest}/>)
    expect(draws).not.toHaveBeenCalled()
    props.onCopyIdentifier!(review)
    props.onCopyLink!(review)
    props.onPulseFrequencyChange!(review, 'weekly')
    expect(latest.onCopyIdentifier).toHaveBeenCalledWith(review)
    expect(latest.onCopyLink).toHaveBeenCalledWith(review)
    expect(latest.onPulseFrequencyChange).toHaveBeenCalledWith(review, 'weekly')

    const link = screen.getByRole('link')
    rerender(<InboxNotificationList notifications={[review]} {...actions} pending={{ review: 'read' }}/>)
    expect(link).toHaveAttribute('aria-disabled', 'true')
    expect(link).toHaveAttribute('aria-busy', 'true')
    expect(draws.mock.lastCall![0].onPulseFrequencyChange).toBeUndefined()
    rerender(<InboxNotificationList notifications={[{ ...review, reviewStatus: 'merged', actorInitials: 'PE' }]} {...actions}/>)
    expect(link).not.toHaveAttribute('aria-disabled')
    expect(within(link).getByTitle('Review merged')).toBeInTheDocument()
    expect(within(link).getByText('PE')).toBeInTheDocument()
  })

  it('reads notifications from the API (paged bootstrap has none) and resolves their issues', async () => {
    renderInbox(pagedData())
    expect(await screen.findByText('Daily Pulse')).toBeInTheDocument()
    expect(within(row('Daily Pulse')).getByText('Update from Apollo')).toBeInTheDocument()
    expect(await screen.findByText('Paged issue')).toBeInTheDocument()
    expect(fetchInboxNotifications).toHaveBeenCalledWith('?limit=50')
    expect(listIssueRecords).toHaveBeenCalledWith(expect.objectContaining({ filter: { field: 'id', operator: 'in', values: ['issue-9'] }, archived: 'all' }), undefined, 'workspace')
    // The sidebar badge follows the server's unread count.
    expect(inboxUnread.state).toEqual({ count: 2, workspaceKey: 'workspace' })
  })

  it('resumes a scroll with the refreshed cursor', async () => {
    let refresh!: (page: NotificationList) => void
    vi.mocked(fetchInboxNotifications)
      .mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'old' }))
      .mockImplementationOnce(() => new Promise(resolve => { refresh = resolve }))
      .mockResolvedValueOnce(list([assignment]))
    renderInbox(pagedData())
    const first = await screen.findByText('Daily Pulse')
    act(() => { window.dispatchEvent(new Event('online')) })
    fireEvent.scroll(first.closest('[role="list"]')!)
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    await act(async () => { refresh(list([dailyPulse], { nextCursor: 'fresh' })) })
    expect(await screen.findByText('Paged issue')).toBeInTheDocument()
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=fresh')
  })

  it('applies row actions to the API rows (mark as read)', async () => {
    vi.mocked(updateInboxNotification).mockImplementation(async (id, input) => ({ ...assignment, id, readAt: input.read ? '2026-10-02T00:00:00.000Z' : undefined }))
    renderInbox(pagedData())
    await screen.findByText('Paged issue')
    expect(row('Paged issue')).toHaveAttribute('data-read', 'false')
    fireEvent.contextMenu(row('Paged issue'))
    await userEvent.setup().click(await screen.findByRole('menuitem', { name: /Mark as read/ }))
    await waitFor(() => expect(updateInboxNotification).toHaveBeenCalledWith('n-issue', { read: true }))
    await waitFor(() => expect(row('Paged issue')).toHaveAttribute('data-read', 'true'))
  })

  it('opening an issue notification loads that issue’s full record into the app', async () => {
    const { onLoadIssueContext } = renderInbox(pagedData())
    await screen.findByText('Paged issue')
    await userEvent.setup().click(row('Paged issue'))
    await waitFor(() => expect(onLoadIssueContext).toHaveBeenCalledWith('issue-9'))
  })

  it('shows the missing issue state when context returns 404 after the summary', async () => {
    const load = vi.fn(async () => undefined).mockRejectedValueOnce(new ApiError('Not found', 404))
    renderInbox(pagedData({ issues: [pagedIssue] }), load)
    await userEvent.click(await screen.findByText('Paged issue'))
    expect(await screen.findByText('Issue is no longer available')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
    expect(load).toHaveBeenCalledOnce()
  })

  it('offers a retry in the open issue when its context request fails', async () => {
    const load = vi.fn(async () => undefined).mockRejectedValueOnce(new TypeError('Failed to fetch'))
    const { rerenderInbox } = renderInbox(pagedData({ issues: [pagedIssue] }), load)
    await userEvent.click(await screen.findByText('Paged issue'))
    const retry = await within(screen.getByTestId('issue-detail')).findByRole('button', { name: 'Retry' })
    expect(load).toHaveBeenCalledTimes(1)
    await userEvent.click(retry)
    expect(load).toHaveBeenCalledTimes(2)
    rerenderInbox(pagedData({ issues: [{ ...pagedIssue, isSummary: false }] }))
    expect(screen.getByTestId('issue-detail')).toHaveTextContent('Paged issue')
  })

  it.each([1, 2])('shows the full issue when a newer summary arrives before context version %i', async firstVersion => {
    const initial = { ...pagedIssue, version: 1 }
    const latest = { ...initial, title: 'Updated issue', version: 2 }
    let data = pagedData({ issues: [initial] })
    let finish!: () => void
    const pending = new Promise<void>(resolve => { finish = resolve })
    const load = vi.fn(async () => {
      const summary = data.issues[0]
      if (summary.version === 1) await pending
      const answer = summary.version === 1 && firstVersion === 1 ? initial : latest
      data = { ...data, issues: mergeIssueRecords(data.issues, [{ ...answer, isSummary: false }]) }
      rerenderInbox(data)
      return undefined
    })
    const { rerenderInbox } = renderInbox(data, load)
    await screen.findByText('Paged issue')
    await userEvent.setup().click(row('Paged issue'))
    expect(screen.getByTestId('issue-detail')).toHaveTextContent('Loading issue')
    data = { ...data, issues: mergeIssueRecords(data.issues, [latest]) }
    rerenderInbox(data)
    await act(async () => finish())
    expect(screen.getByTestId('issue-detail')).toHaveTextContent('Updated issue')
    expect(load).toHaveBeenCalledTimes(firstVersion === 1 ? 2 : 1)
  })

  it('does not keep reading an unchanged summary when the detail is absent', async () => {
    const data = pagedData({ issues: [pagedIssue] })
    const { rerenderInbox, onLoadIssueContext } = renderInbox(data)
    await screen.findByText('Paged issue')
    await userEvent.setup().click(row('Paged issue'))
    rerenderInbox({ ...data, issues: [{ ...pagedIssue }] })
    expect(screen.getByTestId('issue-detail')).toHaveTextContent('Loading issue')
    expect(onLoadIssueContext).toHaveBeenCalledTimes(1)
  })

  it('realtime activity re-reads the first page and adds new notifications on top', async () => {
    renderInbox(pagedData())
    await screen.findByText('Paged issue')
    const fresh = notification({ id: 'n-new', type: 'mention', category: 'mentions', issueId: 'issue-9', createdAt: '2026-10-03T00:00:00.000Z', updatedAt: '2026-10-03T00:00:00.000Z' })
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([fresh, dailyPulse, assignment]))
    act(() => { window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { id: 'e1', type: 'comment.created', actorId: teammate.id } })) })
    await waitFor(() => expect(screen.getAllByRole('link').some(item => item.textContent?.includes('mentioned you'))).toBe(true))
    expect(screen.getByText('Daily Pulse')).toBeInTheDocument()
  })

  it('an access change replaces the loaded rows once and keeps the selection', async () => {
    window.history.replaceState(null, '', '/workspace/inbox?notification=pulse-1')
    renderInbox(pagedData())
    await screen.findByText('Paged issue')
    vi.mocked(fetchInboxNotifications).mockClear()
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([dailyPulse]))
    act(() => {
      for (const id of ['e1', 'e2']) window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { id, type: 'team_member.updated', actorId: viewer.id } }))
    })
    await waitFor(() => expect(screen.queryByText('Paged issue')).not.toBeInTheDocument())
    expect(screen.queryByRole('status', { name: 'Loading notifications' })).not.toBeInTheDocument()
    expect(screen.getByRole('heading', { name: 'Daily Pulse' })).toBeInTheDocument()
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    expect(inboxUnread.state.count).toBe(1)
  })

  it('stops looking up the linked row when a reload omits a snoozed notification', async () => {
    history.replaceState(null, '', desktopInboxLink('workspace', dailyPulse.id))
    renderInbox(pagedData())
    await screen.findByRole('heading', { name: 'Daily Pulse' })
    vi.mocked(fetchInboxNotifications).mockClear().mockImplementation(async query =>
      new URLSearchParams(query).has('id') ? list([{ ...dailyPulse, snoozedUntil: '2099-01-01T00:00:00Z' }]) : list([assignment]))
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(screen.queryByText('Daily Pulse')).toBeNull()
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
  })

  it('keeps the keyboard read while a link is pending and drops the link on rollback', async () => {
    history.replaceState(null, '', desktopInboxLink('workspace', 'off-page'))
    vi.mocked(fetchInboxNotifications).mockImplementation(async query =>
      new URLSearchParams(query).has('id') ? new Promise<NotificationList>(() => {}) : list([dailyPulse, assignment]))
    let fail!: () => void
    vi.mocked(updateInboxNotification).mockImplementationOnce(() => new Promise((_, reject) => { fail = () => reject(new Error('offline')) }))
    renderInbox(pagedData())
    await screen.findByText('Paged issue')
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    row('Daily Pulse').focus()
    fireEvent.keyDown(row('Daily Pulse'), { key: 'ArrowDown' })
    expect.soft(row('Paged issue')).toHaveAttribute('data-read', 'true')
    await act(async () => fail())
    expect(row('Paged issue')).toHaveAttribute('data-read', 'false')
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
  })

  it.each([true, false])('waits for the linked issue summary before reporting availability (found %s)', async found => {
    history.replaceState(null, '', desktopInboxLink('workspace', assignment.id))
    vi.mocked(fetchInboxNotifications).mockImplementation(async query =>
      new URLSearchParams(query).has('id') ? list([assignment]) : list([dailyPulse], { hasMore: true, nextCursor: 'more' }))
    let finish!: (page: IssueQueryPage) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const { onLoadIssueContext } = renderInbox(pagedData())
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledOnce())
    expect(screen.queryByText('Issue is no longer available')).toBeNull()
    expect(screen.getByRole('status', { name: 'Loading notification' })).toBeInTheDocument()
    expect(onLoadIssueContext).toHaveBeenCalledWith(assignment.issueId)
    await act(async () => finish({ items: found ? [pagedIssue] : [], hasMore: false, total: Number(found) }))
    expect(screen.queryByRole('status', { name: 'Loading notification' })).toBeNull()
    if (found) expect(row('Paged issue')).toBeVisible()
    else expect(screen.getByText('Issue is no longer available')).toBeVisible()
  })

  it.each(['visible', 'snoozed', 'deleted', 'forbidden'])('rechecks one off-page link on refresh when %s', async state => {
    history.replaceState(null, '', desktopInboxLink('workspace', dailyPulse.id))
    const lookup = vi.fn().mockResolvedValueOnce(list([dailyPulse])).mockImplementation(async () => {
      if (state === 'forbidden') throw new Error('Forbidden')
      return list([{ ...dailyPulse, ...(state === 'snoozed' ? { snoozedUntil: '2099-01-01T00:00:00Z' }
        : state === 'deleted' ? { deletedAt: '2026-10-01T08:00:00Z' } : {}) }])
    })
    vi.mocked(fetchInboxNotifications).mockImplementation(async query =>
      new URLSearchParams(query).get('id') === dailyPulse.id ? lookup() : list([assignment], { hasMore: true, nextCursor: 'more' }))
    renderInbox(pagedData())
    await screen.findByRole('heading', { name: 'Daily Pulse' })
    for (let refresh = 1; refresh <= 2; refresh++) {
      await act(async () => { window.dispatchEvent(new Event('online')) })
      expect(Boolean(screen.queryByRole('heading', { name: 'Daily Pulse' }))).toBe(state === 'visible')
      expect(lookup).toHaveBeenCalledTimes(state === 'visible' ? refresh + 1 : 2)
    }
  })

  it('opens a linked notification outside the first page', async () => {
    const data = pagedData()
    const address = new URL(desktopInboxLink(data.workspace.urlKey, dailyPulse.id), location.origin)
    expect(parseAppRoute(address.pathname, address.search)).toMatchObject({ kind: 'inbox' })
    window.history.replaceState(null, '', address)
    vi.mocked(fetchInboxNotifications).mockImplementation(async query =>
      new URLSearchParams(query).get('id') === dailyPulse.id ? list([dailyPulse]) : list([assignment], { hasMore: true, nextCursor: 'more' }))
    renderInbox(data)
    expect(await screen.findByRole('heading', { name: 'Daily Pulse' })).toBeInTheDocument()
  })

  it('keeps a ?notification= selection while the first page loads', async () => {
    window.history.replaceState(null, '', '/workspace/inbox?notification=pulse-1')
    renderInbox(pagedData())
    expect(await screen.findByRole('heading', { name: 'Daily Pulse' })).toBeInTheDocument()
  })

  it('displays resolved rows while workspace bootstrap is still pending', async () => {
    renderInbox(pagedData(), undefined, true)
    expect(await screen.findByText('Daily Pulse')).toBeInTheDocument()
    expect(await screen.findByText('Paged issue')).toBeInTheDocument()
    expect(screen.queryByRole('status', { name: 'Loading notifications' })).not.toBeInTheDocument()
  })

  it('displays the empty state while workspace bootstrap is still pending', async () => {
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([]))
    renderInbox(pagedData(), undefined, true)
    expect(await screen.findByText('No notifications')).toBeInTheDocument()
    expect(screen.queryByRole('status', { name: 'Loading notifications' })).not.toBeInTheDocument()
  })

  it('displays the retry error state when the notification page fails while bootstrap is pending', async () => {
    vi.mocked(fetchInboxNotifications).mockRejectedValueOnce(new Error('network error'))
    renderInbox(pagedData(), undefined, true)
    expect(await screen.findByRole('alert')).toHaveTextContent('Unable to load notifications')
    expect(screen.getByRole('button', { name: 'Try again' })).toBeInTheDocument()
    expect(screen.queryByRole('status', { name: 'Loading notifications' })).not.toBeInTheDocument()
  })

  it('discards in-flight notification results if the active viewer or workspace changes', async () => {
    let resolveFirst!: (value: NotificationList) => void
    const otherNotification = notification({ id: 'n-other', recipientId: 'user-2', type: 'mention', category: 'mentions', title: 'Other workspace notice', text: 'Fresh notice', issueId: undefined })
    vi.mocked(fetchInboxNotifications)
      .mockImplementationOnce(() => new Promise<NotificationList>(resolve => { resolveFirst = resolve }))
      .mockResolvedValueOnce(list([otherNotification]))
    const firstData = pagedData()
    const { rerenderInbox } = renderInbox(firstData, undefined, true)
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(1))
    // Switch both active viewer and workspace before the first request settles.
    const nextData = pagedData({
      viewer: { ...viewer, id: 'user-2' },
      workspace: { ...firstData.workspace, id: 'ws-2', urlKey: 'other-workspace', name: 'Other' },
    })
    rerenderInbox(nextData, true)
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(2))
    await act(async () => { resolveFirst(list([dailyPulse, assignment])) })
    expect(await screen.findByText('Other workspace notice')).toBeInTheDocument()
    expect(screen.queryByText('Daily Pulse')).not.toBeInTheDocument()
    expect(screen.queryByText('Paged issue')).not.toBeInTheDocument()
  })
})

describe('usePagedInbox', () => {
  const inbox = { enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }

  it('reloads a failed inbox page when the browser comes online', async () => {
    vi.mocked(fetchInboxNotifications).mockRejectedValueOnce(new Error('offline'))
    const { result, unmount } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(result.current.error).toBe(true))
    act(() => { window.dispatchEvent(new Event('online')) })
    await waitFor(() => expect(result.current.notifications).toEqual([dailyPulse, assignment]))
    expect(result.current.error).toBe(false)
    expect(inboxUnread.state.count).toBe(2)
    unmount()
    act(() => { window.dispatchEvent(new Event('online')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
  })

  it('waits with the next page while a reconnect refreshes the list, and pages again if that fails', async () => {
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'cursor-1', hasMore: true }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(result.current.hasMore).toBe(true))
    let failRefresh!: (reason: unknown) => void
    vi.mocked(fetchInboxNotifications)
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockImplementationOnce(() => new Promise((_, reject) => { failRefresh = reject }))
    act(() => { void result.current.loadMore() })
    act(() => { window.dispatchEvent(new Event('online')) })
    await act(async () => { await result.current.loadMore() })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
    await act(async () => { failRefresh(new Error('offline')) })
    await act(async () => { await result.current.loadMore() })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(4)
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=cursor-1')
  })

  it('resumes an interrupted next page once with the cursor from reconnect', async () => {
    let stale!: (page: NotificationList) => void
    let refresh!: (page: NotificationList) => void
    vi.mocked(fetchInboxNotifications)
      .mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'old' }))
      .mockImplementationOnce(() => new Promise(resolve => { stale = resolve }))
      .mockImplementationOnce(() => new Promise(resolve => { refresh = resolve }))
      .mockResolvedValueOnce(list([assignment]))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(result.current.hasMore).toBe(true))
    act(() => { void result.current.loadMore() })
    expect(result.current.loadingMore).toBe(true)
    act(() => { window.dispatchEvent(new Event('online')) })
    await act(async () => { await result.current.loadMore() })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
    await act(async () => { refresh(list([dailyPulse], { nextCursor: 'fresh' })) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(4)
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=fresh')
    await act(async () => { stale(list([notification({ id: 'stale' })])) })
    expect(result.current.notifications).toEqual([dailyPulse, assignment])
    expect(result.current.loadingMore).toBe(false)
  })

  it('refreshes the unread badge on reconnect with the inbox closed', async () => {
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(list([dailyPulse]))
    const { result } = renderHook(() => useInboxUnread('workspace', true))
    await waitFor(() => expect(result.current).toBe(1))
    act(() => { window.dispatchEvent(new Event('online')) })
    await waitFor(() => expect(result.current).toBe(2))
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=1')
  })

  it.each(['same', 'newer', 'earlier'])('checks the summary read against the reconnect event (%s)', async order => {
    let answer!: (page: IssueQueryPage) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    const eventId = 'reconnect'
    const announce = () => fireEvent(window, new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: 'workspace', force: true, eventId, reconnect: true },
    }))
    if (order !== 'earlier') announce()
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    if (order === 'earlier') announce()
    const activity = (type: string, id: string) => fireEvent(window, new CustomEvent(INBOX_ACTIVITY_EVENT, {
      detail: { type, id, aggregateId: pagedIssue.id, actorId: teammate.id },
    }))
    if (order === 'newer') activity('issue.updated', 'edit')
    await act(async () => { activity('resync', eventId) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    expect(listIssueRecords).toHaveBeenCalledTimes(order === 'same' ? 1 : 2)
    const incoming = order === 'same' ? pagedIssue : { ...pagedIssue, title: 'Older title' }
    await act(async () => { answer({ items: [incoming], hasMore: false, total: 1 }) })
    expect(result.current.issues).toEqual([pagedIssue])
  })

  it('keeps the current summary read when a list refresh has no Inbox event', async () => {
    let answer!: (page: IssueQueryPage) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    fireEvent(window, new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } }))
    await act(async () => { answer({ items: [pagedIssue], hasMore: false, total: 1 }) })
    expect(result.current.issues).toEqual([pagedIssue])
  })

  it('ignores a pending summary when a live edit lands before the next notification page', async () => {
    let answer!: (page: IssueQueryPage) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    fireEvent(window, new CustomEvent(INBOX_ACTIVITY_EVENT, {
      detail: { type: 'issue.updated', aggregateId: pagedIssue.id, actorId: teammate.id },
    }))
    await act(async () => { answer({ items: [{ ...pagedIssue, title: 'Older title' }], hasMore: false, total: 1 }) })
    expect(result.current.issues).toEqual([])
    await act(async () => { await result.current.reload() })
    expect(result.current.issues).toEqual([pagedIssue])
  })

  it.each(['before', 'after'])('resolves the issue when the old summary arrives %s the reloaded page', async order => {
    let answerIssue!: (page: IssueQueryPage) => void
    let answerReload!: (page: NotificationList) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { answerIssue = resolve }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    vi.mocked(fetchInboxNotifications).mockImplementationOnce(() => new Promise(resolve => { answerReload = resolve }))
    act(() => { void result.current.reload() })
    const stale = { items: [{ ...pagedIssue, title: 'Old title' }], hasMore: false, total: 1 }
    if (order === 'before') {
      await act(async () => { answerIssue(stale) })
      expect(result.current.issues).toEqual([])
    }
    await act(async () => { answerReload(list([assignment])) })
    expect(result.current.notifications).toEqual([assignment])
    if (order === 'after') await act(async () => { answerIssue(stale) })
    expect(result.current.issues).toEqual([pagedIssue])
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('resolves the issue on the next successful reload after a failed reload', async () => {
    let answerIssue!: (page: IssueQueryPage) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise(resolve => { answerIssue = resolve }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    vi.mocked(fetchInboxNotifications).mockRejectedValueOnce(new Error('network error'))
    await act(async () => { await result.current.reload() })
    expect(result.current.error).toBe(true)
    await act(async () => { answerIssue({ items: [pagedIssue], hasMore: false, total: 1 }) })
    expect(result.current.issues).toEqual([])
    await act(async () => { await result.current.reload() })
    expect(result.current.error).toBe(false)
    expect(result.current.issues).toEqual([pagedIssue])
  })

  it('asks only once for an issue left out of the answer while the page stays open', async () => {
    vi.mocked(listIssueRecords).mockResolvedValueOnce({ items: [], hasMore: false, total: 0 })
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    act(() => { result.current.replace({ ...assignment, favorite: true }) })
    expect(result.current.issues).toEqual([])
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
  })

  it('keeps an answered issue across reloads', async () => {
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(result.current.issues).toEqual([pagedIssue]))
    await act(async () => { await result.current.reload() })
    expect(result.current.issues).toEqual([pagedIssue])
    expect(listIssueRecords).toHaveBeenCalledTimes(1)
  })

  it('keeps the new answer when an older request fails', async () => {
    let failIssue!: (reason: Error) => void
    vi.mocked(listIssueRecords).mockImplementationOnce(() => new Promise((_, reject) => { failIssue = reject }))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    await act(async () => { await result.current.reload() })
    expect(result.current.issues).toEqual([pagedIssue])
    await act(async () => { failIssue(new Error('network error')) })
    await act(async () => { await result.current.reload() })
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('retries a failed issue request when the row changes', async () => {
    vi.mocked(listIssueRecords).mockRejectedValueOnce(new Error('network error'))
    const { result } = renderHook(() => usePagedInbox(inbox))
    await waitFor(() => expect(listIssueRecords).toHaveBeenCalledTimes(1))
    await act(async () => { result.current.replace({ ...assignment, favorite: true }) })
    expect(result.current.issues).toEqual([pagedIssue])
    expect(listIssueRecords).toHaveBeenCalledTimes(2)
  })

  it('pages with the cursor and merges realtime patches from the app', async () => {
    const second = notification({ id: 'n-old', createdAt: '2026-09-01T00:00:00.000Z', updatedAt: '2026-09-01T00:00:00.000Z' })
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'cursor-1', hasMore: true })).mockResolvedValueOnce(list([second], { hasMore: false }))
    const { result, rerender } = renderHook(({ live }) => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live, loadedIssues: [] }), { initialProps: { live: [] as Notification[] } })
    await waitFor(() => expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1']))
    expect(result.current.hasMore).toBe(true)
    await act(async () => { await result.current.loadMore() })
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=cursor-1')
    expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1', 'n-old'])
    expect(result.current.hasMore).toBe(false)
    // A realtime notification patch (app data.notifications) replaces the row.
    rerender({ live: [{ ...dailyPulse, readAt: '2026-10-02T00:00:00.000Z' }] })
    await waitFor(() => expect(result.current.notifications.find(item => item.id === 'pulse-1')?.readAt).toBe('2026-10-02T00:00:00.000Z'))
  })

  it('keeps a mixed edit on the viewer deadline even if the last actor is remote', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, viewerId: viewer.id, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    const queue = new RealtimeEventQueue()
    for (const actorId of [viewer.id, teammate.id]) {
      const entity = makeIssue()
      queue.push({ id: actorId, actorId, type: 'issue.updated', aggregateId: entity.id, payload: { entity }, createdAt: entity.updatedAt }, 10)
    }
    expect(queue.length).toBe(1)
    const read = vi.mocked(fetchInboxNotifications).mockClear()
    vi.useFakeTimers()
    try {
      await act(async () => {
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
        await vi.advanceTimersByTimeAsync(500)
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: queue.shift() }))
        await vi.advanceTimersByTimeAsync(500)
      })
      expect(read).toHaveBeenCalledTimes(2)
    } finally { vi.useRealTimers() }
  })

  it('replaces the loaded window on a hidden issue removal including sub-issues', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.notifications).toHaveLength(2))
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([dailyPulse]))
    vi.useFakeTimers()
    try {
      await act(async () => {
        const detail = { type: 'issue.deleted', aggregateId: 'parent', actorId: teammate.id, payload: { issueIds: ['parent', assignment.issueId] } }
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail }))
        await vi.advanceTimersByTimeAsync(500)
      })
      expect(result.current.notifications.map(item => item.id)).toEqual([dailyPulse.id])
    } finally { visibility.mockRestore(); vi.useRealTimers() }
  })

  it.each(['action', 'notification'])('keeps the viewer %s when a slower first page also adds a row', async kind => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, viewerId: viewer.id, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    let finish!: (value: NotificationList) => void
    vi.mocked(fetchInboxNotifications).mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const entity = { ...dailyPulse, readAt: '2026-10-03T00:00:00.000Z' }
    const fresh = notification({ id: 'new' })
    vi.useFakeTimers()
    try {
      await act(async () => {
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
        await vi.advanceTimersByTimeAsync(500)
      })
      act(() => {
        if (kind === 'action') result.current.replace(entity)
        else window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'notification.updated', actorId: viewer.id, payload: { entity } } }))
      })
      await act(async () => { finish(list([fresh, dailyPulse, assignment])) })
      expect(result.current.notifications).toEqual([fresh, entity, assignment])
    } finally { vi.useRealTimers() }
  })

  it('keeps the new rows and count when a reload overtakes a first page', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    let finish!: (value: NotificationList) => void
    vi.mocked(fetchInboxNotifications).mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValue(list([dailyPulse]))
    vi.useFakeTimers()
    try {
      await act(async () => {
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
        await vi.advanceTimersByTimeAsync(500)
      })
      await act(async () => { await result.current.reload() })
      await act(async () => { finish(list([dailyPulse, assignment])) })
      expect(result.current.notifications).toEqual([dailyPulse])
      expect(inboxUnread.state.count).toBe(1)
    } finally { vi.useRealTimers() }
  })

  it('keeps a newer first page when an older reload finishes last', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    const fresh = notification({ id: 'new' })
    let finish!: (value: NotificationList) => void
    vi.mocked(fetchInboxNotifications).mockImplementationOnce(() => new Promise(resolve => { finish = resolve })).mockResolvedValue(list([fresh, dailyPulse]))
    vi.useFakeTimers()
    try {
      act(() => { void result.current.reload() })
      await act(async () => {
        window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
        await vi.advanceTimersByTimeAsync(500)
      })
      expect(result.current.notifications[0]).toEqual(fresh)
      const favorite = { ...fresh, favorite: true }
      act(() => result.current.replace(favorite))
      await act(async () => { finish(list([dailyPulse])) })
      expect(result.current.notifications).toEqual([favorite, dailyPulse])
      expect(inboxUnread.state.count).toBe(2)
    } finally { vi.useRealTimers() }
  })

  it('reads the waiting agent reply after a first page fails', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    let fail!: () => void
    const read = vi.mocked(fetchInboxNotifications).mockClear()
      .mockImplementationOnce(() => new Promise((_, reject) => { fail = () => reject(new Error('Offline')) }))
      .mockResolvedValue(list([{ ...dailyPulse, title: 'New reply' }]))
    vi.useFakeTimers()
    try {
      await act(async () => {
        for (const type of ['comment.created', 'agent_task.replied']) {
          window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type, actorId: teammate.id } }))
          await vi.advanceTimersByTimeAsync(500)
        }
        fail()
        await vi.advanceTimersByTimeAsync(2500)
      })
      expect(read).toHaveBeenCalledTimes(2)
      expect(result.current.notifications[0].title).toBe('New reply')
    } finally { vi.useRealTimers() }
  })

  it('combines live first pages, finishes the last read and catches up after hiding', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.notifications).toHaveLength(2))
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    const read = vi.mocked(fetchInboxNotifications).mockClear()
    const change = () => window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    vi.useFakeTimers()
    try {
      for (let i = 0; i < 20; i++) {
        read.mockResolvedValue(list([{ ...dailyPulse, title: String(i) }]))
        change()
        await advance(500)
        if (i === 7) expect(read.mock.calls.length).toBeGreaterThan(1)
      }
      await advance(2500)
      expect(read.mock.calls.length).toBeLessThanOrEqual(6)
      expect(result.current.notifications.find(item => item.id === dailyPulse.id)?.title).toBe('19')
      read.mockClear()
      visibility.mockReturnValue('hidden')
      change()
      await advance(4000)
      change()
      await advance(1000)
      expect(read).not.toHaveBeenCalled()
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(3000)
      expect(read).toHaveBeenCalledOnce()
    } finally { visibility.mockRestore(); vi.useRealTimers() }
  })

  it('finishes a slow first page before reading the final comment and keeps own changes immediate', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, viewerId: viewer.id, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.notifications).toHaveLength(2))
    let finish!: (value: NotificationList) => void
    const read = vi.mocked(fetchInboxNotifications).mockClear()
      .mockImplementationOnce(() => new Promise<NotificationList>(resolve => { finish = resolve }))
      .mockResolvedValue(list([{ ...dailyPulse, title: 'Final' }]))
    const change = (detail: object) => window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail }))
    vi.useFakeTimers()
    try {
      await act(async () => {
        for (let i = 0; i < 6; i++) {
          change({ type: 'comment.created', actorId: teammate.id })
          await vi.advanceTimersByTimeAsync(500)
        }
      })
      expect(read).toHaveBeenCalledOnce()
      await act(async () => { finish(list([dailyPulse])); await vi.advanceTimersByTimeAsync(0) })
      expect(read).toHaveBeenCalledTimes(2)
      expect(result.current.notifications.find(item => item.id === dailyPulse.id)?.title).toBe('Final')
      const entity = { ...dailyPulse, readAt: '2026-10-03T00:00:00.000Z' }
      act(() => { change({ type: 'notification.updated', actorId: viewer.id, payload: { entity } }) })
      expect(result.current.notifications.find(item => item.id === dailyPulse.id)).toEqual(entity)
      await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
      expect(read).toHaveBeenCalledTimes(2)
    } finally { vi.useRealTimers() }
  })

  it('bounds the wait for a stalled first page and ignores its late answer', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.notifications).toHaveLength(2))
    let finish!: (value: NotificationList) => void
    const read = vi.mocked(fetchInboxNotifications).mockClear()
      .mockImplementationOnce(() => new Promise<NotificationList>(resolve => { finish = resolve }))
      .mockResolvedValue(list([{ ...dailyPulse, title: 'Final' }]))
    const change = () => window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
    vi.useFakeTimers()
    try {
      await act(async () => { change(); await vi.advanceTimersByTimeAsync(500); change(); await vi.advanceTimersByTimeAsync(3000) })
      expect(read).toHaveBeenCalledTimes(2)
      await act(async () => { finish(list([dailyPulse])); await vi.advanceTimersByTimeAsync(3000) })
      expect(read).toHaveBeenCalledTimes(2)
      expect(result.current.notifications.find(item => item.id === dailyPulse.id)?.title).toBe('Final')
    } finally { vi.useRealTimers() }
  })

  it('reads twice for a thousand access changes and shows the last state', async () => {
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.notifications).toHaveLength(2))
    vi.mocked(fetchInboxNotifications).mockClear()
    vi.useFakeTimers()
    try {
      let current = list([assignment])
      vi.mocked(fetchInboxNotifications).mockImplementation(async () => current)
      const changed = () => window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { id: 'e', type: 'team_member.updated', actorId: teammate.id } }))
      // The first change counts at once.
      await act(async () => { changed(); await vi.advanceTimersByTimeAsync(0) })
      expect(result.current.notifications.map(item => item.id)).toEqual(['n-issue'])
      await act(async () => {
        for (let index = 1; index < 1000; index++) { changed(); await vi.advanceTimersByTimeAsync(1) }
      })
      current = list([dailyPulse])
      expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
      await act(async () => { await vi.advanceTimersByTimeAsync(4001) })
      expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1'])
      await act(async () => { await vi.advanceTimersByTimeAsync(20_000) })
      expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    } finally { vi.useRealTimers() }
  })

  it('goes on past a first page without readable rows', async () => {
    vi.mocked(fetchInboxNotifications)
      .mockResolvedValueOnce(list([], { unreadCount: 1, nextCursor: 'cursor-1', hasMore: true }))
      .mockResolvedValueOnce(list([], { unreadCount: 1, nextCursor: 'cursor-2', hasMore: true }))
      .mockResolvedValueOnce(list([dailyPulse], { hasMore: false }))
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1'])
    expect(vi.mocked(fetchInboxNotifications).mock.calls.map(call => call[0])).toEqual(['?limit=50', '?limit=50&cursor=cursor-1', '?limit=50&cursor=cursor-2'])
  })

  it('goes on past a next page without readable rows', async () => {
    vi.mocked(fetchInboxNotifications)
      .mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'cursor-1', hasMore: true }))
      .mockResolvedValueOnce(list([], { nextCursor: 'cursor-2', hasMore: true }))
      .mockResolvedValueOnce(list([assignment], { hasMore: false }))
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    await waitFor(() => expect(result.current.settled).toBe(true))
    await act(async () => { await result.current.loadMore() })
    expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1', 'n-issue'])
    expect(result.current.hasMore).toBe(false)
  })

  it('drops the answers to reads from before an access change', async () => {
    const closed = notification({ id: 'n-closed', title: 'Closed' })
    const answers = new Map<string, (value: NotificationList) => void>()
    const read = (query = '') => new Promise<NotificationList>(resolve => { answers.set(query, resolve) })
    const changed = (type: string) => window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { id: type, type, actorId: teammate.id } }))
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(list([dailyPulse], { nextCursor: 'cursor-1', hasMore: true }))
    const { result } = renderHook(() => usePagedInbox({ enabled: true, workspaceKey: 'workspace', live: [], loadedIssues: [], selectedId: 'n-closed' }))
    // Three reads wait: the selected row, the next page and the first page.
    vi.mocked(fetchInboxNotifications).mockImplementation(read)
    await waitFor(() => expect(result.current.settled).toBe(true))
    act(() => { void result.current.loadMore(); changed('comment.created') })
    await waitFor(() => expect(answers.size).toBe(3))
    const older = [...answers.values()]
    answers.clear()
    act(() => { changed('team_member.updated') })
    await waitFor(() => expect(answers.size).toBe(1))
    await act(async () => { answers.get('?limit=50')!(list([dailyPulse])) })
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([]))
    await act(async () => { for (const answer of older) answer(list([closed, assignment], { unreadCount: 9 })) })
    expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1'])
    expect(inboxUnread.state.count).toBe(1)
    // The selected row was asked for again.
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith(expect.stringContaining('id=n-closed'), expect.anything(), 'workspace')
    // The answer to the person's own change does not bring a row back.
    act(() => { result.current.replace({ ...assignment, readAt: '2026-10-02T00:00:00.000Z' }) })
    expect(result.current.notifications.map(item => item.id)).toEqual(['pulse-1'])
  })

  it('does nothing outside paged mode', () => {
    renderHook(() => usePagedInbox({ enabled: false, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
    expect(fetchInboxNotifications).not.toHaveBeenCalled()
  })
})

it.each(['first page', 'next page'])('remembers a linked row found on the %s before the lookup returns', async source => {
  history.replaceState(null, '', desktopInboxLink('workspace', dailyPulse.id))
  let refresh = false
  vi.mocked(fetchInboxNotifications).mockImplementation(async query => {
    const params = new URLSearchParams(query)
    if (params.has('id')) return refresh ? list([dailyPulse]) : new Promise<NotificationList>(() => {})
    if (refresh) return list([assignment], { hasMore: true, nextCursor: 'next' })
    if (source === 'first page') return list([dailyPulse, assignment])
    return params.has('cursor') ? list([dailyPulse]) : list([assignment], { hasMore: true, nextCursor: 'first' })
  })
  renderInbox(pagedData())
  await screen.findByText('Paged issue')
  fireEvent.scroll(screen.getByRole('list'))
  await screen.findByRole('heading', { name: 'Daily Pulse' })
  refresh = true
  await act(async () => { window.dispatchEvent(new Event('online')) })
  expect(screen.getByRole('heading', { name: 'Daily Pulse' })).toBeVisible()
})

it.each(['issue.shared', 'issue.unshared'])('checks the Inbox on %s during a burst of edits', async type => {
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([dailyPulse]))
  const { result } = renderHook(() => usePagedInbox({ enabled: true, viewerId: viewer.id, workspaceKey: 'workspace', live: [], loadedIssues: [] }))
  await waitFor(() => expect(result.current.settled).toBe(true))
  const read = vi.mocked(fetchInboxNotifications).mockClear()
  vi.useFakeTimers()
  try {
    await act(async () => {
      window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'comment.created', actorId: teammate.id } }))
      await vi.advanceTimersByTimeAsync(500)
      window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type, actorId: teammate.id, aggregateId: assignment.issueId } }))
      await vi.advanceTimersByTimeAsync(500)
    })
    expect(read).toHaveBeenCalledTimes(2)
  } finally { vi.useRealTimers() }
})
