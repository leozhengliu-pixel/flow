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

export async function continueSessionWrite<T>(session: AbortSignal, write: () => Promise<T>) {
  while (!session.aborted && issueWriteHolds.size) await Promise.all(issueWriteHolds)
  if (!session.aborted) return write()
}

// Wait for every save, including siblings of one that failed. Editors may
// report failure by resolving false instead of rejecting.
export async function allSaved(saves: Iterable<Promise<unknown>>): Promise<boolean> {
  const results = await Promise.allSettled(saves)
  return results.every(result => result.status === 'fulfilled' && result.value !== false)
}

export async function drainSessionWrites(signal: AbortSignal, pending: ReadonlyMap<string, Promise<unknown>>) {
  let saved = true
  while (!signal.aborted && pending.size) saved = await allSaved(pending.values()) && saved
  return saved
}

/** Unsaved work (draft saves, queued writes) registers a flusher that resolves once it has been sent. */
export type SessionFlusher = (signal: AbortSignal, editorsDone: Promise<unknown>, deadline: Promise<false>) => Promise<unknown>

const flushers = new Set<SessionFlusher>()
const outboxes = new Set<SessionFlusher>()
const issueQueues = new Set<SessionFlusher>()
const editors = new Map<() => Promise<unknown>, { discard: () => void; retained?: () => boolean; dirty?: () => boolean; needsViewerCheck?: () => boolean }>()

export function registerSessionFlusher(flush: SessionFlusher, phase?: 'outbox' | 'issues'): void {
  const group = phase === 'outbox' ? outboxes : phase === 'issues' ? issueQueues : flushers
  group.add(flush)
}

export function registerSessionEditor(flush: () => Promise<unknown>, discard: () => void, retained?: () => boolean, dirty?: () => boolean, needsViewerCheck?: () => boolean) {
  editors.set(flush, { discard, retained, dirty, needsViewerCheck })
  return () => { editors.delete(flush) }
}

export const needsViewerCheck = () => [...editors.values()].some(editor => editor.needsViewerCheck?.())
export const hasRetainedEdits = () => [...editors.values()].some(editor => editor.retained?.())

registerSessionCacheClearer((_viewerId, workspaceKey) => {
  if (!endsSession(workspaceKey)) return
  closing?.release()
  for (const { discard } of editors.values()) discard()
})

export const SESSION_FLUSH_BOUND_MS = 1500

/**
 * Send pending changes as the current viewer. Only a confirmed logout clears unsaved work.
 */
export async function flushBeforeSessionEnd(boundMs = SESSION_FLUSH_BOUND_MS, onFlushed?: () => void): Promise<boolean> {
  let timer: ReturnType<typeof setTimeout> | undefined
  const controller = new AbortController()
  if (onFlushed) controller.signal.addEventListener('abort', onFlushed, { once: true })
  const deadline = new Promise<false>(resolve => { timer = setTimeout(() => { controller.abort(); resolve(false) }, boundMs) })
  // Start editors first. Some await an outbox receipt, so sending must
  // proceed while the editors finish staging their last changes.
  const editorsDone = Promise.race([allSaved([...editors.keys()].map(async flush => flush())), deadline])
  const run = (group: Set<SessionFlusher>) => {
    const work = allSaved([...group].map(async flush => flush(controller.signal, editorsDone, deadline)))
    // Outboxes also read idle stores. Only they know which reads represent unsaved edits.
    return group === outboxes ? work : Promise.race([work, deadline])
  }
  const staged = allSaved([editorsDone, run(outboxes)])
  const issues = run(issueQueues)
  // An outbox that declined an edit can have handed it to the ordinary queue.
  const fallback = staged.then(() => controller.signal.aborted ? undefined : run(issueQueues))
  const saved = await allSaved([run(flushers), issues, staged, fallback])
  if (timer !== undefined) clearTimeout(timer)
  controller.abort()
  return saved && ![...editors.values()].some(editor => editor.dirty?.())
}

// Editors start their final saves synchronously. Hold new submissions from
// then on, and pause even admitted retries once the saving window closes.
let closing: { released: Promise<void>; release: () => void; waiting: boolean; fallback: Map<string, number> } | undefined

export function allowIssueFallback(id: string) {
  if (closing) closing.fallback.set(id, (closing.fallback.get(id) ?? 0) + 1)
}

export function newWriteHold(issueId?: string) {
  if (!closing) return
  if (issueId) {
    const remaining = closing.fallback.get(issueId) ?? 0
    if (remaining) {
      closing.fallback.set(issueId, remaining - 1)
      return
    }
  }
  closing.waiting = true
  return closing.released
}

export function beginSessionFlush() {
  let resume!: () => void
  const released = new Promise<void>(resolve => { resume = resolve })
  const hold = { released, release, waiting: false, fallback: new Map<string, number>() }
  function release() {
    if (closing !== hold) return
    closing = undefined
    issueWriteHolds.delete(released)
    resume()
  }
  const saving = flushBeforeSessionEnd(undefined, () => {
    if (closing === hold) issueWriteHolds.add(released)
  })
  closing = hold
  return { saved: saving.then(saved => saved && !hold.waiting), release }
}
