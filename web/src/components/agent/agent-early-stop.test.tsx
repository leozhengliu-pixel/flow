import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { makeBootstrap } from '@/test/fixtures'
import type { AgentSession, PersonalAgentSkill } from '@/types/flow'
import { AgentChatPanel } from './agent-chat-panel'
import { AgentPage } from './agent-page'

const stamp = '2026-12-01T00:00:00Z'
const chat = (id: string, title: string): AgentSession => ({
  id, slugId: id, title, userId: 'user-1', location: 'page', favorite: false, issueIds: [], skillIds: [],
  createdAt: stamp, updatedAt: stamp, lastReadAt: stamp,
  messages: [{ id: id + '-question', role: 'user', content: title + ' question', createdAt: stamp },
    { id: id + '-answer', role: 'assistant', content: title + ' answer', createdAt: stamp }],
})
const original = chat('q', 'Original'), other = chat('other', 'Other')
const summarySkill = { id: 'summary', userId: 'user-1', name: 'Summarize', instructions: 'Summarize', createdAt: stamp, updatedAt: stamp }
const target = '/api/agent/sessions/q/stop?messageId=reply'
const stops: { url: string; workspace: string | null }[] = []
const streams: ReturnType<typeof openStream>[] = []

function openStream(url: string, workspace: string | null, signal: AbortSignal) {
  let pipe!: ReadableStreamDefaultController<Uint8Array>
  const response = new Response(new ReadableStream<Uint8Array>({
    start(controller) {
      pipe = controller
      signal.addEventListener('abort', () => pipe.error(new DOMException('Aborted', 'AbortError')), { once: true })
      pipe.enqueue(new TextEncoder().encode(': keepalive\n\n'))
    },
  }), { headers: { 'Content-Type': 'text/event-stream' } })
  const start = (session = original, messageId = 'reply', duplicate = false) => act(async () => {
    if (signal.aborted) return
    const frame = JSON.stringify({ type: 'session.started', session, messageId })
    pipe.enqueue(new TextEncoder().encode(('data: ' + frame + '\n\n').repeat(duplicate ? 2 : 1)))
  })
  const complete = (session: AgentSession) => act(async () => {
    pipe.enqueue(new TextEncoder().encode('data: ' + JSON.stringify({ type: 'session.completed', session }) + '\n\n'))
    pipe.close()
  })
  return { response, signal, start, complete, url, workspace, end: () => act(async () => { if (pipe.desiredSize) pipe.close() }) }
}

beforeEach(() => {
  localStorage.clear()
  window.history.replaceState({}, '', '/alpha/agent')
  streams.length = stops.length = 0
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const workspace = new Headers(init.headers).get('X-Workspace-Key')
    if (url === '/api/agent/status') return Response.json({ enabled: true, model: 'model' })
    if (url.endsWith('/stream')) {
      const stream = openStream(url, workspace, init.signal!)
      streams.push(stream)
      return stream.response
    }
    if (url.includes('/stop')) {
      stops.push({ url, workspace })
      return new Response(null, { status: 204 })
    }
    if (url.endsWith('/q')) return Response.json(original)
    if (url.endsWith('/other')) return Response.json(other)
    return new Response(null, { status: 204 })
  })
})

afterEach(async () => {
  for (const stream of streams) await stream.end()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  window.history.replaceState({}, '', '/')
})

const button = (name: string) => screen.getByRole('button', { name })
const editor = () => screen.getByRole('textbox', { name: /Send a message to Flow/ })
const text = () => editor() instanceof HTMLTextAreaElement ? (editor() as HTMLTextAreaElement).value : editor().textContent
const frame = () => act(() => new Promise<void>(resolve => requestAnimationFrame(() => resolve())))

