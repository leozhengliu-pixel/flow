import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { ApiError, isConnectivityError, request, requestRetryingBusy } from './api-client'
import { createDocument, createDraft, deleteAllDrafts, deleteDraft, deleteLoop } from './api'
import { holdSnapshotWrites, releaseSnapshotWrites } from './snapshot-write-gate'
import { clearSessionCaches, holdIssueWrites } from './session-cache-registry'
import { SnapshotUnconfirmedError } from './snapshot-write-gate'
import { pausePaging } from './read-retry'
import { startupRetryDelay } from './startup'

const busy = (retryAfter?: string) => new Response(JSON.stringify({ error: 'busy' }), { status: 503, headers: retryAfter ? { 'Retry-After': retryAfter } : {} })
const ok = (value: unknown) => new Response(JSON.stringify(value), { status: 200, headers: { 'Content-Type': 'application/json' } })

describe('requestRetryingBusy', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    vi.spyOn(Math, 'random').mockReturnValue(0.5)
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('reports the logout timeout even when the request ignores cancellation', async () => {
    const send = vi.spyOn(globalThis, 'fetch').mockImplementation(() => new Promise(() => {}))
    const result = request('/api/auth/logout', { method: 'POST' })
    const rejected = expect(result).rejects.toMatchObject({ status: 408, code: 'logout_timeout' })
    await vi.advanceTimersByTimeAsync(5000)
    await rejected
    expect(send).toHaveBeenCalledOnce()
    expect(send.mock.calls[0][1]?.signal?.aborted).toBe(true)
  })

  it.each(['/api/migrations/preview', '/api/imports/preview', '/api/migrations/job/execute'])('does not repeat a 413 from %s', async url => {
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValue(Response.json({ error: 'Too large', code: 'INVALID_INPUT' }, { status: 413 }))
    const result = request(url, { method: 'POST', body: new FormData() })
    const rejected = expect(result).rejects.toMatchObject({ status: 413 })
    await vi.advanceTimersByTimeAsync(5000)
    await rejected
    expect(send).toHaveBeenCalledOnce()
  })

  it('retries the same GET cursor after the full 429 delay', async () => {
    const url = '/api/notifications?limit=50&cursor=next'
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(new Response(null, { status: 429, headers: { 'Retry-After': '590' } })).mockResolvedValueOnce(ok({ items: [2] }))
    const result = request(url).catch(error => error)
    await vi.advanceTimersByTimeAsync(589999)
    expect(send).toHaveBeenCalledOnce()
    await vi.advanceTimersByTimeAsync(1)
    expect(await result).toEqual({ items: [2] })
    expect(send.mock.calls.map(([path]) => path)).toEqual([url, url])
  })

  it('keeps a paging deadline when the list scrolls', async () => {
    const resume = vi.fn()
    const error = Object.assign(new ApiError('busy', 429), { retryAfterMs: 8000 })
    const pending = pausePaging(undefined, 'body', error).then(resume)
    document.body.dispatchEvent(new Event('scroll'))
    await vi.advanceTimersByTimeAsync(7999)
    expect(resume).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(1)
    await pending
    expect(resume).toHaveBeenCalledOnce()
  })

  it('waits the Retry-After the server names and tries again', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy('2')).mockResolvedValueOnce(ok({ workspace: 'acme' }))
    const result = requestRetryingBusy<{ workspace: string }>('/api/issue-records/bootstrap')
    await vi.advanceTimersByTimeAsync(1999)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    await expect(result).resolves.toEqual({ workspace: 'acme' })
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('uses the supplied document creation key across submissions', async () => {
    const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => ok({ id: 'doc-1' }))
    const key = crypto.randomUUID()
    await createDocument({ title: 'Today' }, 'workspace', key)
    await createDocument({ title: 'Today' }, 'workspace', key)
    expect(send.mock.calls.map(([, init]) => new Headers(init?.headers).get('Idempotency-Key'))).toEqual([key, key])
  })

  it('keeps a create key when retrying a busy submit', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy('1')).mockResolvedValueOnce(ok({ id: 'doc-1' }))
    const result = requestRetryingBusy('/api/documents', { method: 'POST', body: '{}' })
    await vi.advanceTimersByTimeAsync(1000)
    await expect(result).resolves.toEqual({ id: 'doc-1' })
    const keys = fetchMock.mock.calls.map(([, options]) => new Headers(options?.headers).get('Idempotency-Key'))
    expect(keys[0]).toBeTruthy()
    expect(keys).toEqual([keys[0], keys[0]])
  })

  it('returns a busy response after one attempt for an unkeyed POST', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => busy('1'))
    const result = requestRetryingBusy('/api/webhooks/hook-1/rotate-secret', { method: 'POST' })
    const assertion = expect(result).rejects.toMatchObject({ status: 503 })
    await vi.runAllTimersAsync()
    await assertion
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(new Headers(fetchMock.mock.calls[0][1]?.headers).has('Idempotency-Key')).toBe(false)
  })

  it('does not retry a 503 without Retry-After', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy())
    await expect(requestRetryingBusy('/api/issue-records/bootstrap')).rejects.toMatchObject({ status: 503 })
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('gives up after the attempt limit with the last error', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => busy('1'))
    const result = requestRetryingBusy('/api/issue-records/bootstrap', {}, 3)
    const assertion = expect(result).rejects.toBeInstanceOf(ApiError)
    await vi.advanceTimersByTimeAsync(5000)
    await assertion
    expect(fetchMock).toHaveBeenCalledTimes(3)
  })

  it('stops waiting when the request is aborted', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue(busy('10'))
    const controller = new AbortController()
    const result = requestRetryingBusy('/api/issue-records/bootstrap', { signal: controller.signal })
    const assertion = expect(result).rejects.toThrow()
    await vi.advanceTimersByTimeAsync(100)
    controller.abort()
    await assertion
    await vi.advanceTimersByTimeAsync(20000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('retries a busy resource read and leaves PATCH requests single-attempt', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy('2')).mockResolvedValueOnce(ok({ id: 'project-1' }))
    const read = request<{ id: string }>('/api/projects/project-1')
    await vi.advanceTimersByTimeAsync(3000)
    await expect(read).resolves.toEqual({ id: 'project-1' })
    expect(fetchMock).toHaveBeenCalledTimes(2)
    fetchMock.mockReset().mockResolvedValue(busy('2'))
    await expect(request('/api/projects/project-1', { method: 'PATCH', body: '{}' })).rejects.toMatchObject({ status: 503 })
    expect(fetchMock).toHaveBeenCalledTimes(1)
    // Bounded: a read the server keeps turning away fails after three tries.
    fetchMock.mockReset().mockResolvedValue(busy('1'))
    const stuck = request('/api/documents/doc-1')
    const assertion = expect(stuck).rejects.toMatchObject({ status: 503 })
    await vi.advanceTimersByTimeAsync(5000)
    await assertion
    expect(fetchMock).toHaveBeenCalledTimes(3)
  })
})

