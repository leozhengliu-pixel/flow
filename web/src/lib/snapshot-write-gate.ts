/**
 * While a workspace is painted from a local snapshot that no bootstrap has confirmed yet, writes for that
 * workspace wait here. Once the fresh bootstrap is applied they are sent as usual, each exactly once; if the cached
 * view is dropped instead (access lost, a failed load, another viewer, another workspace) they fail like a request
 * that never reached the server, so the caller's usual error handling runs and nothing is sent against data the
 * server never confirmed. Reads, sign-in/sign-out and other workspaces are never held.
 *
 * A held write never waits silently or forever: every waiting write is listed for the UI (which shows why it waits
 * and offers Cancel, and Retry while the bootstrap sits in its backoff), it can be cancelled or aborted through its
 * signal, and it fails with a retryable error once SNAPSHOT_WRITE_WAIT_MS passes without a confirmation.
 */
export class SnapshotUnconfirmedError extends TypeError {
  /** True when trying the same change again later can succeed (the workspace may still be confirmed). */
  readonly retryable: boolean
  constructor(message = 'The workspace could not be loaded, so the change was not sent.', retryable = false) {
    super(message)
    this.name = 'SnapshotUnconfirmedError'
    this.retryable = retryable
  }
}

/** The workspace was not confirmed within the bounded wait: nothing was sent, and the change can be tried again. */
export class SnapshotConfirmationTimeoutError extends SnapshotUnconfirmedError {
  constructor() {
    super('The workspace is still being confirmed, so the change was not sent. Try again in a moment.', true)
    this.name = 'SnapshotConfirmationTimeoutError'
  }
}

/** The person cancelled a write that was waiting for the workspace: nothing was sent. */
export class SnapshotWriteCancelledError extends SnapshotUnconfirmedError {
  constructor() {
    super('Cancelled while waiting for the workspace. The change was not sent.', true)
    this.name = 'SnapshotWriteCancelledError'
  }
}

/** How long one write waits for the workspace confirmation before it fails as retryable. */
export const SNAPSHOT_WRITE_WAIT_MS = 20_000

type Held = { workspaceKey: string }
type Waiter = { id: number; workspaceKey: string; method: string; path: string; settle: (error?: Error) => void }

/** What the UI shows about writes that have not been sent yet. */
export type SnapshotWriteWaitState = {
  /** Writes waiting for the confirmation, oldest first. A write leaves the list the moment it is sent or fails. */
  waiting: ReadonlyArray<{ id: number; workspaceKey: string; method: string; path: string }>
  /** The bootstrap is waiting out a backoff and can be tried again now. */
  canRetry: boolean
}

let held: Held | undefined
let nextWaiterId = 0
const waiters = new Map<number, Waiter>()
let retryNow: (() => void) | undefined
let state: SnapshotWriteWaitState = { waiting: [], canRetry: false }
const listeners = new Set<() => void>()

function publish() {
  state = {
    waiting: [...waiters.values()].map(({ id, workspaceKey, method, path }) => ({ id, workspaceKey, method, path })),
    canRetry: Boolean(retryNow && waiters.size),
  }
  for (const listener of listeners) listener()
}

export function holdSnapshotWrites(workspaceKey: string): void {
  if (!workspaceKey || held?.workspaceKey === workspaceKey) return
  rejectSnapshotWrites()
  held = { workspaceKey }
}

/** The held workspace was confirmed by a fresh bootstrap: send its writes. */
export function releaseSnapshotWrites(workspaceKey?: string): void {
  if (!held || workspaceKey && held.workspaceKey !== workspaceKey) return
  const current = held
  held = undefined
  setSnapshotConfirmationRetry(undefined)
  // Settled synchronously: from here on a waiting write counts as sent, and a late cancel or timeout cannot touch it.
  settleWaiters(current.workspaceKey)
}

function settleWaiters(workspaceKey: string, error?: Error) {
  for (const waiter of [...waiters.values()]) if (waiter.workspaceKey === workspaceKey) waiter.settle(error)
}

/** The cached view was dropped without a confirmation: fail its writes. */
export function rejectSnapshotWrites(workspaceKey?: string): void {
  if (!held || workspaceKey && held.workspaceKey !== workspaceKey) return
  const current = held
  held = undefined
  setSnapshotConfirmationRetry(undefined)
  settleWaiters(current.workspaceKey, new SnapshotUnconfirmedError())
}

export function heldSnapshotWorkspace(): string | undefined {
  return held?.workspaceKey
}

/** Cancels every write still waiting for the confirmation (none of them was sent). Writes already sent are untouched. */
export function cancelSnapshotWrites(): void {
  for (const waiter of [...waiters.values()]) waiter.settle(new SnapshotWriteCancelledError())
}

/**
 * The app registers how to try the confirming bootstrap again right away while it waits out a backoff, and
 * clears it (undefined) when no retry is scheduled. The UI offers Retry only while one is registered.
 */
export function setSnapshotConfirmationRetry(retry: (() => void) | undefined): void {
  if (retryNow === retry) return
  retryNow = retry
  publish()
}

/** Tries the confirming bootstrap again now, if it is waiting out a backoff. */
export function retrySnapshotConfirmation(): boolean {
  const retry = retryNow
  if (!retry) return false
  setSnapshotConfirmationRetry(undefined)
  retry()
  return true
}

export function snapshotWriteWaitState(): SnapshotWriteWaitState {
  return state
}

export function subscribeSnapshotWriteWait(listener: () => void): () => void {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

/**
 * The wait for a request, or undefined when it may go out now. The returned promise settles exactly once: it
 * resolves when the workspace is confirmed (the caller then sends once) and rejects with a SnapshotUnconfirmedError
 * when the cached view is dropped, the wait is cancelled or SNAPSHOT_WRITE_WAIT_MS passes, or with the signal's
 * reason when the caller aborts.
 */
export function snapshotWriteGate(method: string | undefined, url: string, workspaceKey: string | null | undefined, signal?: AbortSignal | null): Promise<void> | undefined {
  if (!held) return undefined
  const verb = (method ?? 'GET').toUpperCase()
  if (verb === 'GET' || verb === 'HEAD' || verb === 'OPTIONS') return undefined
  let path = url
  try { path = new URL(url, 'http://local').pathname } catch { /* keep the raw value */ }
  if (path.startsWith('/api/auth/')) return undefined
  if (workspaceKey !== held.workspaceKey) return undefined
  const heldKey = held.workspaceKey
  return new Promise<void>((resolve, reject) => {
    if (signal?.aborted) return reject(signal.reason ?? new DOMException('Aborted', 'AbortError'))
    const id = ++nextWaiterId
    let timer: ReturnType<typeof setTimeout> | undefined
    const onAbort = () => settle(signal?.reason ?? new DOMException('Aborted', 'AbortError'))
    const settle = (error?: Error) => {
      if (!waiters.delete(id)) return
      if (timer) clearTimeout(timer)
      signal?.removeEventListener('abort', onAbort)
      publish()
      if (error) reject(error)
      else resolve()
    }
    // Release and reject settle it directly (synchronously), so it is sent at most once.
    waiters.set(id, { id, workspaceKey: heldKey, method: verb, path, settle })
    timer = setTimeout(() => settle(new SnapshotConfirmationTimeoutError()), SNAPSHOT_WRITE_WAIT_MS)
    signal?.addEventListener('abort', onAbort, { once: true })
    publish()
  })
}