function show(surface: string, existing = false, agentSkills: PersonalAgentSkill[] = []) {
  const data = makeBootstrap({ agentSessions: existing ? [original, other] : [], agentSkills })
  data.workspace.urlKey = 'alpha'
  const navigate = vi.fn(), changed = vi.fn(), close = vi.fn()
  const view = (open = true, slug = existing ? 'q' : undefined) => (
    <I18nProvider>{surface === 'page'
      ? <AgentPage data={data} chatSlug={slug} onNavigate={navigate} onOpenSidebar={vi.fn()} onSessionChange={changed}/>
      : <AgentChatPanel data={surface === 'floating chat' ? data : undefined} initialSession={existing ? original : undefined}
          issues={[]} open={open} onClose={close} onHide={surface === 'floating chat' ? vi.fn() : undefined} onSessionChange={changed}/>}
    </I18nProvider>
  )
  return { ...render(view()), view, navigate, changed, close }
}

async function send(message: string) {
  await waitFor(() => expect(editor()).toBeEnabled())
  await userEvent.type(editor(), message)
  await userEvent.click(button('Send message'))
  expect(button('Stop responding')).toBeVisible()
  return streams.at(-1)!
}

describe.each(['panel', 'floating chat', 'page'])('early Stop on the %s', surface => {
  it('accepts typing immediately on a silent stream and keeps it through a late start', async () => {
    show(surface)
    const stream = await send('Alpha')
    await userEvent.click(button('Stop responding'))
    expect(button('Send message')).toBeVisible()
    expect(screen.queryByText('Thinking…')).toBeNull()
    expect(text()).toBe(surface === 'page' ? 'Alpha' : '')
    await frame()
    if (surface === 'page') expect(editor()).toHaveFocus()
    else expect(button('Send message')).toHaveFocus()
    await userEvent.type(editor(), 'Beta')
    expect(text()).toContain('Beta')
    await stream.start()
    expect(text()).toContain('Beta')
    expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
    expect(stream.signal.aborted).toBe(true)
  })

  it('releases a silent reader after 30 seconds', async () => {
    show(surface)
    const stream = await send('Alpha')
    vi.useFakeTimers()
    await act(async () => { button('Stop responding').click() })
    await act(async () => { await vi.advanceTimersByTimeAsync(29_999) })
    expect(stream.signal.aborted).toBe(false)
    await act(async () => { await vi.advanceTimersByTimeAsync(1) })
    expect(stream.signal.aborted).toBe(true)
    expect(stops).toEqual([])
    expect(button('Send message')).toBeVisible()
  })

  it('targets the original workspace after leaving a continued chat', async () => {
    const { unmount } = show(surface, true)
    const stream = await send('Alpha')
    await userEvent.click(button('Stop responding'))
    unmount()
    window.history.replaceState({}, '', '/bravo/agent')
    expect(stream.workspace).toBe('alpha')
    expect(stream.url).toBe('/api/agent/sessions/q/messages/stream')
    const immediate = stops.slice()
    await stream.start()
    expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
    expect(immediate).toEqual([])
    expect(stream.signal.aborted).toBe(true)
  })
})

describe.each(['panel', 'floating chat'])('reopening the %s', surface => {
  it.each(['before', 'after'])('keeps a new chat when the old start arrives %s the next send', async order => {
    const { rerender, view, changed, close } = show(surface)
    const first = await send('Alpha')
    await userEvent.click(button('Stop responding'))
    await userEvent.click(button('Close chat'))
    expect(close).toHaveBeenCalledOnce()
    rerender(view(false))
    if (order === 'before') await first.start()
    rerender(view())
    const second = await send('Beta')
    if (order === 'after') await first.start()
    expect(second.url).toBe('/api/agent/sessions/stream')
    expect(screen.queryByText('Beta')).toBeVisible()
    expect(screen.queryByText('Original question')).toBeNull()
    expect(changed).not.toHaveBeenCalled()
    expect(second.signal.aborted).toBe(false)
    expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
    expect(first.signal.aborted).toBe(true)
    await second.start(other, 'next')
    await userEvent.click(button('Stop responding'))
    expect(stops.map(stop => stop.url)).toEqual([target, '/api/agent/sessions/other/stop?messageId=next'])
  })
})

