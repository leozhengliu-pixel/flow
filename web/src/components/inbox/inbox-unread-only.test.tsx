import { mentionFixture } from '@/components/editor/mentions/mention-fixtures'
import { MentionShell, stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { batchNotifications, fetchInboxNotifications, fetchPulseCapabilities, fetchPulseSummary, listIssueRecords, updateInboxNotification } from '@/lib/api'
import { INBOX_ACTIVITY_EVENT, inboxUnread } from '@/lib/inbox-unread'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData, CodeReview, Notification, NotificationList } from '@/types/flow'

import { defaultPriorityInboxRuleState, writePriorityInboxRuleState, PRIORITY_INBOX_RULES_STORAGE_KEY, type PriorityInboxRuleId } from './hosts'
import { InboxAppPage } from './inbox-app-page'

import { UnreadFilterIcon } from './inbox-icons'

vi.mock('./inbox-icons', { spy: true })
const shownRows = vi.hoisted(() => vi.fn())
const tabCounts = vi.hoisted(() => vi.fn())
vi.mock('./inbox-page', async original => {
  const { InboxPage } = await original<typeof import('./inbox-page')>()
  return { InboxPage: (props: Parameters<typeof InboxPage>[0]) => {
    shownRows(props.notifications)
    tabCounts(props.tabCounts)
    return <InboxPage {...props} />
  } }
})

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
vi.mock('@/components/detail/detail-pane', () => ({ DetailPane: ({ issue }: { issue: { title: string } }) => <div data-testid="issue-detail">{issue.title}</div> }))

const READ_AT = '2026-10-02T00:00:00.000Z'

function notification(id: string, issueId: string, createdAt: string, overrides: Partial<Notification> = {}): Notification {
  return {
    id, recipientId: viewer.id, type: 'assignment', sourceType: 'issue', sourceId: issueId, issueId, actor: teammate,
    category: 'assignments', groupKey: id, occurrenceCount: 1, latestActorIds: [], favorite: false, createdAt, updatedAt: createdAt,
    ...overrides,
  } as Notification
}

const unread = [
  notification('n-1', 'issue-1', '2026-10-01T09:00:00.000Z'),
  notification('n-2', 'issue-2', '2026-10-01T08:00:00.000Z'),
  notification('n-3', 'issue-3', '2026-10-01T07:00:00.000Z'),
]
const issues = ['Alpha', 'Bravo', 'Charlie'].map((title, index) => makeIssue({ id: `issue-${index + 1}`, identifier: `TST-${index + 1}`, title }))

function list(notifications: Notification[]): NotificationList {
  return { notifications, unreadCount: notifications.filter(item => !item.readAt).length }
}

function renderInbox(reviews: CodeReview[] = [], onTabChange = vi.fn(), activities: BootstrapData['activities'] = {}) {
  const noop = vi.fn(async () => undefined)
  const data = makeBootstrap({ issueCollectionPaged: true, issues, notifications: [], reviews, activities, comments: {}, userSettings: {} })
  const element = (activeTab: 'all' | 'priority' | 'other', urlKey = data.workspace.urlKey, loaded = issues) => (
    <I18nProvider><TooltipProvider>
      <InboxAppPage onTabChange={onTabChange} activeTab={activeTab} data={{ ...data, issues: loaded, workspace: { ...data.workspace, urlKey } }} onReload={noop} onOpenIssue={vi.fn()} onDeleteRelation={noop} onCreateSubIssue={noop} onReactIssue={noop} onCreateComment={noop} onEditComment={noop} onDeleteComment={noop} onReactComment={noop} onUploadAttachment={noop} onDeleteAttachment={noop} onLoadIssueContext={noop}/>
    </TooltipProvider></I18nProvider>
  )
  const view = render(element('all'))
  return { ...view, change: (...args: Parameters<typeof element>) => view.rerender(element(...args)) }
}

const row = (text: string) => screen.getAllByRole('link').find(item => item.textContent?.includes(text))!
const queryRow = (text: string) => screen.queryAllByRole('link').find(item => item.textContent?.includes(text))
const titles = () => screen.getAllByRole('link').map(item => ['Alpha', 'Bravo', 'Charlie'].find(title => item.textContent?.includes(title))).filter(Boolean)

beforeEach(() => {
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.clearAllMocks()
  localStorage.clear()
  localStorage.setItem('flow:locale', 'en-US')
  // "Show unreads only": the read filter is off.
  localStorage.setItem('flow.inbox.display-options', JSON.stringify({ ordering: 'newest', showSnoozed: false, showRead: false, showUnreadFirst: false, priorityInbox: false, unreadGrouping: 'none' }))
  window.history.replaceState(null, '', '/workspace/inbox')
  inboxUnread.set(0, '')
  vi.mocked(fetchInboxNotifications).mockReset().mockResolvedValue(list(unread))
  vi.mocked(listIssueRecords).mockResolvedValue({ items: issues, hasMore: false, total: 3 } as Awaited<ReturnType<typeof listIssueRecords>>)
  vi.mocked(fetchPulseSummary).mockResolvedValue({ title: 'Daily Pulse', generatedAt: READ_AT, text: '', ai: false, sections: [] })
  vi.mocked(fetchPulseCapabilities).mockResolvedValue({ aiSummaries: false, audio: false })
  let clock = Date.parse(READ_AT)
  vi.mocked(updateInboxNotification).mockImplementation(async (id, input) => {
    const updatedAt = new Date(++clock).toISOString()
    return { ...unread.find(item => item.id === id)!, updatedAt, readAt: input.read ? updatedAt : undefined }
  })
})
afterEach(() => {
  vi.unstubAllGlobals()
  window.history.replaceState(null, '', '/')
})

describe('inbox with unreads only', () => {
  it('keeps the header idle across unrelated issue revisions', async () => {
    const inbox = renderInbox()
    await screen.findByText('Alpha')
    expect(UnreadFilterIcon).toHaveBeenCalled()
    vi.mocked(UnreadFilterIcon).mockClear()
    for (let version = 1; version <= 5; version++) {
      inbox.change('all', undefined, [...issues, makeIssue({ id: 'other', version })])
    }
    expect(UnreadFilterIcon).not.toHaveBeenCalled()
  })

  it('acts on the first row menu after a remote title edit and updates unreads', async () => {
    const inbox = renderInbox()
    await screen.findByText('Alpha')
    inbox.change('all', undefined, [{ ...issues[0], title: 'Changed elsewhere', version: 2 }, ...issues.slice(1)])
    await screen.findByText('Changed elsewhere')
    fireEvent.contextMenu(row('Changed elsewhere'))
    await userEvent.click(await screen.findByRole('menuitem', { name: /Mark as read/ }))
    await waitFor(() => expect(updateInboxNotification).toHaveBeenCalledWith('n-1', { read: true }))
    expect(await screen.findByText('2 unread notifications')).toBeVisible()
  })

  it('keeps a clicked notification listed and selected once opening marks it read', async () => {
    renderInbox()
    await screen.findByText('Alpha')
    await userEvent.setup().click(row('Alpha'))
    await waitFor(() => expect(updateInboxNotification).toHaveBeenCalledWith('n-1', { read: true }))
    await waitFor(() => expect(row('Alpha')).toHaveAttribute('data-read', 'true'))
    expect(titles()).toEqual(['Alpha', 'Bravo', 'Charlie'])
    expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Alpha')
  })

  it('continues keyboard navigation from the opened notification', async () => {
    renderInbox()
    await screen.findByText('Alpha')
    const user = userEvent.setup()
    await user.click(row('Alpha'))
    await waitFor(() => expect(row('Alpha')).toHaveAttribute('data-read', 'true'))
    row('Alpha').focus()
    fireEvent.keyDown(row('Alpha'), { key: 'ArrowDown' })
    await waitFor(() => expect(screen.getByTestId('issue-detail')).toHaveTextContent('Bravo'))
    await waitFor(() => expect(row('Bravo')).toHaveAttribute('data-read', 'true'))
    expect(titles()).toEqual(['Alpha', 'Bravo', 'Charlie'])
    fireEvent.keyDown(row('Bravo'), { key: 'ArrowDown' })
    await waitFor(() => expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie'))
    fireEvent.keyDown(row('Charlie'), { key: 'ArrowUp' })
    await waitFor(() => expect(screen.getByTestId('issue-detail')).toHaveTextContent('Bravo'))
    expect(titles()).toEqual(['Alpha', 'Bravo', 'Charlie'])
  })

  it('drops read notifications once the Inbox is left and re-entered', async () => {
    const first = renderInbox()
    await screen.findByText('Alpha')
    await userEvent.setup().click(row('Alpha'))
    await waitFor(() => expect(row('Alpha')).toHaveAttribute('data-read', 'true'))
    first.unmount()
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list([{ ...unread[0], readAt: READ_AT }, unread[1], unread[2]]))
    renderInbox()
    await screen.findByText('Bravo')
    expect(queryRow('Alpha')).toBeUndefined()
    expect(titles()).toEqual(['Bravo', 'Charlie'])
  })
})

