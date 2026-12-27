import type { BootstrapData, Issue, SyncChanges } from '@/types/flow'
import { accessReadWindow } from './inbox-unread'
import { fetchBootstrap } from './api'
import { ApiError, isConnectivityError, requestRetryingBusy } from './api-client'
import { localStoreBootstrap } from './local-store-bootstrap'
import { clearLocalStores, hasLocalStore, isLocalStoreQuotaError, LOCAL_STORE_BUDGET, localStorageBudget, localStoreGeneration, LocalStoreDB, onLocalStoreDisabled, recordLocalStoreVisit, retainedLocalAuthority, retainLocalStoreAuthority, type LocalCollections, type LocalMeta } from './local-store-db'
import {
  LOCAL_STORE_HEADER, LOCAL_STORE_CAPABILITY, LocalStoreRefreshRequired, LocalStoreReset, compareLocalStoreSeq, localChecksum, localKinds, localRowBytes, localRowFingerprint,
  localStoreAuthority, localStoreBuildId, localStoreEnabled, localStoreEraseReason, markLocalStoreErase, planLocalChanges, projectLocalCollection,
  type LocalChange, type LocalStoreAuthority, type LocalStoreEraseReason,
} from './local-store-model'
import { modelChanges } from './sync-wire'
import { catchUpLocalIssues, keepsIssueViewThrough, localStoreLoadedWorkspace, LocalStoreViewRefresh, readLocalIssueDelta, readLocalIssueManifest } from './local-store-resume'
import { openLocalStoreNotices, type LocalStoreNotice } from './local-store-notice'

const reconcileInterval = 60_000
const manifestInterval = 24 * 60 * 60_000
type ResumeReset = (viewerId: string, workspaceKey: string, reset?: {
  status?: number; keepDatabase?: boolean; retainViewForBaseline?: string; sameAuthorityBaseline?: string; verifiedWorkspaceId?: string
}) => void
export type LocalIssueCommit = { changes: LocalChange[] } | { issues: Issue[] }
type ResumeCommit = (meta: LocalMeta, update: LocalIssueCommit) => void

function idle() {
  return new Promise<void>(resolve => {
    if (typeof window.requestIdleCallback === 'function') window.requestIdleCallback(() => resolve(), { timeout: 500 })
    else window.setTimeout(resolve, 0)
  })
}

function measure(kind: string, start = performance.now()) {
  const name = `flow:local-store:${kind}`
  if (performance.getEntriesByName(name).length >= 256) performance.clearMeasures(name)
  performance.measure(name, { start, end: performance.now() })
}

async function readAuthority(workspaceKey: string, signal?: AbortSignal) {
  const manifest = await requestRetryingBusy<{ schema?: number; capabilities?: string[] }>('/api/sync/manifest?surface=local-store', {
    headers: { 'X-Workspace-Key': workspaceKey }, signal, quiet: true,
  })
  return manifest.schema === 2 && manifest.capabilities?.includes(LOCAL_STORE_CAPABILITY) ? localStoreAuthority(manifest) : undefined
}

function applyToMemory(rows: LocalCollections, changes: LocalChange[]) {
  for (const { kind, id, row } of changes) {
    const collection = rows.get(kind)!
    if (row) collection.set(id, row)
    else collection.delete(id)
  }
}

function sizeAfter(rows: LocalCollections, changes: LocalChange[], bytes: number) {
  const changed = new Map<string, number>()
  for (const { kind, id, row } of changes) {
    const key = `${kind}:${id}`
    const previous = rows.get(kind)?.get(id)
    const oldSize = changed.get(key) ?? (previous ? localRowBytes(previous) : 0)
    const newSize = row ? localRowBytes(row) : 0
    changed.set(key, newSize)
    bytes += newSize - oldSize
  }
  return bytes
}

class ShadowRun {
  readonly viewerId: string
  readonly workspaceKey: string
  private readonly retainedWorkspaceId?: string
  private readonly onReset?: ResumeReset
  private readonly onCommit?: ResumeCommit
  private readonly controller = new AbortController()
  private readonly rows: LocalCollections = new Map()
  private db?: LocalStoreDB
  private meta?: LocalMeta
  private timer?: ReturnType<typeof setTimeout>
  private checkTimer?: ReturnType<typeof setInterval>
  private running = false
  private queued = false
  private verifyAuthority = false
  private page?: 'hidden' | 'restoring'
  private owner: boolean | undefined
  private awaitingCommit?: { cursor?: string; verify: boolean }
  private reader?: AbortController
  private notices?: ReturnType<typeof openLocalStoreNotices>
  private commit?: Extract<LocalStoreNotice, { type: 'commit' }>
  readonly edits = accessReadWindow(920)
  private pagedIssues = false
  private budget = LOCAL_STORE_BUDGET
  private nextManifestAt = Date.now() + manifestInterval
  constructor(viewerId: string, workspaceKey: string, retainedWorkspaceId?: string, onReset?: ResumeReset, onCommit?: ResumeCommit) {
    this.viewerId = viewerId
    this.workspaceKey = workspaceKey
    this.retainedWorkspaceId = retainedWorkspaceId
    this.onReset = onReset
    this.onCommit = onCommit
  }