it('keeps the selected history chat and focus when the stopped reply starts', async () => {
  const { rerender, view, navigate } = show('page', true)
  const stream = await send('Alpha')
  await userEvent.click(button('Stop responding'))
  await frame()
  await userEvent.click(button('Switch agent chat'))
  await userEvent.click(screen.getByRole('option', { name: /Other/ }))
  rerender(view(true, 'other'))
  await frame()
  const selected = screen.queryByText('Other answer')
  const focused = document.activeElement
  await stream.start()
  await frame()
  expect(navigate.mock.calls).toEqual([['/alpha/agent/other']])
  expect(selected).toBeVisible()
  expect(screen.queryByText('Other answer')).toBeVisible()
  expect(document.activeElement).toBe(focused)
  expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
})

it('keeps an edit and its Stop in their own chat after another chat is opened', async () => {
  const { rerender, view } = show('page', true)
  await userEvent.click(button('Edit message'))
  const edit = await send(' again')
  await edit.start()
  rerender(view(true, 'other'))
  await frame()
  expect(screen.queryByText('Editing message')).toBeNull()
  await userEvent.click(button('Stop responding'))
  await frame()
  expect(edit.url).toBe('/api/agent/sessions/q/messages/q-question/stream')
  expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
  const next = await send('Beta')
  expect(next.url).toBe('/api/agent/sessions/other/messages/stream')
})

it('ends an accepted edit even when stopped from another chat', async () => {
  const { rerender, view } = show('page', true)
  await userEvent.click(button('Edit message'))
  const edit = await send(' again')
  await edit.start({ ...original, messages: [{ ...original.messages[0], content: 'Original question again' }] })
  expect.soft(screen.queryByText('Editing message')).toBeNull()
  rerender(view(true, 'other'))
  await userEvent.click(button('Stop responding'))
  const next = await send('Beta')
  expect(next.url).toBe('/api/agent/sessions/other/messages/stream')
  await next.start(other, 'second')
  await next.complete(other)
  rerender(view(true, 'q'))
  expect.soft(screen.queryByText('Editing message')).toBeNull()
  expect((await send('New question')).url).toBe('/api/agent/sessions/q/messages/stream')
})

it.each(['revision', 'reply'])('keeps a newer %s when a canceled edit finishes uploading', async next => {
  const { container } = show('page', true)
  await userEvent.click(button('Edit message'))
  let finish!: (response: Response) => void
  const upload = new Promise<Response>(resolve => { finish = resolve })
  const request = vi.fn(fetch).mockReturnValueOnce(upload)
  vi.stubGlobal('fetch', request)
  const file = new File(['pdf'], 'notes.pdf', { type: 'application/pdf' })
  await userEvent.upload(container.querySelector<HTMLInputElement>('input[type=file]')!, file)
  expect(request).toHaveBeenCalledWith('/api/agent/uploads', expect.anything())
  await userEvent.click(button('Cancel editing'))
  if (next === 'revision') {
    await userEvent.click(button('Edit message'))
    await userEvent.clear(editor())
  }
  await userEvent.type(editor(), 'Revised question')
  await act(async () => finish(Response.json({ name: file.name, contentType: file.type, size: file.size, url: '/uploads/notes.pdf' })))
  expect(text()).toBe('Revised question')
  expect(Boolean(screen.queryByText('Editing message'))).toBe(next === 'revision')
  expect(button('Send message')).toBeEnabled()
})

it.each(['Stop', '503'])('sends the visible edit after interrupting a follow-up with %s', async outcome => {
  show('page', true)
  const { streamRequest, otherRequests } = mockStreamRequest('/api/agent/sessions/q/messages/stream')
  let fail!: (response: Response) => void
  if (outcome === '503') streamRequest.mockReturnValueOnce(new Promise(resolve => { fail = resolve }))
  const stream = await send('Follow-up')
  await userEvent.click(button('Edit message'))
  if (outcome === 'Stop') {
    await userEvent.click(button('Stop responding'))
    await stream.start()
  } else await act(async () => fail(new Response(null, { status: 503 })))
  const sendButton = await screen.findByRole('button', { name: 'Send message' })
  expect(screen.getByText('Editing message')).toBeVisible()
  const visible = text()
  await userEvent.click(sendButton)
  expect(otherRequests).toHaveBeenCalledWith('/api/agent/sessions/q/messages/q-question/stream',
    expect.objectContaining({ method: 'PATCH', body: JSON.stringify({ message: visible }) }))
  expect(visible).toBe('Original question')
})

