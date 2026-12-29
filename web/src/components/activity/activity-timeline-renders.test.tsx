import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { expect, it, vi } from 'vitest'
import * as icons from '@/components/issue/issue-icons'
import * as reactions from '@/components/reactions/emoji-picker'
import * as menus from '@/components/ui/dropdown-menu'
import * as hints from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { Comment } from '@/types/flow'
import { ActivityTimeline } from './activity-timeline'

const root: Comment = { id: 'root', version: 1, body: 'Original', user: teammate, createdAt: '2026-09-02T00:00:00Z', reactions: { '👍': [teammate.id] } }
const props = { viewerId: viewer.id, onReply: vi.fn(), onEdit: vi.fn(), onDelete: vi.fn() }

it('renders only the arriving card and the changed reaction across history refreshes', async () => {
  const cards = vi.spyOn(reactions, 'ReactionPills')
  const history = vi.spyOn(icons, 'PriorityIcon')
  const data = makeBootstrap()
  const events = [{ id: 'event', type: 'issue.updated', actor: viewer, createdAt: '2026-09-01T00:00:00Z', metadata: { priority: '2' } }]
  const comments = [root, ...Array.from({ length: 9 }, (_, i) => ({ ...root, id: String(i) }))]
  const timeline = (rows: Comment[]) => <I18nProvider><ActivityTimeline {...props} context={{ ...data }} events={structuredClone(events)}
    comments={structuredClone(rows)} onReaction={vi.fn()} onResolve={vi.fn()} onThreadSubscription={vi.fn()}/></I18nProvider>
  try {
    const view = render(timeline(comments))
    expect([cards.mock.calls.length, history.mock.calls.length]).toEqual([10, 1])
    cards.mockClear()
    history.mockClear()
    const arrived = [...comments, { ...root, id: 'new', body: 'Incoming' }]
    view.rerender(timeline(arrived))
    expect(screen.getByText('Incoming')).toBeInTheDocument()
    const arrival = [cards.mock.calls.length, history.mock.calls.length]
    cards.mockClear()
    history.mockClear()
    const pill = view.container.querySelector('#comment-root .reaction-pills button')!
    await userEvent.click(pill)
    view.rerender(timeline([{ ...root, reactions: { '👍': [teammate.id, viewer.id] } }, ...arrived.slice(1)]))
    expect(pill).toHaveAttribute('aria-pressed', 'true')
    expect({ arrival, reaction: [cards.mock.calls.length, history.mock.calls.length] }).toEqual({ arrival: [1, 0], reaction: [1, 0] })
  } finally {
    cards.mockRestore()
    history.mockRestore()
  }
})

it('redraws only the renamed viewer’s own thread out of 300', () => {
  const cards = vi.spyOn(reactions, 'ReactionPills')
  try {
    const comments = Array.from({ length: 300 }, (_, i) => ({ ...root, id: String(i), user: i ? teammate : viewer }))
    const data = makeBootstrap()
    const timeline = (user: typeof viewer) => <I18nProvider><ActivityTimeline {...props} events={[]} comments={comments}
      context={{ ...data, users: [user, teammate] }} onReaction={vi.fn()}/></I18nProvider>
    const { rerender, container } = render(timeline(viewer))
    expect(cards).toHaveBeenCalledTimes(300)
    cards.mockClear()
    rerender(timeline({ ...viewer, displayName: 'Fresh name', avatarUrl: '/fresh.png' }))
    expect.soft(cards).toHaveBeenCalledTimes(1)
    expect.soft(container.querySelector('#comment-0 strong')).toHaveTextContent('Fresh name')
    expect(container.querySelector('#comment-0 img')).toHaveAttribute('src', '/fresh.png')
  } finally { cards.mockRestore() }
})

it('keeps deleted authors anonymous with either a newer directory or a newer comment', () => {
  const deleted = { ...teammate, deleted: true, displayName: 'Deleted user', avatarUrl: undefined }
  const person = { ...teammate, avatarUrl: '/old.png' }
  const timeline = (user: typeof teammate, member?: typeof teammate) => <I18nProvider><ActivityTimeline {...props} events={[]}
    comments={[{ ...root, user }]} context={makeBootstrap({ users: member ? [member] : [] })} onReaction={vi.fn()}/></I18nProvider>
  const view = render(timeline(deleted, person))
  expect(view.container.querySelector('strong')).toHaveTextContent('Deleted user')
  view.rerender(timeline(person, deleted))
  expect(view.container.querySelector('strong')).toHaveTextContent('Deleted user')
  expect(view.container.querySelector('header img')).toBeNull()
  view.rerender(timeline(person))
  expect(view.container.querySelector('strong')).toHaveTextContent('Deleted user')
})