  async attach({ checkpoint, seeded }: NonNullable<ReturnType<typeof localStoreLoadedWorkspace>>) {
    // Install revocation listeners before opening the database or waiting for
    // the idle checksum. A permission event during that wait must wake sync.
    this.meta = checkpoint
    this.watch(false)
    const db = await LocalStoreDB.openRetained(checkpoint.viewerId, checkpoint.workspaceId, this.workspaceKey, localStoreGeneration())
    if (this.controller.signal.aborted) { db?.close(); return }
    if (!db) {
      const retained = hasLocalStore(checkpoint.viewerId, checkpoint.workspaceId)
      this.stop('network-fallback')
      this.onReset?.(this.viewerId, this.workspaceKey, { keepDatabase: retained })
      return
    }
    this.db = db
    db.shareSliceReads()
    this.notices = openLocalStoreNotices(checkpoint, notice => {
      if (notice.type !== 'commit' || this.owner === true) return
      this.commit = notice
      this.schedule()
    })
    if (this.owner === false) this.schedule()
    recordLocalStoreVisit()
    try {
      // Verify new baselines on idle. Large repeat visits verify on the timer.
      if (seeded || checkpoint.resume!.issueCount <= 2048) await this.checkIssues(checkpoint)
      else this.nextManifestAt = Date.now() + reconcileInterval
    }
    catch (error) {
      if (error instanceof LocalStoreReset && !this.controller.signal.aborted) {
        await this.recheckBaselineAuthority(checkpoint, error.reason)
      } else this.fail(error)
      return
    }
  }

  eventCursor(baseline?: string) {
    if (!baseline || this.controller.signal.aborted || this.meta?.baseline !== baseline) return
    return this.meta.resume?.eventCursor
  }

  watches(viewerId: string, workspaceKey: string) {
    return !this.controller.signal.aborted && this.viewerId === viewerId && this.workspaceKey === workspaceKey
  }

  accepts(data: BootstrapData, capture: NonNullable<ReturnType<typeof localStoreBootstrap>>) {
    return data.workspace.urlKey === this.workspaceKey && data.viewer.id === this.viewerId && this.db?.valid &&
      this.meta?.workspaceId === capture.authority.workspaceId && this.meta.authzEpoch === capture.authority.authzEpoch &&
      this.pagedIssues === !!data.issueCollectionPaged
  }

  async seed(initial: BootstrapData) {
    const { signal } = this.controller
    let data = initial
    for (let attempt = 0; attempt < 3; attempt++) {
      if (signal.aborted) return
      const capture = localStoreBootstrap(data)
      if (!capture || data.viewer.id !== this.viewerId) {
        this.stop('authority-changed')
        return
      }
      try {
        await this.seedBootstrap(data, capture)
        return
      } catch (error) {
        // The first bootstrap can race startup writes, including grant changes.
        // Retry from a new server snapshot after removing the old grant's rows.
        if (signal.aborted) return
        if (!(error instanceof LocalStoreReset) || this.db || attempt === 2) {
          this.fail(error)
          return
        }
        await clearLocalStores(error.reason, this.viewerId, this.workspaceKey)
        try {
          data = await this.fetchBaseline(signal)
        } catch (error) {
          this.fail(error)
          return
        }
      }
    }
  }

