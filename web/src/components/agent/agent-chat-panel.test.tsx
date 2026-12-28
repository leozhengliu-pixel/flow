import { act, fireEvent, render, screen, within, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import type { AgentSession } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchAgentStatus: vi.fn(), markAgentSessionRead: vi.fn(), updateAgentMessageFeedback: vi.fn(), createAgentSessionFeedback: vi.fn(), getAgentSession: vi.fn(), resolveAgentApproval: vi.fn(), stopAgentSession: vi.fn() }))
const streams = vi.hoisted(() => ({ streamNewAgentSession: vi.fn(), streamAgentSessionMessage: vi.fn(), streamAgentSessionMessageEdit: vi.fn() }))
vi.mock('@/lib/api', () => api)
vi.mock('@/lib/agent-stream', () => streams)

import { AgentChatPanel } from './agent-chat-panel'
import { splitAgentDraft } from './agent-draft'
import { pushAgentSession } from './use-agent-reply-follow'
import { finishedReplySession, runningReplySession } from '@/test/agent-running-reply'

const session: AgentSession = {
  id: 'session-1', slugId: 'chat', userId: 'user-1', title: 'Chat', favorite: false, location: 'toolbar', issueIds: ['issue-1'], skillIds: [],
  messages: [{ id: 'user-message', role: 'user', content: 'Summarize', createdAt: '2026-08-31T00:00:00Z' }, { id: 'assistant-message', role: 'assistant', content: 'Summary', createdAt: '2026-08-31T00:00:01Z' }],
  createdAt: '2026-08-31T00:00:00Z', updatedAt: '2026-08-31T00:00:01Z',
}

