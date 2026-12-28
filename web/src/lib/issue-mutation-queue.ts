import { ApiError, currentWorkspaceKey, deferNewWrite, sessionWrite } from './api-client'
import { isIssueChoice } from './labels'
import { signedOut } from './api-startup'
import { drainSessionWrites, endsSession, issueWriteHolds, registerSessionCacheClearer, registerSessionFlusher } from '@/lib/session-cache-registry'
import type { Issue, IssueUpdateInput } from '@/types/flow'

/*
 * Issue writes are serialised per issue. An issue PATCH that carries
 * `expectedVersion` is a 409 when the stored version moved on, and every write
 * that changes an issue raises its version by exactly one. Without a queue, two
 * quick edits (a status then a priority, a shortcut while a picker's request is
 * in flight, a bulk edit next to a single one) both send the version the screen
 * showed, and the second is refused because of the first.
 *
 * The queue runs one write per issue at a time and remembers the run of
 * versions its own writes produced (`from` -> `to`). A queued write whose
 * expected version falls inside that run was based on a state only our own
 * writes have moved past, so it is sent with the newest version instead. Any
 * other expected version is sent as given: a change from another session still
 * answers 409.
 *
 * A write can also change other issues as a side effect (closing the last
 * sub-issue closes its parent, closing a parent closes its sub-issues). The
 * server lists them with their new versions in the response (`affectedIssues`),
 * and they are recorded the same way, as versions our own write produced, so an
 * edit of the parent made before the realtime update arrives is not a 409.
 */

type Lineage = { from: number; to: number; fields?: Map<string, { from: number; to: number }> }
const editFields = (input: IssueUpdateInput) => Object.entries(input).flatMap(([key, value]) => value == null || key.startsWith('expected') ? [] : [key])
type Conflict = { version: number; error: ApiError<Issue> }
type WaitingUpdate = { path: string; input: IssueUpdateInput; promise: Promise<Issue> }

export const issueQueueKey = (workspace: string, id: string) => JSON.stringify([workspace, id])
const tails = new Map<string, Promise<unknown>>()
const pendingFieldChecks = new Map<string, Promise<unknown>>()
const lineages = new Map<string, Lineage>()
const conflicts = new Map<string, Conflict>()
const waiting = new Map<string, WaitingUpdate>()
// Bumped when the session ends: a write still waiting behind an earlier one is never sent for the next viewer, and a
// write that was already in flight does not record versions into the next viewer's lineages.
let sessionEpoch = 0
// Settles when this epoch's session ends, so a write waiting behind one that never finishes is rejected at once.
let endCurrentSession!: () => void
let currentSessionEnd = new Promise<void>(resolve => { endCurrentSession = resolve })

function sessionEnded() {
  return new ApiError('The session ended before the change was sent', 401)
}

function enqueue<T>(ids: string[], run: () => Promise<T>, byField = false): Promise<T> {
  if (signedOut) return Promise.reject(sessionEnded())
  const previous = ids.flatMap(id => tails.get(id) ?? [])
  const guarded = sessionWrite(run, undefined, true)
  const task = previous.length || issueWriteHolds.size
    ? Promise.race([Promise.all(previous).then(guarded), currentSessionEnd.then(() => Promise.reject(sessionEnded()))])
    : guarded()
  const tail: Promise<unknown> = task.then(() => true, () => false)
  for (const id of ids) tails.set(id, tail)
  if (byField) for (const id of ids) pendingFieldChecks.set(id, tail)
  void tail.then(() => {
    for (const id of ids) {
      if (pendingFieldChecks.get(id) === tail) pendingFieldChecks.delete(id)
      if (tails.get(id) !== tail) continue
      tails.delete(id)
      conflicts.delete(id)
    }
  })
  return task
}

/** The version to send for an edit based on `expected`, after this tab's own earlier writes. */
function versionToSend(id: string, expected: number | undefined, input: IssueUpdateInput) {
  if (expected === undefined) return undefined
  const lineage = lineages.get(id)
  const versions = lineage && editFields(input).map(key => lineage.fields?.get(key) ?? lineage)
  return versions?.length ? Math.max(expected, Math.min(...versions.map(range => expected >= range.from ? range.to : expected))) : expected
}