  private async seedBootstrap(data: BootstrapData, capture: NonNullable<ReturnType<typeof localStoreBootstrap>>) {
    const { authority, generation } = capture
    const { signal } = this.controller
    this.rows.clear()
    this.pagedIssues = !!data.issueCollectionPaged
    this.budget = await localStorageBudget()
    let bytes = 0
    for (const kind of localKinds) {
      await idle()
      if (signal.aborted) return
      if (generation !== localStoreGeneration()) { this.stop('authority-changed'); return }
      const rows = projectLocalCollection(data, kind, authority.head)
      this.rows.set(kind, rows)
      for (const row of rows.values()) bytes += localRowBytes(row)
      if (bytes > this.budget) { this.stop('quota'); return }
    }
    const db = await LocalStoreDB.open(authority, this.workspaceKey, generation)
    if (signal.aborted) { db?.close(); return }
    if (!db) { this.stop('network-fallback'); return }
    try {
      const previous = await db.readMeta()
      // The stamp predates the bootstrap. Catch up before committing the
      // baseline, and leave a concurrent tab's newer checkpoint intact.
      const page = await this.changes(authority)
      const writes = this.plan(page, authority.head, authority.authzEpoch)
      if (page.hasMore) throw new LocalStoreReset('checkpoint-changed', 'Bootstrap changed during the read')
      if (signal.aborted) return
      if (generation !== localStoreGeneration()) { this.stop('authority-changed'); return }
      bytes = sizeAfter(this.rows, writes, bytes)
      applyToMemory(this.rows, writes)
      this.db = db
      const now = Date.now()
      this.meta = await db.writeWithinBudget(bytes - (previous?.bytes ?? 0), available => {
        signal.throwIfAborted()
        return db.seed({ ...authority, head: page.next }, {
          build: localStoreBuildId(), workspaceKey: this.workspaceKey, baseline: crypto.randomUUID(),
          bootstrapAt: now, lastAccessAt: now, fullCollections: [], bytes,
        }, this.rows, previous, undefined, available)
      }, this.budget)
    } finally {
      if (this.db !== db) db.close()
    }
    if (signal.aborted) return
    if (!this.meta) { this.stop('checkpoint-changed'); return }
    recordLocalStoreVisit()
    await this.check(this.meta)
    this.watch()
  }

  private readonly onOnline = () => this.schedule(true)
  private readonly onPageHide = () => {
    this.edits.cancel()
    this.page = 'hidden'
    this.reader?.abort()
  }
  private readonly onPageShow = (event: PageTransitionEvent) => {
    if (!event.persisted) return
    this.page = 'restoring'
    this.onOnline()
  }
  private readonly onStorage = () => {
    if (this.meta?.resume && !this.db?.valid) this.schedule()
  }

  private restartCheck() {
    clearInterval(this.checkTimer)
    this.checkTimer = setInterval(() => {
      if (this.awaitingCommit) this.awaitingCommit.verify = true
      this.schedule()
    }, reconcileInterval)
  }

  watch(checkNow = true) {
    const { signal } = this.controller
    if (signal.aborted) return
    this.restartCheck()
    window.addEventListener('online', this.onOnline, { signal })
    window.addEventListener('focus', () => {
      if (this.pagedIssues) this.page = undefined
      this.onOnline()
    }, { signal })
    window.addEventListener('pagehide', this.onPageHide, { signal })
    window.addEventListener('pageshow', this.onPageShow, { signal })
    window.addEventListener('storage', this.onStorage, { signal })
    if (checkNow) this.schedule()
  }

  schedule(verifyAuthority = false, edit = false) {
    if (!edit) this.edits.cancel()
    if ((!this.meta && !this.retainedWorkspaceId) || this.controller.signal.aborted) return
    this.verifyAuthority ||= verifyAuthority
    if (this.running) { this.queued = true; return }
    this.timer ??= setTimeout(() => {
      this.timer = undefined
      void this.drain()
    }, 50)
  }

  journalActivity(verify = false, cursor?: string, edit = false) {
    if (this.meta?.resume && !this.owner) {
      const previous = this.awaitingCommit
      if (previous?.verify && !previous.cursor) cursor = undefined
      if (cursor && previous?.cursor && compareLocalStoreSeq(previous.cursor, cursor) > 0) cursor = previous.cursor
      this.awaitingCommit = { cursor, verify: verify || !!previous?.verify }
    }
    if (this.pagedIssues && edit && !verify) {
      if (!this.timer) this.edits.changed(() => this.schedule(false, true))
    } else this.schedule()
  }

  ownsStore(owned: boolean) {
    if (this.owner === owned) return
    const previous = this.owner
    this.owner = owned
    this.awaitingCommit = undefined
    if (!owned) this.reader?.abort()
    // The first owner starts from the checkpoint that startup just verified.
    if (previous !== undefined || !owned && this.db) this.schedule(previous === true)
  }

  private fetchBaseline(signal: AbortSignal) {
    return fetchBootstrap(this.workspaceKey, undefined, signal, true)
  }