describe('issue PATCH authorization retries', () => {
  const path = '/api/issue-records/issue-1'
  const init = { method: 'PATCH', body: '{"priority":2,"expectedVersion":3}' }
  const refused = (code: string) => new Response(JSON.stringify({ code, error: 'Try again' }), {
    status: 503, headers: { 'Retry-After': '2' },
  })

  beforeEach(() => vi.useFakeTimers())
  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    window.history.replaceState(null, '', '/')
  })

  it.each(['access_changed', 'authorization_busy'])('retries %s with the original body and workspace', async code => {
    window.history.replaceState(null, '', '/work-a/issue/issue-1')
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(refused(code)).mockResolvedValueOnce(ok({ version: 4 }))
    const result = request(path, init)
    window.history.replaceState(null, '', '/work-b')
    await vi.advanceTimersByTimeAsync(1999)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    await expect(result).resolves.toEqual({ version: 4 })
    expect(fetchMock.mock.calls.map(([, options]) => options?.body)).toEqual([init.body, init.body])
    expect(fetchMock.mock.calls.map(([, options]) => new Headers(options?.headers).get('X-Workspace-Key'))).toEqual(['work-a', 'work-a'])
  })

  it('surfaces a real denial from the fresh authorization check', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(refused('access_changed'))
      .mockResolvedValueOnce(new Response(null, { status: 403 }))
    const assertion = expect(request(path, init)).rejects.toMatchObject({ status: 403 })
    await vi.runAllTimersAsync()
    await assertion
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('gives up after three preflight refusals', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => refused('authorization_busy'))
    const assertion = expect(request(path, init)).rejects.toMatchObject({ status: 503, code: 'authorization_busy' })
    await vi.runAllTimersAsync()
    await assertion
    expect(fetchMock).toHaveBeenCalledTimes(3)
  })

  it('does not replay an ambiguous failure', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy('2')).mockRejectedValueOnce(new TypeError('Lost response'))
    await expect(request(path, init)).rejects.toMatchObject({ status: 503 })
    await expect(request(path, init)).rejects.toMatchObject({ name: 'TypeError' })
    expect(fetchMock).toHaveBeenCalledTimes(2)
  })

  it('stops retrying when the session ends', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(refused('access_changed'))
    const assertion = expect(request(path, init)).rejects.toMatchObject({ status: 401 })
    await vi.advanceTimersByTimeAsync(10)
    clearSessionCaches()
    await assertion
    await vi.runAllTimersAsync()
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })

  it('stops retrying when the caller aborts', async () => {
    const controller = new AbortController()
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(refused('access_changed'))
    const assertion = expect(request(path, { ...init, signal: controller.signal })).rejects.toMatchObject({ name: 'AbortError' })
    await vi.advanceTimersByTimeAsync(10)
    controller.abort()
    await assertion
    await vi.runAllTimersAsync()
    expect(fetchMock).toHaveBeenCalledTimes(1)
  })
})

