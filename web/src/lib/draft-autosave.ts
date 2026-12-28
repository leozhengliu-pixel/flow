import { ClientStorage } from './client-storage'
import { localViewer } from './local-store-db'
import type { Draft } from '@/types/flow'
import { createDraft, deleteDraft, updateDraft } from '@/lib/api'
import { ApiError, currentWorkspaceKey, currentWriteSession, sessionWrite } from '@/lib/api-client'
import { allSaved, registerSessionEditor } from '@/lib/session-cache-registry'
import { composerDraft, composerDraftKey, draftCleanup, readLocalComposerDrafts, writeComposerDraft, type ComposerDraftType, type StoredComposerDraft } from '@/lib/composer-drafts'

/**
 * Autosave for a composer's server draft: one owner per editing context (workspace, draft type, parent resource,
 * composer role), shared by every mount of that composer.
 *
 * - Saves are debounced and serial: at most one request is in flight per context, and edits made meanwhile replace the
 *   content waiting to go, so the latest content is what ends up on the server and a second create can never start while
 *   the first one is pending.
 * - A failed update whose outcome is unknown (network error, timeout, 408/425/429, 5xx, a 404 that is not the API's own)
 *   is retried on the same draft. Only the API's "resource not found" answer for the draft makes it create a new one, and only
 *   while the context is still being edited.
 * - Every create carries a key generated for this draft, so a create that is retried after a lost response gets the
 *   draft the server already made back instead of a copy.
 * - Sending (detach + discard) waits for the draft's in-flight request before deleting it, so a draft never outlives the
 *   comment it became, and a deleted draft is never shown or reused again.
 */

export const DRAFT_AUTOSAVE_DELAY = 350
const RETRY_FIRST_MS = 1_000
const RETRY_LAST_MS = 30_000
const RETRY_ATTEMPTS = 8
const DELETE_ATTEMPTS = 4

export interface DraftSaveInput {
  type: string
  resourceId: string
  title?: string
  body: string
  metadata?: Record<string, unknown>
}

export interface DraftSeed {
  id?: string
  clientKey?: string
  input?: DraftSaveInput
}

export interface DraftAutosaveHooks {
  /** A save of the context's current draft finished. */
  saved?: (draft: Draft, input: DraftSaveInput) => void
  /** The context no longer has a draft (it was sent, discarded or emptied). */
  cleared?: () => void
  clearDeviceCopy?: () => void
  prepareClear?: (id?: string, revision?: string) => () => void
  prepareSent?: (id?: string, confirmed?: string) => (body: string) => void
}

/** A draft generation taken off the composer (it is being sent): delete it once sent, or give it back if the send failed. */
export interface DetachedDraft {
  trackPost<T>(sentBody: string, post: Promise<T>): Promise<T>
  discard: (sentBody?: string) => Promise<boolean>
  /** Makes the draft the context's draft again; false when the context already has another one. */
  restore: () => boolean
}

interface Generation {
  sent?: (body: string) => void
  id?: string
  clientKey: string
  wanted?: { input: DraftSaveInput; fingerprint: string; admitted?: boolean }
  /** The content the server is known to hold. */
  confirmed?: string
  /** Last confirmed revision for local cleanup, even while an update awaits retry. */
  lastConfirmed?: string
  serverRevision?: string
  mirrorRevision?: string
  savedWithoutRevision?: boolean
  /** Content the server refused for good, or gave up retrying; waits for different content. */
  parked?: string
  parkedForRetry?: boolean
  /** The input of a create whose outcome is unknown: the server may hold it under clientKey. */
  uncertainCreate?: DraftSaveInput & { creationKey: string }
  inflight?: Promise<void>
  retryTimer?: ReturnType<typeof setTimeout>
  retries: number
  open: boolean
}

type Failure = 'missing' | 'retry' | 'final'

function failureOf(error: unknown): Failure {
  if (error instanceof ApiError) {
    // The API answers a draft the user does not have with its own JSON "resource not found"; any other 404 (a proxy, a route
    // being deployed) says nothing about the draft.
    if (error.status === 404) {
      const missing = error.code === 'resource not found' || (error.code === 'NOT_FOUND' && error.message === 'resource not found')
      return missing ? 'missing' : 'retry'
    }
    if (error.status === 0 || error.status === 408 || error.status === 425 || error.status === 429 || error.status >= 500) return 'retry'
    return 'final'
  }
  // A network error, timeout or abort: the request may or may not have been applied.
  return 'retry'
}