  private changes({ workspaceId, head, authzEpoch }: LocalStoreAuthority) {
    const params = new URLSearchParams({ surface: 'local-store', workspaceId, after: head, authzEpoch, limit: '100' })
    return requestRetryingBusy<SyncChanges>(`/api/sync/changes?${params}`, {
      headers: { 'X-Workspace-Key': this.workspaceKey, [LOCAL_STORE_HEADER]: this.viewerId }, signal: this.controller.signal, quiet: true,
    }).then(page => {
      if (!Array.isArray(page?.transactions)) throw new LocalStoreReset('journal-invalid', 'Invalid local store journal page')
      return modelChanges(page)
    })
  }

  private plan(page: SyncChanges, head: string, epoch: string) {
    const writes = planLocalChanges(page, head, epoch)
    return this.pagedIssues ? writes.filter(change => change.kind !== 'issue') : writes
  }

  private async drain() {
    if (this.running || this.controller.signal.aborted || this.page === 'hidden') return
    this.running = true
    const verifyAuthority = this.verifyAuthority
    this.verifyAuthority = false
    try {
      if (!this.meta || !this.db) {
        await this.verifyRetainedAuthority()
        return
      }
      if (this.meta.resume) {
        const restoring = this.page === 'restoring'
        this.page = undefined
        if (restoring && !this.db.valid) {
          // Page hide closed the connection. Keep the mounted list and its
          // pending edits only when the same authorized baseline remains.
          const meta = this.meta
          const db = await LocalStoreDB.openRetained(meta.viewerId, meta.workspaceId, this.workspaceKey, localStoreGeneration())
          const latest = await db?.readMeta().catch(error => { db.close(); throw error })
          if (!db?.valid || !latest?.resume || latest.baseline !== meta.baseline || latest.authzEpoch !== meta.authzEpoch || this.controller.signal.aborted) {
            db?.close()
            throw new LocalStoreReset('idb-closed', 'Local store baseline changed')
          }
          this.db = db
          db.shareSliceReads()
        }
        if (this.owner !== true) {
          const { db, meta } = this
          // An earlier owner may only check access. Focus also checks for
          // changes missed without any delivery. A later wakeup supersedes
          // a read already in progress, even at the same disk checkpoint.
          await this.readOwnerCommit(db, meta)
          const checkpoint = this.meta
          const target = this.awaitingCommit?.cursor
          if (target && checkpoint.resume && compareLocalStoreSeq(checkpoint.resume.eventCursor, target) >= 0) this.awaitingCommit = undefined
          if ((verifyAuthority || this.awaitingCommit?.verify) && !this.owner) {
            const waiting = this.awaitingCommit
            const delta = await readLocalIssueDelta(checkpoint, this.controller.signal)
            if (this.owner || !db.valid || this.controller.signal.aborted) return
            if (this.awaitingCommit !== waiting) {
              if (verifyAuthority) this.schedule(true)
              return
            }
            if (!waiting?.cursor || compareLocalStoreSeq(delta.stamp.eventCursor, waiting.cursor) >= 0) this.awaitingCommit = undefined
            if (delta.changes.length) this.onCommit?.(checkpoint, { changes: delta.changes })
          }
        } else await this.drainIssues(this.db, this.meta)
        return
      }
      let updated = false
      let meta: LocalMeta = this.meta
      for (let pageIndex = 0; ; pageIndex++) {
        const page = await this.changes(meta)
        const writes = this.plan(page, meta.head, meta.authzEpoch)
        if (page.next !== meta.head) {
          if (this.controller.signal.aborted) return
          let start = performance.now()
          const bytes = sizeAfter(this.rows, writes, meta.bytes)
          if (bytes > this.budget) throw new LocalStoreReset('quota', 'Local store exceeded its budget')
          const db = this.db
          const committed = await db.writeWithinBudget(bytes - meta.bytes, available => {
            this.controller.signal.throwIfAborted()
            if (bytes > available) throw new LocalStoreReset('quota', 'Local store exceeded its budget')
            start = performance.now()
            return db.apply(meta, page.next, bytes, writes)
          }, this.budget)
          if (!committed) { this.stop('checkpoint-changed'); return }
          this.meta = meta = committed
          if (writes.length) measure('delta-write', start)
          applyToMemory(this.rows, writes)
          updated ||= writes.length > 0
        }
        if (!page.hasMore) break
        if (pageIndex === 99) throw new LocalStoreReset('quota', 'Local store catch-up exceeded its page budget')
        await idle()
      }
      const due = Date.now() >= this.nextManifestAt
      if (due && !this.controller.signal.aborted) await this.reconcile(meta)
      if (updated || due) await this.check(meta)
    } catch (error) {
      if (error instanceof DOMException && error.name === 'AbortError') return
      if (this.meta?.resume && error instanceof LocalStoreReset) {
        await this.recheckBaselineAuthority(this.meta, error.reason, error instanceof LocalStoreViewRefresh ? error : undefined)
        return
      }
      if (this.meta?.resume && isLocalStoreQuotaError(error)) {
        if (!this.controller.signal.aborted) {
          measure('reset')
          this.stop('quota')
          this.onReset?.(this.viewerId, this.workspaceKey, { keepDatabase: true })
        }
      } else if (this.meta?.resume && error instanceof ApiError && [400, 401, 403, 404].includes(error.status)) {
        if (!this.controller.signal.aborted) {
          measure('reset')
          const reason = error.status === 401 ? 'session-ended' : error.status === 400 ? 'journal-invalid' : 'access-revoked'
          void this.db?.discard(reason)
          this.stop(reason)
          this.onReset?.(this.viewerId, this.workspaceKey, { status: error.status })
        }
      } else if (error instanceof ApiError && error.status === 409) {
        // A busy workspace can change while the server projects the page.
        // Keep the committed cursor and let the next event or timer retry.
      } else if (error instanceof LocalStoreRefreshRequired) await this.refreshBaseline(error.reason)
      else this.fail(error)
    }
    finally {
      this.running = false
      if (this.queued) { this.queued = false; this.schedule() }
    }
  }

