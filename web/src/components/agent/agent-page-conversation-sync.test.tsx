import { controlAnimationFrames } from '@/test/animation-frames'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { mergeAgentSession } from '@/lib/agent-session-merge'
import type { AgentMessage, AgentSession, BootstrapData } from '@/types/flow'

const api = vi.hoisted(() => ({
  createAgentSession: vi.fn(), createAgentSessionMessage: vi.fn(), deleteAgentSession: vi.fn(),
  fetchAgentStatus: vi.fn(), getAgentSession: vi.fn(), markAgentSessionRead: vi.fn(), stopAgentSession: vi.fn(), updateAgentSession: vi.fn(), updateAgentSessionMessage: vi.fn(), updateAgentMessageFeedback: vi.fn(), resolveAgentApproval: vi.fn(),
}))
const streams = vi.hoisted(() => ({ streamNewAgentSession: vi.fn(), streamAgentSessionMessage: vi.fn(), streamAgentSessionMessageEdit: vi.fn() }))
vi.mock('@/lib/api', () => api)
vi.mock('@/lib/agent-stream', () => streams)

import { AgentPage } from './agent-page'
import { AgentRichText } from './agent-rich-text'
import { applyAgentStreamEvent } from './agent-stream-state'

vi.mock('./agent-rich-text', { spy: true })

class StatusError extends Error {
  status: number
  constructor(message: string, status: number) { super(message); this.status = status }
}

const base = Date.now() - 60_000
const at = (seconds: number) => new Date(base + seconds * 1000).toISOString()
const message = (id: string, role: 'user' | 'assistant', content: string, seconds: number, extra: Partial<AgentMessage> = {}): AgentMessage =>
  ({ id, role, content, createdAt: at(seconds), ...(role === 'assistant' ? { parts: [{ id: `${id}_text`, type: 'text', status: 'completed', text: content }] } : {}), ...extra })
const chat = (overrides: Partial<AgentSession> = {}): AgentSession => ({
  id: 'session-chat', slugId: 'chat', userId: 'user-1', title: 'Release plan', favorite: false, location: 'page', issueIds: [], skillIds: [],
  messages: [
    message('q1', 'user', 'Plan the release', 0),
    message('a1', 'assistant', 'Here is the release plan.', 1),
    message('q2', 'user', 'Add the dates', 2),
    message('a2', 'assistant', 'The dates are set.', 3),
  ],
  createdAt: at(0), updatedAt: at(3), ...overrides,
})
const summaryOf = (session: AgentSession, overrides: Partial<AgentSession> = {}): AgentSession => ({ ...session, messages: [], messagesOmitted: true, ...overrides })
const bubbles = () => document.querySelectorAll('[data-message-id]').length
const page = (data: BootstrapData, chatSlug = 'chat', onSessionChange = vi.fn()) => <I18nProvider><AgentPage chatSlug={chatSlug} data={data} onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onSessionChange={onSessionChange}/></I18nProvider>

beforeEach(() => {
  Object.values(api).forEach(mock => mock.mockReset())
  Object.values(streams).forEach(mock => mock.mockReset())
  api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'model' })
  api.markAgentSessionRead.mockResolvedValue(undefined)
  api.stopAgentSession.mockResolvedValue(undefined)
})
afterEach(() => vi.useRealTimers())

