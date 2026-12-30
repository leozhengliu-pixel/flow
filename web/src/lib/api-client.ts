import { fetchKeepalive } from './keepalive'
import { SnapshotUnconfirmedError, snapshotWriteGate } from '@/lib/snapshot-write-gate'
import { invalidateLocalStoreResponse, localViewer, verifyViewer, viewerConfirmation } from '@/lib/local-store-db'
import { endsSession, issueWriteHolds, newWriteHold, registerSessionCacheClearer } from '@/lib/session-cache-registry'
import { activeBrowserTelemetry, configureBrowserTelemetry, stopBrowserTelemetry } from './browser-telemetry'
import { refreshAfterConfirmedWrite } from './confirmed-write'
import { createRoutes } from './api-create-routes.generated'
const pageRealtimeClientId = crypto.randomUUID()
const createPath = new RegExp(`^(?:${createRoutes.map(route => route.split('/').map(segment => segment.startsWith('{') ? '[^/]+' : segment).join('/')).join('|')})$`)
const issuePatchPath = /^\/api\/(?:issue-records|issues)\/[^/]+$/

export class ApiError<T = unknown> extends Error {
  status: number
  staleIds?: string[]
  missingErrorBody?: boolean
  retryAfterMs?: number
  listSpreadMs?: number
  code?: string
  current?: T
  /** Values for the message of the error code (a provider name, a limit). */
  params?: Record<string, string>

  constructor(message: string, status: number, code?: string, current?: T, params?: Record<string, string>) {
    super(message)
    this.name = 'ApiError'
    this.status = status
    this.code = code
    this.current = current
    this.params = params
  }
}

/**
 * An interrupted request says nothing about the session or access: fetch's
 * network TypeError and the timeout or gateway responses below.
 */
export function isConnectivityError(error: unknown): boolean {
  if (error instanceof SnapshotUnconfirmedError) return false
  if (error instanceof ApiError) return [408, 502, 503, 504].includes(error.status)
  return error instanceof TypeError
}

export function realtimeClientId() {
  return pageRealtimeClientId
}

export function jsonRequest(method: string, input: unknown): RequestInit {
  return {
    method,
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(input),
  }
}

// A read with its own backoff counts every HTTP attempt, including 503s with Retry-After.
const readsWithOwnRetry = new WeakMap<AbortSignal, AbortSignal>()
let readSession = new AbortController()

export function currentReadSession() {
  return readSession.signal
}

export function cancelPendingReads(reason?: ApiError) {
  const previous = readSession
  readSession = new AbortController()
  previous.abort(reason)
}

// A sync client can add its own cancellation to a caller-managed read.
export function withReadCancellation(signal: AbortSignal, cancellation: AbortSignal) {
  const child = AbortSignal.any([signal, cancellation])
  const session = readsWithOwnRetry.get(signal)
  if (session) readsWithOwnRetry.set(child, session)
  return child
}

export async function singleReadAttempt<T>(signal: AbortSignal, read: () => Promise<T>): Promise<T> {
  const session = currentReadSession()
  signal.throwIfAborted()
  session.throwIfAborted()
  readsWithOwnRetry.set(signal, session)
  try {
    const result = await read()
    session.throwIfAborted()
    return result
  } finally {
    readsWithOwnRetry.delete(signal)
  }
}

