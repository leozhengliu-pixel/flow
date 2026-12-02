import { afterEach, describe, expect, it, vi } from 'vitest'
import { apiFetch } from './api-client'
import {
  cancelSnapshotWrites, heldSnapshotWorkspace, holdSnapshotWrites, rejectSnapshotWrites, releaseSnapshotWrites, retrySnapshotConfirmation,
  setSnapshotConfirmationRetry, SNAPSHOT_WRITE_WAIT_MS, SnapshotConfirmationTimeoutError, SnapshotUnconfirmedError, SnapshotWriteCancelledError,
  snapshotWriteGate, snapshotWriteWaitState, subscribeSnapshotWriteWait,
} from './snapshot-write-gate'

afterEach(() => { releaseSnapshotWrites(); vi.unstubAllGlobals() })

describe('snapshot write gate', () => {
  it('holds only writes for the unconfirmed workspace', () => {
    expect(snapshotWriteGate('POST', '/api/issues', 'acme')).toBeUndefined()
    holdSnapshotWrites('acme')
    expect(snapshotWriteGate('POST', '/api/issues', 'acme')).toBeInstanceOf(Promise)
    expect(snapshotWriteGate('patch', '/api/issues/1', 'acme')).toBeInstanceOf(Promise)
    expect(snapshotWriteGate('DELETE', '/api/issues/1', 'acme')).toBeInstanceOf(Promise)
    // Reads, sign-in/sign-out and other workspaces go out at once.
    expect(snapshotWriteGate('GET', '/api/issues', 'acme')).toBeUndefined()
    expect(snapshotWriteGate(undefined, '/api/bootstrap', 'acme')).toBeUndefined()
    expect(snapshotWriteGate('POST', '/api/auth/logout', 'acme')).toBeUndefined()
    expect(snapshotWriteGate('POST', '/api/issues', 'beta')).toBeUndefined()
    expect(snapshotWriteGate('POST', '/api/issues', '')).toBeUndefined()
  })

  it('sends held writes once the workspace is confirmed', async () => {
    holdSnapshotWrites('acme')
    const gate = snapshotWriteGate('POST', '/api/issues', 'acme')!
    let sent = false
    void gate.then(() => { sent = true })
    await Promise.resolve()
    expect(sent).toBe(false)
    releaseSnapshotWrites('beta')
    await Promise.resolve()
    expect(sent).toBe(false)
    releaseSnapshotWrites('acme')
    await gate
    expect(sent).toBe(true)
    expect(heldSnapshotWorkspace()).toBeUndefined()
    expect(snapshotWriteGate('POST', '/api/issues', 'acme')).toBeUndefined()
  })

  it('fails held writes like an unsent request when the cached view is dropped', async () => {
    holdSnapshotWrites('acme')
    const gate = snapshotWriteGate('POST', '/api/issues', 'acme')!
    rejectSnapshotWrites('acme')
    await expect(gate).rejects.toBeInstanceOf(SnapshotUnconfirmedError)
    await expect(gate).rejects.toBeInstanceOf(TypeError)
  })

  it('fails the writes of a workspace replaced by another unconfirmed one', async () => {
    holdSnapshotWrites('acme')
    const gate = snapshotWriteGate('POST', '/api/issues', 'acme')!
    holdSnapshotWrites('beta')
    await expect(gate).rejects.toBeInstanceOf(SnapshotUnconfirmedError)
    expect(heldSnapshotWorkspace()).toBe('beta')
  })

  it('makes apiFetch wait for confirmation before sending a write', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    holdSnapshotWrites('acme')
    const write = apiFetch('/api/issues', { method: 'POST', headers: { 'X-Workspace-Key': 'acme' }, body: '{}' })
    const read = apiFetch('/api/issues', { headers: { 'X-Workspace-Key': 'acme' } })
    await read
    expect(fetch).toHaveBeenCalledTimes(1)
    releaseSnapshotWrites('acme')
    expect((await write).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect((fetch.mock.calls[1] as unknown[])[1]).toMatchObject({ method: 'POST' })
  })
})