function priorityOn() {
  const options = JSON.parse(localStorage.getItem('flow.inbox.display-options')!)
  localStorage.setItem('flow.inbox.display-options', JSON.stringify({ ...options, priorityInbox: true }))
}

const other = notification('integration', '', READ_AT, { type: 'integration', category: 'integrations' })
const page = (items: Notification[], nextCursor: string) => ({ ...list(items), hasMore: true, nextCursor })

describe('filling the filtered Inbox', () => {
  afterEach(() => vi.restoreAllMocks())

  it('continues through hidden and short pages, counts loaded unreads and navigates both ways', async () => {
    priorityOn()
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(100)
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockImplementation(function (this: Element) {
      return this.querySelectorAll('[role=listitem]').length * 60
    })
    vi.mocked(fetchInboxNotifications)
      .mockResolvedValueOnce(page(Array.from({ length: 50 }, (_, i) => ({ ...other, id: String(i) })), 'first'))
      .mockResolvedValueOnce(page([unread[0], other], 'second'))
      .mockResolvedValueOnce(page([unread[2]], 'third'))
    renderInbox()
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(3))
    expect(await screen.findByText('2 unread notifications')).toBeInTheDocument()
    expect(titles()).toEqual(['Alpha', 'Charlie'])
    expect(vi.mocked(fetchInboxNotifications).mock.calls.map(([query]) => query))
      .toEqual(['?limit=50', '?limit=50&cursor=first&skipUnreadCount=true', '?limit=50&cursor=second&skipUnreadCount=true'])
    row('Alpha').focus()
    fireEvent.keyDown(row('Alpha'), { key: 'ArrowDown' })
    await waitFor(() => expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie'))
    fireEvent.keyDown(row('Charlie'), { key: 'ArrowUp' })
    await waitFor(() => expect(screen.getByTestId('issue-detail')).toHaveTextContent('Alpha'))
  })

  it('stops after five pages without a match and resumes on a scroll gesture', async () => {
    let calls = 0
    vi.mocked(fetchInboxNotifications).mockImplementation(async () => {
      if (++calls === 6) return list([unread[1]])
      return page(calls === 2 ? [] : [{ ...unread[0], id: String(calls), readAt: READ_AT }], String(calls))
    })
    renderInbox()
    await waitFor(() => expect(calls).toBe(5))
    expect(screen.queryByText('No unreads')).toBeNull()
    fireEvent.wheel(screen.getByRole('list'), { deltaY: 10 })
    expect(await screen.findByText('Bravo')).toBeInTheDocument()
    expect(calls).toBe(6)
  })

  it('keeps one page in flight for a type filter and stops on close', async () => {
    const filter = [{ id: 'type', property: 'notificationType', operator: 'is', values: [{ value: 'mention', valueLabel: 'Mention' }] }]
    window.history.replaceState(null, '', '?filter=' + encodeURIComponent(btoa(JSON.stringify(filter))))
    let finish!: (result: NotificationList) => void
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page(unread, '1'))
      .mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    const view = renderInbox()
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(2))
    expect(screen.queryByText('No notifications matching the filters')).toBeNull()
    fireEvent.scroll(screen.getByRole('list'))
    view.unmount()
    await act(async () => finish(page([], '2')))
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
  })

  it('only shows the empty state after the last page', async () => {
    priorityOn()
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([other], '1')).mockResolvedValueOnce(list([other]))
    renderInbox()
    expect(await screen.findByText('No unreads')).toBeInTheDocument()
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
  })
})


it.each(['tab', 'filter', 'workspace'])('uses the current %s when a pending page lands', async change => {
  priorityOn()
  let finish!: (result: NotificationList) => void
  const first = change === 'filter' ? { ...unread[0], readAt: READ_AT } : other
  vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([first], '1'))
    .mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce(list([unread[1]]))
  const view = renderInbox()
  await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(2))
  if (change === 'filter') fireEvent.click(screen.getByLabelText('Show read'))
  else if (change === 'tab') view.change('other')
  else view.change('all', 'second')
  await act(async () => finish(page([unread[2]], '2')))
  expect(fetchInboxNotifications).toHaveBeenCalledTimes(change === 'workspace' ? 3 : 2)
  if (change === 'workspace') expect(titles()).toEqual(['Bravo'])
  if (change === 'tab') expect(queryRow('Charlie')).toBeUndefined()
  if (change === 'filter') expect(titles()).toEqual(['Alpha', 'Charlie'])
})

it('does not start a queued read after closing', async () => {
  renderInbox().unmount()
  await act(async () => {})
  expect(fetchInboxNotifications).not.toHaveBeenCalled()
})

it('resets the five-page allowance on new visible rows and waits on failure', async () => {
  let calls = 0
  vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(200)
  vi.mocked(fetchInboxNotifications).mockImplementation(async () => {
    if (++calls === 8) throw new Error('offline')
    return page(calls === 4 ? [unread[0]] : [{ ...unread[1], readAt: READ_AT }], String(calls))
  })
  try {
    renderInbox()
    await waitFor(() => expect(calls).toBe(8))
    expect(titles()).toEqual(['Alpha'])
    expect(calls).toBe(8)
  } finally {
    vi.restoreAllMocks()
  }
})

const displayKey = 'flow.inbox.display-options'
function otherTab(priorityInbox: boolean) {
  const newValue = JSON.stringify({ ...JSON.parse(localStorage.getItem(displayKey)!), priorityInbox })
  localStorage.setItem(displayKey, newValue)
  fireEvent(window, new StorageEvent('storage', { key: displayKey, newValue }))
}

async function renderSettings(values = {}) {
  const { PersonalSettings } = await import('../settings/personal-settings')
  const data = makeBootstrap({ userSettings: {}, integrationConnections: [] })
  const setValue = vi.fn()
  const view = render(<I18nProvider><PersonalSettings page="notifications" data={data} values={values} setValue={setValue} onNavigate={vi.fn()} onReload={vi.fn()} onBack={vi.fn()} onCustomizeSidebar={vi.fn()}/></I18nProvider>)
  return { ...view, setValue, toggle: screen.getByRole('checkbox', { name: 'Priority inbox' }) }
}

it('shares the Notifications switch with Inbox and follows another tab without changing read options', async () => {
  const settings = await renderSettings()
  await userEvent.click(settings.toggle)
  expect(settings.setValue).not.toHaveBeenCalled()
  expect(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ showRead: false, priorityInbox: true })
  settings.unmount()
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([unread[0], other, { ...unread[1], readAt: READ_AT }]))
  renderInbox()
  await screen.findByText('Alpha')
  expect(screen.getAllByRole('listitem')).toHaveLength(1)
  otherTab(false)
  expect(screen.getAllByRole('listitem')).toHaveLength(2)
  expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
})

