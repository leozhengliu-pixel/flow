import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { createRef } from 'react'
import { I18nProvider } from '@/i18n/i18n'
import type { AgentSession } from '@/types/flow'
import { buildChatHistory, chatHistoryGroup, isChatRelatedTo } from './agent-chat-history-model'
import { AgentChatHistoryPopover } from './agent-chat-history-popover'

const api = vi.hoisted(() => ({ listAgentSessions: vi.fn(), markAgentSessionRead: vi.fn() }))
vi.mock('@/lib/api', () => api)

// Tuesday, 13 October 2026, 09:00 local time.
const NOW = new Date(2026, 9, 13, 9, 0, 0)
const MINUTE = 60_000
const HOUR = 60 * MINUTE
const DAY = 24 * HOUR

function session(id: string, title: string, age: number, extra: Partial<AgentSession> = {}): AgentSession {
  const updatedAt = new Date(NOW.getTime() - age).toISOString()
  return {
    id, slugId: `${id}-slug`, userId: 'user-1', title, favorite: false, location: 'page', issueIds: [], skillIds: [], messages: [],
    createdAt: updatedAt, updatedAt, ...extra,
  }
}

const sessions = [
  session('a', 'QA Pill Measure Options', 27 * MINUTE),
  session('b', 'Choose Next QA Action', 29 * MINUTE),
  session('c', 'Formatting Test with FLO-1', 4 * DAY),
  session('d', '介绍 参照应用的 cycle', 13 * DAY),
  session('e', 'Triage agent', 14 * DAY),
  session('f', 'create team: yes', 15 * DAY, { lastReadAt: new Date(NOW.getTime() - 16 * DAY).toISOString() }),
  session('g', 'Summarize Document 123', 2 * MINUTE, { documentIds: ['doc-1'], location: 'toolbar' }),
]

function renderPopover(props: Partial<Parameters<typeof AgentChatHistoryPopover>[0]> = {}) {
  const onSelect = vi.fn()
  const onClose = vi.fn()
  const anchorRef = createRef<HTMLButtonElement>()
  const dialog = (changes = props) => (
    <I18nProvider>
      <button aria-label="Chat history" ref={anchorRef} type="button" />
      <AgentChatHistoryPopover anchorRef={anchorRef} onClose={onClose} onSelect={onSelect} open sessions={sessions} {...changes} />
    </I18nProvider>
  )
  const view = render(dialog())
  return { onSelect, onClose, anchorRef, ...view, update: (changes: typeof props) => view.rerender(dialog(changes)) }
}

describe('chat history grouping', () => {
  it('groups by calendar week, newest first, with the reference labels', () => {
    const { sections } = buildChatHistory(sessions.slice().sort((x, y) => Date.parse(y.updatedAt) - Date.parse(x.updatedAt)), { now: NOW })
    expect(sections.map((section) => [section.label, section.count, section.sessions.map((item) => item.id).join('')])).toEqual([
      ['Today', undefined, 'gab'],
      ['Last week', undefined, 'c'],
      ['{count} weeks ago', 2, 'def'],
    ])
  })

  it('labels yesterday, this week and weeks further back', () => {
    const at = (days: number) => chatHistoryGroup(new Date(NOW.getTime() - days * DAY).toISOString(), NOW)
    expect(at(0).label).toBe('Today')
    expect(at(1).label).toBe('Yesterday')
    // Oct 11 (Sunday) belongs to the previous Monday-first week; Oct 12 is yesterday.
    expect(at(2).label).toBe('Last week')
    expect(at(8).label).toBe('Last week')
    expect(at(9).id).toBe('weeks-2')
    expect(at(16)).toMatchObject({ label: '{count} weeks ago', count: 3 })
    expect(at(120).label).toBe('Older')
    expect(chatHistoryGroup(NOW.toISOString(), new Date(2026, 9, 15, 9)).label).toBe('This week')
  })

  it('lists related chats first and does not repeat them in the time groups', () => {
    const { sections } = buildChatHistory(sessions, { now: NOW, related: { type: 'document', id: 'doc-1' } })
    expect(sections[0]).toMatchObject({ id: 'related', entity: 'document' })
    expect(sections[0].sessions.map((item) => item.id)).toEqual(['g'])
    expect(sections.flatMap((section) => section.sessions).filter((item) => item.id === 'g')).toHaveLength(1)
    expect(isChatRelatedTo(sessions[6], { type: 'document', id: 'doc-1' })).toBe(true)
    expect(isChatRelatedTo(sessions[6], { type: 'project', id: 'doc-1' })).toBe(false)
  })

  it('searches titles into one flat list ranked by where the query appears', () => {
    const result = buildChatHistory(sessions, { query: 'qa', now: NOW })
    expect(result.flat).toBe(true)
    expect(result.rows.map((item) => item.id)).toEqual(['a', 'b'])
    expect(buildChatHistory(sessions, { query: 'zzzq' }).rows).toEqual([])
  })
})