  private async recheckBaselineAuthority(meta: LocalMeta, reason: LocalStoreEraseReason, directory?: LocalStoreViewRefresh) {
    const { signal } = this.controller
    if (this.page && !this.db?.valid) return
    let keep = false
    let status: number | undefined
    let retainViewForBaseline: string | undefined
    let sameAuthorityBaseline: string | undefined
    let verifiedWorkspaceId: string | undefined
    let discardReason: LocalStoreEraseReason = 'authority-changed'
    try {
      const manifest = await readLocalIssueManifest(meta, false, signal)
      verifiedWorkspaceId = manifest.workspaceId
      const retained = retainedLocalAuthority(meta.viewerId, meta.workspaceId, meta.workspaceKey)
      // A browser can close this connection while the database and outbox remain authorized.
      keep = retained?.authzEpoch === manifest.authzEpoch
      if (keep && this.db?.valid && manifest.authzEpoch === meta.authzEpoch) {
        const invalidated = await this.db.invalidateReadModel(meta, reason)
        if (this.db.valid) sameAuthorityBaseline = meta.baseline
        // A same-epoch directory change keeps the mounted list until its replacement is ready.
        if (invalidated && keepsIssueViewThrough(directory, meta, manifest)) retainViewForBaseline = meta.baseline
      }
    } catch (error) {
      if (error instanceof ApiError) status = error.status
      if (isConnectivityError(error) || status === 409 || status === 429) return
      discardReason = status === 401 ? 'session-ended' : status === 403 || status === 404 ? 'access-revoked' : localStoreEraseReason(error)
    }
    if (signal.aborted) return
    measure('reset')
    if (!keep) void this.db?.discard(discardReason)
    this.stop(keep ? reason : discardReason)
    this.onReset?.(this.viewerId, this.workspaceKey, { status, keepDatabase: keep, retainViewForBaseline, sameAuthorityBaseline, verifiedWorkspaceId })
  }

  private async drainIssues(db: LocalStoreDB, meta: LocalMeta) {
    if (!db.valid) throw new LocalStoreReset('idb-closed', 'Local store was removed')
    const reader = this.reader = new AbortController()
    this.budget = await localStorageBudget()
    reader.signal.throwIfAborted()
    const latest = await db.readMeta()
    if (latest?.baseline === meta.baseline && latest.head !== meta.head) {
      await this.readOwnerCommit(db, meta)
      meta = this.meta!
    }
    const update = await catchUpLocalIssues(db, meta, reader.signal, this.budget)
    if (this.controller.signal.aborted || reader.signal.aborted) return
    if (update) {
      this.restartCheck()
      this.meta = update.checkpoint
      if (update.changes.length) this.onCommit?.(update.checkpoint, { changes: update.changes })
      if (update.checkpoint !== meta) this.notices?.post({ type: 'commit', head: update.checkpoint.head, from: meta.head,
        baseline: meta.baseline, stores: ['issue'], ids: update.changes.length <= 500 ? update.changes.map(change => change.id) : [], count: update.changes.length })
    } else {
      // Another tab may have applied the same journal page while we read it.
      const latest = await db.readMeta()
      if (!latest || latest.baseline !== meta.baseline) throw new LocalStoreReset('checkpoint-changed', 'Local store baseline changed')
      const snapshot = await db.readIssueWorkspace(latest)
      if (snapshot && db.valid && !this.controller.signal.aborted) {
        this.meta = latest
        this.onCommit?.(latest, { issues: snapshot.issues })
      }
      this.queued = true
      return
    }
    if (Date.now() >= this.nextManifestAt) {
      await this.reconcile(this.meta)
      await this.checkIssues(this.meta)
    }
  }