it('reflects Inbox changes and storage events in Notifications', async () => {
  const view = renderInbox()
  await screen.findByText('Alpha')
  fireEvent.keyDown(window, { key: 'V', shiftKey: true })
  await userEvent.click(await screen.findByRole('checkbox', { name: 'Enable priority inbox' }))
  view.unmount()
  const { toggle } = await renderSettings()
  expect(toggle).toBeChecked()
  otherTab(false)
  expect(toggle).not.toBeChecked()
})

it('keeps an existing Settings choice when there is no saved Inbox switch', async () => {
  localStorage.removeItem(displayKey)
  const { toggle } = await renderSettings({ priorityInbox: true })
  expect(toggle).toBeChecked()
  expect(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ priorityInbox: true })
})

const notice = (type: string, category: Notification['category'], sourceType = 'issue', id = type) => notification(
  id, sourceType === 'issue' ? 'issue-1' : '', READ_AT,
  { type, category, sourceType, sourceId: id, projectId: sourceType === 'project' ? 'project-1' : undefined },
)
const priority = [
  notice('assignment', 'assignments'), notice('mention', 'mentions'), notice('comment', 'comments'),
  notice('activity', 'subscriptions'), notice('activity', 'statusChanges', 'issue', 'status'),
  notice('triage', 'triage'), notice('agentReply', 'comments'), notice('codingApproval', 'mentions'),
  { ...notice('codeReview', 'mentions', 'codeReview'), reviewId: 'review' },
  notice('issueReminder', 'reminders'), notice('projectReminder', 'reminders', 'project'),
  notice('initiativeReminder', 'reminders', 'initiative'), notice('documentReminder', 'reminders', 'document'),
  notice('projectUpdateReminder', 'reminders', 'project'), notice('projectUpdateDueReminder', 'reminders', 'project'),
  notice('updateComment', 'updates', 'project'), notice('updateReaction', 'updates', 'project'),
  notice('documentMention', 'mentions', 'document'), notice('documentCommentMention', 'mentions', 'document'),
  notice('documentNewComment', 'comments', 'document'), notice('documentThreadResolved', 'comments', 'document'),
  notice('documentCommentReaction', 'reactions', 'document'), notice('workflow', 'loops'),
  notice('welcomeMessage', 'updates', 'workspace'), notice('announcement', 'updates', 'workspace'),
]
const ordinary = [
  other, notice('pulseSummary', 'pulse', 'pulse'), notice('workflow', 'loops', 'workflow', 'unresolved'),
  ...['documentChanges', 'documentMoved', 'documentDeleted', 'documentRestored', 'documentAddedAsOwner', 'documentRemovedAsOwner']
    .map(type => notice(type, 'documents', 'document')),
  ...['documentSubscribed', 'documentUnsubscribed'].map(type => notice(type, 'subscriptions', 'document')),
]

async function expectTabs(moved: string[] = [], added: string[] = []) {
  priorityOn()
  const all = [...priority, ...ordinary]
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list(all))
  const view = renderInbox([{ id: 'review', title: 'Review', slugId: 'review', status: 'open' } as CodeReview])
  const expected = [...priority.map(item => item.id).filter(id => !moved.includes(id)), ...added]
  const rows = () => Array.from(view.container.querySelectorAll('[data-notification-id]'), el => el.getAttribute('data-notification-id')).sort()
  await screen.findByRole('list')
  expect(rows()).toEqual(expected.sort())
  expect(tabCounts).toHaveBeenLastCalledWith({ priority: expected.length, other: all.length - expected.length })
  view.change('other')
  expect(rows()).toEqual(all.map(item => item.id).filter(id => !expected.includes(id)).sort())
  view.unmount()
}

it('preserves every default classification with absent or previously saved default rules', async () => {
  await expectTabs()
  localStorage.setItem(PRIORITY_INBOX_RULES_STORAGE_KEY, JSON.stringify(defaultPriorityInboxRuleState()))
  await expectTabs()
})

it.each<[PriorityInboxRuleId, string[]]>([
  ['assigned-to-you', ['assignment']],
  ['mentions', ['mention', 'documentMention', 'documentCommentMention', 'codingApproval']],
  ['replies', ['comment', 'agentReply', 'documentNewComment']],
  ['triage-responsibility', ['triage']],
  ['subscribed-issue-activity', ['activity', 'status']],
  ['project-updates', ['updateComment', 'updateReaction']],
  ['update-reminders', ['projectUpdateReminder', 'projectUpdateDueReminder']],
  ['reviews', ['codeReview']],
])('limits a saved change to %s to its own notifications', async (id, moved) => {
  localStorage.setItem(PRIORITY_INBOX_RULES_STORAGE_KEY, JSON.stringify({ ...defaultPriorityInboxRuleState(), [id]: false }))
  await expectTabs(moved)
})

it('keeps explicit resolved thread choices separate from replies', async () => {
  writePriorityInboxRuleState({ ...defaultPriorityInboxRuleState(), 'resolved-threads': true })
  await expectTabs()
  writePriorityInboxRuleState(defaultPriorityInboxRuleState())
  await expectTabs(['documentThreadResolved'])
})

it('applies document activity only to document changes', async () => {
  writePriorityInboxRuleState({ ...defaultPriorityInboxRuleState(), 'document-activity': true })
  await expectTabs([], ordinary.filter(item => item.category === 'documents').map(item => item.id))
})

it('keeps project subscriptions separate from issue and document subscriptions', async () => {
  writePriorityInboxRuleState({ ...defaultPriorityInboxRuleState(), 'subscribed-project-activity': true })
  await expectTabs()
})

it('merges a read toggle with a newer Priority choice and ignores delayed events', async () => {
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([unread[0], other]))
  renderInbox()
  await screen.findByText('Alpha')
  const stale = localStorage.getItem(displayKey)!
  priorityOn()
  fireEvent.click(screen.getByLabelText('Show read'))
  expect.soft(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ priorityInbox: true, showRead: true })
  fireEvent(window, new StorageEvent('storage', { key: displayKey, newValue: stale }))
  expect(screen.getAllByRole('listitem')).toHaveLength(1)
  expect(screen.getByLabelText('Show unreads only')).toBeInTheDocument()
})

it('merges a Settings toggle with newer Inbox display options', async () => {
  const { toggle } = await renderSettings()
  localStorage.setItem(displayKey, JSON.stringify({ ...JSON.parse(localStorage.getItem(displayKey)!), ordering: 'oldest' }))
  await userEvent.click(toggle)
  expect(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ priorityInbox: true, ordering: 'oldest' })
})

it('keeps the old choice if Inbox changes a different option before Settings opens', async () => {
  localStorage.removeItem(displayKey)
  const view = renderInbox()
  await screen.findByText('Alpha')
  fireEvent.click(screen.getByLabelText('Show unreads only'))
  view.unmount()
  const { toggle } = await renderSettings({ priorityInbox: true })
  expect(toggle).toBeChecked()
  expect(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ showRead: false, priorityInbox: true })
})

it('updates both tabs and counts when a rule changes in another tab', async () => {
  priorityOn()
  renderInbox()
  await screen.findByText('Alpha')
  writePriorityInboxRuleState({ ...defaultPriorityInboxRuleState(), 'assigned-to-you': false })
  fireEvent(window, new StorageEvent('storage', { key: PRIORITY_INBOX_RULES_STORAGE_KEY, newValue: localStorage.getItem(PRIORITY_INBOX_RULES_STORAGE_KEY) }))
  expect(tabCounts).toHaveBeenLastCalledWith({ priority: 0, other: 3 })
  expect(queryRow('Alpha')).toBeUndefined()
  expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
})

