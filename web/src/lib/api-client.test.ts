import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { ApiError, isConnectivityError, request, requestRetryingBusy } from './api-client'
import { SnapshotUnconfirmedError } from './snapshot-write-gate'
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

  it('waits the Retry-After the server names and tries again', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(busy('2')).mockResolvedValueOnce(ok({ workspace: 'acme' }))
    const result = requestRetryingBusy<{ workspace: string }>('/api/issue-records/bootstrap')
    await vi.advanceTimersByTimeAsync(1999)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(1)
    await expect(result).resolves.toEqual({ workspace: 'acme' })
    expect(fetchMock).toHaveBeenCalledTimes(2)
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

describe('create requests', () => {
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