  private async readOwnerCommit(db: LocalStoreDB, previous: LocalMeta) {
    if (!db.valid) throw new LocalStoreReset('idb-closed', 'Local store was removed')
    const notice = this.commit
    this.commit = undefined
    // A commit without issue changes (a skipped document write) only moves the checkpoint.
    if (notice?.from === previous.head && notice.baseline === previous.baseline && Array.isArray(notice.ids) && (notice.ids.length || notice.count === 0)) {
      const read = await db.readCommittedIssues(notice.ids, notice)
      if (read && db.valid && !this.controller.signal.aborted) {
        this.meta = read.meta
        if (read.changes.length) this.onCommit?.(read.meta, { changes: read.changes })
        return
      }
    }
    const latest = await db.readMeta()
    if (!latest?.resume || latest.baseline !== previous.baseline) throw new LocalStoreReset('checkpoint-changed', 'Local store baseline changed')
    if (latest.head === previous.head) { this.meta = latest; return }
    const view = await db.readIssueWorkspace(latest)
    if (view && db.valid && !this.controller.signal.aborted) {
      this.meta = latest
      this.onCommit?.(latest, { issues: view.issues })
    }
  }

  private async verifyRetainedAuthority() {
    const workspaceId = this.retainedWorkspaceId
    if (!workspaceId) { this.stop(); return }
    if (!hasLocalStore(this.viewerId, workspaceId)) { this.stop('authority-changed'); return }
    const { signal } = this.controller
    const generation = localStoreGeneration()
    const db = await LocalStoreDB.openRetained(this.viewerId, workspaceId, this.workspaceKey, generation)
    let meta: LocalMeta | undefined
    try {
      meta = await db?.readMeta()
      if (signal.aborted) return
      if (db && meta?.resume) {
        if (this.owner) {
          // Older Issues followers read this checkpoint on resync.
          const reader = this.reader = new AbortController()
          const budget = await localStorageBudget()
          reader.signal.throwIfAborted()
          await catchUpLocalIssues(db, meta, reader.signal, budget)
        } else await readLocalIssueDelta(meta, signal)
        return
      }
      const scope = await readAuthority(this.workspaceKey, signal)
      if (signal.aborted || generation !== localStoreGeneration()) return
      if (scope?.viewerId === this.viewerId && scope.workspaceId === workspaceId) {
        await retainLocalStoreAuthority(scope, this.workspaceKey, generation)
      } else {
        await clearLocalStores('authority-changed', this.viewerId, this.workspaceKey)
      }
    } catch (error) {
      if (signal.aborted) return
      if (error instanceof LocalStoreReset && db?.valid) {
        try {
          const manifest = await readLocalIssueManifest({ viewerId: this.viewerId, workspaceId, workspaceKey: this.workspaceKey }, false, signal)
          if (meta?.authzEpoch === manifest.authzEpoch) await db.invalidateReadModel(meta, error.reason)
          else await retainLocalStoreAuthority(manifest, this.workspaceKey, generation)
        } catch (cause) {
          if (!signal.aborted && cause instanceof ApiError && [401, 403, 404].includes(cause.status)) {
            await db.discard(cause.status === 401 ? 'session-ended' : 'access-revoked')
          }
        }
      } else if (error instanceof ApiError && [403, 404].includes(error.status)) {
        this.stop('access-revoked')
        this.onReset?.(this.viewerId, this.workspaceKey, { status: error.status })
      }
    } finally { db?.close() }
    if (!signal.aborted && !hasLocalStore(this.viewerId, workspaceId)) this.stop('authority-changed')
  }

  private async refreshBaseline(reason: LocalStoreEraseReason) {
    const { signal } = this.controller
    if (signal.aborted) return
    measure('reset')
    clearInterval(this.checkTimer)
    this.checkTimer = undefined
    this.db?.close()
    this.db = undefined
    this.meta = undefined
    await clearLocalStores(reason, this.viewerId, this.workspaceKey)
    if (signal.aborted) return
    try {
      await this.seed(await this.fetchBaseline(signal))
    } catch (error) { this.fail(error) }
  }