it('shows a remote reply and author update, then uses current rights and handler on first menu use', async () => {
  const old = vi.fn(), latest = vi.fn()
  const timeline = (comments: Comment[], canModerate: boolean, onThreadSubscription: typeof old) =>
    <I18nProvider><ActivityTimeline {...props} events={[]} comments={comments} canModerate={canModerate}
      onReaction={vi.fn()} onThreadSubscription={onThreadSubscription}/></I18nProvider>
  const view = render(timeline([root], false, old))
  const changed = { ...root, user: { ...teammate, displayName: 'New name', avatarUrl: '/new.png' } }
  const rows = [changed, { ...changed, id: 'reply', parentId: root.id, body: 'Remote reply' }]
  view.rerender(timeline(rows, false, old))
  view.rerender(timeline(rows, true, old))
  view.rerender(timeline(structuredClone(rows), true, latest))
  const card = view.container.querySelector<HTMLElement>('[data-activity-anchor="comment-root"]')!
  expect(card.querySelector('strong')).toHaveTextContent('New name')
  expect(card.querySelector('img')).toHaveAttribute('src', '/new.png')
  expect(screen.getByText('Remote reply')).toBeInTheDocument()
  await userEvent.click(within(card).getByRole('button', { name: 'Comment options' }))
  expect(screen.getByRole('menuitem', { name: 'Delete comment' })).toBeInTheDocument()
  expect(screen.queryByRole('menuitem', { name: 'Edit comment' })).toBeNull()
  await userEvent.click(screen.getByRole('menuitem', { name: 'Subscribe to thread' }))
  expect(latest).toHaveBeenCalledExactlyOnceWith(root.id, 'subscribed')
  expect(old).not.toHaveBeenCalled()
})

it('refreshes label color, reaction order and relative times without a version change', () => {
  vi.useFakeTimers()
  try {
    vi.setSystemTime(new Date('2026-09-02T00:00:45Z'))
    const data = makeBootstrap()
    const events = [{ id: 'event', type: 'issue.updated', actor: teammate, createdAt: root.createdAt, metadata: { addedLabelIds: data.labels[0].id } }]
    const timeline = (color: string, reactions: Comment['reactions']) =>
      <I18nProvider><ActivityTimeline {...props} events={events} comments={[{ ...root, reactions }]} onReaction={vi.fn()}
        context={{ ...data, labels: [{ ...data.labels[0], color }] }}/></I18nProvider>
    const view = render(timeline('#ff0000', { '👍': [teammate.id], '❤️': [viewer.id] }))
    const label = view.container.querySelector<HTMLElement>('.activity-label i')!
    expect(label.style.backgroundColor).toBe('rgb(255, 0, 0)')
    expect(screen.getAllByText('just now')).toHaveLength(2)
    view.rerender(timeline('#00ff00', { '❤️': [viewer.id], '👍': [teammate.id] }))
    expect(label.style.backgroundColor).toBe('rgb(0, 255, 0)')
    expect(view.container.querySelector('.reaction-pills button')).toHaveTextContent('❤️')
    act(() => vi.advanceTimersByTime(30_000))
    expect(screen.getAllByText('1min ago')).toHaveLength(2)
  } finally {
    vi.useRealTimers()
  }
})

it('reveals the latest inline selection and removes the quote when it is cleared', async () => {
  const reveal = vi.fn()
  const name = 'flow-reveal-description-selection'
  window.addEventListener(name, reveal)
  try {
    const timeline = (selection?: { issueId: string; from: number; to: number; text: string }) =>
      <I18nProvider><ActivityTimeline {...props} events={[]} comments={[{ ...root, body: 'Original.', bodyData: { selection } }]} onReaction={vi.fn()}/></I18nProvider>
    const first = { issueId: 'issue', from: 1, to: 5, text: 'Text' }
    const latest = { ...first, from: 8, to: 12 }
    const view = render(timeline(first))
    view.rerender(timeline(latest))
    await userEvent.click(screen.getByRole('button', { name: 'Text' }))
    expect(reveal).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ detail: latest }))
    view.rerender(timeline())
    expect(screen.queryByRole('button', { name: 'Text' })).toBeNull()
  } finally {
    window.removeEventListener(name, reveal)
  }
})

const reply = { ...root, id: 'answer', parentId: root.id, body: 'First reply' }