it.each([
  ['immediate 503', 'Hi'], ['rejected fetch', 'Hi'], ['503 after composition', '你好'],
])('shows the first message sent again after %s', async (outcome, message) => {
  show('page')
  await waitFor(() => expect(editor()).toBeEnabled())
  if (outcome === '503 after composition') {
    fireEvent.compositionStart(editor())
    editor().textContent = message
    fireEvent.compositionEnd(editor(), { data: message })
    fireEvent.input(editor(), { data: message })
  } else await userEvent.type(editor(), message)
  const { streamRequest } = mockStreamRequest('/api/agent/sessions/stream')
  if (outcome === 'rejected fetch') streamRequest.mockRejectedValueOnce(new TypeError('Offline'))
  else streamRequest.mockResolvedValueOnce(new Response(null, { status: 503 }))
  // Keep the clear and the immediate failure in the same React batch.
  await act(async () => {
    button('Send message').click()
    await new Promise(requestAnimationFrame)
  })
  const visible = text()
  await userEvent.click(button('Send message'))
  expect(streamRequest).toHaveBeenCalledTimes(2)
  expect(JSON.parse(String(streamRequest.mock.calls[1][1]?.body))).toMatchObject({ message })
  expect(visible).toBe(message)
})

function mockStreamRequest(url: string) {
  const streamRequest = vi.fn(fetch)
  const otherRequests = vi.fn(fetch)
  vi.stubGlobal('fetch', (input: RequestInfo | URL, init?: RequestInit) =>
    input === url ? streamRequest(input, init) : otherRequests(input, init))
  return { streamRequest, otherRequests }
}

async function addSummarySkill() {
  await userEvent.click(button('Add files and more'))
  await userEvent.click(screen.getByRole('menuitem', { name: /^Skill/ }))
  await userEvent.click(screen.getByRole('menuitem', { name: 'Summarize' }))
}

it.each(['during upload', 'after upload'])('sends the file and a single skill after switching chats %s', async timing => {
  const { container, rerender, view } = show('page', true, [summarySkill])
  await userEvent.click(button('Edit message'))
  await userEvent.clear(editor())
  await userEvent.type(editor(), 'First ')
  await addSummarySkill()
  const { streamRequest, otherRequests } = mockStreamRequest('/api/agent/sessions/q/messages/q-question/stream')
  let finish!: (response: Response) => void
  otherRequests.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
  const file = new File(['pdf'], 'notes.pdf', { type: 'application/pdf' })
  await userEvent.upload(container.querySelector<HTMLInputElement>('input[type=file]')!, file)
  expect(otherRequests).toHaveBeenCalledWith('/api/agent/uploads', expect.anything())
  expect(button('Send message')).toBeDisabled()
  if (timing === 'during upload') rerender(view(true, 'other'))
  await act(async () => finish(Response.json({ name: file.name, contentType: file.type, size: file.size, url: '/uploads/notes.pdf' })))
  if (timing === 'after upload') rerender(view(true, 'other'))
  rerender(view(true, 'q'))
  expect.soft(editor().querySelector('[data-mention-id="summary"]')).toBeInTheDocument()
  await addSummarySkill()
  await userEvent.click(button('Send message'))
  expect(streamRequest).toHaveBeenCalledOnce()
  const message = JSON.parse(String(streamRequest.mock.calls[0][1]?.body)).message
  expect.soft(message).toContain('::file[notes.pdf](/uploads/notes.pdf){size="3" type="application/pdf"}')
  expect(message.match(/\/Summarize/g)).toHaveLength(1)
})