  private async reconcile(meta: LocalMeta) {
    const { signal } = this.controller
    this.nextManifestAt = Date.now() + reconcileInterval
    if (meta.resume) {
      const manifest = await readLocalIssueManifest(meta, true, signal)
      if (manifest.authzEpoch !== meta.authzEpoch) throw new LocalStoreReset('authority-changed', 'Issue authorization changed')
      if (manifest.head !== meta.head) { this.queued = true; return }
      if (manifest.revision !== meta.resume.revision || manifest.issueCount !== meta.resume.issueCount) {
        measure('count-mismatch')
        throw new LocalStoreReset('baseline-incomplete', 'Local active issue count differs from the manifest')
      }
      measure('count-match')
      this.nextManifestAt = Date.now() + manifestInterval
      return
    }
    const scope = await readAuthority(this.workspaceKey, signal)
    if (!scope || scope.viewerId !== this.viewerId || scope.workspaceId !== meta.workspaceId || scope.authzEpoch !== meta.authzEpoch) {
      throw new LocalStoreReset('authority-changed', 'Local store permission changed')
    }
    if (compareLocalStoreSeq(scope.head, meta.head) < 0) throw new LocalStoreReset('journal-resync', 'Local store journal rewound')
    if (scope.head !== meta.head) { this.queued = true; return }

    // The manifest has no counts for these projections. Compare with a fresh
    // directory bootstrap at the same head.
    const data = await this.fetchBaseline(signal)
    const capture = localStoreBootstrap(data)
    if (!capture || capture.authority.authzEpoch !== meta.authzEpoch || capture.authority.viewerId !== meta.viewerId ||
        capture.authority.workspaceId !== meta.workspaceId) throw new LocalStoreReset('authority-changed', 'Local store authority changed')
    const current = await this.changes(meta)
    this.plan(current, meta.head, meta.authzEpoch)
    if (current.head !== meta.head || capture.authority.head !== meta.head || this.pagedIssues !== !!data.issueCollectionPaged) return
    for (const kind of localKinds) {
      await idle()
      if (signal.aborted || !this.db?.valid) return
      const expected = projectLocalCollection(data, kind, meta.head).size
      if (expected !== this.rows.get(kind)!.size) {
        measure('count-mismatch')
        throw new LocalStoreReset('baseline-incomplete', 'Local store count differs from bootstrap')
      }
    }
    measure('count-match')
    this.nextManifestAt = Date.now() + manifestInterval
  }

  private async checkIssues(meta: LocalMeta) {
    const db = this.db!
    let cursor: string | undefined
    let count = 0
    let checksum = 0
    const limit = 512
    for (;;) {
      await idle()
      if (this.controller.signal.aborted || !db.valid) return
      const rows = await db.readIssueChunk(cursor, limit)
      if (!rows) return
      for (const row of rows) checksum ^= localRowFingerprint(row).hash
      count += rows.length
      if (rows.length < limit) break
      cursor = rows.at(-1)?.id
    }
    const actual = await db.readMeta()
    if (actual?.baseline !== meta.baseline || actual.head !== meta.head || !db.valid) return
    const mismatch = count !== meta.resume?.issueCount || checksum !== meta.resume?.issueFingerprint
    measure(mismatch ? 'checksum-mismatch' : 'checksum-match')
    if (mismatch) throw new LocalStoreReset('baseline-incomplete', 'Local store checksum mismatch')
  }

  private async check(meta: LocalMeta) {
    const db = this.db!
    let mismatch = false
    for (const kind of localKinds) {
      await idle()
      if (this.controller.signal.aborted || !db.valid) return
      const actual = await db.readRows(kind)
      const expected = this.rows.get(kind)!
      if (!actual) return
      if (actual.length !== expected.size || actual.length && await localChecksum(actual) !== await localChecksum(expected.values())) {
        mismatch = true
        break
      }
    }
    const actual = await db.readMeta()
    if (actual?.baseline !== meta.baseline || actual.head !== meta.head || !db.valid) return
    measure(mismatch ? 'checksum-mismatch' : 'checksum-match')
    if (mismatch) throw new LocalStoreReset('baseline-incomplete', 'Local store checksum mismatch')
  }

