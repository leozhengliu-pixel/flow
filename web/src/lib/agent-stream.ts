import type { AgentFileAttachment, AgentMessagePart, AgentSession } from '@/types/flow'
import { stopAgentSession } from './api'
import { startingAgentStreams } from './agent-stream-stop'
import { ApiError, apiFetch, currentWorkspaceKey, currentWriteSession, jsonRequest } from '@/lib/api-client'
export { createAgentStreamEventCoalescer } from './agent-stream-coalescer'

export interface AgentStreamEvent {
  type: 'session.started' | 'text.delta' | 'text.replaced' | 'reasoning.delta' | 'tool.started' | 'tool.delta' | 'tool.completed' | 'tool.approval_required' | 'tool.approval_resolved' | 'elicitation.requested' | 'elicitation.resolved' | 'session.completed' | 'error'
  session?: AgentSession
  messageId?: string
  delta?: string
  part?: AgentMessagePart
  approvalId?: string
  decision?: 'approved' | 'rejected'
  error?: string
  /** A new part goes ahead of this one (a phase title above the tool rows it names). */
  beforePartId?: string
}


export type AgentStreamInput = {
  message: string
  issueIds?: string[]
  projectIds?: string[]
  documentIds?: string[]
  initiativeIds?: string[]
  userIds?: string[]
  /** Loops the conversation builds; a draft loop turns on the loop-builder prompt. */
  loopIds?: string[]
  mentions?: { type: 'issue' | 'project' | 'document' | 'initiative' | 'user'; id: string; label: string }[]
  skillIds?: string[]
  location?: 'page' | 'toolbar'
  /** Files sent with the message: images as data URLs, text files as text (see agentFileAttachment). */
  attachments?: AgentFileAttachment[]
}

/** Resources @-mentioned in a follow-up message; the server adds them to the conversation. */
export type AgentMessageMentions = {
  issueIds?: string[]
  projectIds?: string[]
  documentIds?: string[]
  initiativeIds?: string[]
  userIds?: string[]
  loopIds?: string[]
  mentions?: { type: 'issue' | 'project' | 'document' | 'initiative' | 'user'; id: string; label: string }[]
  /** Skills the message runs with (its skill chips); the server adds them to the conversation. */
  skillIds?: string[]
  /** Picks an option of the reply's pending question (ask_user). */
  answer?: { partId: string; value: string }
  /** Files sent with the message. */
  attachments?: AgentFileAttachment[]
}

export function streamNewAgentSession(input: AgentStreamInput, onEvent: (event: AgentStreamEvent) => void, signal?: AbortSignal) {
  return streamAgentRequest('/api/agent/sessions/stream', 'POST', input, onEvent, signal)
}

export function streamAgentSessionMessage(id: string, message: string, onEvent: (event: AgentStreamEvent) => void, signal?: AbortSignal, mentions?: AgentMessageMentions) {
  return streamAgentRequest(`/api/agent/sessions/${encodeURIComponent(id)}/messages/stream`, 'POST', { message, ...mentions }, onEvent, signal)
}

/** Edits (or retries) a user message; `attachments`, when given, replace the message's files, otherwise they are kept. */
export function streamAgentSessionMessageEdit(id: string, messageId: string, message: string, onEvent: (event: AgentStreamEvent) => void, signal?: AbortSignal, attachments?: AgentFileAttachment[]) {
  return streamAgentRequest(`/api/agent/sessions/${encodeURIComponent(id)}/messages/${encodeURIComponent(messageId)}/stream`, 'PATCH', { message, ...(attachments?.length ? { attachments } : {}) }, onEvent, signal)
}

async function streamAgentRequest(url: string, method: 'POST' | 'PATCH', input: unknown, onEvent: (event: AgentStreamEvent) => void, signal?: AbortSignal) {
  if (!signal || signal.aborted) return readAgentStream(url, method, input, onEvent, signal)
  const workspace = currentWorkspaceKey(), owner = currentWriteSession()
  const controller = new AbortController(), abort = () => controller.abort()
  const reader = AbortSignal.any([signal, controller.signal])
  let timer: ReturnType<typeof setTimeout> | undefined
  return new Promise<AgentSession>((resolve, reject) => {
    // Until the request is sent, Stop cancels it like any other. Afterwards the reply runs on the server.
    const dispatched = () => startingAgentStreams.set(signal, () => {
      if (timer !== undefined) return
      reject(new DOMException('Aborted', 'AbortError'))
      timer = setTimeout(abort, 30_000)
      owner.addEventListener('abort', abort, { once: true })
      if (owner.aborted) abort()
      onEvent = event => {
        if (!reader.aborted && event.type === 'session.started' && event.session?.id && event.messageId)
          void stopAgentSession(event.session.id, event.messageId, { workspace, owner }).catch(() => undefined)
        abort()
      }
    })
    readAgentStream(url, method, input, event => { startingAgentStreams.delete(signal); onEvent(event) }, reader, dispatched).then(resolve, reject).finally(() => {
      startingAgentStreams.delete(signal)
      clearTimeout(timer)
      owner.removeEventListener('abort', abort)
    })
  })
}

async function readAgentStream(url: string, method: 'POST' | 'PATCH', input: unknown, onEvent: (event: AgentStreamEvent) => void, signal?: AbortSignal, onDispatch?: () => void) {
  const response = await apiFetch(url, { ...jsonRequest(method, input), signal, onDispatch })
  if (!response.ok) {
    const payload = await response.json().catch(() => null)
    throw new ApiError(payload?.error || `Request failed: ${response.status}`, response.status, payload?.code, payload?.current)
  }
  if (!response.body) throw new Error('Flow Agent returned an empty stream')
  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let buffer = ''
  let completed: AgentSession | undefined
  const consume = (block: string) => {
    const data = block.split(/\r?\n/).filter(line => line.startsWith('data:')).map(line => line.slice(5).trimStart()).join('\n')
    if (!data) return
    const event = JSON.parse(data) as AgentStreamEvent
    onEvent(event)
    if (event.type === 'error') throw new Error(event.error || 'Flow Agent stream failed')
    if (event.type === 'session.completed') completed = event.session
  }
  try {
    while (true) {
      const { value, done } = await reader.read()
      buffer += decoder.decode(value, { stream: !done })
      const blocks = buffer.split(/\r?\n\r?\n/)
      buffer = blocks.pop() ?? ''
      blocks.forEach(consume)
      if (done) break
    }
    if (buffer.trim()) consume(buffer)
  } finally {
    reader.releaseLock()
  }
  if (!completed) throw new Error('Flow Agent stream ended before completion')
  return completed
}