describe('Agent chat panel streaming', () => {
  it('retries a saved failure by replacing its reply, without duplicating the user message', async () => {
    const failed = { ...session, messages: [session.messages[0], { ...session.messages[1], content: '', parts: [{ id: 'error', type: 'error' as const, text: 'json: unexpected end of JSON input', status: 'error' as const }] }] }
    api.getAgentSession.mockResolvedValue(failed)
    streams.streamAgentSessionMessageEdit.mockImplementation(() => new Promise(() => {}))
    render(<I18nProvider><AgentChatPanel initialSession={failed} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })).toBeEnabled())
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(streams.streamAgentSessionMessageEdit).toHaveBeenCalledWith('session-1', 'user-message', 'Summarize', expect.any(Function), expect.any(AbortSignal)))
    expect(streams.streamAgentSessionMessage).not.toHaveBeenCalled()
    expect(screen.getAllByText('Summarize')).toHaveLength(1)
  })
  beforeEach(() => {
    api.fetchAgentStatus.mockReset().mockResolvedValue({ enabled: true, model: 'model' })
    Object.values(streams).forEach(mock => mock.mockReset())
  })

  it('streams a new toolbar conversation and keeps selected issue context', async () => {
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      onEvent({ type: 'session.started', session: { ...session, messages: session.messages.slice(0, 1) }, messageId: 'assistant-message' })
      onEvent({ type: 'text.delta', messageId: 'assistant-message', delta: 'Summary' })
      onEvent({ type: 'session.completed', session })
      return session
    })
    const user = userEvent.setup()
    const data = makeBootstrap()
    const onSessionChange = vi.fn()
    render(<I18nProvider><AgentChatPanel issues={[issueToExplorerRow(data.issues[0], 'workspace')]} onClose={vi.fn()} onSessionChange={onSessionChange} open/></I18nProvider>)
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    await user.type(input, 'Summarize')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await waitFor(() => expect(onSessionChange).toHaveBeenCalledWith(session))
    expect(streams.streamNewAgentSession).toHaveBeenCalledWith(expect.objectContaining({ message: 'Summarize', issueIds: [data.issues[0].id], location: 'toolbar' }), expect.any(Function), expect.any(AbortSignal))
    expect(screen.getByText('Summary')).toBeVisible()
  })

  it('sends a pasted screenshot as an attachment, not as text in the message', async () => {
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      onEvent({ type: 'session.completed', session })
      return session
    })
    const user = userEvent.setup()
    render(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    const screenshot = new File(['png-bytes'], 'image.png', { type: 'image/png' })
    fireEvent.paste(input, { clipboardData: { files: [screenshot], getData: () => '' } })
    expect(await screen.findByText('image.png')).toBeVisible()
    await user.type(input, 'What is wrong here?')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await waitFor(() => expect(streams.streamNewAgentSession).toHaveBeenCalled())
    const [sent] = streams.streamNewAgentSession.mock.calls[0]
    expect(sent.message).toBe('What is wrong here?')
    expect(sent.attachments).toEqual([{ name: 'image.png', contentType: 'image/png', size: 9, content: expect.stringMatching(/^data:image\/png;base64,/) }])
  })

  it('shows a sent message\'s images as thumbnails and other files by name', async () => {
    const withFiles: AgentSession = {
      ...session,
      messages: [
        { ...session.messages[0], attachments: [{ name: 'screen.png', contentType: 'image/png', size: 10, url: '/uploads/agent_attachment_1_0_screen.png' }, { name: 'spec.pdf', contentType: 'application/pdf', size: 900 }] },
        session.messages[1],
      ],
    }
    render(<I18nProvider><AgentChatPanel initialSession={withFiles} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    const thumbnail = await screen.findByRole('img', { name: 'screen.png' })
    expect(thumbnail).toHaveAttribute('src', '/uploads/agent_attachment_1_0_screen.png')
    expect(thumbnail.closest('a')).toHaveAttribute('href', '/uploads/agent_attachment_1_0_screen.png')
    expect(screen.getByText('spec.pdf')).toBeVisible()
  })

  it('hands a finished assistant reply back through onUseResponse', async () => {
    const onUseResponse = vi.fn()
    const onClose = vi.fn()
    const user = userEvent.setup()
    render(<I18nProvider><AgentChatPanel initialSession={session} issues={[]} onClose={onClose} onUseResponse={onUseResponse} useResponseLabel="Insert into update" open/></I18nProvider>)
    const buttons = await screen.findAllByRole('button', { name: 'Insert into update' })
    expect(buttons).toHaveLength(1)
    await user.click(buttons[0])
    expect(onUseResponse).toHaveBeenCalledWith('Summary')
    expect(onClose).toHaveBeenCalled()
  })

  it('aborts an in-flight stream from the stop control', async () => {
    let signal: AbortSignal | undefined
    streams.streamNewAgentSession.mockImplementation((_input, _onEvent, nextSignal) => {
      signal = nextSignal
      return new Promise((_resolve, reject) => nextSignal.addEventListener('abort', () => reject(new DOMException('Aborted', 'AbortError'))))
    })
    const user = userEvent.setup()
    render(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    await user.type(input, 'Long task')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await user.click(await screen.findByRole('button', { name: 'Stop responding' }))
    expect(signal?.aborted).toBe(true)
  })

  it('renders persisted reasoning and markdown in toolbar conversations', async () => {
    const richSession: AgentSession = {
      ...session,
      messages: [{
        id: 'assistant-rich', role: 'assistant', content: '## Result\n\n- **Passed** checks', createdAt: '2026-08-31T00:00:01Z',
        parts: [{ id: 'msg_narration_0', type: 'reasoning', text: 'Inspected the workspace', status: 'completed' }],
      }],
    }
    const user = userEvent.setup()
    render(<I18nProvider><AgentChatPanel initialSession={richSession} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    expect(await screen.findByRole('heading', { name: 'Result' })).toBeVisible()
    expect(screen.getByRole('list')).toBeVisible()
    await user.click(screen.getByText('Work completed'))
    expect(screen.getByText('Inspected the workspace')).toBeVisible()
  })

  it('attaches the current page entity to the first message and shows it as added to context', async () => {
    streams.streamNewAgentSession.mockImplementation(async (_input, onEvent) => {
      onEvent({ type: 'session.started', session: { ...session, messages: session.messages.slice(0, 1) }, messageId: 'assistant-message' })
      onEvent({ type: 'session.completed', session })
      return session
    })
    const user = userEvent.setup()
    const { rerender } = render(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open pageContext={{ type: 'project', id: 'project-1', label: 'Compare Test' }}/></I18nProvider>)
    expect(screen.getByText('Compare Test')).toBeVisible()
    // Navigating before the conversation starts swaps the attached entity.
    rerender(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open pageContext={{ type: 'document', id: 'document-1', label: 'Launch plan' }}/></I18nProvider>)
    expect(screen.queryByText('Compare Test')).not.toBeInTheDocument()
    expect(screen.getByText('Launch plan')).toBeVisible()
    rerender(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open pageContext={{ type: 'project', id: 'project-1', label: 'Compare Test' }}/></I18nProvider>)
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    await user.type(input, 'Summarize')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await waitFor(() => expect(streams.streamNewAgentSession).toHaveBeenCalled())
    expect(streams.streamNewAgentSession).toHaveBeenCalledWith(expect.objectContaining({ projectIds: ['project-1'], documentIds: [] }), expect.any(Function), expect.any(AbortSignal))
    expect(await screen.findByText('added to context')).toBeVisible()
    expect(screen.getByText('Compare Test')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Remove from context' })).not.toBeInTheDocument()
    expect(input).toHaveAttribute('placeholder', 'Reply…')
    expect(screen.queryByText('You')).not.toBeInTheDocument()
    expect(screen.queryByText('Flow Agent')).not.toBeInTheDocument()
  })

  it('does not send the page entity once its chip is removed', async () => {
    streams.streamNewAgentSession.mockResolvedValue(session)
    const user = userEvent.setup()
    render(<I18nProvider><AgentChatPanel issues={[]} onClose={vi.fn()} open pageContext={{ type: 'project', id: 'project-1', label: 'Compare Test' }}/></I18nProvider>)
    await user.click(screen.getByRole('button', { name: 'Remove from context' }))
    expect(screen.queryByText('Compare Test')).not.toBeInTheDocument()
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    await user.type(input, 'Summarize')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    await waitFor(() => expect(streams.streamNewAgentSession).toHaveBeenCalled())
    expect(streams.streamNewAgentSession).toHaveBeenCalledWith(expect.objectContaining({ projectIds: [] }), expect.any(Function), expect.any(AbortSignal))
    expect(screen.queryByText('added to context')).not.toBeInTheDocument()
  })

  it('offers the reference app\'s thumbs up, feedback and copy actions on finished replies and saves the rating', async () => {
    const user = userEvent.setup()
    // user-event installs its own clipboard stub, so replace it afterwards.
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    api.updateAgentMessageFeedback.mockImplementation(async (_id: string, messageId: string, input: { rating?: string; comment?: string }) => ({ ...session, messages: session.messages.map(message => message.id === messageId ? { ...message, feedback: input.rating ? { rating: input.rating, comment: input.comment, updatedAt: '' } : undefined } : message) }))
    render(<I18nProvider><AgentChatPanel initialSession={session} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    const helpful = await screen.findByRole('button', { name: 'This was helpful' })
    await user.click(helpful)
    expect(api.updateAgentMessageFeedback).toHaveBeenCalledWith('session-1', 'assistant-message', { rating: 'positive' })
    expect(await screen.findByRole('button', { name: 'Remove feedback' })).toHaveAttribute('aria-pressed', 'true')
    // Thumbs down opens the reference app's "Leave feedback" dialog; Send waits for a note.
    await user.click(screen.getByRole('button', { name: 'Leave feedback…' }))
    const dialog = await screen.findByRole('dialog', { name: 'Leave feedback' })
    expect(within(dialog).getByText('Send our team your feedback for the AI generated content')).toBeVisible()
    expect(within(dialog).getByRole('button', { name: 'Send' })).toBeDisabled()
    await user.type(within(dialog).getByRole('textbox', { name: 'Tell us more' }), 'Wrong numbers')
    await user.click(within(dialog).getByRole('button', { name: 'Send' }))
    await waitFor(() => expect(api.updateAgentMessageFeedback).toHaveBeenLastCalledWith('session-1', 'assistant-message', { rating: 'negative', comment: 'Wrong numbers' }))
    await user.click(screen.getAllByRole('button', { name: 'Copy message' }).at(-1)!)
    expect(writeText).toHaveBeenCalledWith('Summary')
  })
})

describe('splitAgentDraft', () => {
  it('moves a finished update block out of the chat text', () => {
    const reply = 'I drafted an update from the project goals.\n\n```update\nWe matched layout.\n\n- Next: typography\n```'
    expect(splitAgentDraft(reply, 'update')).toEqual({ prose: 'I drafted an update from the project goals.', draft: 'We matched layout.\n\n- Next: typography' })
  })

  it('hides an unfinished block while streaming and ignores other fences', () => {
    expect(splitAgentDraft('Drafting…\n```update\nWe matched', 'update')).toEqual({ prose: 'Drafting…', draft: undefined })
    expect(splitAgentDraft('```ts\nconst a = 1\n```', 'update').prose).toContain('const a = 1')
    expect(splitAgentDraft('plain', undefined)).toEqual({ prose: 'plain' })
  })
})

describe('Agent chat panel following a reply that runs on the server', () => {
  beforeEach(() => {
    api.fetchAgentStatus.mockReset().mockResolvedValue({ enabled: true, model: 'model' })
    api.getAgentSession.mockReset()
    api.resolveAgentApproval.mockReset()
    api.stopAgentSession.mockReset().mockResolvedValue(undefined)
    Object.values(streams).forEach(mock => mock.mockReset())
  })

  it('retries a failed approval decision, not the prompt or its workspace writes', async () => {
    const running = runningReplySession()
    api.getAgentSession.mockResolvedValue(running)
    api.resolveAgentApproval.mockRejectedValueOnce(new Error('json: unexpected end of JSON input')).mockResolvedValue({ approvalId: 'approval-1', decision: 'approved' })
    render(<I18nProvider><AgentChatPanel initialSession={running} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    await userEvent.click(await screen.findByRole('button', { name: 'Approve tool' }))
    await userEvent.click(await screen.findByRole('button', { name: 'Retry' }))
    expect(api.resolveAgentApproval).toHaveBeenCalledTimes(2)
    expect(api.resolveAgentApproval).toHaveBeenLastCalledWith('session-live', 'approval-1', 'approve')
    expect(streams.streamAgentSessionMessage).not.toHaveBeenCalled()
    act(() => pushAgentSession(finishedReplySession(running)))
  })

  it('shows the partial reply after a reload with a live approval card and Stop, and answers the approval once', async () => {
    const user = userEvent.setup()
    const running = runningReplySession()
    api.getAgentSession.mockResolvedValue(running)
    api.resolveAgentApproval.mockResolvedValue({ approvalId: 'approval-1', decision: 'approved' })
    render(<I18nProvider><AgentChatPanel initialSession={running} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    expect(await screen.findByText('Checking the branch first.')).toBeVisible()
    expect(screen.getByRole('region', { name: 'Local tools requests information' })).toBeVisible()
    expect(screen.getByRole('button', { name: 'Stop responding' })).toBeVisible()
    await user.click(await screen.findByRole('button', { name: 'Approve tool' }))
    expect(api.resolveAgentApproval).toHaveBeenCalledWith('session-live', 'approval-1', 'approve')
    // Stays off until the saved reply shows the approval resolved: a second click never answers it twice.
    await waitFor(() => expect(screen.getByRole('button', { name: 'Reject tool' })).toBeDisabled())
    expect(api.resolveAgentApproval).toHaveBeenCalledTimes(1)
    api.getAgentSession.mockResolvedValue(finishedReplySession(running))
    await waitFor(() => expect(screen.getByText('Deleted the branch.')).toBeVisible(), { timeout: 4000 })
    expect(screen.queryByRole('button', { name: 'Approve tool' })).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Stop responding' })).not.toBeInTheDocument()
  })

  it('updates when the approval is answered on another surface, and Stop ends the reply on the server', async () => {
    const user = userEvent.setup()
    const running = runningReplySession()
    api.getAgentSession.mockResolvedValue(running)
    render(<I18nProvider><AgentChatPanel initialSession={running} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    expect(await screen.findByRole('button', { name: 'Approve tool' })).toBeEnabled()
    await user.click(screen.getByRole('button', { name: 'Stop responding' }))
    expect(api.stopAgentSession).toHaveBeenCalledWith('session-live', 'a')
    // The Agent page (or another tab) answered: the realtime push reaches this panel without waiting for a poll.
    act(() => pushAgentSession(finishedReplySession(running)))
    expect(await screen.findByText('Deleted the branch.')).toBeVisible()
    expect(screen.queryByRole('button', { name: 'Approve tool' })).not.toBeInTheDocument()
    expect(screen.getByText('Response sent')).toBeVisible()
  })
})

describe('Agent chat panel after a dropped stream', () => {
  const asked: AgentSession = { ...session, messages: [...session.messages, { id: 'user-2', role: 'user', content: 'Write the checklist', createdAt: new Date().toISOString() }], updatedAt: '2026-08-31T00:00:05Z' }
  const finished: AgentSession = { ...asked, messages: [...asked.messages, { id: 'assistant-2', role: 'assistant', content: 'Created the checklist.', createdAt: '2026-08-31T00:00:06Z' }], updatedAt: '2026-08-31T00:00:06Z' }
  beforeEach(() => {
    Object.values(api).forEach(mock => mock.mockReset())
    Object.values(streams).forEach(mock => mock.mockReset())
    api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'model' })
    api.markAgentSessionRead.mockResolvedValue(undefined)
    api.stopAgentSession.mockResolvedValue(undefined)
  })
  const send = async () => {
    const user = userEvent.setup()
    const input = screen.getByRole('textbox', { name: 'Send a message to Flow Agent' })
    await waitFor(() => expect(input).toBeEnabled())
    await user.type(input, 'Write the checklist')
    await user.click(screen.getByRole('button', { name: 'Send message' }))
    return input
  }

  it('reads the conversation instead of offering a Retry that would run the turn again', async () => {
    api.getAgentSession.mockResolvedValue(finished)
    streams.streamAgentSessionMessage.mockImplementation(async (_id, _message, onEvent) => {
      onEvent({ type: 'session.started', session: asked, messageId: 'assistant-2' })
      onEvent({ type: 'text.delta', messageId: 'assistant-2', delta: 'Creat' })
      throw new Error('Flow Agent stream ended before completion')
    })
    const onSessionChange = vi.fn()
    render(<I18nProvider><AgentChatPanel initialSession={session} issues={[]} onClose={vi.fn()} onSessionChange={onSessionChange} open/></I18nProvider>)
    const input = await send()
    expect(await screen.findByText('Created the checklist.')).toBeVisible()
    expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
    expect(screen.getAllByText('Write the checklist')).toHaveLength(1)
    expect(input).toHaveTextContent('')
    expect(onSessionChange).toHaveBeenCalledWith(finished)
    expect(streams.streamAgentSessionMessage).toHaveBeenCalledTimes(1)
    expect(streams.streamAgentSessionMessageEdit).not.toHaveBeenCalled()
  })

  it('still lets the user retry a send the server never took', async () => {
    streams.streamAgentSessionMessage.mockRejectedValueOnce(new Error('Failed to fetch')).mockImplementation(() => new Promise(() => {}))
    render(<I18nProvider><AgentChatPanel initialSession={session} issues={[]} onClose={vi.fn()} open/></I18nProvider>)
    await send()
    expect(await screen.findByRole('alert')).toBeVisible()
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(streams.streamAgentSessionMessage.mock.calls.length + streams.streamAgentSessionMessageEdit.mock.calls.length).toBe(2))
    expect(api.getAgentSession).not.toHaveBeenCalled()
  })

  it('keeps the messages when a refreshed list hands in the same chat as a summary', async () => {
    const panel = (initial: AgentSession) => <I18nProvider><AgentChatPanel initialSession={initial} issues={[]} onClose={vi.fn()} open/></I18nProvider>
    const view = render(panel(session))
    expect(await screen.findByText('Summary')).toBeVisible()
    view.rerender(panel({ ...session, title: 'Renamed', messages: [], messagesOmitted: true }))
    expect(screen.getByText('Summary')).toBeVisible()
    expect(await screen.findByText('Renamed')).toBeVisible()
    expect(api.getAgentSession).not.toHaveBeenCalled()
  })
})

it('shares only the new rating from a panel feedback response', async () => {
  const feedback = { rating: 'positive', updatedAt: session.updatedAt }
  const onSessionChange = vi.fn()
  api.fetchAgentStatus.mockResolvedValue({ enabled: true, model: 'model' })
  api.getAgentSession.mockResolvedValue(session)
  api.updateAgentMessageFeedback.mockResolvedValueOnce({
    ...session, title: 'Earlier title', messages: [{ ...session.messages[1], feedback, content: 'Earlier text' }],
  })
  render(<I18nProvider><AgentChatPanel initialSession={session} issues={[]} onClose={vi.fn()} onSessionChange={onSessionChange} open/></I18nProvider>)
  await userEvent.click(await screen.findByRole('button', { name: 'This was helpful' }))
  expect(onSessionChange.mock.calls.at(-1)?.[0]).toEqual({
    ...session, messages: [session.messages[0], { ...session.messages[1], feedback }],
  })
  expect(screen.getByText('Summary')).toBeVisible()
})