describe('POST retries', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('uses one key per submit across a lost response and a 503', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch')
      .mockRejectedValueOnce(new TypeError('connection closed after commit'))
      .mockResolvedValueOnce(busy('1'))
      .mockResolvedValueOnce(ok({ id: 'doc-1' }))
      .mockResolvedValueOnce(ok({ id: 'doc-2' }))
    const init = { method: 'POST', body: '{"title":"Same title"}' }
    const result = request('/api/documents', init)
    await vi.advanceTimersByTimeAsync(1250)
    await expect(result).resolves.toEqual({ id: 'doc-1' })
    await expect(request('/api/documents', init)).resolves.toEqual({ id: 'doc-2' })

    const keys = fetchMock.mock.calls.map(([, options]) => new Headers(options?.headers).get('Idempotency-Key'))
    expect(keys).toHaveLength(4)
    expect(keys[0]).toBeTruthy()
    expect(keys.slice(0, 3)).toEqual([keys[0], keys[0], keys[0]])
    expect(keys[3]).toBeTruthy()
    expect(keys[3]).not.toBe(keys[0])
  })

  const postFailures = [
    { name: 'HTTP 500', respond: () => new Response(null, { status: 500 }), error: { status: 500 }, unkeyedAttempts: 1 },
    { name: 'HTTP 429', respond: () => new Response(null, { status: 429, headers: { 'Retry-After': '1' } }), error: { status: 429 }, unkeyedAttempts: 3 },
    { name: 'a network error', respond: () => { throw new TypeError('Failed to fetch') }, error: { name: 'TypeError' }, unkeyedAttempts: 1 },
  ]

  it.each(postFailures)('retries $name with a caller-supplied POST key', async ({ respond }) => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementationOnce(async () => respond()).mockResolvedValueOnce(ok({ id: 'doc-1' }))
    const result = request('/api/documents', { method: 'POST', headers: { 'idempotency-key': 'doc-submit' }, body: '{}' })
    const assertion = expect(result).resolves.toEqual({ id: 'doc-1' })
    await vi.runAllTimersAsync()
    await assertion
    const keys = fetchMock.mock.calls.map(([, options]) => new Headers(options?.headers).get('Idempotency-Key'))
    expect(keys).toEqual(['doc-submit', 'doc-submit'])
  })

  it.each(postFailures)('applies the unkeyed POST retry policy to $name', async ({ respond, error, unkeyedAttempts }) => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => respond())
    const result = request('/api/webhooks/hook-1/rotate-secret', { method: 'POST' })
    const assertion = expect(result).rejects.toMatchObject(error)
    await vi.runAllTimersAsync()
    await assertion
    const keys = fetchMock.mock.calls.map(([, options]) => new Headers(options?.headers).get('Idempotency-Key'))
    expect(keys).toEqual(Array(unkeyedAttempts).fill(null))
  })
})

describe('isConnectivityError', () => {
  it('names an unreachable server or gateway, never a refusal or a held write', () => {
    expect(isConnectivityError(new TypeError('Failed to fetch'))).toBe(true)
    for (const status of [408, 502, 503, 504]) expect(isConnectivityError(new ApiError('down', status))).toBe(true)
    for (const status of [400, 401, 403, 404, 409, 429, 500]) expect(isConnectivityError(new ApiError('no', status))).toBe(false)
    expect(isConnectivityError(new SnapshotUnconfirmedError())).toBe(false)
    expect(isConnectivityError(new DOMException('Aborted', 'AbortError'))).toBe(false)
  })

  it('backs off from 1 s, doubling, up to 15 s', () => {
    expect([0, 1, 2, 3, 4, 5, 20].map(startupRetryDelay)).toEqual([1000, 2000, 4000, 8000, 15000, 15000, 15000])
  })
})