function versionOf(value: unknown) {
  const version = (value as Partial<Issue> | null | undefined)?.version
  return typeof version === 'number' && Number.isFinite(version) ? version : undefined
}

/** Records the versions of the other issues a successful write of this tab changed. */
function recordAffected(workspace: string, result: unknown) {
  const written = result as Partial<Issue> | null | undefined
  const affected = written?.affectedIssues
  if (!written || !Array.isArray(affected)) return
  // Each was raised by this write, from the version just below.
  for (const issue of affected) if (issue?.id) recordWrite(workspace, issueQueueKey(workspace, issue.id), undefined, issue)
  // Only the queue reads it; the issue the caller gets is the issue.
  delete written.affectedIssues
}

/** Records the version a successful write of this tab produced. */
function recordWrite(workspace: string, id: string, sent: number | undefined, result: unknown, input: IssueUpdateInput = {}, byField = false) {
  if (isIssueChoice(input)) return
  recordAffected(workspace, result)
  const version = versionOf(result)
  if (version === undefined) return
  const lineage = lineages.get(id)
  if (sent !== undefined) {
    // Unchanged (a repeat of stored values keeps the version).
    if (version <= sent) return
    const advance = (prior?: Lineage) => ({ from: prior?.to === sent ? prior.from : sent, to: version })
    if (!byField && !lineage?.fields && version === sent + 1) return void lineages.set(id, advance(lineage))
    const fields = new Map(lineage?.fields)
    for (const key of editFields(input)) fields.set(key, advance(fields.get(key) ?? lineage))
    lineages.set(id, { from: lineage?.from ?? sent, to: lineage?.to ?? sent, fields })
    return
  }
  // A write without a version merges into the stored issue; one that changed
  // it moved the version from `version - 1`.
  if (lineage && version <= lineage.to) return
  if (lineage?.fields) for (const range of lineage.fields.values()) if (range.to === version - 1) range.to = version
  lineages.set(id, { ...lineage, from: lineage?.to === version - 1 ? lineage.from : version - 1, to: version })
}

function recordFailure(id: string, error: unknown) {
  if (!(error instanceof ApiError) || error.status !== 409) return
  lineages.delete(id)
  const version = versionOf(error.current)
  if (version !== undefined) conflicts.set(id, { version, error: error as ApiError<Issue> })
}

/** Runs one write to an issue after the writes queued before it. */
export function queueIssueWrite<T>(issueId: string, write: () => Promise<T>, workspace = currentWorkspaceKey()): Promise<T> {
  const id = issueQueueKey(workspace, issueId)
  const deferred = deferNewWrite(() => queueIssueWrite(issueId, write, workspace), id)
  if (deferred) return deferred
  waiting.delete(id)
  const epoch = sessionEpoch
  return enqueue([id], () => write().then(
    result => { if (epoch === sessionEpoch) recordWrite(workspace, id, undefined, result); return result },
    error => { if (epoch === sessionEpoch) recordFailure(id, error); throw error },
  ))
}

/** A field write that can merge with the next one queued behind it. */
function mergeable(input: IssueUpdateInput) {
  return !isIssueChoice(input) && input.documentUpdateIds === undefined && input.expectedDocumentVersion === undefined
}

/**
 * Queues a PATCH of one issue. Consecutive field edits that are still waiting
 * for an earlier write can merge. After a batch or assignment, different fields can need different versions.
 */