it('mounts no untouched comment menus, pickers or activity hints', async ({ onTestFinished }) => {
  const menu = vi.spyOn(menus, 'DropdownMenu')
  const picker = vi.spyOn(reactions, 'EmojiPicker')
  const hint = vi.spyOn(hints, 'FlowTooltip')
  const user = userEvent.setup()
  const copy = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
  onTestFinished(() => { menu.mockRestore(); picker.mockRestore(); hint.mockRestore(); copy.mockRestore() })
  const events = [{ id: 'event', type: 'issue.created', actor: viewer, createdAt: root.createdAt, metadata: {} }]
  const { container } = render(<I18nProvider><ActivityTimeline {...props} events={events} comments={[root, reply]} onReaction={vi.fn()}/></I18nProvider>)
  expect(screen.getAllByLabelText('Comment options')).toHaveLength(2)
  expect(screen.getAllByLabelText('Add reaction')).toHaveLength(2)
  expect([menu, picker, hint].map(spy => spy.mock.calls.length)).toEqual([0, 0, 0])
  const time = container.querySelector<HTMLAnchorElement>('.activity-time a')!
  act(() => time.focus())
  expect(screen.getByRole('tooltip')).toHaveTextContent(time.getAttribute('aria-label')!)
  await user.keyboard('{Enter}')
  expect(copy).toHaveBeenCalledExactlyOnceWith(time.href)
  expect(time.hash).toBe('#activity-event')
})

it('opens both controls on the first Enter in tab order and restores focus after a new comment', async () => {
  const user = userEvent.setup()
  const timeline = (comments: Comment[], canModerate = false) => <I18nProvider><ActivityTimeline {...props}
    events={[]} comments={comments} canModerate={canModerate} onReaction={vi.fn()}/></I18nProvider>
  const view = render(timeline([root]))
  const reaction = screen.getByLabelText('Add reaction')
  const options = screen.getByLabelText('Comment options')
  act(() => screen.getByRole('link').focus())
  for (const trigger of [reaction, options]) {
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    await user.tab()
    expect(trigger).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(trigger).toHaveAttribute('aria-expanded', 'true')
    if (trigger === reaction) {
      expect(screen.getByLabelText('Search emoji…')).toHaveFocus()
    } else {
      const item = screen.getByRole('menuitem', { name: 'Copy link to comment' })
      expect(item).toHaveFocus()
      const incoming = { ...root, id: 'new', body: 'New comment', createdAt: '2026-09-02T00:00:01Z' }
      view.rerender(timeline([root, incoming], true))
      expect(screen.getByText(incoming.body)).toBeInTheDocument()
      expect(item).toHaveFocus()
      expect(screen.getByRole('menuitem', { name: 'Delete comment' })).toBeVisible()
    }
    await user.keyboard('{Escape}')
    await waitFor(() => expect(trigger).toHaveFocus())
  }
})

it('keeps emoji search focused when Comment options finishes closing', async ({ onTestFinished }) => {
  vi.useFakeTimers()
  onTestFinished(() => { vi.useRealTimers() })
  render(<I18nProvider><ActivityTimeline {...props} events={[]} comments={[root]} onReaction={vi.fn()}/></I18nProvider>)
  const reaction = screen.getByLabelText('Add reaction')
  fireEvent.pointerDown(screen.getByLabelText('Comment options'), { button: 0, pointerType: 'mouse' })
  fireEvent.keyDown(screen.getByRole('menu'), { key: 'Escape' })
  fireEvent.click(reaction)
  const search = screen.getByLabelText('Search emoji…')
  expect(search).toHaveFocus()
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(search).toHaveFocus()
  fireEvent.keyDown(search, { key: 'Escape' })
  await act(() => vi.advanceTimersByTimeAsync(0))
  expect(reaction).toHaveFocus()
})

it('opens reply options on the first right click', () => {
  render(<I18nProvider><ActivityTimeline {...props} events={[]} comments={[root, reply]} onReaction={vi.fn()}/></I18nProvider>)
  const options = screen.getAllByLabelText('Comment options')[1]
  fireEvent.contextMenu(options, { button: 2 })
  expect(options).toHaveAttribute('aria-expanded', 'true')
  expect(screen.getByRole('menuitem', { name: 'Copy link to comment' })).toBeVisible()
})

it('keeps the reply picker search through an update and sends the reaction to the latest handler', async () => {
  const user = userEvent.setup()
  const latest = vi.fn()
  const timeline = (body: string, onReaction: typeof latest) => <I18nProvider><ActivityTimeline {...props}
    events={[]} comments={[root, { ...reply, body }]} onReaction={onReaction}/></I18nProvider>
  const view = render(timeline(reply.body, vi.fn()))
  const button = screen.getAllByLabelText('Add reaction')[1]
  await user.click(button)
  const search = screen.getByLabelText('Search emoji…')
  await user.keyboard('rocket')
  view.rerender(timeline('Edited reply', latest))
  expect(screen.getByText('Edited reply')).toBeInTheDocument()
  expect(search).toHaveFocus()
  expect(search).toHaveValue('rocket')
  await user.click(screen.getByTitle('rocket'))
  expect(latest).toHaveBeenCalledExactlyOnceWith(reply.id, '🚀')
  await waitFor(() => expect(button).toHaveFocus())
})