describe('Inbox continuation', () => {
  afterEach(() => vi.restoreAllMocks())

  it('follows an empty server page on a single scroll in a full list', async () => {
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(100)
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(160)
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([unread[0]], 'first'))
      .mockResolvedValueOnce(page([], 'second')).mockResolvedValueOnce(list([unread[1]]))
    renderInbox()
    await screen.findByText('Alpha')
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    await act(async () => { fireEvent.scroll(screen.getByRole('list')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
    expect(titles()).toEqual(['Alpha', 'Bravo'])
  })

  it('retries a failed continuation with the keyboard after empty pages', async () => {
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([other], 'first'))
      .mockResolvedValueOnce(page([], 'second')).mockRejectedValueOnce(new Error('offline'))
      .mockResolvedValueOnce(list([unread[1]]))
    priorityOn()
    renderInbox()
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(3))
    const retry = screen.getByRole('button', { name: 'Retry' })
    retry.focus()
    await userEvent.keyboard('{Enter}')
    expect(await screen.findByText('Bravo')).toBeInTheDocument()
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(4)
  })

  it('keeps the filter allowance across refreshes and offers a keyboard action', async () => {
    let calls = 0
    priorityOn()
    vi.mocked(fetchInboxNotifications).mockImplementation(async () => {
      calls++
      return calls > 6 ? list([unread[0]]) : page([{ ...other, id: String(calls) }], String(calls))
    })
    renderInbox()
    await waitFor(() => expect(calls).toBe(5))
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect.soft(calls).toBe(6)
    const more = screen.getByRole('button', { name: 'Load more' })
    expect(more).toBeVisible()
    more.focus()
    await userEvent.keyboard('{Enter}')
    expect(await screen.findByText('Alpha')).toBeVisible()
    expect(calls).toBe(7)
  })

  it('continues a filtered list only while the tab is visible', async () => {
    priorityOn()
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([other], 'first')).mockResolvedValueOnce(list(unread))
    renderInbox()
    await act(async () => {})
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    expect(await screen.findByText('Alpha')).toBeVisible()
  })
})

it('offers keyboard recovery when the first readable page fails after two empty server pages', async () => {
  vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([], 'one'))
    .mockResolvedValueOnce(page([], 'two')).mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce(list([unread[0]]))
  renderInbox()
  const retry = await screen.findByRole('button', { name: 'Try again' })
  expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
  retry.focus()
  await userEvent.keyboard('{Enter}')
  expect(await screen.findByText('Alpha')).toBeVisible()
})

it('waits for visibility if a page lands in a hidden tab', async () => {
  priorityOn()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  let finish!: (result: NotificationList) => void
  vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([other], 'first'))
    .mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce(list(unread))
  try {
    renderInbox()
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(2))
    visibility.mockReturnValue('hidden')
    fireEvent(document, new Event('visibilitychange'))
    await act(async () => finish(page([other], 'second')))
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    await screen.findByText('Alpha')
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
  } finally { visibility.mockRestore() }
})

it('keeps interrupted automatic paging paused during a hidden reconnect', async () => {
  priorityOn()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([other], 'first'))
    .mockImplementationOnce(() => new Promise(() => {}))
    .mockResolvedValueOnce(page([other], 'fresh'))
    .mockResolvedValueOnce(list(unread))
  try {
    renderInbox()
    await screen.findByRole('list')
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    await waitFor(() => expect(fetchInboxNotifications).toHaveBeenCalledTimes(2))
    visibility.mockReturnValue('hidden')
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    await screen.findByText('Alpha')
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=fresh&skipUnreadCount=true')
  } finally { visibility.mockRestore() }
})

it('normalizes the latest ordering before saving a read toggle', async () => {
  const view = renderInbox()
  await screen.findByText('Alpha')
  localStorage.setItem(displayKey, JSON.stringify({ ...JSON.parse(localStorage.getItem(displayKey)!), ordering: 'invalid', priorityInbox: true }))
  fireEvent.click(screen.getByLabelText('Show read'))
  expect(JSON.parse(localStorage.getItem(displayKey)!)).toMatchObject({ ordering: 'newest', priorityInbox: true, showRead: true })
  view.unmount()
  renderInbox()
  expect(await screen.findByLabelText('Show unreads only')).toBeVisible()
})

describe('Inbox paging recovery', () => {
  afterEach(() => vi.restoreAllMocks())

  it.each(['old', undefined])('retries a failed refresh from the start with cursor %s', async cursor => {
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(cursor ? page([unread[0]], cursor) : list([unread[0]]))
      .mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(list([unread[1]]))
    renderInbox()
    await screen.findByText('Alpha')
    await act(async () => { window.dispatchEvent(new Event('online')) })
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await screen.findByText('Bravo')
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50')
    expect(queryRow('Alpha')).toBeUndefined()
  })

  it('publishes every fifth empty page and retries page six at its cursor', async () => {
    let calls = 0
    vi.mocked(fetchInboxNotifications).mockImplementation(async query => {
      if (++calls === 6) throw new Error('offline')
      const n = Number(new URLSearchParams(query).get('cursor')) + 1
      return n <= 10 ? page([], String(n)) : list([])
    })
    renderInbox()
    await act(async () => {})
    expect(calls).toBe(5)
    const more = () => fireEvent.click(screen.getByRole('button', { name: 'Load more' }))
    more()
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }))
    await act(async () => {})
    expect(vi.mocked(fetchInboxNotifications).mock.calls.slice(5, 7).map(([query]) => query)).toEqual(['?limit=50&cursor=5&skipUnreadCount=true', '?limit=50&cursor=5&skipUnreadCount=true'])
    expect(calls).toBe(11)
    more()
    expect(await screen.findByText('No unreads')).toBeVisible()
    expect(calls).toBe(12)
  })

  it('pauses empty pages while hidden and opens the linked entry on page four', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    window.history.replaceState(null, '', '/workspace/inbox?notification=n-1')
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([], 'one')).mockResolvedValueOnce(page([], 'two'))
      .mockResolvedValueOnce(page([], 'three')).mockResolvedValueOnce(list([unread[0]]))
    renderInbox()
    await act(async () => {})
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Alpha')
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(4)
  })

  it.each([1, 2, 6])('keeps a page %i error while hidden until recovery', async failedPage => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    let calls = 0
    vi.mocked(fetchInboxNotifications).mockImplementation(async () => {
      if (++calls < failedPage) return page([], String(calls))
      if (calls > failedPage) return list([unread[1]])
      visibility.mockReturnValue('hidden')
      document.dispatchEvent(new Event('visibilitychange'))
      throw new Error('offline')
    })
    renderInbox()
    if (failedPage === 6) fireEvent.click(await screen.findByRole('button', { name: 'Load more' }))
    const retry = await screen.findByRole('button', { name: failedPage === 6 ? 'Retry' : 'Try again' })
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    expect(calls).toBe(failedPage)
    if (failedPage === 1) fireEvent(window, new Event('online'))
    else fireEvent.click(retry)
    expect(await screen.findByText('Bravo')).toBeVisible()
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith(failedPage === 6 ? '?limit=50&cursor=5&skipUnreadCount=true' : '?limit=50')
  })

  it('cancels the hidden empty-page wait when the workspace changes', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([], 'old')).mockResolvedValueOnce(list([unread[1]]))
    const view = renderInbox()
    await act(async () => {})
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    view.change('all', 'second')
    await screen.findByText('Bravo')
    visibility.mockReturnValue('visible')
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    expect(titles()).toEqual(['Bravo'])
  })

  it('pauses a scroll between empty pages and retries the last cursor', async () => {
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([unread[0]], 'one'))
      .mockImplementationOnce(async () => {
        visibility.mockReturnValue('hidden')
        return page([], 'two')
      }).mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(list([unread[1]]))
    renderInbox()
    await screen.findByText('Alpha')
    await act(async () => { fireEvent.scroll(screen.getByRole('list')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('visible')
    fireEvent(document, new Event('visibilitychange'))
    fireEvent.click(await screen.findByRole('button', { name: 'Retry' }))
    await screen.findByText('Bravo')
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=two&skipUnreadCount=true')
  })

  it('resumes one pending scroll with the refreshed cursor after a hidden reconnect', async () => {
    vi.spyOn(Element.prototype, 'clientHeight', 'get').mockReturnValue(100)
    vi.spyOn(Element.prototype, 'scrollHeight', 'get').mockReturnValue(160)
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(page([unread[0]], 'old'))
      .mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValueOnce(page([unread[0]], 'fresh')).mockResolvedValueOnce(page([unread[1]], 'next'))
    renderInbox()
    await screen.findByText('Alpha')
    fireEvent.scroll(screen.getByRole('list'))
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
    visibility.mockReturnValue('hidden')
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(3)
    visibility.mockReturnValue('visible')
    await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
    fireEvent(document, new Event('visibilitychange'))
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(4)
    expect(fetchInboxNotifications).toHaveBeenLastCalledWith('?limit=50&cursor=fresh&skipUnreadCount=true')
    expect(titles()).toEqual(['Alpha', 'Bravo'])
  })
})

