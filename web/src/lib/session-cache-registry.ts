/**
 * In-memory caches that hold one viewer's data (paged issue lists, ...) register a clearer here.
 * `clearNavigationCache` runs them on logout, account switch and workspace access loss, so a cache
 * never has to import (or be imported by) the navigation cache itself.
 */
export type SessionCacheClearer = (viewerId?: string, workspaceKey?: string) => void

/**
 * True when the whole session ends (logout, account switch): no workspace is named. A workspace-scoped clear
 * (access loss, sync reset) keeps the same viewer's in-flight work, so state with unsaved work only drops on this.
 */
export function endsSession(workspaceKey?: string): boolean {
  return workspaceKey === undefined
}

const clearers = new Set<SessionCacheClearer>()

export function registerSessionCacheClearer(clear: SessionCacheClearer): void {
  clearers.add(clear)
}

export function clearSessionCaches(viewerId?: string, workspaceKey?: string): void {
  for (const clear of clearers) clear(viewerId, workspaceKey)
}

// Pause issue writes while a logout or a viewer check is pending.
export const issueWriteHolds = new Set<Promise<void>>()

export function holdIssueWrites() {
  let release!: () => void
  const hold = new Promise<void>(resolve => { release = resolve })
  issueWriteHolds.add(hold)
  return () => {
    issueWriteHolds.delete(hold)
    release()
  }
}

/** Unsaved work (draft saves, queued writes) registers a flusher that resolves once it has been sent. */
export type SessionFlusher = (signal: AbortSignal, editorsDone: Promise<unknown>) => Promise<unknown>

const flushers = new Set<SessionFlusher>()
const outboxes = new Set<SessionFlusher>()
const issueQueues = new Set<SessionFlusher>()
const editors = new Map<() => Promise<unknown>, () => void>()

export function registerSessionFlusher(flush: SessionFlusher, phase?: 'outbox' | 'issues'): void {
  const group = phase === 'outbox' ? outboxes : phase === 'issues' ? issueQueues : flushers
  group.add(flush)
}

export function registerSessionEditor(flush: () => Promise<unknown>, discard: () => void) {
  editors.set(flush, discard)
  return () => { editors.delete(flush) }
}

registerSessionCacheClearer((_viewerId, workspaceKey) => {
  if (endsSession(workspaceKey)) for (const discard of editors.values()) discard()
})

export const SESSION_FLUSH_BOUND_MS = 1500

/**
 * Sends what is still pending while the session cookie is valid, waiting at most `boundMs`. Whatever is left after the
 * bound is dropped by the session clearers, never sent as the next viewer. Call before the logout request.
 */
export async function flushBeforeSessionEnd(boundMs = SESSION_FLUSH_BOUND_MS, onFlushed?: () => void, peer = false): Promise<void> {
  let timer: ReturnType<typeof setTimeout> | undefined
  const controller = new AbortController()
  if (onFlushed) controller.signal.addEventListener('abort', onFlushed, { once: true })
  const deadline = new Promise<void>(resolve => { timer = setTimeout(resolve, boundMs) })
  // Start editors first. Some await an outbox receipt, so sending must
  // proceed while the editors finish staging their last changes.
  const editorsDone = Promise.allSettled([...editors.keys()].map(async flush => flush()))
  const run = (group: Set<SessionFlusher>) => Promise.allSettled([...group].map(async flush => flush(controller.signal, editorsDone)))
  const staged = Promise.all([editorsDone, peer ? undefined : run(outboxes)])
  const issues = run(issueQueues)
  // An outbox that declined an edit can have handed it to the ordinary queue.
  const fallback = staged.then(() => controller.signal.aborted ? undefined : run(issueQueues))
  const work = Promise.all([run(flushers), issues, fallback])
  await Promise.race([work, deadline])
  if (timer !== undefined) clearTimeout(timer)
  controller.abort()
}