describe('snapshot write gate: bounded, visible, cancellable waits', () => {
  afterEach(() => { cancelSnapshotWrites(); setSnapshotConfirmationRetry(undefined); vi.useRealTimers() })

  const write = (signal?: AbortSignal) => apiFetch('/api/documents', { method: 'POST', headers: { 'X-Workspace-Key': 'acme' }, body: '{}', signal })

  it('lists a held write as waiting (not sent) until confirmation, then sends it exactly once', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    holdSnapshotWrites('acme')
    const pending = write()
    expect(snapshotWriteWaitState().waiting).toEqual([expect.objectContaining({ workspaceKey: 'acme', method: 'POST', path: '/api/documents' })])
    await Promise.resolve()
    expect(fetch).not.toHaveBeenCalled()
    releaseSnapshotWrites('acme')
    // A second confirmation, a late cancel or a late timeout never sends it again.
    releaseSnapshotWrites('acme')
    cancelSnapshotWrites()
    expect((await pending).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(snapshotWriteWaitState().waiting).toEqual([])
  })

  it('keeps waiting across transient bootstrap retries and sends when a retry confirms', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    vi.useFakeTimers()
    holdSnapshotWrites('acme')
    const pending = write()
    // A failed bootstrap keeps the cached view: it holds the same workspace again and schedules a retry.
    const retry = vi.fn()
    setSnapshotConfirmationRetry(retry)
    holdSnapshotWrites('acme')
    expect(snapshotWriteWaitState()).toMatchObject({ canRetry: true })
    expect(retrySnapshotConfirmation()).toBe(true)
    expect(retry).toHaveBeenCalledTimes(1)
    expect(snapshotWriteWaitState()).toMatchObject({ canRetry: false })
    expect(retrySnapshotConfirmation()).toBe(false)
    await vi.advanceTimersByTimeAsync(SNAPSHOT_WRITE_WAIT_MS - 1)
    expect(fetch).not.toHaveBeenCalled()
    releaseSnapshotWrites('acme')
    expect((await pending).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(1)
  })

  it('fails a write with a retryable error after the bounded wait, without sending it', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    vi.useFakeTimers()
    holdSnapshotWrites('acme')
    const pending = write()
    const failed = expect(pending).rejects.toBeInstanceOf(SnapshotConfirmationTimeoutError)
    await vi.advanceTimersByTimeAsync(SNAPSHOT_WRITE_WAIT_MS)
    await failed
    await expect(pending).rejects.toMatchObject({ retryable: true })
    expect(snapshotWriteWaitState().waiting).toEqual([])
    // The workspace is still held: a confirmation later does not send the expired write.
    expect(heldSnapshotWorkspace()).toBe('acme')
    releaseSnapshotWrites('acme')
    await Promise.resolve()
    expect(fetch).not.toHaveBeenCalled()
    // Trying again after the confirmation goes out at once.
    vi.useRealTimers()
    expect((await write()).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(1)
  })

  it('cancels waiting writes, which are never sent', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    holdSnapshotWrites('acme')
    const first = write()
    const second = write()
    expect(snapshotWriteWaitState().waiting).toHaveLength(2)
    cancelSnapshotWrites()
    await expect(first).rejects.toBeInstanceOf(SnapshotWriteCancelledError)
    await expect(second).rejects.toMatchObject({ retryable: true })
    expect(snapshotWriteWaitState().waiting).toEqual([])
    releaseSnapshotWrites('acme')
    await Promise.resolve()
    expect(fetch).not.toHaveBeenCalled()
  })

  it('stops waiting when the caller aborts', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    holdSnapshotWrites('acme')
    const controller = new AbortController()
    const pending = write(controller.signal)
    controller.abort()
    await expect(pending).rejects.toMatchObject({ name: 'AbortError' })
    expect(snapshotWriteWaitState().waiting).toEqual([])
    releaseSnapshotWrites('acme')
    await Promise.resolve()
    expect(fetch).not.toHaveBeenCalled()
  })

  it('fails at once, not retryable, when the cached view is dropped', async () => {
    holdSnapshotWrites('acme')
    const pending = write()
    rejectSnapshotWrites('acme')
    await expect(pending).rejects.toMatchObject({ name: 'SnapshotUnconfirmedError', retryable: false })
    expect(snapshotWriteWaitState().waiting).toEqual([])
  })

  it('notifies subscribers when the waiting list changes', () => {
    const listener = vi.fn()
    const unsubscribe = subscribeSnapshotWriteWait(listener)
    holdSnapshotWrites('acme')
    void write().catch(() => undefined)
    expect(listener).toHaveBeenCalledTimes(1)
    cancelSnapshotWrites()
    expect(listener).toHaveBeenCalledTimes(2)
    unsubscribe()
  })
})