it.each(['full', 'private'])('keeps Inbox choices with %s storage and a second tab', async mode => {
  const read = Storage.prototype.getItem
  const write = Storage.prototype.setItem
  const get = vi.spyOn(Storage.prototype, 'getItem').mockImplementation(function (this: Storage, key) {
    if (key === displayKey && mode === 'private') throw new DOMException('Unavailable')
    return read.call(this, key)
  })
  const set = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key === displayKey) throw new DOMException('Full')
    write.call(this, key, value)
  })
  try {
    renderInbox()
    await screen.findByText('Alpha')
    const toggle = mode === 'private' ? 'Show unreads only' : 'Show read'
    fireEvent.click(screen.getByLabelText(toggle))
    fireEvent.keyDown(window, { key: 'V', shiftKey: true })
    await userEvent.click(await screen.findByRole('checkbox', { name: 'Enable priority inbox' }))
    await userEvent.keyboard('{Escape}')
    const next = mode === 'private' ? 'Show read' : 'Show unreads only'
    expect.soft(screen.queryByLabelText(next)).toBeInTheDocument()
    const newValue = JSON.stringify({ ...JSON.parse(read.call(localStorage, displayKey)!), ordering: 'oldest' })
    write.call(localStorage, displayKey, newValue)
    fireEvent(window, new StorageEvent('storage', { key: displayKey, newValue }))
    expect(screen.queryByLabelText(next)).toBeInTheDocument()
    expect(titles()[0]).toBe(mode === 'private' ? 'Alpha' : 'Charlie')
  } finally { get.mockRestore(); set.mockRestore() }
})

it('returns to all from the empty Other tab', async () => {
  const change = vi.fn()
  const view = renderInbox([], change)
  await screen.findByText('Alpha')
  view.change('other')
  await userEvent.click(await screen.findByRole('button', { name: 'Show all notifications' }))
  expect(change).toHaveBeenCalledExactlyOnceWith('all')
})

it('keeps priority rule edits from both tabs before and after storage events', async () => {
  priorityOn()
  const { toggle } = await renderSettings()
  expect(toggle).toBeChecked()
  await userEvent.click(screen.getByText('Priority notifications'))
  const rules = defaultPriorityInboxRuleState()
  writePriorityInboxRuleState({ ...rules, mentions: false })
  await userEvent.click(screen.getByRole('switch', { name: 'Disable Reviews' }))
  expect.soft(JSON.parse(localStorage.getItem(PRIORITY_INBOX_RULES_STORAGE_KEY)!)).toMatchObject({ mentions: false, reviews: false })
  writePriorityInboxRuleState({ ...rules, mentions: false, reviews: true })
  fireEvent(window, new StorageEvent('storage', { key: PRIORITY_INBOX_RULES_STORAGE_KEY }))
  expect(screen.getByRole('switch', { name: 'Enable Mentions' })).not.toBeChecked()
  expect(screen.getByRole('switch', { name: 'Disable Reviews' })).toBeChecked()
})

it('keeps two priority edits with unavailable storage', async () => {
  priorityOn()
  await renderSettings()
  await userEvent.click(screen.getByText('Priority notifications'))
  const write = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw new DOMException('Full') })
  try {
    await userEvent.click(screen.getByRole('switch', { name: 'Disable Mentions' }))
    await userEvent.click(screen.getByRole('switch', { name: 'Disable Reviews' }))
    expect(screen.getByRole('switch', { name: 'Enable Mentions' })).not.toBeChecked()
  } finally { write.mockRestore() }
})

it('continues through pending read receipts and keeps the new selection after a late failure', async () => {
  let fail!: (cause: Error) => void
  vi.mocked(updateInboxNotification).mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
    .mockImplementationOnce(() => new Promise(() => {}))
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.setup().click(row('Alpha'))
  const move = (key: string) => fireEvent.keyDown(document.activeElement!, { key })
  move('ArrowDown')
  move('ArrowDown')
  expect(row('Charlie')).toHaveFocus()
  await act(async () => fail(new Error('offline')))
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie')
  move('ArrowUp')
  expect(row('Bravo')).toHaveFocus()
  move('ArrowUp')
  expect(row('Alpha')).toHaveFocus()
})

it.each(['unread first', 'focus'])('keeps the next visible row in %s ordering when opening an unread row', async mode => {
  localStorage.setItem('flow.inbox.display-options', JSON.stringify({ ordering: 'newest', showSnoozed: false, showRead: true, showUnreadFirst: mode === 'unread first', unreadGrouping: mode === 'focus' ? 'focus' : 'none' }))
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([{ ...unread[0], readAt: READ_AT }, ...unread.slice(1)]))
  renderInbox()
  await screen.findByText('Bravo')
  expect(titles()).toEqual(['Bravo', 'Charlie', 'Alpha'])
  await userEvent.setup().click(row('Bravo'))
  await waitFor(() => expect(row('Bravo')).toHaveAttribute('data-read', 'true'))
  fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' })
  expect(row('Charlie')).toHaveFocus()
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie')
  fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' })
  expect(row('Alpha')).toHaveFocus()
  expect(titles()).toEqual(['Bravo', 'Charlie', 'Alpha'])
})

it('reloads the current linked notification and moves again without losing other URL state', async () => {
  window.history.replaceState({ page: 1 }, '', '/workspace/inbox?notification=n-1&tab=all#anchor')
  const first = renderInbox()
  expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Alpha')
  row('Alpha').focus()
  fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' })
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Bravo')
  first.unmount()
  renderInbox()
  expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Bravo')
  row('Bravo').focus()
  fireEvent.keyDown(document.activeElement!, { key: 'ArrowDown' })
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie')
  expect(window.location.search).toBe('?notification=n-3&tab=all')
  expect(window.location.hash).toBe('#anchor')
  expect(window.history.state).toEqual({ page: 1 })
  fireEvent.click(screen.getByRole('button', { name: 'Back to Inbox' }))
  expect(window.location.search).toBe('?tab=all')
})