describe('session ownership of delayed requests', () => {
  beforeEach(() => { vi.useFakeTimers(); vi.spyOn(Math, 'random').mockReturnValue(0.5) })
  afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

  it.each(['draft', 'checkpoint'])('stops the %s retry during Retry-After', async kind => {
    const failed = kind === 'draft' ? new Response(null, { status: 429, headers: { 'Retry-After': '1' } }) : busy('1')
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(failed).mockResolvedValueOnce(ok({ id: 'saved' }))
    const result = (kind === 'draft' ? createDraft({ body: 'edit' }) :
      requestRetryingBusy('/api/documents/d/checkpoint', { method: 'PATCH', body: '{}' })).catch(error => error)
    await vi.advanceTimersByTimeAsync(1)
    expect(send).toHaveBeenCalledOnce()
    expect(vi.getTimerCount()).toBeGreaterThan(0)
    clearSessionCaches()
    await vi.runAllTimersAsync()
    expect(send).toHaveBeenCalledOnce()
    expect(await result).toMatchObject({ status: 401 })
  })

  it('checks a waiting snapshot write again when the workspace is released', async () => {
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(ok({}))
    holdSnapshotWrites('acme')
    const result = request('/api/account/settings', { method: 'PATCH', headers: { 'X-Workspace-Key': 'acme' } }).catch(error => error)
    expect(send).not.toHaveBeenCalled()
    clearSessionCaches()
    releaseSnapshotWrites()
    expect(await result).toMatchObject({ status: 401 })
    expect(send).not.toHaveBeenCalled()
  })

  it('waits for the viewer check before retrying a draft', async () => {
    const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(new Response(null, { status: 429 })).mockResolvedValueOnce(ok({ id: 'saved' }))
    const result = createDraft({ body: 'edit' })
    await vi.advanceTimersByTimeAsync(1)
    const release = holdIssueWrites()
    try {
      await vi.advanceTimersByTimeAsync(250)
      expect(send).toHaveBeenCalledOnce()
      clearSessionCaches('viewer', 'acme')
    } finally { release() }
    await expect(result).resolves.toMatchObject({ id: 'saved' })
    expect(send).toHaveBeenCalledTimes(2)
  })
})

it('keeps POST reads and logout available while writes wait', async () => {
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => ok({}))
  const release = holdIssueWrites()
  const paths = ['/api/issue-records/visibility', '/api/sync/batch?surface=local-store', '/api/auth/logout']
  const reads = paths.map(path => request(path, { method: 'POST' }))
  const sent = send.mock.calls.map(([path]) => path)
  release()
  await Promise.all(reads)
  send.mockRestore()
  expect(sent).toEqual(paths)
})

it('accepts public writes without a known viewer after sign-out', async () => {
  clearSessionCaches()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => ok({}))
  try {
    for (const path of ['/api/asks', '/api/auth/register', '/api/invitations/accept', '/api/invite-links/join']) {
      await request(path, { method: 'POST', body: '{}' })
    }
    expect(send).toHaveBeenCalledTimes(4)
  } finally { send.mockRestore() }
})

it('sends the draft expectation only for loop discard', async () => {
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(null, { status: 204 }))
  try {
    await deleteLoop('one', undefined, 'draft')
    await deleteLoop('one')
    expect(send.mock.calls.map(([url, init]) => [url, init?.method])).toEqual([
      ['/api/loops/one?expectedStatus=draft', 'DELETE'],
      ['/api/loops/one', 'DELETE'],
    ])
  } finally { send.mockRestore() }
})

it('sends exact draft revisions and distinguishes an empty list from an unversioned delete', async () => {
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(null, { status: 204 }))
  const updatedAt = '2026-09-01T00:00:00.123456789Z'
  try {
    await deleteDraft('first', undefined, updatedAt)
    await deleteAllDrafts({ first: updatedAt })
    await deleteAllDrafts({})
    await deleteDraft('first')
    expect(send.mock.calls.map(([url, init]) => [url, init?.method, init?.body])).toEqual([
      ['/api/drafts/first?updatedAt=' + encodeURIComponent(updatedAt), 'DELETE', undefined],
      ['/api/drafts', 'DELETE', JSON.stringify({ revisions: { first: updatedAt } })],
      ['/api/drafts', 'DELETE', JSON.stringify({ revisions: {} })],
      ['/api/drafts/first', 'DELETE', undefined],
    ])
  } finally { send.mockRestore() }
})

it('keeps the draft workspace for retries, updates and cleanup after navigation', async () => {
  const { DraftAutosave } = await import('./draft-autosave')
  const original = location.pathname
  const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(new Response(null, { status: 425 })).mockImplementation(async () => ok({ id: 'd' }))
  vi.useFakeTimers()
  try {
    history.replaceState(null, '', '/work-a')
    const draft = new DraftAutosave()
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'one' })
    draft.flush()
    await vi.advanceTimersByTimeAsync(0)
    history.replaceState(null, '', '/work-b')
    await vi.runAllTimersAsync()
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'two' })
    await draft.settle()
    await draft.discard()
    expect(send.mock.calls.map(([, init]) => init?.method)).toEqual(['POST', 'POST', 'PATCH', 'DELETE'])
    expect(send.mock.calls.map(([, init]) => new Headers(init?.headers).get('X-Workspace-Key'))).toEqual(Array(4).fill('work-a'))
  } finally { history.replaceState(null, '', original); send.mockRestore(); vi.useRealTimers() }
})