describe('AgentChatHistoryPopover', () => {
  beforeEach(() => {
    api.listAgentSessions.mockReset()
    api.listAgentSessions.mockResolvedValue([])
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(NOW)
  })
  afterEach(() => vi.useRealTimers())

  it('cancels the outstanding page when history closes', () => {
    api.listAgentSessions.mockReturnValueOnce(new Promise(() => {}))
    const { update } = renderPopover()
    const signal = api.listAgentSessions.mock.calls[0][1]
    expect(signal?.aborted).toBe(false)
    update({ open: false })
    expect(api.listAgentSessions).toHaveBeenCalledOnce()
    expect(signal.aborted).toBe(true)
  })

  it('renders nothing while closed', () => {
    renderPopover({ open: false })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('shows group headers, titles, short ages and the unread dot', () => {
    renderPopover()
    const dialog = screen.getByRole('dialog', { name: 'Chat history' })
    expect(screen.getByRole('combobox', { name: 'Chat history' })).toHaveFocus()
    expect(screen.getByPlaceholderText('Chat history')).toBeVisible()
    for (const heading of ['Today', 'Last week', '2 weeks ago']) expect(within(dialog).getByText(heading)).toBeInTheDocument()
    const row = (title: string) => screen.getByText(title).closest('[role=option]') as HTMLElement
    expect(within(row('QA Pill Measure Options')).getByText('27min')).toBeInTheDocument()
    expect(within(row('Summarize Document 123')).getByText('2min')).toBeInTheDocument()
    expect(within(row('Formatting Test with FLO-1')).getByText('4d')).toBeInTheDocument()
    expect(within(row('介绍 参照应用的 cycle')).getByText('13d')).toBeInTheDocument()
    expect(within(row('Triage agent')).getByText('2w')).toBeInTheDocument()
    // Only the chat updated after it was last read is unread.
    expect(row('create team: yes').querySelector('[class*="dot"]')).not.toBeNull()
    expect(row('Triage agent').querySelector('[class*="dot"]')).toBeNull()
    expect(row('QA Pill Measure Options').querySelector('[class*="dot"]')).toBeNull()
  })

  it('puts the page entity\'s chats under "Related to this …" and labels toolbar chats', () => {
    renderPopover({ related: { type: 'document', id: 'doc-1' }, toolbarSessionIds: ['g'] })
    const headings = screen.getAllByRole('group').map((group) => group.getAttribute('aria-label'))
    expect(headings[0]).toBe('Related to this document')
    expect(headings.filter((label) => label === 'Today')).toHaveLength(1)
    const row = screen.getByText('Summarize Document 123').closest('[role=option]') as HTMLElement
    expect(within(row).getByText('Toolbar')).toBeInTheDocument()
    expect(screen.getByText('QA Pill Measure Options').closest('[role=option]')).not.toHaveTextContent('Toolbar')
  })

  it('filters while typing, hides the headings and highlights the best match', async () => {
    const user = userEvent.setup()
    renderPopover()
    await user.type(screen.getByRole('combobox'), 'qa')
    expect(screen.getAllByRole('option').map((option) => option.textContent)).toEqual([expect.stringContaining('QA Pill'), expect.stringContaining('Choose Next QA')])
    expect(screen.queryByText('Today')).not.toBeInTheDocument()
    expect(screen.getAllByRole('option')[0]).toHaveAttribute('data-focused', 'true')
    expect(screen.getByRole('status')).toHaveTextContent('Showing 2 items')
    await user.type(screen.getByRole('combobox'), ' pill')
    expect(screen.getByRole('status')).toHaveTextContent(/^Showing 1 item$/)
    expect(screen.getByRole('combobox')).toHaveAccessibleDescription('Scroll down or search to load older chats.')
    await user.clear(screen.getByRole('combobox'))
    expect(screen.getAllByRole('option').some((option) => option.getAttribute('data-focused') === 'true')).toBe(false)
  })

  it('shows an empty state when nothing matches', async () => {
    const user = userEvent.setup()
    renderPopover()
    await user.type(screen.getByRole('combobox'), 'zzzq')
    expect(await screen.findByText('No matching history')).toBeInTheDocument()
    expect(screen.queryByRole('option')).not.toBeInTheDocument()
  })

  it('moves with the arrow keys (wrapping), Tab and End, tracking the active option', async () => {
    const user = userEvent.setup()
    renderPopover()
    const input = screen.getByRole('combobox')
    const focused = () => screen.getAllByRole('option').findIndex((option) => option.getAttribute('data-focused') === 'true')
    expect(focused()).toBe(-1)
    await user.keyboard('{ArrowDown}')
    expect(focused()).toBe(0)
    expect(input).toHaveAttribute('aria-activedescendant', screen.getAllByRole('option')[0].id)
    await user.keyboard('{ArrowDown}{Tab}')
    expect(focused()).toBe(2)
    await user.keyboard('{ArrowUp}{ArrowUp}{ArrowUp}')
    expect(focused()).toBe(sessions.length - 1)
    await user.keyboard('{Home}')
    expect(focused()).toBe(0)
    await user.keyboard('{End}')
    expect(focused()).toBe(sessions.length - 1)
    expect(input).toHaveFocus()
  })

  it('keeps the last chat focused while ArrowDown loads older chats', async () => {
    api.listAgentSessions.mockResolvedValueOnce({ items: sessions.slice(0, 2), nextCursor: 'more' }).mockResolvedValueOnce([sessions[2]])
    renderPopover({ sessions: [] })
    const last = await screen.findByText(sessions[1].title)
    fireEvent.mouseMove(last)
    const down = () => fireEvent.keyDown(screen.getByRole('combobox'), { key: 'ArrowDown' })
    down()
    expect(last.closest('[role=option]')).toHaveAttribute('data-focused', 'true')
    const older = await screen.findByText(sessions[2].title)
    down()
    expect(older.closest('[role=option]')).toHaveAttribute('data-focused', 'true')
  })

  it('follows the mouse', async () => {
    const user = userEvent.setup()
    renderPopover()
    await user.hover(screen.getByText('Choose Next QA Action'))
    expect(screen.getByText('Choose Next QA Action').closest('[role=option]')).toHaveAttribute('data-focused', 'true')
  })

  it('Enter opens the highlighted chat without leaving the page', async () => {
    const user = userEvent.setup()
    const location = window.location.href
    const { onSelect, onClose } = renderPopover()
    await user.keyboard('{Enter}')
    expect(onSelect).not.toHaveBeenCalled()
    await user.keyboard('{ArrowDown}{ArrowDown}{Enter}')
    expect(onSelect).toHaveBeenCalledTimes(1)
    expect(onSelect.mock.calls[0][0].id).toBe('a')
    expect(onClose).toHaveBeenCalledWith()
    expect(window.location.href).toBe(location)
  })

  it('clicking a row selects that chat and closes', async () => {
    const user = userEvent.setup()
    const location = window.location.href
    const { onSelect, onClose } = renderPopover()
    await user.click(screen.getByText('Triage agent'))
    expect(onSelect).toHaveBeenCalledWith(expect.objectContaining({ id: 'e' }))
    expect(onClose).toHaveBeenCalled()
    expect(window.location.href).toBe(location)
  })

  it('Escape inside the popover closes it and asks to restore focus; clicks outside close it, the button does not', async () => {
    const user = userEvent.setup()
    const { onClose, anchorRef } = renderPopover()
    await user.keyboard('{Escape}')
    expect(onClose).toHaveBeenCalledWith({ restoreFocus: true })
    onClose.mockClear()
    await user.click(anchorRef.current!)
    expect(onClose).not.toHaveBeenCalled()
    await user.click(document.body)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('does not list chats without a slug or loop builder chats', () => {
    renderPopover({ sessions: [session('x', 'Unsaved chat', MINUTE, { slugId: '' }), session('y', 'Loop builder', MINUTE, { loopIds: ['loop-1'] }), session('z', 'Saved chat', MINUTE)] })
    expect(screen.getAllByRole('option')).toHaveLength(1)
    expect(screen.getByText('Saved chat')).toBeInTheDocument()
  })

  it.each([true, false])('fills short history pages and finds older related chats (related %s)', async related => {
    const older = session('old', 'Older notes', 20 * DAY, { documentIds: ['doc-1'] })
    api.listAgentSessions.mockResolvedValueOnce({ items: sessions.slice(0, 3), nextCursor: 'two' })
      .mockResolvedValueOnce({ items: [], nextCursor: 'three' }).mockResolvedValueOnce([older])
    renderPopover({ sessions: [], related: related ? { type: 'document', id: 'doc-1' } : undefined })
    const view = screen.getByRole('listbox').parentElement!
    Object.defineProperties(view, { clientHeight: { value: 300 }, scrollHeight: { value: related ? 600 : 300 } })
    await waitFor(() => expect(api.listAgentSessions).toHaveBeenCalledTimes(related ? 3 : 2))
    expect(api.listAgentSessions.mock.calls).toEqual(related ? [['', expect.any(AbortSignal)], ['two', expect.any(AbortSignal)], ['three', expect.any(AbortSignal)]] : [['', expect.any(AbortSignal)], ['two', expect.any(AbortSignal)]])
    if (!related) fireEvent.wheel(view, { deltaY: 1 })
    await screen.findByText(older.title)
    expect(screen.getAllByRole('option')[related ? 0 : 3]).toHaveTextContent(older.title)
  })

  it('bounds history opening to 200 rows, scrolls one page and searches through 1,000 chats', async () => {
    const chats = Array.from({ length: 1000 }, (_, i) => session(String(i), 'History ' + i, i * MINUTE))
    let rows = 0
    api.listAgentSessions.mockImplementation(async (cursor: string) => {
      const end = Number(cursor) + 200
      const items = chats.slice(Number(cursor), end)
      rows += items.length
      return { items, nextCursor: end < chats.length ? String(end) : '' }
    })
    const { onSelect } = renderPopover({ sessions: [sessions[5]], toolbarSessionIds: [sessions[5].id] })
    Object.defineProperties(screen.getByRole('listbox').parentElement!, { clientHeight: { value: 200 }, scrollHeight: { get: () => 328 + rows * 2 } })
    await screen.findByText('History 199')
    const cost = { requests: api.listAgentSessions.mock.calls.length, rows }
    console.info('history open', cost)
    expect(cost).toEqual({ requests: 1, rows: 200 })
    const open = screen.getByText('Toolbar').closest('[role=option]')
    expect(open).toHaveAttribute('data-unread', 'true')
    const viewport = screen.getByRole('listbox').parentElement!
    fireEvent.scroll(viewport, { target: { scrollTop: 400 } })
    expect(await screen.findByText('History 399')).toBeVisible()
    expect(screen.getByText('Toolbar').closest('[role=option]')).toBe(open)
    expect(viewport.scrollTop).toBe(400)
    expect(api.listAgentSessions).toHaveBeenCalledTimes(2)
    const input = screen.getByRole('combobox')
    fireEvent.change(input, { target: { value: 'History 999' } })
    await screen.findByText('History 999')
    expect(api.listAgentSessions.mock.calls).toEqual([['', expect.any(AbortSignal)], ['200', expect.any(AbortSignal)], ['400', expect.any(AbortSignal)], ['600', expect.any(AbortSignal)], ['800', expect.any(AbortSignal)]])
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onSelect).toHaveBeenCalledWith(chats[999])
  })

  it('keeps a search started during the first read ranked as older replies arrive', async () => {
    const newer = session('recent', 'Latest plan', MINUTE)
    const older = session('older', 'Plan review', DAY, { lastReadAt: new Date(NOW.getTime() - 2 * DAY).toISOString() })
    const interrupted = { ...older, messages: [{ id: 'reply', role: 'assistant', createdAt: older.updatedAt,
      content: 'Partial', outcome: { status: 'interrupted' } }] }
    let finish!: () => void
    api.listAgentSessions.mockResolvedValueOnce({ items: [newer], nextCursor: 'more' })
      .mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items: [interrupted], nextCursor: '' }) }))
    const { onSelect } = renderPopover({ sessions: [] })
    const input = screen.getByRole('combobox')
    fireEvent.change(input, { target: { value: 'plan' } })
    expect(await screen.findByText(newer.title)).toBeVisible()
    expect(screen.getByRole('option')).toHaveAttribute('data-focused', 'true')
    await act(async () => finish())
    const top = screen.getAllByRole('option')[0]
    expect(top).toHaveTextContent('Stopped responding')
    expect(top).toHaveAttribute('data-unread', 'true')
    expect(top).toHaveAttribute('data-focused', 'true')
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onSelect).toHaveBeenCalledWith(interrupted)
  })

  it('searches all 60 chats automatically and waits for the oldest before showing no matches', async () => {
    const chats = Array.from({ length: 60 }, (_, i) => session(String(i), 'History ' + i, i * MINUTE))
    let finish!: () => void
    api.listAgentSessions.mockResolvedValueOnce({ items: chats.slice(0, 50), nextCursor: 'older' })
      .mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items: chats.slice(50), nextCursor: '' }) }))
    const { onSelect } = renderPopover({ sessions: [] })
    expect(await screen.findByText('History 0')).toBeVisible()
    expect(screen.queryByText('Load more')).toBeNull()
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'History 59' } })
    await waitFor(() => expect(api.listAgentSessions).toHaveBeenCalledTimes(2))
    expect(screen.queryByText('No matching history')).toBeNull()
    await act(async () => finish())
    expect(screen.getByText('History 59')).toBeVisible()
    expect(screen.getByRole('option')).toHaveAttribute('data-focused', 'true')
    fireEvent.keyDown(screen.getByRole('combobox'), { key: 'Enter' })
    expect(onSelect).toHaveBeenCalledWith(chats[59])
    expect(api.listAgentSessions.mock.calls).toEqual([['', expect.any(AbortSignal)], ['older', expect.any(AbortSignal)]])
    fireEvent.change(screen.getByRole('combobox'), { target: { value: '' } })
    expect(screen.getAllByRole('option')).toHaveLength(60)
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'no match' } })
    expect(screen.getByText('No matching history')).toBeVisible()
  })

  it('keeps live edits and deletions when a stale page arrives', async () => {
    let finish!: () => void
    const first = Promise.resolve({ items: [sessions[0]], nextCursor: 'older' })
    api.listAgentSessions.mockReturnValueOnce(first)
      .mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items: sessions.slice(0, 3), nextCursor: '' }) }))
    const { update } = renderPopover({ sessions: sessions.slice(0, 2) })
    await act(async () => { await first })
    expect(await screen.findByText(sessions[0].title)).toBeVisible()
    fireEvent.scroll(screen.getByRole('listbox').parentElement!)
    await waitFor(() => expect(api.listAgentSessions).toHaveBeenCalledTimes(2))
    const edited = session('a', 'Renamed', MINUTE)
    update({ sessions: [edited] })
    await act(async () => finish())
    expect(screen.getByText('Renamed')).toBeVisible()
    expect(screen.getByText(sessions[2].title)).toBeVisible()
    expect(screen.getAllByRole('option')).toHaveLength(2)
  })

  it('drops a deleted page-only chat and stops on close', async () => {
    let finish!: () => void
    api.listAgentSessions.mockResolvedValueOnce({ items: [sessions[0]], nextCursor: 'older' })
      .mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items: [], nextCursor: 'oldest' }) }))
    const { update } = renderPopover({ sessions: [] })
    expect(await screen.findByText(sessions[0].title)).toBeVisible()
    fireEvent.scroll(screen.getByRole('listbox').parentElement!)
    await waitFor(() => expect(api.listAgentSessions).toHaveBeenCalledTimes(2))
    update({ sessions: [], removed: new Set([sessions[0].id]) })
    expect(screen.queryByText(sessions[0].title)).toBeNull()
    update({ open: false })
    await act(async () => finish())
    expect(api.listAgentSessions.mock.calls).toEqual([['', expect.any(AbortSignal)], ['older', expect.any(AbortSignal)]])
  })

  it('retries only the failed page and keeps earlier chats once', async () => {
    api.listAgentSessions.mockResolvedValueOnce({ items: [sessions[0]], nextCursor: 'older' })
      .mockRejectedValueOnce(new Error('busy')).mockResolvedValueOnce({ items: [sessions[0], sessions[2]], nextCursor: '' })
    renderPopover({ sessions: [] })
    expect(await screen.findByText(sessions[0].title)).toBeVisible()
    fireEvent.scroll(screen.getByRole('listbox').parentElement!)
    expect(await screen.findByRole('alert')).toHaveTextContent("Couldn't load chat history.")
    expect(screen.getByText(sessions[0].title)).toBeVisible()
    fireEvent.click(screen.getByText('Retry'))
    expect(await screen.findByText(sessions[2].title)).toBeVisible()
    expect(screen.getAllByRole('option')).toHaveLength(2)
    expect(api.listAgentSessions.mock.calls).toEqual([['', expect.any(AbortSignal)], ['older', expect.any(AbortSignal)], ['older', expect.any(AbortSignal)]])
    expect(screen.queryByRole('alert')).toBeNull()
  })

  it('reaches Retry with Tab and activates it with Enter after a page fails', async () => {
    const user = userEvent.setup()
    api.listAgentSessions.mockResolvedValueOnce({ items: [sessions[0]], nextCursor: 'more' })
      .mockRejectedValueOnce(new Error('busy')).mockResolvedValueOnce({ items: [sessions[1]], nextCursor: '' })
    const { onSelect } = renderPopover({ sessions: [] })
    expect(await screen.findByText(sessions[0].title)).toBeVisible()
    fireEvent.scroll(screen.getByRole('listbox').parentElement!)
    const retry = await screen.findByRole('button', { name: 'Retry' })
    await user.keyboard('{ArrowDown}{Tab}')
    expect(retry).toHaveFocus()
    await user.keyboard('{Enter}')
    expect(await screen.findByText(sessions[1].title)).toBeVisible()
    expect(onSelect).not.toHaveBeenCalled()
    expect(screen.getByRole('combobox')).toHaveFocus()
  })

  it('shows a restored chat again when a live copy replaces a removed page result', async () => {
    const removed = new Set([sessions[0].id])
    api.listAgentSessions.mockResolvedValueOnce({ items: [sessions[0], sessions[1]], nextCursor: '' })
    const { update } = renderPopover({ sessions: [], removed })
    expect(await screen.findByText(sessions[1].title)).toBeVisible()
    expect(screen.queryByText(sessions[0].title)).toBeNull()
    update({ sessions: [sessions[0]], removed })
    expect(screen.getByText(sessions[0].title)).toBeVisible()
  })

  it('opens an inline interrupted reply with its history label and messages', async () => {
    const chat = { ...sessions[0], messages: [{ id: 'reply', role: 'assistant', createdAt: sessions[0].updatedAt,
      content: 'Part of the reply', outcome: { status: 'interrupted' } }] }
    api.listAgentSessions.mockResolvedValueOnce({ items: [chat], nextCursor: '' })
    const { onSelect } = renderPopover({ sessions: [] })
    fireEvent.click(await screen.findByText('Stopped responding'))
    expect(onSelect).toHaveBeenCalledWith(chat)
  })

  it('shows a failed first read instead of an empty list', async () => {
    api.listAgentSessions.mockRejectedValueOnce(new Error('busy'))
    renderPopover({ sessions: [] })
    expect(await screen.findByRole('alert')).toBeVisible()
    expect(screen.queryByText('No matching history')).toBeNull()
  })

  it('asks the server for chats when the page loaded without them', async () => {
    api.listAgentSessions.mockResolvedValue([session('late', 'Loaded on open', 3 * HOUR)])
    renderPopover({ sessions: [] })
    expect(await screen.findByText('Loaded on open')).toBeInTheDocument()
    expect(screen.getByText('Loaded on open').closest('[role=option]')).toHaveTextContent('3h')
    expect(api.listAgentSessions).toHaveBeenCalledTimes(1)
  })
})