it('returns through the phone header and opens another notification', async () => {
  vi.stubGlobal('matchMedia', (media: string) => ({ media, matches: media === '(max-width: 767px)' || media === '(max-width: 800px)', addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  renderInbox()
  await screen.findByText('Alpha')
  fireEvent.click(row('Alpha'))
  const back = screen.getByRole('button', { name: 'Back to Inbox' })
  expect(back.previousElementSibling).toHaveAccessibleName('Open sidebar')
  expect(back).toHaveTextContent(/^Inbox$/)
  expect(back).toBeVisible()
  fireEvent.click(back)
  expect(screen.queryByTestId('issue-detail')).toBeNull()
  fireEvent.click(row('Bravo'))
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Bravo')
})

const press = (key: string) => fireEvent.keyDown(document.activeElement!, { key })
const writes = vi.mocked(updateInboxNotification)

it.each(['u', 'Delete'])('keeps the explicit %s when returning to a row with an outstanding receipt', async key => {
  let finish!: (result: Notification) => void
  writes.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    .mockImplementation(async (id, input) => ({
      ...unread.find(item => item.id === id)!, updatedAt: READ_AT,
      readAt: input.read === false ? undefined : READ_AT, deletedAt: input.deleted ? READ_AT : undefined,
    }))
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  press('ArrowDown')
  await act(async () => {})
  press(titles()[0] === 'Alpha' ? 'ArrowUp' : 'ArrowDown')
  expect(row('Alpha')).toHaveFocus()
  press(key)
  const expected = key === 'u' ? 'false' : undefined
  expect(queryRow('Alpha')?.dataset.read).toBe(expected)
  await act(async () => finish({ ...unread[0], updatedAt: READ_AT, readAt: READ_AT }))
  expect(queryRow('Alpha')?.dataset.read).toBe(expected)
  expect(writes.mock.calls).toEqual([['n-1', { read: true }], ['n-2', { read: true }], ['n-1', key === 'u' ? { read: false } : { deleted: true }]])
})

it.each(['Delete', 'Backspace', 'h', 'u'])('handles %s immediately after moving to an unread notification', async key => {
  let finish!: (result: Notification) => void
  writes.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  renderInbox()
  await screen.findByText('Alpha')
  act(() => row('Alpha').focus())
  press('ArrowDown')
  expect(press(key)).toBe(false)
  expect(writes).toHaveBeenCalledTimes(1)
  await act(async () => finish({ ...unread[1], readAt: READ_AT }))
  if (key === 'h') expect(screen.getByRole('textbox', { name: 'Snooze time' })).toBeVisible()
  else expect(writes.mock.calls).toEqual([['n-2', { read: true }], ['n-2', key === 'u' ? { read: false } : { deleted: true }]])
})

function showRead() {
  const key = 'flow.inbox.display-options'
  localStorage.setItem(key, JSON.stringify({ ...JSON.parse(localStorage.getItem(key)!), showRead: true }))
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list(unread.map(item => ({ ...item, readAt: READ_AT }))))
  writes.mockImplementation(async (id, input) => ({
    ...unread.find(item => item.id === id)!, readAt: READ_AT, deletedAt: input.deleted ? READ_AT : undefined,
  }))
}

it.each(['offline', 'missing'])('handles a linked notification beyond page one when %s', async mode => {
  history.replaceState(null, '', '/workspace/inbox?notification=n-3')
  const read = vi.mocked(fetchInboxNotifications).mockResolvedValueOnce(list(unread.slice(0, 2)))
  if (mode === 'offline') read.mockRejectedValueOnce(new Error('offline'))
  else read.mockResolvedValueOnce(list([]))
  const view = renderInbox()
  await screen.findByText('Alpha')
  await act(async () => {})
  expect(location.search).toBe(mode === 'offline' ? '?notification=n-3' : '')
  if (mode === 'missing') return
  view.unmount()
  renderInbox()
  expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Charlie')
  act(() => row('Charlie').focus())
  press('ArrowUp')
  expect(location.search).toBe('?notification=n-2')
})

it('restores a linked notification after a failed deletion and reload', async () => {
  showRead()
  history.replaceState(null, '', '/workspace/inbox?notification=n-1')
  let fail!: (error: Error) => void
  writes.mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
  const view = renderInbox()
  await screen.findByTestId('issue-detail')
  act(() => row('Alpha').focus())
  press('Delete')
  await act(async () => fail(new Error('offline')))
  expect(location.search).toBe('?notification=n-1')
  view.unmount()
  renderInbox()
  expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Alpha')
  await userEvent.click(screen.getByRole('button', { name: 'Back to Inbox' }))
  await userEvent.click(row('Bravo'))
  expect(location.search).toBe('?notification=n-2')
})

it.each(['Display', 'Snooze', 'dialog', 'editor', 'outside'])('leaves list shortcuts with %s', async surface => {
  showRead()
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  if (surface === 'Display') await userEvent.click(screen.getByRole('button', { name: 'Display options' }))
  else if (surface === 'Snooze') {
    press('h')
    await waitFor(() => expect(screen.getByRole('menuitem', { name: 'An hour from now' })).toHaveFocus())
  } else if (surface === 'dialog') {
    const dialog = document.createElement('div')
    dialog.setAttribute('role', 'dialog')
    screen.getByTestId('issue-detail').append(dialog)
    press('Delete')
    dialog.tabIndex = 0
    dialog.focus()
  } else if (surface === 'editor') {
    const editor = document.createElement('textarea')
    screen.getByTestId('issue-detail').append(editor)
    editor.focus()
  } else row('Alpha').blur()
  fireEvent.keyDown(document.activeElement!, { key: 'Backspace', shiftKey: true })
  fireEvent.keyDown(document.activeElement!, { key: 'u', altKey: true })
  expect(batchNotifications).not.toHaveBeenCalled()
  expect(writes).not.toHaveBeenCalled()
})

it.each([false, true])('aligns focus and detail when deletion fails after moving on %s', async moved => {
  showRead()
  let fail!: (error: Error) => void
  writes.mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  press('Delete')
  await waitFor(() => expect(row('Bravo')).toHaveFocus())
  if (moved) press('ArrowDown')
  await act(async () => fail(new Error('offline')))
  const title = moved ? 'Charlie' : 'Alpha'
  expect(screen.getByTestId('issue-detail')).toHaveTextContent(title)
  expect(row(title)).toHaveFocus()
  expect(row(title)).toHaveAttribute('aria-current', 'page')
  press('Backspace')
  expect(writes).toHaveBeenLastCalledWith(moved ? 'n-3' : 'n-1', { deleted: true })
})

it('keeps the open detail when Tab moves focus and Delete removes the focused row', async () => {
  const user = userEvent.setup()
  renderInbox()
  await screen.findByText('Alpha')
  await user.click(row('Alpha'))
  for (let i = 0; i < 6 && document.activeElement !== row('Bravo'); i++) await user.tab()
  expect(row('Bravo')).toHaveFocus()
  live({ ...unread[2], occurrenceCount: 2, updatedAt: READ_AT })
  expect(row('Bravo')).toHaveFocus()
  expect(row('Bravo')).toHaveAttribute('data-read', 'false')
  expect(row('Alpha')).toHaveAttribute('aria-current', 'page')
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Alpha')
  press('Delete')
  expect(writes.mock.calls).toEqual([['n-1', { read: true }], ['n-2', { deleted: true }]])
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Alpha')
})

function live(entity: Notification) {
  act(() => { window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: { type: 'notification.updated', payload: { entity } } })) })
}

it.each(['none', 'unread first', 'focus', 'unread only'])('continues past stamped read receipts in %s', async mode => {
  localStorage.setItem('flow.inbox.display-options', JSON.stringify({
    ordering: 'newest', showRead: mode !== 'unread only', showSnoozed: false, priorityInbox: false,
    showUnreadFirst: mode === 'unread first', unreadGrouping: mode === 'focus' ? 'focus' : 'none',
  }))
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  press('ArrowDown')
  await act(async () => {})
  expect(titles()).toEqual(['Alpha', 'Bravo', 'Charlie'])
  press('ArrowDown')
  await act(async () => {})
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie')
  expect(row('Charlie')).toHaveFocus()
  live({ ...unread[1], occurrenceCount: 2, updatedAt: '2026-10-03T00:00:00.000Z' })
  expect(titles()).toEqual(['Bravo', 'Alpha', 'Charlie'])
})

