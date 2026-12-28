import { keepTitleRecovery, titleRecoveryKey } from './issue-title-recovery'
import type { Issue, IssueUpdateInput } from '@/types/flow'
import { ApiError, isConnectivityError, jsonRequest, realtimeClientId, request, sessionWrite } from './api-client'
import { isIssueChoice, unsupportedChoice } from './labels'
import { issueQueueKey } from './issue-mutation-queue'
import { readAuthSession, signedOut } from './api-startup'
import { clearLocalStores, LocalStoreDB, localStoreGeneration, retainedLocalAuthority, retainedLocalStores } from './local-store-db'
import { LOCAL_STORE_HEADER } from './local-store-model'
import { openLocalStoreNotices, localStoreOwnerName, type LocalStoreScope } from './local-store-notice'
import type { OutboxEdit, OutboxOutcome } from './local-store-outbox-model'
import { readLocalIssueManifest } from './local-store-resume'
import { refreshAfterConfirmedWrite } from './confirmed-write'
import { allSaved, allowIssueFallback, registerSessionFlusher } from './session-cache-registry'

const tabs = new Map<string, ReturnType<typeof createLocalOutbox>>()
const receiptWindowMs = 7 * 24 * 60 * 60_000
const forbiddenFields = ['description', 'descriptionData', 'descriptionState', 'contentState', 'expectedDocumentVersion', 'documentUpdateIds']

export type LocalOutboxView = { scope: LocalStoreScope; token: string; edits: OutboxEdit[] }
type EditConfirmation = { issue: Issue } | { rebaseVersion?: number }

export const drainIssueEdits = (scope: LocalStoreScope, ids: Set<string>, signal: AbortSignal) =>
  tabs.get(localStoreOwnerName(scope))?.drain(ids, signal)

export const hasPendingIssueEdit = (scope: LocalStoreScope, ids: Set<string>) => tabs.get(localStoreOwnerName(scope))?.hasPending(ids)
export function queueDurableIssueEdit(scope: LocalStoreScope, issueId: string, input: IssueUpdateInput, mutationId?: string) {
  // A team move can retire the outbox's own grant. Its caller also needs the
  // server's new issue identifier, which the cross-tab receipt doesn't carry.
  if (input.teamId !== undefined || (input.expectedVersion === undefined && !isIssueChoice(input)) || forbiddenFields.some(field => Object.hasOwn(input, field))) return undefined
  const tab = tabs.get(localStoreOwnerName(scope))
  if (!tab) return undefined
  const staged = sessionWrite(() => tab.enqueue(issueId, input, mutationId))()
  tab.staging.set(staged, issueId)
  return staged.then(edit => {
    if (!edit) allowIssueFallback(issueQueueKey(scope.workspaceKey, issueId))
    return edit
  }).finally(() => tab.staging.delete(staged))
}

registerSessionFlusher(async (signal, editorsDone, deadline) => {
  const stores = retainedLocalStores()
  if (!stores.length) return
  // Sign-out can also start on a page without a workspace subscription.
  const viewers = new Set([...tabs.values()].filter(tab => tab.valid()).map(tab => tab.viewerId))
  const viewerId = viewers.size === 1 ? [...viewers][0] : undefined
  let session: ReturnType<typeof readAuthSession> | undefined
  return allSaved(stores.map(async ({ token, ...scope }) => {
    if (signal.aborted || (viewerId && scope.viewerId !== viewerId) ||
        retainedLocalAuthority(scope.viewerId, scope.workspaceId, scope.workspaceKey)?.token !== token) return
    const tab = tabs.get(localStoreOwnerName(scope))
    const outbox = tab?.valid() ? tab : createLocalOutbox(scope)
    const checkViewer = async () => {
      if (viewerId) return viewerId === scope.viewerId
      session ??= readAuthSession({ signal })
      return (await session).user.id === scope.viewerId
    }
    // Only a completed read can rule out edits left by a previous tab.
    const retired = () => !outbox.valid()
    try {
      const work = outbox.finish(signal, checkViewer, outbox === tab ? editorsDone : undefined)
      return await Promise.race([work, deadline.then(retired)])
    } catch { return retired() }
    finally { if (outbox !== tab) outbox.close() }
  }))
}, 'outbox')

export function connectLocalOutbox(scope: LocalStoreScope, changed: () => void, rejected: (error: ApiError, issueId: string) => void, showPending: (view?: LocalOutboxView) => void) {
  const name = localStoreOwnerName(scope)
  const tab = createLocalOutbox(scope, { changed, rejected, showPending })
  tabs.set(name, tab)
  return {
    owner: tab.owner,
    close() {
      if (tabs.get(name) === tab) tabs.delete(name)
      tab.close()
    },
  }
}