export function queueIssueUpdate(issueId: string, path: string, input: IssueUpdateInput, send: (input: IssueUpdateInput) => Promise<Issue>, workspace = currentWorkspaceKey()): Promise<Issue> {
  const id = issueQueueKey(workspace, issueId)
  const deferred = deferNewWrite(() => queueIssueUpdate(issueId, path, input, send, workspace), id)
  if (deferred) return deferred
  const pending = waiting.get(id)
  // An assignment can confirm the existing assignee at a newer version.
  // Only the submitted fields were checked against our displayed version.
  const byField = input.expectedVersion !== undefined && (input.assigneeId !== undefined || input.delegateId !== undefined)
  const fieldVersions = byField || pendingFieldChecks.has(id) || lineages.get(id)?.fields
  if (pending && pending.path === path && mergeable(pending.input) && mergeable(input) && pending.input.expectedVersion === input.expectedVersion &&
    (!fieldVersions || editFields(pending.input).sort().join() === editFields(input).sort().join())) {
    Object.assign(pending.input, input)
    return pending.promise
  }
  waiting.delete(id)
  // Only an edit that has to wait can take later edits in.
  const mustWait = tails.has(id)
  const body: IssueUpdateInput = { ...input }
  const promise = enqueue([id], () => {
    if (waiting.get(id)?.input === body) waiting.delete(id)
    const conflict = conflicts.get(id)
    // Queued behind a write that met another session's change: this edit was
    // based on the same outdated issue, so it shares that conflict.
    if (conflict && body.expectedVersion !== undefined && body.expectedVersion < conflict.version) return Promise.reject(conflict.error)
    const expectedVersion = versionToSend(id, body.expectedVersion, body)
    const epoch = sessionEpoch
    return send(expectedVersion === undefined ? body : { ...body, expectedVersion }).then(
      result => { if (epoch === sessionEpoch) recordWrite(workspace, id, expectedVersion, result, body, byField); return result },
      error => { if (epoch === sessionEpoch) recordFailure(id, error); throw error },
    )
  }, byField)
  if (mustWait) {
    waiting.set(id, { path, input: body, promise })
    void promise.catch(() => { if (waiting.get(id)?.promise === promise) waiting.delete(id) })
  }
  return promise
}

/** Queues a write of several issues (a batch update) behind each issue's earlier writes. */
export function queueIssuesWrite(ids: string[], input: IssueUpdateInput, write: (expectedVersions?: Record<string, number>) => Promise<Issue[]>, workspace = currentWorkspaceKey(), versions?: Record<string, number>): Promise<Issue[]> {
  const deferred = deferNewWrite(() => queueIssuesWrite(ids, input, write, workspace, versions))
  if (deferred) return deferred
  const unique = [...new Set(ids)].map(id => issueQueueKey(workspace, id))
  for (const id of unique) waiting.delete(id)
  const epoch = sessionEpoch
  return enqueue(unique, () => {
    const sent = versions && ids.every(id => Number.isSafeInteger(versions[id]) && versions[id] > 0)
      ? Object.fromEntries(ids.map(id => [id, versionToSend(issueQueueKey(workspace, id), versions[id], input)!])) : undefined
    return write(sent).then(
      issues => { if (epoch === sessionEpoch) for (const issue of issues ?? []) if (issue?.id) recordWrite(workspace, issueQueueKey(workspace, issue.id), sent?.[issue.id], issue, input, true); return issues },
      error => { if (epoch === sessionEpoch && error instanceof ApiError) for (const id of error.staleIds ?? []) recordFailure(issueQueueKey(workspace, id), error); throw error },
    )
  }, true)
}

/** Clears the queue state (tests). */
export function resetIssueMutationQueue() {
  tails.clear()
  pendingFieldChecks.clear()
  lineages.clear()
  conflicts.clear()
  waiting.clear()
}

registerSessionCacheClearer((_viewerId, workspaceKey) => {
  if (!endsSession(workspaceKey)) return
  sessionEpoch++
  issueWriteHolds.clear()
  endCurrentSession()
  currentSessionEnd = new Promise<void>(resolve => { endCurrentSession = resolve })
  resetIssueMutationQueue()
})

registerSessionFlusher(signal => {
  // Later edits wait separately from updates already admitted for sign-out.
  waiting.clear()
  return drainSessionWrites(signal, tails)
}, 'issues')