it('keeps consecutive deletes moving forward after a live insert', async () => {
  showRead()
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Bravo'))
  live({ ...unread[0], id: 'new', readAt: READ_AT, createdAt: READ_AT, updatedAt: READ_AT })
  expect(titles()).toEqual(['Alpha', 'Alpha', 'Bravo', 'Charlie'])
  press('Delete')
  await act(async () => {})
  expect(row('Charlie')).toHaveFocus()
  press('Delete')
  expect(writes.mock.calls.map(([id]) => id)).toEqual(['n-2', 'n-3'])
})

it('follows Back and Forward between Inbox entries and continues moving from the restored detail', async () => {
  showRead()
  history.replaceState(null, '', '/workspace/inbox?notification=n-1')
  renderInbox()
  await screen.findByTestId('issue-detail')
  act(() => row('Alpha').focus())
  press('ArrowDown')
  history.pushState(null, '', '/workspace/inbox?notification=n-3')
  await userEvent.click(row('Charlie'))
  const go = (delta: number) => act(async () => {
    await new Promise<void>(resolve => {
      window.addEventListener('popstate', () => resolve(), { once: true })
      history.go(delta)
    })
  })
  await go(-1)
  expect(location.search).toBe('?notification=n-2')
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Bravo')
  expect(row('Bravo')).toHaveFocus()
  await go(1)
  expect(screen.getByTestId('issue-detail')).toHaveTextContent('Charlie')
  expect(row('Charlie')).toHaveFocus()
  press('ArrowUp')
  expect(location.search).toBe('?notification=n-2')
  expect(row('Bravo')).toHaveFocus()
})

it('keeps snooze input and restored focus independent of the open row', async () => {
  const user = userEvent.setup()
  renderInbox()
  await screen.findByText('Alpha')
  await user.click(row('Alpha'))
  act(() => row('Bravo').focus())
  expect(writes).toHaveBeenCalledTimes(1)
  press('h')
  const input = screen.getByRole('textbox', { name: 'Snooze time' })
  await user.type(input, 'tomorrow')
  live({ ...unread[2], updatedAt: READ_AT })
  expect(input).toHaveFocus()
  expect(input).toHaveValue('tomorrow')
  await user.keyboard('{Escape}')
  await waitFor(() => expect(row('Bravo')).toHaveFocus())
  expect(row('Alpha')).toHaveAttribute('aria-current', 'page')
  expect(writes).toHaveBeenCalledTimes(1)
  press('u')
  expect(writes).toHaveBeenLastCalledWith('n-2', { read: true })
  expect(row('Alpha')).toHaveAttribute('aria-current', 'page')
})

it('ignores a key sent to a row that does not have focus', async () => {
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  const field = document.createElement('textarea')
  screen.getByTestId('issue-detail').append(field)
  field.focus()
  fireEvent.keyDown(row('Alpha'), { key: 'Delete' })
  expect(writes.mock.calls).toEqual([['n-1', { read: true }]])
})

it.each(['dialog', 'comment', 'filter', 'context menu'])('leaves focus in the %s across live arrivals', async surface => {
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  if (surface === 'context menu') {
    fireEvent.contextMenu(row('Bravo'))
    await screen.findByRole('menu', { name: 'Notification actions' })
  } else {
    const field = document.createElement(surface === 'comment' ? 'textarea' : 'input')
    if (surface === 'dialog') field.setAttribute('role', 'dialog')
    const parent = surface === 'filter' ? document.querySelector('.flow-inbox__list-pane')! : screen.getByTestId('issue-detail')
    parent.append(field)
    field.focus()
  }
  const target = document.activeElement
  expect(target).not.toBe(document.body)
  for (let i = 0; i < 3; i++) {
    live({ ...unread[2], id: 'new-' + i, updatedAt: new Date(Date.parse(READ_AT) + 1000 * i).toISOString() })
    expect(target).toHaveFocus()
  }
  expect(writes).toHaveBeenCalledTimes(1)
})

it.each(['workspace switch', 'sign-out', 'unmount'])('retires queued Inbox writes on %s', async mode => {
  let finish!: (item: Notification) => void
  writes.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  const view = renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  press('Delete')
  expect(writes.mock.calls).toEqual([['n-1', { read: true }]])
  if (mode === 'workspace switch') view.change('all', 'elsewhere')
  else if (mode === 'sign-out') act(() => clearSessionCaches())
  else view.unmount()
  await act(async () => finish({ ...unread[0], readAt: READ_AT }))
  expect(writes).toHaveBeenCalledTimes(1)
})

it('retries the queued deletion after a receipt and a deletion both fail', async () => {
  let fail!: (cause: Error) => void
  writes.mockImplementationOnce(() => new Promise((_, reject) => { fail = reject }))
    .mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce({ ...unread[0], deletedAt: READ_AT })
  renderInbox()
  await screen.findByText('Alpha')
  await userEvent.click(row('Alpha'))
  press('Delete')
  await act(async () => fail(new Error('receipt failed')))
  expect(row('Alpha')).toHaveAttribute('data-read', 'false')
  await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
  expect(writes.mock.calls).toEqual([['n-1', { read: true }], ['n-1', { deleted: true }], ['n-1', { deleted: true }]])
  expect(queryRow('Alpha')).toBeUndefined()
})

it('keeps the visible time and tooltip in sync with the occurrence used for ordering', async () => {
  vi.setSystemTime(new Date('2026-10-02T01:00:00Z'))
  try {
    renderInbox()
    await screen.findByText('Alpha')
    const time = () => row('Bravo').querySelector('time')
    expect(time()).toHaveTextContent('17h')
    await userEvent.click(row('Bravo'))
    expect(time()).toHaveAttribute('title', unread[1].updatedAt)
    expect(time()).toHaveTextContent('17h')
    live({ ...unread[1], occurrenceCount: 2, updatedAt: READ_AT })
    expect(time()).toHaveAttribute('title', READ_AT)
    expect(time()).toHaveTextContent('1h')
    expect(titles()[0]).toBe('Bravo')
  } finally { vi.useRealTimers() }
})

it('keeps a shared link to a notification in the other tab', async () => {
  priorityOn()
  history.replaceState(null, '', '/workspace/inbox?notification=integration')
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([...unread, other]))
  renderInbox()
  await screen.findByText('Alpha')
  expect(location.search).toBe('?notification=integration')
  expect(row('Alpha')).not.toHaveAttribute('aria-current')
})

function updateReminders(kind: 'project' | 'initiative', post = vi.fn()) {
  stubEditorEnvironment()
  const data = mentionFixture({ notifications: [], comments: {}, userSettings: {}, issueCollectionPaged: true })
  const names = ['North', 'South']
  data.projects = names.map(name => ({ ...data.projects[0], id: name, name }))
  data.initiatives = names.map(name => ({ ...data.initiatives[0], id: name, name }))
  const notices = names.map(name => notification(name, '', READ_AT, {
    type: `${kind}UpdateReminder` as Notification['type'], sourceType: kind, sourceId: name,
    projectId: kind === 'project' ? name : undefined,
  }))
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list(notices))
  vi.mocked(updateInboxNotification).mockImplementation(async id => ({ ...notices.find(item => item.id === id)!, readAt: READ_AT }))
  const noop = vi.fn(async () => undefined)
  const page = (value = data) => <MentionShell data={value}><TooltipProvider>
    <InboxAppPage data={value} onCreateProjectUpdate={post} onCreateInitiativeUpdate={post}
      onReload={noop} onOpenIssue={vi.fn()} onDeleteRelation={noop} onCreateSubIssue={noop} onReactIssue={noop}
      onCreateComment={noop} onEditComment={noop} onDeleteComment={noop} onReactComment={noop} onUploadAttachment={noop} onDeleteAttachment={noop}/>
  </TooltipProvider></MentionShell>
  const view = render(page())
  const user = userEvent.setup()
  const open = async (name: string) => {
    await waitFor(() => expect(queryRow(name)).toBeDefined())
    await user.click(row(name))
  }
  return { data, user, open, change: (value: typeof data) => view.rerender(page(value)) }
}