function createLocalOutbox(scope: LocalStoreScope, listeners?: {
  changed: () => void
  rejected: (error: ApiError, issueId: string) => void
  showPending: (view?: LocalOutboxView) => void
}) {
  const { viewerId, workspaceId, workspaceKey } = scope
  const session = new AbortController()
  const initial = retainedLocalAuthority(viewerId, workspaceId, workspaceKey)
  let eligible: boolean | undefined
  let owner: AbortController | undefined
  // The writer's requests outlive a handoff to another tab but not sign-out.
  let writes = new AbortController()
  let pending = false
  let running = false
  let finishing = false
  let appended: (() => void) | undefined
  const staging = new Map<Promise<unknown>, string>()
  let waitUntil = 0
  const waits = new Map<string, { issueId: string; acknowledged: Promise<EditConfirmation>; resolve(result: EditConfirmation): void; reject(error: unknown): void }>()
  const acknowledging = new Set<string>()
  const valid = () => !signedOut && !session.signal.aborted && initial?.token === retainedLocalAuthority(viewerId, workspaceId, workspaceKey)?.token && !!initial
  const open = () => valid() ? LocalStoreDB.openRetained(viewerId, workspaceId, workspaceKey, localStoreGeneration(), true) : undefined
  const path = (id: string) => `/api/issue-records/${encodeURIComponent(id)}`
  const headers = () => ({ 'X-Workspace-Key': workspaceKey, [LOCAL_STORE_HEADER]: viewerId })
  const authorized = async (signal: AbortSignal) => {
    if (!valid()) return false
    const manifest = await readLocalIssueManifest(scope, false, signal).catch(async error => {
      if (!signal.aborted && valid() && error instanceof ApiError && error.status === 404) await clearLocalStores('access-revoked', viewerId, workspaceKey)
      throw error
    })
    if (!valid()) return false
    if (manifest.authzEpoch !== initial?.authzEpoch) {
      await clearLocalStores('authority-changed', viewerId, workspaceKey)
      return false
    }
    eligible = manifest.outbox
    return eligible
  }
  let checking: Promise<boolean> | undefined
  const eligibility = () => checking ??= authorized(session.signal).finally(() => { checking = undefined })

  let pendingRead = 0
  let displayed = ''
  async function refreshPending() {
    const stamp = ++pendingRead
    if (!valid()) return
    const db = await open()
    if (!db) return
    const edits = await db.pendingEdits().finally(() => db.close())
    if (!edits || stamp !== pendingRead || !valid()) return
    const key = edits.map(edit => edit.id).join(',')
    if (key === displayed) return
    if (edits.length && !(eligible ?? await eligibility())) return
    if (!valid() || stamp !== pendingRead) return
    displayed = key
    listeners?.showPending(edits.length ? { scope, token: initial!.token, edits } : undefined)
  }
  const readPending = () => { void refreshPending().catch(() => undefined) }
  if (listeners) readPending()

  const confirm = (id: string, result: EditConfirmation) => {
    if (!valid()) return
    const waiting = waits.get(id)
    waits.delete(id)
    waiting?.resolve(result)
  }

  const acknowledge = async (id: string) => {
    const waiting = waits.get(id)
    if (!waiting || acknowledging.has(id)) return
    acknowledging.add(id)
    try {
      const db = await open()
      if (!db || !valid()) {
        db?.close()
        throw new ApiError('Sync authorization changed', 403)
      }
      const outcome = await db.editOutcome(id).finally(() => db.close())
      if (!outcome) return
      if (outcome.ok) {
        // Only the sending tab has the full PATCH response. The disk receipt is enough to finish in the other tab.
        confirm(id, { rebaseVersion: outcome.rebaseVersion })
        refreshAfterConfirmedWrite(eligibility)
        return
      }
      await eligibility()
      const current = outcome.status === 409
        ? await request<Issue>(path(waiting.issueId), { headers: headers(), signal: session.signal }) : undefined
      if (!valid()) throw new ApiError('Sync authorization changed', 403)
      waits.delete(id)
      waiting.reject(new ApiError(outcome.message, outcome.status, outcome.code, current))
    } catch (error) {
      if (valid() && isConnectivityError(error)) return
      if (waits.delete(id)) waiting.reject(error)
    } finally { acknowledging.delete(id) }
  }

  const bus = listeners && openLocalStoreNotices(scope, notice => {
    if (notice.type === 'outbox' || notice.type === 'settled') readPending()
    if (notice.type === 'outbox') wake()
    if (notice.type === 'settled' && typeof notice.id === 'string') void acknowledge(notice.id)
  })

  const send = async (edit: OutboxEdit, sending: AbortSignal) => {
    const init = jsonRequest('PATCH', edit.input)
    let rebaseVersion: number | undefined
    const timeout = new AbortController()
    const timer = setTimeout(() => timeout.abort(), 30_000)
    const issue = await request<Issue>(path(edit.issueId), {
      ...init, signal: AbortSignal.any([session.signal, sending, timeout.signal]),
      onResponse(response) {
        const version = Number(response.headers.get('X-Flow-Local-Rebase-Version'))
        if (edit.input.expectedVersion !== undefined && version === edit.input.expectedVersion + 1) rebaseVersion = version
      },
      headers: { ...init.headers, ...headers(), 'X-Flow-Local-Mutation': edit.id, 'X-Flow-Local-Authz-Epoch': initial!.authzEpoch },
    }).finally(() => clearTimeout(timer))
    return { issue, rebaseVersion }
  }

  const retries = new Map<string, { count: number; after: number; uncertain: boolean }>()
  // signal stops the next send, sending also cancels the outstanding one.
  async function flush(signal: AbortSignal, sending = signal, checkViewer?: () => Promise<boolean>) {
    let db = await open()
    if (!db) return !valid()
    try {
      const edits = await db.pendingEdits()
      signal.throwIfAborted()
      if (!edits) return !valid()
      if (!edits.length || (checkViewer && !await checkViewer())) return
      if (!await authorized(signal)) return !valid()
      let saved = true
      const deferred = new Set<string>()
      for (const { id, issueId } of edits) {
        signal.throwIfAborted()
        const retry = retries.get(id)
        if (deferred.has(issueId) || (retry && Date.now() < retry.after)) { deferred.add(issueId); saved = false; continue }
        if (!db.valid || !valid()) return
        const edit = await db.markEditSent(id)
        if (!edit) continue
        // Losing ownership stops the next send. An outstanding request can
        // still finish and record its receipt while the session is live.
        if (signal.aborted || !valid()) return
        let outcome: OutboxOutcome
        try {
          if (Date.now() - edit.createdAt > receiptWindowMs) throw new ApiError('Could not update issue', 409)
          const { issue, rebaseVersion } = await send(edit, sending)
          if (edit.input.title !== undefined) keepTitleRecovery(titleRecoveryKey(viewerId, workspaceId, edit.issueId))
          confirm(edit.id, { issue })
          outcome = { ok: true, rebaseVersion }
        } catch (error) {
          if (sending.aborted || !valid()) return
          // A replay may have reached a compatible server before this refusal.
          const uncertain = retry?.uncertain ?? Boolean(edit.sent)
          if (!(error instanceof ApiError) || isConnectivityError(error) || error.status === 429 || error.status >= 500) {
            const refused = error instanceof ApiError && (error.status === 429 || error.status === 503 &&
              (error.code === 'access_changed' || error.code === 'authorization_busy'))
            if (isIssueChoice(edit.input)) retries.set(id, { count: retry?.count ?? 0, after: 0, uncertain: uncertain || !refused })
            throw error
          }
          saved = false
          const unsupported = unsupportedChoice(error, edit.input)
          if (unsupported && (retry?.count ?? 0) < 3) {
            retries.set(id, { count: (retry?.count ?? 0) + 1, after: Date.now() + 1500, uncertain })
            deferred.add(issueId)
            continue
          }
          outcome = unsupported && uncertain
            ? { ok: false, status: 503, code: 'write_unconfirmed', message: error.message }
            : { ok: false, status: error.status, code: error.code, message: error.message }
        }
        if (sending.aborted || !valid()) return
        retries.delete(id)
        if (!db.valid) {
          const reopened = await open()
          if (!reopened) return
          db.close()
          db = reopened
          if (sending.aborted || !valid()) return
        }
        if (!outcome.ok && outcome.status === 409 && edit.input.title) keepTitleRecovery(titleRecoveryKey(viewerId, workspaceId, edit.issueId), edit.input.title)
        if (await db.settleEdit(edit, outcome) && listeners) {
          if (outcome.ok || outcome.status === 403 || outcome.status === 404) refreshAfterConfirmedWrite(listeners.changed)
          if (!outcome.ok && !waits.has(edit.id)) {
            listeners.rejected(new ApiError(outcome.message, outcome.status, outcome.code), issueId)
          }
          bus?.post({ type: 'settled', id: edit.id })
          void acknowledge(edit.id)
          readPending()
        }
      }
      if (!checkViewer) await db.clearSettledEdits(Date.now() - 60 * 60_000)
      return saved
    } finally { db.close() }
  }

  function wake() {
    if (!owner || finishing) return
    if (running) { pending = true; return }
    if (Date.now() < waitUntil) return
    running = true
    const { signal } = owner
    void flush(signal, writes.signal).catch(() => { if (!signal.aborted) waitUntil = Date.now() + 1500 }).finally(() => {
      running = false
      if (pending) {
        pending = false
        wake()
      }
    })
  }
  const timer = listeners && setInterval(() => {
    wake()
    readPending()
    for (const id of waits.keys()) void acknowledge(id)
  }, 2000)
  if (listeners) window.addEventListener('online', wake)

  return {
    viewerId,
    valid,
    staging,
    hasPending: (ids: Set<string>) => [...staging.values()].some(id => ids.has(id)) || [...waits.values()].some(edit => ids.has(edit.issueId)),
    async drain(ids: Set<string>, signal: AbortSignal) {
      await Promise.allSettled([...staging].filter(([, id]) => ids.has(id)).map(([work]) => work))
      // Let the active writer finish overlapping edits, including any scheduled retry.
      if (owner) await Promise.allSettled([...waits.values()].filter(edit => ids.has(edit.issueId)).map(edit => edit.acknowledged))
      signal.throwIfAborted()
      const db = await open()
      if (!db) return
      const overlaps = async () => (await db.pendingEdits())?.some(edit => ids.has(edit.issueId))
      try {
        if (await overlaps()) {
          await flush(signal)
          if (!valid() || await overlaps()) throw new ApiError('Could not update issue', 503)
        }
      } finally { db.close() }
    },
    async finish(signal: AbortSignal, checkViewer: () => Promise<boolean>, editorsDone?: Promise<unknown>) {
      // Replace any writer retry that could outlast sign-out. The stored
      // mutation ID stays the same even if the first PATCH reached the server.
      finishing = true
      signal.addEventListener('abort', () => { finishing = false; appended = undefined }, { once: true })
      writes.abort()
      writes = new AbortController()
      if (owner) {
        owner.abort()
        owner = new AbortController()
      }
      // Wait for local appends, never for a receipt from the writer in another tab.
      const staged = await allSaved(staging.keys())
      if (signal.aborted) return
      const sendPending = async (saved: boolean) => await flush(signal, signal, checkViewer) !== false && saved
      let pass = sendPending(staged)
      if (!editorsDone) return pass
      // An editor can stage another title once its earlier save is confirmed.
      // Serialize that pass behind the one already sending this workspace.
      appended = () => {
        pass = pass.then(saved => signal.aborted ? false : sendPending(saved))
        void pass.catch(() => undefined)
      }
      try {
        await Promise.allSettled([editorsDone, pass])
        return await pass
      } finally { appended = undefined }
    },
    async enqueue(issueId: string, input: IssueUpdateInput, mutationId?: string) {
      if (!(eligible ?? await eligibility())) return undefined
      const db = await open()
      // A retired outbox can decline a fresh edit before staging it. The
      // caller then uses the regular version-checked issue update.
      if (!valid()) {
        db?.close()
        return undefined
      }
      if (!db) throw new ApiError('Could not update issue', 503)
      const bytes = JSON.stringify(input).length * 2 + 256
      const edit = { issueId, input, id: mutationId ?? crypto.randomUUID(), editor: realtimeClientId(), createdAt: Date.now(), bytes }
      try {
        if (bytes > 64_000 || !await db.writeWithinBudget(bytes, budget => db.appendEdit(edit, budget))) {
          throw new ApiError('Could not update issue', 503)
        }
      } finally { db.close() }
      if (!valid()) throw new ApiError('Sync authorization changed', 403)
      let resolve!: (result: EditConfirmation) => void, reject!: (error: unknown) => void
      const acknowledged = new Promise<EditConfirmation>((ok, fail) => { resolve = ok; reject = fail })
      waits.set(edit.id, { issueId, acknowledged, resolve, reject })
      readPending()
      bus?.post({ type: 'outbox' })
      appended?.()
      wake()
      return { acknowledged }
    },
    owner(owns: boolean) {
      owner?.abort()
      owner = owns ? new AbortController() : undefined
      if (owner) { waitUntil = 0; wake() }
    },
    close() {
      session.abort()
      owner?.abort()
      owner = undefined
      clearInterval(timer)
      window.removeEventListener('online', wake)
      bus?.close()
      if (displayed) listeners?.showPending(undefined)
      for (const waiting of waits.values()) waiting.reject(new ApiError('Could not update issue', 503))
      waits.clear()
    },
  }
}