it.each(['Stop', '503'])('retries the revised message after picking a file and skill during an edit interrupted by %s', async outcome => {
  const { container } = show('page', true, [summarySkill])
  await userEvent.click(button('Edit message'))
  await userEvent.clear(editor())
  const { streamRequest, otherRequests } = mockStreamRequest('/api/agent/sessions/q/messages/q-question/stream')
  let fail!: (response: Response) => void
  if (outcome === '503') streamRequest.mockReturnValueOnce(new Promise(resolve => { fail = resolve }))
  const stream = await send('Revised question')
  await userEvent.click(button('Add files and more'))
  await userEvent.click(screen.getByRole('menuitem', { name: /^File/ }))
  await userEvent.upload(container.querySelector<HTMLInputElement>('input[type=file]')!, new File(['pdf'], 'notes.pdf', { type: 'application/pdf' }))
  expect(otherRequests).not.toHaveBeenCalledWith('/api/agent/uploads', expect.anything())
  expect(editor().querySelector('[data-agent-block]')).toBeNull()
  await addSummarySkill()
  expect.soft(editor().querySelector('[data-mention-id="summary"]')).toBeNull()
  if (outcome === 'Stop') {
    await userEvent.click(button('Stop responding'))
    await stream.start()
  } else await act(async () => fail(new Response(null, { status: 503 })))
  expect.soft(text()).toBe('Revised question')
  await userEvent.click(button('Send message'))
  expect(streamRequest).toHaveBeenCalledTimes(2)
  expect(streamRequest.mock.calls[1][1]).toMatchObject({ method: 'PATCH', body: JSON.stringify({ message: 'Revised question' }) })
})

it.each(['Stop', '503'])('shows the first message sent again after adding a skill and %s', async outcome => {
  show('page', false, [summarySkill])
  const { streamRequest } = mockStreamRequest('/api/agent/sessions/stream')
  let fail!: (response: Response) => void
  if (outcome === '503') streamRequest.mockReturnValueOnce(new Promise(resolve => { fail = resolve }))
  const stream = await send('Original question')
  await addSummarySkill()
  expect(editor().querySelector('[data-mention-id="summary"]')).toBeInTheDocument()
  if (outcome === 'Stop') {
    await userEvent.click(button('Stop responding'))
    await stream.start()
  } else await act(async () => fail(new Response(null, { status: 503 })))
  const visible = text()
  await userEvent.click(button('Send message'))
  expect(streamRequest).toHaveBeenCalledTimes(2)
  expect(JSON.parse(String(streamRequest.mock.calls[1][1]?.body))).toMatchObject({ message: 'Original question', skillIds: ['summary'] })
  expect(visible).toBe('Original question')
})

it('ends the detached reader on sign-out', async () => {
  show('panel')
  const stream = await send('Alpha')
  await userEvent.click(button('Stop responding'))
  expect(stream.signal.aborted).toBe(false)
  await act(async () => { clearSessionCaches() })
  expect(stream.signal.aborted).toBe(true)
  await stream.start()
  expect(stops).toEqual([])
})

it('releases the timeout on end of stream without changing the draft', async () => {
  show('panel')
  const stream = await send('Alpha')
  vi.useFakeTimers()
  await act(async () => { button('Stop responding').click() })
  expect(stream.signal.aborted).toBe(false)
  await stream.end()
  await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
  expect(stream.signal.aborted).toBe(false)
  expect(stops).toEqual([])
  expect(text()).toBe('')
  expect(screen.queryByRole('alert')).toBeNull()
})

it('sends one targeted Stop for repeated clicks and duplicate start frames', async () => {
  show('panel')
  const stream = await send('Alpha')
  const stop = button('Stop responding')
  await act(async () => { stop.click(); stop.click() })
  await stream.start(original, 'reply', true)
  expect(stream.signal.aborted).toBe(true)
  expect(stops).toEqual([{ url: target, workspace: 'alpha' }])
})