describe.each(['project', 'initiative'] as const)('%s reminders', kind => {
  it('shows the confirmed report while history loads, fails and retries', async () => {
    const saved = { id: 'report', projectId: 'North', initiativeId: 'North', user: viewer, body: 'Confirmed', health: 'onTrack' as const, createdAt: READ_AT, comments: [], reactions: {}, attachments: [] }
    const { open, user, change, data } = updateReminders(kind, vi.fn().mockResolvedValue(saved))
    await open('North')
    await user.click(await screen.findByRole('textbox', { name: /update/i }))
    await user.keyboard('Confirmed')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    expect(screen.queryByText(`No ${kind} updates yet`)).toBeNull()
    expect(screen.getByRole('article', { name: '' })).toHaveTextContent('Confirmed')
    expect(screen.getByText('Loading…')).toBeVisible()
    fireEvent(window, new CustomEvent(`flow:${kind}-history-failed`, { detail: 'North' }))
    expect(screen.getByRole('article', { name: '' })).toHaveTextContent('Confirmed')
    const request = vi.fn()
    window.addEventListener('flow:entity-updates-request', request)
    try {
      await user.click(screen.getByRole('button', { name: 'Retry' }))
      expect(request).toHaveBeenCalledWith(expect.objectContaining({ detail: expect.objectContaining({ kind, ids: ['North'] }) }))
    } finally { window.removeEventListener('flow:entity-updates-request', request) }
    await open('South')
    expect(screen.queryByText('Confirmed')).toBeNull()
    await open('North')
    expect(screen.getByRole('article', { name: '' })).toHaveTextContent('Confirmed')
    change({ ...data, [`${kind}Updates`]: { North: [saved, { ...saved, id: 'old', body: 'Earlier' }] } })
    expect(screen.getAllByRole('article', { name: '' })).toHaveLength(2)
    expect(screen.getByText('Earlier')).toBeVisible()
    expect(screen.queryByText('Loading…')).toBeNull()
  })
})

describe.each(['project', 'initiative'] as const)('%s reminder drafts', kind => {
  const box = () => screen.findByRole('textbox', { name: /update/i })
  const health = (name: string) => screen.getByRole('button', { name })

  it('restores the body and health per reminder and clears only the submitted draft', async () => {
    let finish!: () => void
    const post = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
    const { open, user } = updateReminders(kind, post)
    await open('North')
    await user.click(await box())
    await user.keyboard('North only')
    await user.click(health('At risk'))
    await open('South')
    expect(await box()).toHaveTextContent(/^$/)
    expect(health('On track')).toHaveClass('is-active')
    await user.click(await box())
    await user.keyboard('South only')
    await user.click(health('Off track'))
    await open('North')
    expect(await box()).toHaveTextContent('North only')
    expect(health('At risk')).toHaveClass('is-active')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    expect(post).toHaveBeenCalledWith('North', { body: 'North only', health: 'atRisk' })
    await open('South')
    await act(async () => finish())
    expect(await box()).toHaveTextContent('South only')
    expect(health('Off track')).toHaveClass('is-active')
    await open('North')
    await user.click(screen.getAllByRole('button', { name: 'New update' })[0])
    expect(await box()).toHaveTextContent(/^$/)
    expect(health('On track')).toHaveClass('is-active')
  })

  it('retains later changes in the sending field and drops drafts on workspace change', async () => {
    let finish!: () => void
    const post = vi.fn(() => new Promise<void>(resolve => { finish = resolve }))
    const { open, user, change, data } = updateReminders(kind, post)
    await open('North')
    await user.click(await box())
    await user.keyboard('First')
    await user.click(screen.getByRole('button', { name: 'Post update' }))
    await user.click(await box())
    await user.keyboard('Later')
    await user.click(health('At risk'))
    await act(async () => finish())
    expect(await box()).toHaveTextContent('Later')
    expect(health('At risk')).toHaveClass('is-active')
    change({ ...data, workspace: { ...data.workspace, id: 'another' } })
    expect(await box()).toHaveTextContent(/^$/)
    change(data)
    expect(await box()).toHaveTextContent(/^$/)
    await user.click(await box())
    await user.keyboard('Sign out')
    act(() => clearSessionCaches(viewer.id, data.workspace.urlKey))
    expect(await box()).toHaveTextContent('Sign out')
    act(() => clearSessionCaches())
    expect(await box()).toHaveTextContent(/^$/)
  })
})

it('ages visible notifications and preserves unchanged rows as snoozes expire', async () => {
  vi.useFakeTimers({ toFake: ['Date', 'setInterval', 'clearInterval'] })
  try {
    const now = Date.now()
    const items = unread.map((item, i) => ({ ...item, updatedAt: new Date(now - (i ? 7200000 : 300000)).toISOString(),
      snoozedUntil: i === 2 ? new Date(now + 30000).toISOString() : undefined }))
    vi.mocked(fetchInboxNotifications).mockResolvedValue(list(items))
    renderInbox()
    await screen.findByText('Alpha')
    const older = () => shownRows.mock.lastCall![0].find((item: Notification) => item.id === 'n-2')
    expect(row('Alpha')).toHaveTextContent('5m')
    expect(queryRow('Charlie')).toBeUndefined()
    const before = older()
    expect(before).toBeDefined()
    act(() => vi.advanceTimersByTime(60_000))
    expect(row('Alpha')).toHaveTextContent('6m')
    expect(row('Alpha')).toHaveAccessibleName(/6m/)
    expect(older()).toBe(before)
    fireEvent.click(row('Charlie'))
    expect(await screen.findByTestId('issue-detail')).toHaveTextContent('Charlie')
  } finally { vi.useRealTimers() }
})

it('renders issue notification summaries in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list([
    unread[0], { ...unread[1], type: 'mention' }, { ...unread[2], type: 'issueUpdated', occurrenceCount: 2 },
  ]))
  renderInbox()
  await screen.findByText('Alpha')
  expect.soft(row('Alpha')).toHaveTextContent('Teammate 将事项指派给了你')
  expect.soft(row('Bravo')).toHaveTextContent('Teammate 在 TST-2 中提到了你')
  expect(row('Charlie')).toHaveTextContent('Teammate 更新了该事项 · 2 条更新')
})

it('uses the recorded workflow name for earlier moves in Chinese', async ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  vi.mocked(fetchInboxNotifications).mockResolvedValue(list(unread.map(item => ({ ...item, activityId: item.id, type: 'issueUpdated' }))))
  const moves = [{ state: 'Review', stateType: 'started' }, { state: 'Done', stateType: 'completed' }, { state: 'Done', stateType: 'started' }]
  renderInbox([], vi.fn(), Object.fromEntries(unread.map((item, i) => [item.issueId, [{
    id: item.id, type: 'issue.updated', actor: teammate, createdAt: item.createdAt, metadata: { stateId: 'past', ...moves[i] },
  }]])))
  await screen.findByText('Alpha')
  expect.soft(row('Alpha')).toHaveTextContent('将事项移至Review')
  expect.soft(row('Bravo')).toHaveTextContent('将事项移至完成')
  expect(row('Charlie')).toHaveTextContent('将事项移至Done')
})