function newClientKey() {
  const random = typeof crypto !== 'undefined' && 'randomUUID' in crypto ? crypto.randomUUID() : `${Date.now().toString(36)}${Math.random().toString(36).slice(2)}`
  return `draft-key:${random}`
}

function stable(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(stable)
  if (!value || typeof value !== 'object') return value
  return Object.fromEntries(Object.keys(value).sort().filter(key => (value as Record<string, unknown>)[key] !== undefined).map(key => [key, stable((value as Record<string, unknown>)[key])]))
}

/** What a save would put on the server, independent of object identity and key order. */
export function draftFingerprint(input: DraftSaveInput) {
  return JSON.stringify(stable({ type: input.type, resourceId: input.resourceId, title: input.title ?? '', body: input.body, metadata: input.metadata ?? {} }))
}

export function isDraftOlder(current?: string, updatedAt?: string) {
  if (!current || !updatedAt) return false
  const delta = Date.parse(updatedAt) - Date.parse(current)
  const fraction = (time: string) => (time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0')
  return delta === 0 ? fraction(updatedAt) > fraction(current) : delta > 0
}

function pristine(generation: Generation) {
  return !generation.id && !generation.wanted && !generation.inflight && !generation.uncertainCreate
}

function freshGeneration(): Generation {
  return { clientKey: newClientKey(), retries: 0, open: true }
}

const later = (ms: number) => new Promise<void>(resolve => setTimeout(resolve, ms))

async function retryCleanup<T>(write: () => Promise<T>) {
  for (let attempt = 1; ; attempt++) {
    try { return await write() } catch (error) {
      if (failureOf(error) !== 'retry' || attempt >= DELETE_ATTEMPTS) throw error
      await later(Math.min(RETRY_LAST_MS, RETRY_FIRST_MS * 2 ** (attempt - 1)))
    }
  }
}

export class DraftAutosave {
  private readonly session = currentWriteSession()
  private readonly workspace: string
  constructor(workspace = currentWorkspaceKey()) { this.workspace = workspace }
  hooks: DraftAutosaveHooks = {}
  private generation = freshGeneration()
  private readonly posting = new Set<Generation>()
  readonly restored = new Set<(input: DraftSaveInput) => void>()
  get hasPendingPost() { return this.posting.size > 0 }
  postingDraft(id: string, key?: string) { return this.hasPendingPost && [...this.posting].some(item => item.id === id || item.clientKey === key) }
  private debounce?: ReturnType<typeof setTimeout>
  /** Debounced: content to save, or null to discard the draft. */
  private pending?: DraftSaveInput | null

  /** The content this context is saving or holds: what a composer mounting for it should show. */
  get latest(): DraftSaveInput | undefined {
    if (this.pending === null) return undefined
    return this.pending ?? this.generation.wanted?.input
  }

  get draftId() { return this.generation.id }
  get pristine() { return pristine(this.generation) && this.pending === undefined }

  get idle() { return !this.dirty && !this.generation.inflight && !this.generation.uncertainCreate }
  /** A clean mirror can adopt its first server revision on open. */
  seed(seed?: DraftSeed, serverRevision?: string, mirrorRevision?: string) {
    if (seed?.id && seed.id === this.draftId && this.idle && serverRevision) {
      const previous = this.generation.serverRevision
      if (previous ? isDraftOlder(previous, serverRevision) : !this.generation.savedWithoutRevision) this.abandon()
    }
    const generation = this.generation
    if (!seed?.id || discardedDraftIds.has(seed.id) || !this.pristine) return
    generation.id = seed.id
    generation.serverRevision = serverRevision
    generation.mirrorRevision = mirrorRevision
    if (seed.clientKey) generation.clientKey = seed.clientKey
    if (seed.input) {
      const fingerprint = draftFingerprint(seed.input)
      generation.confirmed = fingerprint
      generation.lastConfirmed = fingerprint
      generation.wanted = { input: seed.input, fingerprint }
    }
  }

  /** Saves `input` (or, with null, discards the draft) after the autosave delay, unless it is what the server already has. */
  schedule(input: DraftSaveInput | null) {
    this.clearDebounce()
    const generation = this.generation
    if (input ? draftFingerprint(input) === (generation.wanted?.fingerprint ?? generation.confirmed) : pristine(generation)) {
      if (!input) this.hooks.clearDeviceCopy?.()
      this.pending = undefined
      return
    }
    this.pending = input
    this.debounce = setTimeout(() => this.flush(), DRAFT_AUTOSAVE_DELAY)
  }

  private keepalive = false
  flushOnLeave() {
    if (this.pending === undefined || (this.pending !== null && (this.generation.inflight || this.generation.retryTimer !== undefined))) return
    this.keepalive = true
    try { this.flush() } finally { this.keepalive = false }
  }

  /** Sends what is waiting for the autosave delay now (a composer unmounting). */
  flush() {
    this.clearDebounce()
    // Keep newer input pending until the edit admitted by settle has finished.
    if (this.generation.wanted?.admitted) return
    const pending = this.pending
    this.pending = undefined
    if (pending === null) void this.detach('clear').discard()
    else if (pending) this.save(pending)
  }

  /** Drops what is waiting for the autosave delay. */
  cancelPending() {
    this.clearDebounce()
    this.pending = undefined
  }

  /** Takes the current draft off the context (it is being sent); later edits start a new draft. */
  detach(reason?: 'clear'): DetachedDraft {
    const pending = this.pending
    this.cancelPending()
    const generation = this.generation
    // If the post fails, restore() also saves text that was still waiting for the autosave delay.
    if (pending) generation.wanted = { input: pending, fingerprint: draftFingerprint(pending) }
    generation.sent = this.hooks.prepareSent?.(generation.id, generation.lastConfirmed)
    this.close(generation)
    this.generation = freshGeneration()
    return {
      trackPost: (sentBody, post) => {
        this.posting.add(generation)
        const cleanup = post.then(sessionWrite(() => this.discardGeneration(generation, sentBody), this.session)).catch(() => false)
        const done = () => { this.posting.delete(generation); unregister() }
        const unregister = registerSessionEditor(() => cleanup, done)
        void cleanup.finally(done)
        return post
      },
      discard: sentBody => {
        const cleanup = this.discardGeneration(generation, sentBody, reason === 'clear')
        return cleanup.finally(registerSessionEditor(() => cleanup, () => {}))
      },
      restore: () => {
        if (this.generation === generation) return true
        const wanted = generation.wanted
        if (!this.pristine && !this.session.aborted && wanted?.input.metadata?.resourceType === 'project' && wanted.fingerprint !== generation.confirmed) {
          // Keep the refused edit in Drafts without replacing the new editor's mirror.
          const recovery = new DraftAutosave(this.workspace)
          const key = recovery.generation.clientKey
          autosaves.set(key, recovery)
          recovery.hooks.saved = () => { autosaves.delete(key) }
          recovery.save(wanted.input)
        }
        if (!this.pristine) return false
        generation.open = true
        generation.retries = 0
        this.generation = generation
        this.pump(generation)
        if (!this.session.aborted && generation.wanted) for (const show of this.restored) show(generation.wanted.input)
        return true
      },
    }
  }

  /**
   * The session ended: nothing waiting for the autosave delay or a retry is sent any more. The server drafts already
   * saved stay on the server (and in the local copy) for their owner; a request already in flight was sent as them.
   */
  abandon() {
    this.cancelPending()
    this.close(this.generation)
    this.generation = freshGeneration()
  }

  /** Sends what is waiting for the autosave delay and resolves once no request of this context is in flight or due. */
  async settle() {
    // Sign-out has already collected the editors it will wait for, so join this discard here.
    if (this.pending === null && !this.generation.wanted?.admitted) {
      return await this.detach('clear').discard() && !this.dirty
    }
    this.flush()
    // Only the edit queued at sign-out may follow an in-flight save through the hold.
    const wanted = this.generation.wanted
    if (wanted) wanted.admitted = true
    clearTimeout(this.generation.retryTimer)
    this.generation.retryTimer = undefined
    if (this.generation.parkedForRetry) this.generation.parked = undefined
    this.pump(this.generation)
    for (let generation = this.generation; generation.inflight; generation = this.generation) await generation.inflight
    if (wanted) wanted.admitted = false
    if (this.pending !== undefined && this.debounce === undefined) this.flush()
    return !this.dirty
  }

  get needsViewerCheck() { return Boolean(this.generation.uncertainCreate) && this.dirty }

  get dirty() {
    return this.pending !== undefined || this.generation.wanted?.fingerprint !== this.generation.confirmed
  }

  /** Deletes the context's draft, after whatever request it has in flight. */
  discard() {
    return this.detach().discard()
  }

  /** The draft was deleted elsewhere (the drafts page): the context starts over instead of showing or saving it again. */
  forget(id: string) {
    const generation = this.generation
    if (generation.id !== id) return
    this.cancelPending()
    this.close(generation)
    this.generation = freshGeneration()
  }

  private clearDebounce() {
    if (this.debounce !== undefined) clearTimeout(this.debounce)
    this.debounce = undefined
  }

  private close(generation: Generation) {
    generation.open = false
    if (generation.retryTimer !== undefined) clearTimeout(generation.retryTimer)
    generation.retryTimer = undefined
  }

  private save(input: DraftSaveInput) {
    const generation = this.generation
    generation.wanted = { input, fingerprint: draftFingerprint(input) }
    this.pump(generation)
  }

  private pump(generation: Generation) {
    if (this.session.aborted || !generation.open || generation.inflight || generation.retryTimer !== undefined || !generation.wanted) return
    const { input, fingerprint } = generation.wanted
    if (fingerprint === generation.confirmed || fingerprint === generation.parked) return
    generation.inflight = this.send(generation, input, fingerprint).finally(() => {
      generation.inflight = undefined
      this.pump(generation)
    })
  }

  private async send(generation: Generation, input: DraftSaveInput, fingerprint: string) {
    const retry = generation.uncertainCreate
    const create = !generation.id && (retry && draftFingerprint(retry) === fingerprint ? retry : { ...input, creationKey: crypto.randomUUID() })
    try {
      const body = { ...(create || input), clientKey: generation.clientKey }
      const options: [string, boolean?] = this.keepalive ? [this.workspace, true] : [this.workspace]
      const write = sessionWrite(() => generation.id ? updateDraft(generation.id, body, ...options) : createDraft(body, ...options),
        this.session, generation.wanted?.admitted)
      const saved = await write()
      generation.id = saved.id
      generation.serverRevision = saved.updatedAt ?? ''
      generation.savedWithoutRevision = !saved.updatedAt
      generation.confirmed = fingerprint
      generation.lastConfirmed = fingerprint
      generation.parked = undefined
      generation.uncertainCreate = undefined
      generation.retries = 0
      if (generation.open && generation === this.generation) this.hooks.saved?.(saved, input)
    } catch (error) {
      const failure = failureOf(error)
      if (failure !== 'retry' || generation.retries >= RETRY_ATTEMPTS) generation.parkedForRetry = failure === 'retry'
      if (failure === 'missing' && !create) {
        // The server has no such draft (deleted elsewhere): the next pump creates one, if the context is still edited.
        generation.id = undefined
        generation.confirmed = undefined
        generation.lastConfirmed = undefined
        return
      }
      if (failure === 'retry') {
        if (create) generation.uncertainCreate = create
        // The update may have arrived, so the server's text is unknown until one is confirmed.
        else generation.confirmed = undefined
        this.retryLater(generation, fingerprint)
        return
      }
      generation.parked = fingerprint
    }
  }

  private retryLater(generation: Generation, fingerprint: string) {
    if (!generation.open) return
    if (generation.retries >= RETRY_ATTEMPTS) {
      generation.parked = fingerprint
      generation.retries = 0
      return
    }
    const delay = Math.min(RETRY_LAST_MS, RETRY_FIRST_MS * 2 ** generation.retries)
    generation.retries++
    generation.retryTimer = setTimeout(() => {
      generation.retryTimer = undefined
      this.pump(generation)
    }, delay)
  }

  private async discardGeneration(generation: Generation, sentBody?: string, clearing = false) {
    const keepalive = this.keepalive
    if (clearing) generation.serverRevision ??= generation.mirrorRevision
    const clear = sentBody === undefined ? this.hooks.prepareClear?.(generation.id, clearing ? generation.serverRevision : undefined) ?? this.hooks.cleared : undefined
    if (sentBody !== undefined && !this.session.aborted) generation.sent?.(sentBody)
    this.close(generation)
    if (generation.id) discardedDraftIds.add(generation.id)
    const recover = sessionWrite(() => createDraft({ ...generation.uncertainCreate, clientKey: generation.clientKey }, this.workspace), this.session)
    const remove = sessionWrite(() => deleteDraft(id!, this.workspace, ...options), this.session)
    while (generation.inflight) await generation.inflight
    if (this.session.aborted) return false
    if (!generation.id && generation.uncertainCreate) {
      // A create whose answer was lost may have made the draft: ask again with the same key, then delete what it names.
      try { const saved = await retryCleanup(recover); generation.id = saved.id; generation.serverRevision = saved.updatedAt ?? '' } catch { return false }
      generation.uncertainCreate = undefined
    }
    const id = generation.id
    const sentRevision = sentBody !== undefined && generation.wanted?.input.metadata?.resourceType === 'project' ? generation.serverRevision ?? generation.mirrorRevision : undefined
    const options: [string?, boolean?] = keepalive ? [generation.serverRevision, true] : clearing ? [generation.serverRevision] : sentRevision ? [sentRevision] : []
    generation.id = undefined
    generation.wanted = undefined
    if (id) {
      discardedDraftIds.add(id)
      const sentKey = JSON.stringify(['sent-draft', localViewer, this.workspace, id])
      if (sentBody !== undefined) ClientStorage.setEphemeralSession(sentKey, true)
      // The page may close before the delete reply. Keep any newer local revision.
      if (keepalive && generation.serverRevision) clear?.()
      try { await retryCleanup(remove) } catch (error) {
        const conflict = !this.session.aborted && error instanceof ApiError && error.status === 409
        if (conflict && (clearing || sentRevision)) discardedDraftIds.delete(id)
        if (conflict && sentRevision) ClientStorage.removeEphemeralSession(sentKey)
        if (failureOf(error) !== 'missing') return false
      }
    }
    if (this.session.aborted) return false
    if (this.pristine || (clearing && this.hooks.prepareClear)) clear?.()
    return true
  }
}

const autosaves = new Map<string, DraftAutosave>()
const discardedDraftIds = new Set<string>()

if (typeof window !== 'undefined') {
  const flush = () => { for (const draft of autosaves.values()) draft.flushOnLeave() }
  window.addEventListener('pagehide', flush)
  document.addEventListener('visibilitychange', () => { if (document.visibilityState === 'hidden') flush() })
}

/** The autosave for an editing context, created on first use and shared by every mount of its composer. */
export function draftAutosaveFor(key: string, seed?: DraftSeed) {
  let autosave = autosaves.get(key)
  if (!autosave) autosaves.set(key, autosave = new DraftAutosave())
  autosave.seed(seed)
  return autosave
}

export function linkedDraft(drafts: Draft[], resourceId: string, workspaceId: string | undefined, ...types: ComposerDraftType[]) {
  const id = new URLSearchParams(window.location.search).get('draftId')
  if (!id || wasDiscardedDraft(id)) return
  const matches = (draft: Draft) => draft.resourceId === resourceId && types.some(type => draft.type === type) && (serverDraftId(draft) ?? draft.id) === id
  const draft = drafts.find(matches) ?? (localViewer && workspaceId ? readLocalComposerDrafts(localViewer, workspaceId).find(matches) : undefined)
  return draft && { ...draft, linkedId: id }
}
/**
 * The autosave of a comment/update composer's draft, mirrored to the local copy, adopting the saved draft (from the drafts
 * list or the local copy) when the context has none yet.
 */
export function composerDraftAutosave(type: ComposerDraftType, resourceType: string, resourceId: string, workspaceId: string | undefined, persisted?: { id?: string; linkedId?: string; local?: boolean; updatedAt?: string; clientKey?: string; title?: string; body: string; metadata?: Record<string, unknown> }, mode: 'open' | 'select' | 'refresh' = 'open') {
  const id = serverDraftId(persisted)
  const userId = localViewer
  const key = [userId, workspaceId, currentWorkspaceKey(), type, resourceType, resourceId, 'top-level'].join('|')
  const current = (id && autosaves.get(key + '|' + id)) || draftAutosaveFor(key)
  const autosave = persisted?.linkedId && !current.pristine && current.draftId !== id ? draftAutosaveFor(key + '|' + persisted.linkedId) : current
  // An explicit selection may replace a previous clean draft, including with an empty composer.
  if (mode === 'select' && autosave.idle && (!id || id !== autosave.draftId)) autosave.abandon()
  const serverRevision = mode !== 'refresh' && !persisted?.local && persisted?.id === id ? persisted?.updatedAt : undefined
  const local = workspaceId && userId && composerDraft(type, resourceId, userId, workspaceId, id)
  autosave.hooks = {
    saved: (saved, input) => {
      if (!local || userId !== saved.userId) return
      writeComposerDraft({ userId, id: saved.id, type, resourceId, title: input.title, body: input.body, metadata: input.metadata, updatedAt: saved.updatedAt }, workspaceId)
      local.retire()
    },
    cleared: () => local && local.clear(),
    // Before the first save there is no server draft to discard. Retire only the copy opened here.
    clearDeviceCopy: local && resourceType !== 'issue' && persisted && !id && local.value && !local.value.id &&
      local.value.body === persisted.body && local.value.updatedAt === persisted.updatedAt
      ? draftCleanup(composerDraftKey(type, resourceId, userId, workspaceId), local.retire, ClientStorage.stringify(local.value)) : undefined,
    prepareClear: local ? (discardedId, revision) => {
      const key = composerDraftKey(type, resourceId, userId, workspaceId)
      const raw = ClientStorage.getString(key)
      const saved = ClientStorage.get<StoredComposerDraft>(key) ?? local.value
      const matches = revision === undefined || saved?.updatedAt === revision || isDraftOlder(saved?.updatedAt, revision)
      return saved?.id === discardedId && matches ? draftCleanup(key, local.retire, raw) : () => {}
    } : undefined,
    prepareSent: local ? (sentId, confirmed) => {
      // The final edit may still be waiting for autosave. Only retire the copy present at submission.
      const key = composerDraftKey(type, resourceId, userId, workspaceId)
      const raw = ClientStorage.getString(key)
      const saved = ClientStorage.get<StoredComposerDraft>(key)
      return body => {
        if (saved && (!saved.id || saved.id === sentId) && (saved.body === body || draftFingerprint(saved) === confirmed)
          && ClientStorage.getString(key) === raw) local.clear()
        else local.retire()
      }
    } : undefined,
  }
  // A reopened project editor starts a separate draft while the post owns this one.
  if (persisted && !wasDiscardedDraft(id) && !(resourceType === 'project' && id && current.postingDraft(id, persisted.clientKey))) {
    // A linked mirror's remoteId identifies the draft, but isn't part of the saved content.
    const metadata = { ...persisted.metadata }
    if (persisted.id?.startsWith('local:')) delete metadata.remoteId
    autosave.seed({ id, clientKey: persisted.clientKey, input: { type, resourceId, title: persisted.title ?? '', body: persisted.body, metadata } }, serverRevision, persisted.updatedAt ?? '')
  }
  return autosave
}

/** Stop outstanding retries while keeping saved drafts with their owner. */
export function resetDraftAutosaves() {
  for (const autosave of autosaves.values()) autosave.abandon()
  autosaves.clear()
  discardedDraftIds.clear()
}

/** A draft deleted outside its composer (the drafts page): no composer restores or keeps saving it. */
export function forgetDraft(id?: string) {
  if (!id) return
  discardedDraftIds.add(id)
  for (const autosave of autosaves.values()) autosave.forget(id)
}

/** A draft this page deleted (its comment was sent or it was discarded); a stale copy of it must not come back. */
export function wasDiscardedDraft(id?: string) {
  return Boolean(id && (discardedDraftIds.has(id) || ClientStorage.getEphemeralSession(JSON.stringify(['sent-draft', localViewer, currentWorkspaceKey(), id]))))
}

/** The server draft behind a draft entry: a local copy names it in metadata.remoteId. */
export function serverDraftId(draft?: { id?: string; metadata?: Record<string, unknown> }) {
  if (!draft?.id) return undefined
  if (!draft.id.startsWith('local:')) return draft.id
  const remote = draft.metadata?.remoteId
  return typeof remote === 'string' && remote ? remote : undefined
}

registerSessionEditor(
  () => allSaved([...autosaves.values()].map(autosave => autosave.settle())),
  resetDraftAutosaves, undefined, () => [...autosaves.values()].some(autosave => autosave.dirty),
  () => [...autosaves.values()].some(autosave => autosave.needsViewerCheck),
)
