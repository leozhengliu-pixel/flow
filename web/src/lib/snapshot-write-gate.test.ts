import { afterEach, describe, expect, it, vi } from 'vitest'
import { apiFetch } from './api-client'
import {
  cancelSnapshotWrites, heldSnapshotWorkspace, holdSnapshotWrites, rejectSnapshotWrites, releaseSnapshotWrites, retrySnapshotConfirmation,
  setSnapshotConfirmationRetry, setSnapshotWriteAuthorityCheck, SNAPSHOT_AUTHORITY_RETRY_MS, SNAPSHOT_WRITE_WAIT_MS, SnapshotConfirmationTimeoutError, SnapshotUnconfirmedError, SnapshotWriteCancelledError,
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

describe('snapshot write gate: cheaper write-authority confirmation', () => {
  afterEach(() => { cancelSnapshotWrites(); setSnapshotWriteAuthorityCheck(undefined) })

  const documentPost = () => apiFetch('/api/documents', { method: 'POST', headers: { 'X-Workspace-Key': 'acme' }, body: '{}' })
  const flush = async () => { for (let i = 0; i < 5; i++) await Promise.resolve() }

  it('sends a held write once the authority check confirms, while the bootstrap is still pending', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    let confirm!: (value: boolean) => void
    const check = vi.fn(() => new Promise<boolean>(resolve => { confirm = resolve }))
    setSnapshotWriteAuthorityCheck(check)
    holdSnapshotWrites('acme')
    expect(check).not.toHaveBeenCalled() // Nothing waits yet: opening a cached workspace costs no request.
    const first = documentPost()
    const second = documentPost()
    await flush()
    expect(check).toHaveBeenCalledTimes(1)
    expect(check).toHaveBeenCalledWith('acme')
    expect(fetch).not.toHaveBeenCalled()
    confirm(true)
    expect((await first).status).toBe(200)
    expect((await second).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(snapshotWriteWaitState().waiting).toEqual([])
    // The bootstrap confirming later sends nothing again; later writes go out at once.
    releaseSnapshotWrites('acme')
    expect(heldSnapshotWorkspace()).toBeUndefined()
    await documentPost()
    expect(fetch).toHaveBeenCalledTimes(3)
  })

  it('keeps writes held when the check refuses, and does not ask again for the same hold', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    const check = vi.fn(async () => false)
    setSnapshotWriteAuthorityCheck(check)
    holdSnapshotWrites('acme')
    const first = documentPost()
    await flush()
    const second = documentPost()
    await flush()
    expect(check).toHaveBeenCalledTimes(1)
    expect(fetch).not.toHaveBeenCalled()
    expect(snapshotWriteWaitState().waiting).toHaveLength(2)
    // The bootstrap's refusal still drops them unsent.
    rejectSnapshotWrites('acme')
    await expect(first).rejects.toBeInstanceOf(SnapshotUnconfirmedError)
    await expect(second).rejects.toBeInstanceOf(SnapshotUnconfirmedError)
    expect(fetch).not.toHaveBeenCalled()
  })

  it('asks again after a failed check, on the next held write', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    const check = vi.fn<(key: string) => Promise<boolean>>().mockRejectedValueOnce(new TypeError('offline')).mockResolvedValueOnce(true)
    setSnapshotWriteAuthorityCheck(check)
    holdSnapshotWrites('acme')
    const first = documentPost()
    await flush()
    expect(fetch).not.toHaveBeenCalled()
    const second = documentPost()
    expect((await first).status).toBe(200)
    expect((await second).status).toBe(200)
    expect(check).toHaveBeenCalledTimes(2)
    expect(fetch).toHaveBeenCalledTimes(2)
  })

  it('asks again by itself after an unanswered check while a write still waits', async () => {
    vi.useFakeTimers()
    try {
      const fetch = vi.fn(async () => new Response('{}', { status: 201 }))
      vi.stubGlobal('fetch', fetch)
      // The account read is busy twice (as under load), then confirms: the waiting write goes out without another write.
      const check = vi.fn<(key: string) => Promise<boolean>>().mockRejectedValueOnce(new TypeError('busy')).mockRejectedValueOnce(new TypeError('busy')).mockResolvedValueOnce(true)
      setSnapshotWriteAuthorityCheck(check)
      holdSnapshotWrites('acme')
      const pending = documentPost()
      await flush()
      expect(check).toHaveBeenCalledTimes(1)
      expect(fetch).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(SNAPSHOT_AUTHORITY_RETRY_MS[0])
      expect(check).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(SNAPSHOT_AUTHORITY_RETRY_MS[1])
      expect(check).toHaveBeenCalledTimes(3)
      expect((await pending).status).toBe(201)
      expect(fetch).toHaveBeenCalledTimes(1)
      // Nothing waits any more: no further checks.
      await vi.advanceTimersByTimeAsync(10_000)
      expect(check).toHaveBeenCalledTimes(3)
    } finally {
      vi.useRealTimers()
    }
  })

  it('stops asking once no write waits', async () => {
    vi.useFakeTimers()
    try {
      vi.stubGlobal('fetch', vi.fn(async () => new Response('{}', { status: 201 })))
      const check = vi.fn<(key: string) => Promise<boolean>>().mockRejectedValue(new TypeError('busy'))
      setSnapshotWriteAuthorityCheck(check)
      holdSnapshotWrites('acme')
      const pending = documentPost()
      await flush()
      cancelSnapshotWrites()
      await expect(pending).rejects.toBeInstanceOf(SnapshotWriteCancelledError)
      await vi.advanceTimersByTimeAsync(10_000)
      expect(check).toHaveBeenCalledTimes(1)
    } finally {
      vi.useRealTimers()
    }
  })

  it('ignores a confirmation that arrives after its hold was replaced', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    const answers: Array<(value: boolean) => void> = []
    setSnapshotWriteAuthorityCheck(() => new Promise<boolean>(resolve => { answers.push(resolve) }))
    holdSnapshotWrites('acme')
    const stale = documentPost()
    await flush()
    // The cached view is dropped, then acme is shown from its cache again: a new hold with its own check.
    rejectSnapshotWrites('acme')
    await expect(stale).rejects.toBeInstanceOf(SnapshotUnconfirmedError)
    holdSnapshotWrites('acme')
    let sent = false
    const fresh = documentPost()
    void fresh.then(() => { sent = true }, () => undefined)
    await flush()
    expect(answers).toHaveLength(2)
    answers[0](true) // The first hold's answer: it no longer applies.
    await flush()
    expect(sent).toBe(false)
    expect(fetch).not.toHaveBeenCalled()
    answers[1](true)
    expect((await fresh).status).toBe(200)
    expect(fetch).toHaveBeenCalledTimes(1)
  })

  it('checks right away when registered while a write is already waiting', async () => {
    const fetch = vi.fn(async () => new Response('{}', { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    holdSnapshotWrites('acme')
    const pending = documentPost()
    await flush()
    const check = vi.fn(async () => true)
    setSnapshotWriteAuthorityCheck(check)
    expect((await pending).status).toBe(200)
    expect(check).toHaveBeenCalledWith('acme')
  })
})