  private fail(error: unknown) {
    if (this.controller.signal.aborted) return
    if (isConnectivityError(error) || error instanceof ApiError && error.status === 429) {
      if (this.meta) return // Keep the previous committed cursor and retry on the next wakeup.
    }
    const reason = error instanceof ApiError ? 'network-fallback' : localStoreEraseReason(error)
    if (this.meta?.resume) {
      void this.recheckBaselineAuthority(this.meta, reason)
      return
    }
    measure('reset')
    if (import.meta.env.DEV) console.debug('Local store shadow stopped', error instanceof Error ? error.message : '')
    if (this.db) void this.db.discard(reason)
    else if (error instanceof LocalStoreReset) void clearLocalStores(reason, this.viewerId, this.workspaceKey)
    this.stop(reason)
  }

  stop(reason?: LocalStoreEraseReason) {
    if (reason) markLocalStoreErase(reason)
    this.controller.abort()
    this.reader?.abort()
    this.notices?.close()
    this.edits.cancel()
    clearTimeout(this.timer)
    clearInterval(this.checkTimer)
    this.db?.close()
    this.rows.clear()
  }
}

export function createLocalStoreShadow(onReset?: ResumeReset, onCommit?: ResumeCommit) {
  let run: ShadowRun | undefined
  let ready: ShadowRun | undefined
  let wakePending = false
  let ownership: { viewerId: string; workspaceKey: string; owned: boolean } | undefined
  const coordinate = (candidate: ShadowRun) => {
    if (ownership && candidate.watches(ownership.viewerId, ownership.workspaceKey)) candidate.ownsStore(ownership.owned)
  }
  const onOnline = () => {
    wakePending = true
    if (ready) {
      wakePending = false
      ready.schedule(true)
    }
  }
  const settled = (candidate: ShadowRun, clearPending = false) => {
    if (run !== candidate) return
    ready = candidate
    if (clearPending) wakePending = false
    else if (wakePending) { wakePending = false; candidate.schedule(true) }
  }
  return {
    listen() {
      if (!localStoreEnabled()) return
      window.addEventListener('online', onOnline)
      const unlisten = onLocalStoreDisabled(() => {
        const current = run
        current?.stop()
        ready = run = undefined
        if (current) onReset?.(current.viewerId, current.workspaceKey)
      })
      return () => {
        window.removeEventListener('online', onOnline)
        unlisten()
      }
    },
    confirm(data: BootstrapData) {
      if (!localStoreEnabled()) return
      const restored = localStoreLoadedWorkspace(data)
      if (restored) {
        run?.stop()
        ready = undefined
        const candidate = new ShadowRun(data.viewer.id, data.workspace.urlKey, data.workspace.id, onReset, onCommit)
        run = candidate
        coordinate(candidate)
        void candidate.attach(restored).then(() => settled(candidate))
        return
      }
      const capture = localStoreBootstrap(data)
      if (!capture) {
        const { viewer, workspace } = data
        if (run?.watches(viewer.id, workspace.urlKey)) { run.schedule(); return }
        // A projected route has no complete seed, but it still needs to
        // notice revocations of rows left by a previous full bootstrap.
        if (!localStoreEnabled() || !hasLocalStore(viewer.id, workspace.id)) return
        run?.stop()
        ready = undefined
        const candidate = new ShadowRun(viewer.id, workspace.urlKey, workspace.id, onReset)
        run = candidate
        coordinate(candidate)
        candidate.watch()
        settled(candidate, true)
        return
      }
      if (run?.accepts(data, capture)) { run.schedule(); return }
      run?.stop()
      ready = undefined
      const candidate = new ShadowRun(data.viewer.id, data.workspace.urlKey)
      run = candidate
      void candidate.seed(data).then(() => settled(candidate, true))
    },
    eventCursor(baseline?: string) { return run?.eventCursor(baseline) },
    scope(viewerId?: string, workspaceKey?: string) {
      if (run && (run.viewerId !== viewerId || run.workspaceKey !== workspaceKey)) { run.stop(); ready = undefined; run = undefined }
    },
    navigate(viewerId: string | undefined, workspaceKey: string) {
      if (run && run.viewerId === viewerId && run.workspaceKey === workspaceKey && run.edits.pending()) run.schedule()
      else run?.edits.cancel()
    },
    schedule(viewerId?: string, workspaceKey?: string, verify?: boolean, cursor?: string, edit?: boolean) {
      if (run?.viewerId === viewerId && run?.workspaceKey === workspaceKey) run?.journalActivity(verify, cursor, edit)
    },
    owner(viewerId: string, workspaceKey: string, owned: boolean) {
      ownership = { viewerId, workspaceKey, owned }
      if (run) coordinate(run)
    },
    stop() { run?.stop(); ready = undefined; run = undefined },
  }
}