export async function request<T>(url: string, init?: ApiRequestInit): Promise<T> {
  const method = (init?.method ?? 'GET').toUpperCase()
  if (method === 'GET' || method === 'HEAD') {
    return requestRetryingBusy<T>(url, init ?? {}, 3)
  }
  if (url === '/api/auth/logout' && method === 'POST') {
    const timeout = new AbortController()
    const signal = init?.signal ? AbortSignal.any([init.signal, timeout.signal]) : timeout.signal
    const deadline = abortableDelay(5000, timeout.signal).then(() => { throw new ApiError('Logging out took too long', 408, 'logout_timeout') })
    return Promise.race([retryPost<T>(url, { ...init, signal }), deadline]).finally(() => timeout.abort())
  }
  if (method === 'POST' && init) return retryPost<T>(url, init)
  if (method === 'PATCH' && typeof init?.body === 'string' && issuePatchPath.test(url.split(/[?#]/, 1)[0])) {
    return retryIssuePatch<T>(url, init)
  }
  return parseResponse<T>(await apiFetch(url, init))
}

function isCreateRequest(url: string, method?: string) {
  return method?.toUpperCase() === 'POST' && createPath.test(url.split(/[?#]/, 1)[0])
}

function setCreateKey(headers: Headers) {
  if (!headers.get('Idempotency-Key')) headers.set('Idempotency-Key', crypto.randomUUID())
}

let writeSession = new AbortController()
registerSessionCacheClearer((_viewerId, workspaceKey) => {
  if (!endsSession(workspaceKey)) return
  writeSession.abort(new ApiError('The session ended before the change was sent', 401))
  writeSession = new AbortController()
})

export const currentWriteSession = (signal?: AbortSignal | null) => signal ? AbortSignal.any([signal, writeSession.signal]) : writeSession.signal

export function captureWriteScope() {
  const session = currentWriteSession(), workspace = currentWorkspaceKey()
  return () => !session.aborted && workspace === currentWorkspaceKey()
}

// A queued callback and the request it starts share one admission.
let dispatching = false
// A new edit waiting for the logout decision joins its queue only after cancellation.
// The flush can then finish draining the writes it already admitted.
export function deferNewWrite<T>(enqueue: () => Promise<T>, issueKey?: string) {
  const wait = !dispatching && newWriteHold(issueKey)
  if (wait) return wait.then(sessionWrite(enqueue, undefined, true))
}

export function sessionWrite<T>(send: () => Promise<T>, session = currentWriteSession(), admitted = false) {
  const wait = !admitted && !dispatching && newWriteHold()
  function submit(): Promise<T> {
    if (session.aborted) return Promise.reject(session.reason)
    const check = issueWriteHolds.size ? Promise.all(issueWriteHolds) : verifyViewer?.()
    if (check) return check.then(() => {
      if (verifyViewer) throw new ApiError('Could not confirm the current session', 503)
      return submit()
    })
    const previous = dispatching
    dispatching = true
    try { return send() } finally { dispatching = previous }
  }
  return wait ? () => wait.then(submit) : submit
}

function postRead(url: string, init: RequestInit) {
  return init.method?.toUpperCase() === 'POST' && (
    (init.signal && readsWithOwnRetry.has(init.signal)) || /^\/api\/(sync\/batch|issue-records\/visibility)(?:\?|$)/.test(url)
  )
}

async function retryIssuePatch<T>(url: string, init: ApiRequestInit): Promise<T> {
  const signal = currentWriteSession(init.signal)
  const headers = new Headers(init.headers)
  if (!headers.has('X-Workspace-Key')) headers.set('X-Workspace-Key', currentWorkspaceKey())
  for (let attempt = 0; ; attempt++) {
    signal.throwIfAborted()
    const response = await apiFetch(url, { ...init, headers, signal }, attempt > 0)
    try {
      return await parseResponse<T>(response)
    } catch (error) {
      // These codes are preflight refusals. A gateway or connection failure
      // can happen after commit, so the original version cannot be replayed.
      const retryable = error instanceof ApiError && error.status === 503 &&
        (error.code === 'access_changed' || error.code === 'authorization_busy')
      if (attempt >= 2 || !retryable) throw error
      const retryAfter = Number(response.headers?.get('Retry-After')) * 1000
      if (retryAfter > 30_000) throw error
      await abortableDelay(retryAfter > 0 ? retryAfter : 250 * 2 ** attempt, signal)
    }
  }
}

async function retryPost<T>(url: string, init: ApiRequestInit, attempts = 3): Promise<T> {
  if (url === '/api/auth/logout' || (init.signal && readsWithOwnRetry.has(init.signal))) attempts = 1
  if (init.body instanceof ReadableStream) return parseResponse<T>(await apiFetch(url, init))
  const headers = new Headers(init.headers)
  if (isCreateRequest(url, init.method)) setCreateKey(headers)
  const keyed = Boolean(headers.get('Idempotency-Key'))
  // A retry must keep the original workspace even if the person navigated.
  if (!headers.has('X-Workspace-Key')) headers.set('X-Workspace-Key', currentWorkspaceKey())
  const signal = postRead(url, init) ? init.signal ?? undefined : currentWriteSession(init.signal)
  init = { ...init, headers }

  for (let attempt = 0; ; attempt++) {
    signal?.throwIfAborted()
    let response: Response | undefined
    try {
      response = await apiFetch(url, init, attempt > 0)
      return await parseResponse<T>(response)
    } catch (error) {
      const status = error instanceof ApiError ? error.status : 0
      const retryable = status === 429 || (keyed && (isConnectivityError(error) || (status >= 500 && status < 600)))
      if (attempt + 1 >= attempts || init.signal?.aborted || !retryable) throw error
      const retryAfter = Number(response?.headers.get('Retry-After')) * 1000
      if (retryAfter > 30_000) throw error
      await abortableDelay(retryAfter > 0 ? retryAfter : 250 * 2 ** attempt, signal)
    }
  }
}

export function abortableDelay(ms: number, signal?: AbortSignal | null) {
  return new Promise<void>((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason ?? new DOMException('Aborted', 'AbortError'))
    const timer = setTimeout(() => { signal?.removeEventListener('abort', onAbort); resolve() }, ms)
    const onAbort = () => { clearTimeout(timer); reject(signal?.reason ?? new DOMException('Aborted', 'AbortError')) }
    signal?.addEventListener('abort', onAbort, { once: true })
  })
}

function listSpread(response: Response) {
  return response.status === 429 && response.headers?.get('X-RateLimit-List-Remaining') === '0'
    ? Math.floor(Math.random() * 5000) : undefined
}

/**
 * Retries busy reads with jitter for 503 and the full server delay for 429. POSTs use
 * the same key and rate-limit rules as request(). Aborting stops the wait.
 */
export async function requestRetryingBusy<T>(url: string, init: ApiRequestInit = {}, attempts = 5): Promise<T> {
  if (init.method?.toUpperCase() === 'POST') return retryPost<T>(url, init, attempts)
  if (init.signal && readsWithOwnRetry.has(init.signal)) attempts = 1
  const read = /^(GET|HEAD)$/i.test(init.method ?? 'GET')
  const signal = read ? (init.signal ? AbortSignal.any([init.signal, currentReadSession()]) : currentReadSession()) : currentWriteSession(init.signal)
  const workspace = currentWorkspaceKey()
  for (let attempt = 1; ; attempt++) {
    signal?.throwIfAborted()
    const response = await apiFetch(url, init, attempt > 1)
    const limited = read && response.status === 429
    if ((!limited && response.status !== 503) || attempt >= attempts) return parseResponse<T>(response)
    const retryAfter = Number(response.headers?.get('Retry-After'))
    if (!Number.isFinite(retryAfter) || retryAfter <= 0 || retryAfter > 2_147_483) return parseResponse<T>(response)
    await response.body?.cancel().catch(() => undefined)
    const delay = limited ? retryAfter * 1000 + (listSpread(response) ?? 0) : Math.min(retryAfter, 30) * 1000 * (0.75 + Math.random() * 0.5)
    await abortableDelay(Math.min(2_147_483_647, delay), signal)
    if (limited && currentWorkspaceKey() !== workspace) throw new DOMException('Workspace changed', 'AbortError')
  }
}

async function parseResponse<T>(response: Response): Promise<T> {
	if (!response.ok) {
		const payload = await response.json().catch(() => null)
		const error = new ApiError(payload?.error_description || payload?.error || `Request failed: ${response.status}`, response.status, payload?.code ?? payload?.error, payload?.current, payload?.params && typeof payload.params === 'object' ? payload.params : undefined)
		if (payload === null) error.missingErrorBody = true
		if (Array.isArray(payload?.staleIds)) error.staleIds = payload.staleIds
		error.listSpreadMs = listSpread(response)
		const header = response.headers?.get('Retry-After')
		const delay = header && !Number.isFinite(Number(header)) ? Date.parse(header) - Date.now() : Number(header) * 1000
		if (Number.isFinite(delay) && delay > 0) error.retryAfterMs = delay
		throw error
	}
	if (response.status === 204) return undefined as T
	return response.json()
}

/** `quiet` keeps a failed speculative call from raising the authentication-policy event. */
export type ApiRequestInit = RequestInit & {
  quiet?: boolean
  /** Called when the request goes out, after any wait for the workspace to be confirmed. */
  onDispatch?: () => void
  onResponse?: (response: Response) => void
  /** The share of the request body sent so far (0 to 1); an upload that reports it goes out as an XMLHttpRequest. */
  onUploadProgress?: (fraction: number) => void
}

export function apiFetch(url: string, { quiet, onDispatch, onResponse, onUploadProgress, ...init }: ApiRequestInit = {}, admitted = false) {
  url = url.replace(/^\/api\/issues(?=\/|\?|$)/, '/api/issue-records')
  const workspaceKey = currentWorkspaceKey()
  const headers = new Headers(init.headers)
  if (isCreateRequest(url, init.method)) setCreateKey(headers)
  if (workspaceKey && !headers.has('X-Workspace-Key')) headers.set('X-Workspace-Key', workspaceKey)
  if (headers.get('X-Workspace-Key') === '') headers.delete('X-Workspace-Key')
  headers.set('X-Client-ID', realtimeClientId())
  // A write for a workspace shown from an unconfirmed local snapshot waits (bounded, cancellable) for the fresh
  // bootstrap, and is sent once when it confirms the workspace.
  const read = /^(GET|HEAD|OPTIONS)$/i.test(init.method ?? 'GET') || postRead(url, init)
  const owner = read || url === '/api/auth/logout' ? undefined : currentWriteSession(init.signal)
  const gate = !read && snapshotWriteGate(init.method, url, headers.get('X-Workspace-Key'), owner ?? init.signal)
  const session = init.signal && readsWithOwnRetry.get(init.signal)
  if (session && init.signal) {
    session.throwIfAborted()
    init.signal = AbortSignal.any([init.signal, session])
  }
  const fetchResponse = async (renewed = false): Promise<Response> => {
    const viewer = localViewer
    const confirmation = viewerConfirmation
    onDispatch?.()
    const response = await send(url, init, headers, quiet, workspaceKey, onUploadProgress)
    if (session) init.signal?.throwIfAborted()
    onResponse?.(response)
    // A reply from before the latest sign-in cannot expire the renewed session.
    if (response.status === 401 && confirmation !== viewerConfirmation) {
      if (!renewed && owner && viewer && viewer === localViewer && /^\/api\/drafts(?:\/|$)/.test(url)) {
        return sessionWrite(() => fetchResponse(true), owner, true)()
      }
      return response
    }
    if (response.status === 401 && session && session === currentReadSession()) cancelPendingReads(new ApiError('Unauthorized', 401))
    const clearing = invalidateLocalStoreResponse(url, response, headers.get('X-Workspace-Key') ?? '')
    if (clearing) {
      // allow-post-write-read: only unsuccessful responses and reads await cleanup
      if (!response.ok || /^(?:GET|HEAD)$/i.test(init.method ?? 'GET')) return clearing.then(() => response)
      // The opt-out already disabled local reads and writes in this tab. Disk cleanup can finish after the response.
      refreshAfterConfirmedWrite(() => clearing)
    }
    return response
  }
  const dispatch = owner ? sessionWrite(fetchResponse, owner, admitted || headers.has('X-Flow-Local-Mutation') || headers.has('X-Flow-Presence')) : fetchResponse
  return gate ? gate.then(() => dispatch()) : dispatch()
}

/** fetch has no upload progress, so a body that reports it is sent with XMLHttpRequest and answered as a Response. */
function sendWithProgress(url: string, init: RequestInit, headers: Headers, onProgress: (fraction: number) => void) {
  return new Promise<Response>((resolve, reject) => {
    const request = new XMLHttpRequest()
    const abort = () => request.abort()
    request.open((init.method ?? 'GET').toUpperCase(), url)
    headers.forEach((value, name) => request.setRequestHeader(name, value))
    request.upload.onprogress = event => { if (event.lengthComputable && event.total > 0) onProgress(event.loaded / event.total) }
    request.onload = () => {
      init.signal?.removeEventListener('abort', abort)
      const status = request.status
      const responseHeaders: Record<string, string> = { 'Content-Type': request.getResponseHeader('Content-Type') ?? 'application/json' }
      const retryAfter = request.getResponseHeader('Retry-After')
      if (retryAfter) responseHeaders['Retry-After'] = retryAfter
      const telemetryRoute = activeBrowserTelemetry() && request.getResponseHeader('Flow-Telemetry-Route')
      if (telemetryRoute) responseHeaders['Flow-Telemetry-Route'] = telemetryRoute
      resolve(new Response(status === 204 || status === 205 ? null : request.responseText, { status, headers: responseHeaders }))
    }
    request.onerror = () => { init.signal?.removeEventListener('abort', abort); reject(new TypeError('Network request failed')) }
    request.onabort = () => reject(init.signal?.reason ?? new DOMException('Aborted', 'AbortError'))
    if (init.signal?.aborted) return reject(init.signal.reason ?? new DOMException('Aborted', 'AbortError'))
    init.signal?.addEventListener('abort', abort, { once: true })
    request.send(init.body as XMLHttpRequestBodyInit | null | undefined)
  })
}

function send(url: string, init: RequestInit, headers: Headers, quiet: boolean | undefined, workspaceKey: string, onUploadProgress?: (fraction: number) => void) {
	const sent = onUploadProgress && typeof XMLHttpRequest !== 'undefined' ? sendWithProgress(url, init, headers, onUploadProgress) : (init.keepalive ? fetchKeepalive : fetch)(url, { ...init, headers, credentials: 'same-origin' })
	return sent.then(async response => {
    if (url === '/api/auth/session' || url === '/api/auth/login' || url === '/api/auth/token-login') {
      configureBrowserTelemetry(response)
    } else if (url === '/api/auth/logout' && response.ok) {
      stopBrowserTelemetry()
    }
    activeBrowserTelemetry()?.api(response, init.method)
    if(response.status===403 && !quiet) {
      const payload=await response.clone().json().catch(()=>null)
      if(payload?.code==='mfa_required'||payload?.code==='authentication_method_required') window.dispatchEvent(new CustomEvent('flow:authentication-policy',{detail:{code:payload.code,workspaceKey:headers.get('X-Workspace-Key') ?? workspaceKey}}))
    }
    return response
  }, (error: unknown) => {
    if (!init.signal?.aborted) activeBrowserTelemetry()?.api(undefined, init.method)
    throw error
  })
}

export function currentWorkspaceKey() {
  if (typeof window === 'undefined') return ''
  const key = decodeURIComponent(window.location.pathname.split('/').filter(Boolean)[0] ?? '')
  return ['join', 'login', 'signup', 'verify-email', 'forgot-password', 'reset-password', 'invite', 'oauth'].includes(key) ? '' : key
}
