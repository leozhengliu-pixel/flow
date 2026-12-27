import { act, fireEvent, render, screen } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { finishedReplySession, runningReplySession } from '@/test/agent-running-reply'
import { AgentChatPanel } from './agent-chat-panel'
import { AgentPage } from './agent-page'
import { AgentRichText } from './agent-rich-text'
import { clearLiveAgentSession, setLiveAgentSession } from './agent-live-sessions'
import { applyAgentStreamEvent } from './agent-stream-state'

vi.mock('./agent-rich-text', { spy: true })
vi.mock('@/lib/api', () => ({
  fetchAgentStatus: async () => ({ enabled: true }),
  getAgentSession: async () => chat,
}))

const chat = finishedReplySession(runningReplySession({ location: 'page' }))
const data = makeBootstrap({ agentSessions: [chat], agentSkills: [] })
const page = <AgentPage chatSlug={chat.slugId} data={data} onNavigate={vi.fn()} onOpenSidebar={vi.fn()} onSessionChange={vi.fn()}/>

it.each(['page', 'panel'])('keeps saved messages out of %s draft renders', async surface => {
  render(<I18nProvider>{surface === 'page' ? page : <AgentChatPanel initialSession={chat} data={data} issues={[]} onClose={vi.fn()} open/>}</I18nProvider>)
  await screen.findByText('Deleted the branch.')
  const editor = screen.getByRole('textbox', { name: /Send a message/ })
  expect(editor).toHaveAttribute('contenteditable', 'true')
  const renders = vi.mocked(AgentRichText)
  expect(renders).toHaveBeenCalled()
  renders.mockClear()
  editor.textContent = 'x'
  fireEvent.input(editor)
  expect(editor).toHaveTextContent('x')
  expect(renders).toHaveBeenCalledTimes(0)
})

it('renders the receiving message once when a text delta arrives', async () => {
  const live = applyAgentStreamEvent(chat, { type: 'session.started', session: chat, messageId: 'next' })!
  setLiveAgentSession(live)
  try {
    render(<I18nProvider>{page}</I18nProvider>)
    await screen.findByText('Deleted the branch.')
    const renders = vi.mocked(AgentRichText)
    renders.mockClear()
    const first = applyAgentStreamEvent(live, { type: 'text.delta', messageId: 'next', delta: 'More' })!
    act(() => setLiveAgentSession(first))
    expect(await screen.findByText('More')).toBeVisible()
    // The first delta mounts the rich text editor. The next one updates it in place.
    expect(renders.mock.calls.every(([props]) => props.content === 'More')).toBe(true)
    renders.mockClear()
    act(() => setLiveAgentSession(applyAgentStreamEvent(first, { type: 'text.delta', messageId: 'next', delta: ' text' })!))
    expect(await screen.findByText('More text')).toBeVisible()
    expect(renders.mock.calls.map(([props]) => props.content)).toEqual(['More text'])
  } finally {
    act(() => clearLiveAgentSession(chat.id))
  }
})