describe('a chat read whole and a refreshed list', () => {
  function transcript() {
    const viewport = screen.getByRole('group', { name: 'Agent conversation' })
    Object.defineProperties(viewport, {
      clientHeight: { value: 300 }, scrollHeight: { value: 1500 },
      scrollTo: { value: () => { viewport.scrollTop = 1200 } },
    })
    return viewport
  }

  async function reading(saved: AgentSession) {
    const frame = controlAnimationFrames()
    api.getAgentSession.mockResolvedValue(saved)
    const data = makeBootstrap({ agentSessions: [saved] })
    const { rerender } = render(page(data))
    await act(async () => {})
    const viewport = transcript()
    frame()
    const scroll = (top: number) => fireEvent.scroll(viewport, { target: { scrollTop: top } })
    scroll(35)
    return { viewport, frame, scroll, update: (next: AgentSession, flush = true) => {
      if (next.id !== saved.id) api.getAgentSession.mockResolvedValue(next)
      rerender(page({ ...data, agentSessions: [next] }, next.slugId))
      if (flush) frame()
    } }
  }

  it('keeps the reading position for remote questions and follows when opening another chat', async () => {
    // Older unanswered questions have no pending reply placeholder.
    const saved = chat({ messages: [message('q1', 'user', 'Plan the release', -900)] })
    const { viewport, update, scroll } = await reading(saved)
    update({ ...saved, title: 'Renamed', updatedAt: at(4) })
    expect(viewport.scrollTop).toBe(35)
    update(chat({ messages: [...saved.messages, message('a1', 'assistant', 'Plan', -800)], updatedAt: at(5) }))
    expect(viewport.scrollTop).toBe(35)
    update({ ...saved, updatedAt: at(6) })
    expect(viewport.scrollTop).toBe(35)
    update(chat({ messages: [...saved.messages, message('q3', 'user', 'Next', -700)], updatedAt: at(7) }))
    expect.soft(viewport.scrollTop).toBe(35)
    scroll(35)
    update(chat({ messages: [...saved.messages, message('q4', 'user', 'Recent question', 8)], updatedAt: at(8) }))
    expect.soft(viewport.scrollTop).toBe(35)
    scroll(35)
    update(chat({ messages: [...saved.messages, message('q5', 'user', 'From elsewhere', 9), message('a5', 'assistant', 'Ready', 10)], updatedAt: at(10) }))
    expect(viewport).toHaveTextContent('Ready')
    expect.soft(viewport.scrollTop).toBe(35)
    scroll(35)
    update(chat({ id: 'different', slugId: 'other', updatedAt: at(11) }))
    expect(viewport).toHaveTextContent('The dates are set.')
    expect(viewport.scrollTop).toBe(1200)
    await act(async () => {})
  })

  it('checks the reading position again before a queued scroll', async () => {
    const saved = chat()
    const { viewport, update, frame, scroll } = await reading(saved)
    scroll(1200)
    update(chat({ messages: [...saved.messages, message('q3', 'user', 'Remote', 4)], updatedAt: at(4) }), false)
    scroll(35)
    frame()
    expect(viewport.scrollTop).toBe(35)
    scroll(1190)
    update(chat({ messages: [...saved.messages, message('q3', 'user', 'Remote', 4), message('a3', 'assistant', 'Done', 5)], updatedAt: at(5) }))
    expect(viewport.scrollTop).toBe(1200)
  })

  it.each(['send', 'edit', 'retry'])('follows a local %s once and respects a scroll before acknowledgement', async action => {
    const saved = chat()
    if (action === 'retry') saved.messages[3] = message('a2', 'assistant', '', 3, { parts: [{ id: 'error', type: 'error', status: 'error', text: 'Provider timed out' }] })
    const asked = chat({ messages: action === 'send' ? [...saved.messages, message('q3', 'user', 'Next', 4)] : saved.messages.slice(0, -1) })
    let acknowledge!: () => void, finish!: () => void
    const hold = (emit: (event: unknown) => void) => new Promise<void>(resolve => {
      acknowledge = () => emit({ type: 'session.started', session: asked, messageId: 'a3' })
      finish = () => { emit({ type: 'session.completed', session: chat({ messages: [...asked.messages, message('a3', 'assistant', 'Done', 5)] }) }); resolve() }
    })
    streams.streamAgentSessionMessage.mockImplementation((_id, _message, emit) => hold(emit))
    streams.streamAgentSessionMessageEdit.mockImplementation((_id, _question, _message, emit) => hold(emit))
    const { viewport, frame, scroll } = await reading(saved)
    const user = userEvent.setup()
    if (action === 'send') await user.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Next')
    if (action === 'edit') await user.click(screen.getAllByRole('button', { name: 'Edit message' }).at(-1)!)
    await user.click(screen.getByRole('button', { name: action === 'retry' ? 'Retry' : 'Send message' }))
    frame()
    expect(viewport.scrollTop).toBeGreaterThanOrEqual(1200)
    scroll(35)
    act(acknowledge)
    frame()
    expect.soft(viewport.scrollTop).toBe(35)
    await act(async () => finish())
    frame()
    expect(viewport).toHaveTextContent('Done')
    expect(viewport.scrollTop).toBe(35)
    expect(streams.streamAgentSessionMessage.mock.calls.length + streams.streamAgentSessionMessageEdit.mock.calls.length).toBe(1)
  })

  it('keeps the reading position when the first send receives its saved chat ID', async () => {
    const frame = controlAnimationFrames()
    const asked = chat({ messages: [message('q1', 'user', 'Plan the release', 0)] })
    let acknowledge!: () => void, finish!: () => void
    streams.streamNewAgentSession.mockImplementation((_input, emit) => new Promise<void>(resolve => {
      acknowledge = () => emit({ type: 'session.started', session: asked, messageId: 'a1' })
      finish = () => { emit({ type: 'session.completed', session: chat() }); resolve() }
    }))
    render(page(makeBootstrap({ agentSessions: [] }), ''))
    const user = userEvent.setup()
    await user.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Plan the release')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    const viewport = transcript()
    frame()
    expect(viewport.scrollTop).toBe(1200)
    fireEvent.scroll(viewport, { target: { scrollTop: 35 } })
    act(acknowledge)
    frame()
    expect(viewport.scrollTop).toBe(35)
    await act(async () => finish())
    frame()
    expect(viewport).toHaveTextContent('The dates are set.')
    expect(viewport.scrollTop).toBe(35)
  })

  it.each(['send', 'body', 'tooltip', 'dialog', 'menu', 'history', 'dismissed menu', 'dismissed history'])('respects focus after a reply with %s', async surface => {
    const saved = chat()
    const asked = chat({ messages: [...saved.messages, message('q3', 'user', 'Next', 4)] })
    let finish!: () => void
    streams.streamAgentSessionMessage.mockImplementation((_id, _message, emit) => new Promise<void>(resolve => {
      emit({ type: 'session.started', session: asked, messageId: 'a3' })
      finish = () => { emit({ type: 'session.completed', session: chat({ messages: [...asked.messages, message('a3', 'assistant', 'Done', 5)] }) }); resolve() }
    }))
    api.getAgentSession.mockResolvedValue(saved)
    render(page(makeBootstrap({ agentSessions: [saved] })))
    const user = userEvent.setup()
    const editor = await screen.findByRole('textbox', { name: /Send a message/ })
    await user.type(editor, 'Next')
    const send = screen.getByRole('button', { name: 'Send message' })
    await user.click(send)
    expect(send).toHaveFocus()
    let expected = editor
    if (surface === 'body') send.blur()
    if (surface === 'dialog') {
      render(<div role="dialog"/>)
      send.blur()
      expected = document.body
    }
    if (surface === 'tooltip') {
      await user.hover(screen.getByRole('button', { name: 'Add files and more' }))
      await screen.findByRole('tooltip', { name: 'Add files and more' })
    }
    if (surface.endsWith('menu') || surface.endsWith('history')) {
      const history = surface.endsWith('history')
      const trigger = screen.getByRole('button', { name: history ? 'Switch agent chat' : 'Chat options' })
      await user.click(trigger)
      expected = history ? await screen.findByRole('textbox', { name: 'Chat history' }) : await screen.findByRole('menu')
      if (surface.startsWith('dismissed')) {
        await user.keyboard('{Escape}')
        expected = trigger
      }
      await waitFor(() => expect(expected).toHaveFocus())
    }
    const frame = controlAnimationFrames()
    await act(async () => finish())
    frame()
    expect(screen.getByText('Done')).toBeVisible()
    expect(expected).toHaveFocus()
  })

  it('follows a send and streaming text until the reader scrolls up', async () => {
    const saved = chat()
    const asked = chat({ messages: [...saved.messages, message('q3', 'user', 'Next', 4)] })
    let delta!: () => void, finish!: () => void
    streams.streamAgentSessionMessage.mockImplementation((_id, _message, emit) => new Promise<void>(resolve => {
      emit({ type: 'session.started', session: asked, messageId: 'a3' })
      delta = () => emit({ type: 'text.delta', messageId: 'a3', delta: 'Working' })
      finish = () => { emit({ type: 'session.completed', session: chat({ messages: [...asked.messages, message('a3', 'assistant', 'Done', 5)] }) }); resolve() }
    }))
    const { viewport, frame, scroll } = await reading(saved)
    const user = userEvent.setup()
    await user.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Next')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    frame()
    expect(viewport.scrollTop).toBeGreaterThanOrEqual(1200)
    scroll(1190)
    delta()
    frame()
    frame()
    expect(viewport).toHaveTextContent('Working')
    expect(viewport.scrollTop).toBe(1200)
    scroll(35)
    delta()
    frame()
    frame()
    expect(viewport.scrollTop).toBe(35)
    await act(async () => finish())
    frame()
    expect(viewport.scrollTop).toBe(35)
  })

  it('does not redraw unchanged history on workspace refresh, send or completion', async () => {
    const saved = chat()
    const data = makeBootstrap({ agentSessions: [summaryOf(saved)] })
    api.getAgentSession.mockResolvedValue(saved)
    const view = render(page(data))
    await screen.findByText('The dates are set.')
    const renders = vi.mocked(AgentRichText)
    const history = saved.messages.slice(0, -1).map(item => item.content)
    const repeated = () => renders.mock.calls.map(([props]) => props.content).filter(text => text && history.includes(text))
    expect(repeated()).toContain('Here is the release plan.')
    renders.mockClear()
    view.rerender(page(makeBootstrap({ agentSessions: data.agentSessions })))
    expect.soft(repeated()).toEqual([])
    const asked = chat({ messages: [...chat().messages, message('q3', 'user', 'Next', 4)] })
    const done = chat({ messages: [...structuredClone(asked.messages), message('a3', 'assistant', 'Done', 5)] })
    let finish!: () => void
    streams.streamAgentSessionMessage.mockImplementation((_id, _message, onEvent) => new Promise<void>(resolve => {
      onEvent({ type: 'session.started', session: asked, messageId: 'a3' })
      finish = () => { onEvent({ type: 'session.completed', session: done }); resolve() }
    }))
    const user = userEvent.setup()
    await user.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Next')
    renders.mockClear()
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await screen.findByText('Thinking…')
    expect.soft(repeated()).toEqual([])
    renders.mockClear()
    await act(async () => finish())
    expect(await screen.findByText('Done')).toBeVisible()
    expect(repeated()).toEqual([])
  })

  it.each(['session.started', 'session.completed'] as const)('keeps only fully equal messages on %s', type => {
    const saved = chat()
    const incoming = structuredClone(saved)
    incoming.messages[1].parts![0].text = 'Edited elsewhere'
    incoming.messages[3].outcome = { status: 'interrupted' }
    const next = applyAgentStreamEvent(saved, { type, session: incoming })!
    expect(next.messages.slice(0, 4)).toEqual(incoming.messages)
    expect(next.messages.filter((item, index) => item === saved.messages[index]).map(item => item.id)).toEqual(['q1', 'q2'])
  })

  it('refreshes links after remote renames and edits the current prompt on the first click', async () => {
    const saved = chat()
    saved.messages[1] = message('a1', 'assistant', 'TST-1 for @teammate', 1)
    api.getAgentSession.mockResolvedValue(saved)
    const data = makeBootstrap({ agentSessions: [saved] })
    const view = render(page(data))
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="issue"]')).toHaveTextContent('Test issue'))
    const edited = { ...data, issues: structuredClone(data.issues), users: structuredClone(data.users) }
    edited.issues[0].title = 'Revised scope'
    edited.users[1].displayName = 'New name'
    view.rerender(page(edited))
    await waitFor(() => expect(document.querySelector('a[data-agent-entity="issue"]')).toHaveTextContent('Revised scope'))
    expect(document.querySelector('a[data-agent-entity="user"]')).toHaveTextContent('New name')
    const updated = structuredClone(saved)
    updated.messages[2].content = 'Add the owners'
    view.rerender(page({ ...edited, agentSessions: [updated] }))
    const row = document.querySelector<HTMLElement>('[data-message-id="q2"]')!
    await userEvent.setup().click(within(row).getByRole('button', { name: 'Edit message' }))
    expect(screen.getByRole('textbox', { name: /Send a message/ })).toHaveTextContent('Add the owners')
  })

  it('copies the current sentence on first click after a remote edit replaces formatted text', async () => {
    const user = userEvent.setup()
    const write = vi.spyOn(navigator.clipboard, 'writeText').mockResolvedValue()
    const saved = chat()
    saved.messages[1] = message('a1', 'assistant', '**Draft**', 1)
    api.getAgentSession.mockResolvedValue(saved)
    const data = makeBootstrap({ agentSessions: [saved] })
    const view = render(page(data))
    await screen.findByText('Draft', { selector: 'strong' })
    const updated = chat({ updatedAt: at(9) })
    const text = 'Reviewed, ready to ship.'
    updated.messages[1] = message('a1', 'assistant', text, 1)
    view.rerender(page({ ...data, agentSessions: [updated] }))
    const row = (await screen.findByText(text)).closest('article')!
    await user.click(within(row).getByRole('button', { name: 'Copy message' }))
    expect(write).toHaveBeenCalledWith(text)
  })

  it('uses the latest callback on the first feedback click without redrawing a linked reply', async () => {
    const saved = chat()
    saved.messages[1] = message('a1', 'assistant', 'See TST-1', 1)
    api.getAgentSession.mockResolvedValue(saved)
    api.updateAgentMessageFeedback.mockResolvedValue(saved)
    const data = makeBootstrap({ agentSessions: [saved] })
    const previous = vi.fn(), current = vi.fn()
    const view = render(page(data, 'chat', previous))
    await screen.findByText('Test issue')
    const renders = vi.mocked(AgentRichText)
    renders.mockClear()
    view.rerender(page({ ...data, agentSessions: [summaryOf(saved)] }, 'chat', current))
    expect(renders).not.toHaveBeenCalled()
    const row = document.querySelector<HTMLElement>('[data-message-id="a1"]')!
    await userEvent.setup().click(within(row).getByRole('button', { name: 'This was helpful' }))
    expect(api.updateAgentMessageFeedback).toHaveBeenCalledWith(saved.id, 'a1', { rating: 'positive' })
    expect(current).toHaveBeenCalledWith(saved.id, saved)
    expect(previous).not.toHaveBeenCalled()
  })

  it('keeps the messages when a metadata refresh sends the chat as a summary again', async () => {
    api.getAgentSession.mockResolvedValue(chat())
    const view = render(page(makeBootstrap({ agentSessions: [summaryOf(chat())] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    expect(bubbles()).toBe(4)
    // The workspace metadata is refreshed (another tab edited a project): the same chat comes back as a summary.
    view.rerender(page(makeBootstrap({ agentSessions: [summaryOf(chat())] })))
    view.rerender(page(makeBootstrap({ agentSessions: [summaryOf(chat(), { title: 'Release plan v2' })] })))
    expect(bubbles()).toBe(4)
    expect(screen.getByText('The dates are set.')).toBeVisible()
    expect(api.getAgentSession).toHaveBeenCalledTimes(1)
  })

  it('reads the chat again when a newer summary says it changed, showing the old messages meanwhile', async () => {
    api.getAgentSession.mockResolvedValueOnce(chat())
    const view = render(page(makeBootstrap({ agentSessions: [summaryOf(chat())] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    let answer!: (session: AgentSession) => void
    api.getAgentSession.mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    const edited = chat({ updatedAt: at(9), messages: [...chat().messages.slice(0, 2), message('q2', 'user', 'Add the owners', 8), message('a3', 'assistant', 'The owners are set.', 9)] })
    view.rerender(page(makeBootstrap({ agentSessions: [summaryOf(edited)] })))
    await waitFor(() => expect(api.getAgentSession).toHaveBeenCalledTimes(2))
    expect(bubbles()).toBe(4)
    await act(async () => answer(edited))
    expect(await screen.findByText('The owners are set.')).toBeVisible()
    expect(screen.queryByText('The dates are set.')).not.toBeInTheDocument()
  })

  it('drops a late read made for an older version', async () => {
    let first!: (session: AgentSession) => void
    api.getAgentSession.mockImplementationOnce(() => new Promise(resolve => { first = resolve }))
    const view = render(page(makeBootstrap({ agentSessions: [summaryOf(chat())] })))
    await waitFor(() => expect(api.getAgentSession).toHaveBeenCalledTimes(1))
    const newer = chat({ updatedAt: at(9), messages: [...chat().messages, message('q3', 'user', 'Ship it', 8), message('a3', 'assistant', 'Shipped.', 9)] })
    api.getAgentSession.mockResolvedValueOnce(newer)
    view.rerender(page(makeBootstrap({ agentSessions: [summaryOf(newer)] })))
    expect(await screen.findByText('Shipped.')).toBeVisible()
    await act(async () => first(chat()))
    expect(screen.getByText('Shipped.')).toBeVisible()
    expect(bubbles()).toBe(6)
  })

  it('starts over for another viewer: nothing read for the previous one carries over', async () => {
    api.getAgentSession.mockResolvedValueOnce(chat())
    const data = makeBootstrap({ agentSessions: [summaryOf(chat())] })
    const view = render(page(data))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    api.getAgentSession.mockRejectedValue(new StatusError('agent chat not found', 404))
    view.rerender(page({ ...data, viewer: { ...data.viewer, id: 'someone-else' }, agentSessions: [summaryOf(chat())] }))
    expect(await screen.findByText('This chat is no longer available.')).toBeVisible()
    expect(screen.queryByText('The dates are set.')).not.toBeInTheDocument()
  })

  it('hides a chat that is gone (deleted, or access revoked) and offers nothing to retry', async () => {
    api.getAgentSession.mockRejectedValue(new StatusError('agent chat not found', 404))
    // The list still carried the whole chat from before.
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    expect(await screen.findByText('This chat is no longer available.')).toBeVisible()
    expect(bubbles()).toBe(0)
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
    expect(api.getAgentSession).toHaveBeenCalledTimes(1)
  })

  it('keeps showing a chat it already has whole when re-reading it fails, without a notice', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    api.getAgentSession.mockRejectedValue(new TypeError('Failed to fetch'))
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
    expect(api.getAgentSession).toHaveBeenCalledTimes(4)
    expect(screen.getByText('The dates are set.')).toBeVisible()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
  })

  it('retries a failed read a few times, then says so and reads again on Retry', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    api.getAgentSession.mockRejectedValue(new StatusError('Request failed: 502', 502))
    render(page(makeBootstrap({ agentSessions: [summaryOf(chat())] })))
    await act(async () => { await vi.advanceTimersByTimeAsync(15_000) })
    expect(api.getAgentSession).toHaveBeenCalledTimes(4)
    expect(screen.getByText("Couldn't load this chat.")).toBeVisible()
    // Bounded: no more reads on their own.
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
    expect(api.getAgentSession).toHaveBeenCalledTimes(4)
    api.getAgentSession.mockResolvedValue(chat())
    await act(async () => screen.getByRole('button', { name: 'Retry' }).click())
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    expect(screen.queryByText("Couldn't load this chat.")).not.toBeInTheDocument()
    expect(api.getAgentSession).toHaveBeenCalledTimes(5)
  })
})

describe('a reply whose stream breaks', () => {
  const asked = () => chat({ messages: [...chat().messages, message('q3', 'user', 'Write the checklist', 10)], updatedAt: at(10) })
  const finished = () => chat({ messages: [...asked().messages, message('a3', 'assistant', 'Created the checklist.', 12, { durationMs: 2000 })], updatedAt: at(12) })
  const dropAfterStart = () => streams.streamAgentSessionMessage.mockImplementation(async (_id, _message, onEvent) => {
    onEvent({ type: 'session.started', session: asked(), messageId: 'a3' })
    onEvent({ type: 'text.delta', messageId: 'a3', delta: 'Creat', part: { id: 'a3_text', type: 'text', status: 'running', text: 'Creat' } })
    // A proxy closes the connection: no error event, the body just ends.
    throw new Error('Flow Agent stream ended before completion')
  })
  const sendFollowUp = async () => {
    const user = userEvent.setup({ advanceTimers: ms => { if (vi.isFakeTimers()) vi.advanceTimersByTime(ms) } })
    const editor = await screen.findByRole('textbox', { name: 'Send a message to Flow AI' })
    await waitFor(() => expect(screen.getByRole('button', { name: 'Send message' })).toBeEnabled())
    await user.type(editor, 'Write the checklist')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    return editor
  }

  it('reads the server’s final conversation once, without sending the message again or duplicating it', async () => {
    api.getAgentSession.mockResolvedValueOnce(chat()).mockResolvedValue(finished())
    dropAfterStart()
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    const editor = await sendFollowUp()
    const conversation = screen.getByRole('group', { name: 'Agent conversation' })
    expect(await within(conversation).findByText('Created the checklist.')).toBeVisible()
    expect(within(conversation).getAllByText('Write the checklist')).toHaveLength(1)
    expect(bubbles()).toBe(6)
    expect(editor).toHaveTextContent('')
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(streams.streamAgentSessionMessage).toHaveBeenCalledTimes(1)
    expect(streams.streamAgentSessionMessageEdit).not.toHaveBeenCalled()
    expect(streams.streamNewAgentSession).not.toHaveBeenCalled()
  })

  it('shows the reply still running on the server, then how it ended', async () => {
    const running = chat({ messages: [...asked().messages, message('a3', 'assistant', 'Creating', 11, { status: 'streaming', parts: [{ id: 'a3_text', type: 'text', status: 'running', text: 'Creating' }] })], updatedAt: at(10) })
    api.getAgentSession.mockResolvedValueOnce(chat()).mockResolvedValueOnce(running).mockResolvedValue(finished())
    dropAfterStart()
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    await sendFollowUp()
    expect(await screen.findByText('Creating')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Stop responding' })).toBeVisible()
    expect(await screen.findByText('Created the checklist.', undefined, { timeout: 4000 })).toBeVisible()
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Stop responding' })).not.toBeInTheDocument())
    expect(streams.streamAgentSessionMessage).toHaveBeenCalledTimes(1)
  })

  it('keeps the reply running while reads fail, pauses after a few, and catches up once back online', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    api.getAgentSession.mockResolvedValueOnce(chat()).mockRejectedValue(new TypeError('Failed to fetch'))
    dropAfterStart()
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    await sendFollowUp()
    // Step the clock a tick at a time so the page renders between reads, as it does in a browser.
    const advance = async (ms: number) => { for (let step = 0; step < ms; step += 500) await act(async () => { await vi.advanceTimersByTimeAsync(500) }) }
    await advance(20_000)
    const reads = api.getAgentSession.mock.calls.length
    expect(reads).toBe(1 + 5)
    // Like the reference app, nothing changes in the message: still working, no error, no Retry.
    expect(screen.getByRole('button', { name: 'Stop responding' })).toBeVisible()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
    await advance(20_000)
    expect(api.getAgentSession).toHaveBeenCalledTimes(reads)
    api.getAgentSession.mockResolvedValue(finished())
    await act(async () => { window.dispatchEvent(new Event('online')) })
    expect(await screen.findByText('Created the checklist.')).toBeVisible()
    await waitFor(() => expect(screen.queryByRole('button', { name: 'Stop responding' })).not.toBeInTheDocument())
    expect(streams.streamAgentSessionMessage).toHaveBeenCalledTimes(1)
    expect(streams.streamAgentSessionMessageEdit).not.toHaveBeenCalled()
  })

  it('treats Stop as the end of the reply, not as a dropped connection', async () => {
    api.getAgentSession.mockResolvedValueOnce(chat())
    streams.streamAgentSessionMessage.mockImplementation((_id, _message, onEvent, signal: AbortSignal) => {
      onEvent({ type: 'session.started', session: asked(), messageId: 'a3' })
      return new Promise((_resolve, reject) => signal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError'))))
    })
    render(page(makeBootstrap({ agentSessions: [chat()] })))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    await sendFollowUp()
    await userEvent.click(await screen.findByRole('button', { name: 'Stop responding' }))
    // A stopped reply leaves the question standing alone, and the page is idle again.
    expect(await screen.findByRole('button', { name: 'Send message' })).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Stop responding' })).not.toBeInTheDocument()
    expect(screen.getAllByText('Write the checklist')).toHaveLength(1)
    await new Promise(resolve => setTimeout(resolve, 2500))
    expect(api.stopAgentSession).toHaveBeenCalledWith('session-chat', 'a3')
    // Only the read that opened the chat: a stopped reply is not followed.
    expect(api.getAgentSession).toHaveBeenCalledTimes(1)
  })

  it('drops a recovery read that lands after switching to another chat', async () => {
    const other = chat({ id: 'session-other', slugId: 'other', title: 'Other', messages: [message('o1', 'user', 'Other question', 0), message('o2', 'assistant', 'Other answer.', 1)] })
    let late!: (session: AgentSession) => void
    api.getAgentSession.mockImplementation((id: string) => id === 'session-other' ? Promise.resolve(other) : Promise.resolve(chat()))
    dropAfterStart()
    const data = makeBootstrap({ agentSessions: [chat(), other] })
    const view = render(page(data))
    expect(await screen.findByText('The dates are set.')).toBeVisible()
    api.getAgentSession.mockImplementation((id: string) => id === 'session-other' ? Promise.resolve(other) : new Promise(resolve => { late = resolve }))
    await sendFollowUp()
    await waitFor(() => expect(late).toBeDefined())
    view.rerender(page(data, 'other'))
    expect(await screen.findByText('Other answer.')).toBeVisible()
    await act(async () => late(finished()))
    expect(screen.getByText('Other answer.')).toBeVisible()
    expect(screen.queryByText('Created the checklist.')).not.toBeInTheDocument()
  })
})

it.each(['workspace refresh', 'timer'])('relabels yesterday after a midnight %s without redrawing bodies', async source => {
  const saved = chat()
  const date = new Date(2026, 9, 21, 23, 50)
  saved.messages.forEach(message => { message.createdAt = date.toISOString() })
  vi.useFakeTimers({ toFake: ['Date', 'setTimeout', 'clearTimeout'] })
  vi.setSystemTime(date)
  api.getAgentSession.mockResolvedValue(saved)
  const view = render(page(makeBootstrap({ agentSessions: [saved] })))
  expect(screen.getByText('The dates are set.')).toBeVisible()
  const header = () => screen.getByRole('group', { name: 'Agent conversation' }).querySelector('time')
  expect(header()).toHaveTextContent('Today')
  vi.mocked(AgentRichText).mockClear()
  if (source === 'timer') {
    act(() => vi.advanceTimersByTime(10 * 60_000))
  } else {
    vi.setSystemTime(new Date(2026, 9, 22, 0, 5))
    view.rerender(page(makeBootstrap({ agentSessions: [saved] })))
  }
  expect(header()).not.toHaveTextContent('Today')
  expect(AgentRichText).not.toHaveBeenCalled()
})

it('late feedback does not hide a newer reply', async () => {
  const saved = chat()
  const newer = chat({ messages: [...saved.messages, message('q3', 'user', 'Follow up', 12), message('a3', 'assistant', 'Newer reply', 13)], updatedAt: at(13) })
  api.getAgentSession.mockResolvedValue(saved)
  let finish!: () => void
  api.updateAgentMessageFeedback.mockReturnValue(new Promise(resolve => { finish = () => resolve({ ...saved, updatedAt: at(7) }) }))
  const view = render(page(makeBootstrap({ agentSessions: [saved] })))
  const row = (await screen.findByText('Here is the release plan.')).closest('article')!
  await userEvent.click(within(row).getByRole('button', { name: 'This was helpful' }))
  view.rerender(page(makeBootstrap({ agentSessions: [newer] })))
  expect(await screen.findByText('Newer reply')).toBeVisible()
  await act(async () => finish())
  expect(screen.getByText('Newer reply')).toBeVisible()
})

function ratedChat(...ids: string[]) {
  const saved = chat()
  saved.messages = saved.messages.map(item => ids.includes(item.id)
    ? { ...item, feedback: { rating: 'positive', updatedAt: at(30) } } : item)
  return saved
}

it('applies tied feedback responses to just the rated reply, including the shared chat', async () => {
  const saved = chat()
  api.getAgentSession.mockResolvedValue(saved)
  let finish!: () => void
  api.updateAgentMessageFeedback.mockReturnValueOnce(new Promise(resolve => {
    finish = () => resolve({ ...ratedChat('a1'), title: 'Old title' })
  })).mockResolvedValueOnce(ratedChat('a1', 'a2'))
  const shared = vi.fn()
  render(page(makeBootstrap({ agentSessions: [saved] }), 'chat', shared))
  await screen.findByText('The dates are set.')
  const user = userEvent.setup()
  for (const text of ['Here is the release plan.', 'The dates are set.']) {
    await user.click(within(screen.getByText(text).closest('article')!).getByRole('button', { name: 'This was helpful' }))
  }
  expect(screen.getAllByRole('button', { name: 'Remove feedback' })).toHaveLength(2)
  await act(async () => finish())
  expect(screen.getAllByRole('button', { name: 'Remove feedback' })).toHaveLength(2)
  expect(shared.mock.calls.at(-1)?.[1]).toEqual(ratedChat('a1', 'a2'))
})

it.each([true, false])('ignores a superseded feedback response when removing first is %s', async removeFirst => {
  const saved = removeFirst ? ratedChat('a1') : chat()
  api.getAgentSession.mockResolvedValue(saved)
  let finish!: () => void
  api.updateAgentMessageFeedback.mockReturnValueOnce(new Promise(resolve => {
    finish = () => resolve(removeFirst ? chat() : ratedChat('a1'))
  })).mockResolvedValueOnce(saved)
  const shared = vi.fn()
  render(page(makeBootstrap({ agentSessions: [saved] }), 'chat', shared))
  const row = within((await screen.findByText('Here is the release plan.')).closest('article')!)
  const user = userEvent.setup()
  for (const remove of [removeFirst, !removeFirst]) {
    await user.click(row.getByRole('button', { name: remove ? 'Remove feedback' : 'This was helpful' }))
  }
  expect(api.updateAgentMessageFeedback).toHaveBeenCalledTimes(2)
  shared.mockClear()
  await act(async () => finish())
  expect(shared).not.toHaveBeenCalled()
  expect(row.getByRole('button', { name: removeFirst ? 'Remove feedback' : 'This was helpful' })).toBeVisible()
})

it('ignores a rating after switching chats', async () => {
  const saved = chat()
  const other = chat({ id: 'other', slugId: 'other', messages: [message('a1', 'assistant', 'Other reply', 4)] })
  const data = makeBootstrap({ agentSessions: [saved, other] })
  api.getAgentSession.mockImplementation(async id => id === other.id ? other : saved)
  let finish!: () => void
  api.updateAgentMessageFeedback.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve(ratedChat('a1')) }))
  const shared = vi.fn()
  const view = render(page(data, 'chat', shared))
  await userEvent.click((await screen.findAllByRole('button', { name: 'This was helpful' }))[0])
  view.rerender(page(data, 'other', shared))
  expect(await screen.findByText('Other reply')).toBeVisible()
  shared.mockClear()
  await act(async () => finish())
  expect(shared).not.toHaveBeenCalled()
  expect(screen.getByText('Other reply')).toBeVisible()
})

it('removes only the requested rating from a newer shared session', async () => {
  const saved = ratedChat('a1', 'a2')
  const data = makeBootstrap({ agentSessions: [saved] })
  api.getAgentSession.mockResolvedValue(saved)
  api.updateAgentMessageFeedback.mockResolvedValueOnce(chat())
  const local = vi.fn()
  const newer = { ...saved, title: 'Current title', updatedAt: at(40) }
  let shared = newer
  render(<I18nProvider><AgentPage chatSlug="chat" data={data} onNavigate={vi.fn()} onOpenSidebar={vi.fn()}
    onSessionChange={local} onMessageFeedback={(next, id) => { shared = mergeAgentSession(shared, next, id) }}/>
  </I18nProvider>)
  const first = within((await screen.findByText('Here is the release plan.')).closest('article')!)
  await userEvent.click(first.getByRole('button', { name: 'Remove feedback' }))
  expect(shared).toEqual({ ...newer, messages: ratedChat('a2').messages })
  expect(local).not.toHaveBeenCalled()
  expect(screen.getAllByRole('button', { name: 'Remove feedback' })).toHaveLength(1)
})

it.each([
  { remove: false, first: true },
  { remove: true, first: true },
  { remove: false, first: false },
])('keeps feedback through a new reply (remove: $remove, feedback saved first: $first)', async ({ remove, first }) => {
  const saved = remove ? ratedChat('a1') : chat()
  const updated = remove ? chat() : ratedChat('a1')
  const asked = chat({ updatedAt: at(4), messages: [...saved.messages, message('q3', 'user', 'Next', 4)] })
  const done = chat({ updatedAt: at(5), messages: [...asked.messages, message('a3', 'assistant', 'Done', 5)] })
  const shared = vi.fn()
  api.getAgentSession.mockResolvedValue(saved)
  let finish!: () => void, progress!: () => void, rate!: () => void
  streams.streamAgentSessionMessage.mockImplementation((_id, _message, emit) => new Promise<void>(resolve => {
    emit({ type: 'session.started', session: asked, messageId: 'a3' })
    progress = () => emit({ type: 'text.delta', messageId: 'a3', delta: 'Working' })
    finish = () => { emit({ type: 'session.completed', session: done }); resolve() }
  }))
  api.updateAgentMessageFeedback.mockReturnValueOnce(new Promise(resolve => { rate = () => resolve(updated) }))
  render(page(makeBootstrap({ agentSessions: [saved] }), 'chat', shared))
  await screen.findByText('The dates are set.')
  const user = userEvent.setup()
  await user.type(screen.getByRole('textbox', { name: /Send a message/ }), 'Next')
  await user.click(screen.getByRole('button', { name: 'Send message' }))
  await screen.findByText('Thinking…')
  const row = () => within(screen.getByText('Here is the release plan.').closest('article')!)
  await user.click(row().getByRole('button', { name: remove ? 'Remove feedback' : 'This was helpful' }))
  const choice = () => row().queryByRole('button', { name: remove ? 'This was helpful' : 'Remove feedback' })
  if (first) {
    await act(async () => rate())
    expect(choice()).toBeVisible()
    act(progress)
    await screen.findByText('Working')
    expect.soft(choice()).toBeInTheDocument()
  }
  await act(async () => finish())
  if (!first) await act(async () => rate())
  expect(await screen.findByText('Done')).toBeVisible()
  expect.soft(choice()).toBeInTheDocument()
  expect(shared.mock.calls.at(-1)?.[1].messages).toEqual([...updated.messages, ...done.messages.slice(4)])
})
