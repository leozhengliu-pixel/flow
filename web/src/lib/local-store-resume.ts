import type { AccountBootstrap, AuthSession, BootstrapData, IssueListSLA, SyncChanges } from '@/types/flow'
import { slaFeatureEnabled } from '@/components/settings/sla-model'
import type { AppRoute } from './app-routes'
import { ApiError, requestRetryingBusy } from './api-client'
import { localStoreBootstrap } from './local-store-bootstrap'
import { clearUnlistedLocalStores, isLocalStoreQuotaError, LocalStoreDB, localStoreGeneration, retainedLocalAuthority, retainedLocalHead, retainedLocalWorkspaceId, retainLocalStoreAuthority, LOCAL_STARTUP_ISSUE_LIMIT, LOCAL_STORE_BUDGET, type LocalCollections, type LocalMeta, type LocalResume } from './local-store-db'
import { readRememberedWorkspace } from './navigation-cache'
import {
  LOCAL_STORE_HEADER, LOCAL_STORE_ISSUE_CAPABILITY, LocalStoreRefreshRequired, LocalStoreReset, decimal, issueListDirectoryOnly, issueListKeepsRowsThrough, issueListSkipsInvalidation,
  localKinds, localRowBytes, localRowFingerprint, localStoreAuthority, localStoreBuildId, localStoreEnabled, localStoreEraseReason, markLocalStoreErase, planLocalChanges,
  projectLocalCollection, projectLocalIssueRecord, type LocalChange, type LocalRow, type LocalStoreAuthority,
} from './local-store-model'
import { modelChanges, modelRecordPage, type SyncWireRecord } from './sync-wire'

interface Scope { viewerId: string; workspaceId: string; workspaceKey: string }
type Checkpoint = Pick<LocalResume, 'revision' | 'eventCursor'>
type IssueManifest = LocalStoreAuthority & Checkpoint & { issueCount?: number; outbox: boolean }
type JournalPage = SyncChanges & Checkpoint
/**
 * A directory change (favorites, projects, labels, cycles, teams and similar)
 * needs a new issue list baseline, and nothing in the journal page can remove
 * a visible row. The mounted list stays on screen while the baseline reloads if
 * a manifest still shows this head, revision and authorization epoch.
 */
export class LocalStoreViewRefresh extends LocalStoreRefreshRequired {
  readonly head: string
  readonly revision: string

  constructor(head: string, revision: string) {
    super('journal-invalidated', 'Workspace directory changed')
    this.head = head
    this.revision = revision
  }
}

/** The manifest read after a directory change still matches it: same epoch, no later write. */
export function keepsIssueViewThrough(refresh: LocalStoreViewRefresh | undefined, meta: Pick<LocalMeta, 'authzEpoch'>, manifest: Pick<IssueManifest, 'authzEpoch' | 'head' | 'revision'>) {
  return !!refresh && manifest.authzEpoch === meta.authzEpoch && refresh.head === manifest.head && refresh.revision === manifest.revision
}
const confirmed = new WeakMap<BootstrapData, { checkpoint: LocalMeta; seeded: boolean }>()
export const localStoreLoadedWorkspace = (data: BootstrapData) => confirmed.get(data)

export function localStoreRoute(route: AppRoute) {
  if (!localStoreEnabled()) return false
  if (route.kind === 'my-issues') return route.view !== 'activity' && route.view !== 'shared'
  return ['workspace-issues', 'team-issues', 'team-board'].includes(route.kind)
}

const directoryFields = [
  'workspace', 'viewer', 'viewerRole', 'chatPlatform', 'trashRetentionDays', 'uploadMaxBytes', 'workspaceSettings', 'userSettings',
  'users', 'members', 'teamMembers', 'teams', 'teamSettings', 'teamParents', 'states', 'labels', 'labelGroups',
  'projects', 'projectStatuses', 'projectDisplayDefault', 'initiatives', 'cycles', 'cycleSettings', 'customers',
  'customerStatuses', 'customerTiers', 'savedViews', 'favorites', 'favoriteFolders', 'subscriptions',
  'threadSubscriptions', 'teamResourceSections', 'teamPinnedResources', 'releases', 'releasePipelines',
  'slaRules', 'issueTemplates', 'customEmojis', 'inboxUnreadCount', 'reviewCount',
] as const satisfies readonly (keyof BootstrapData)[]

function emptyCollections(data: BootstrapData) {
  return Object.fromEntries(Object.entries(data).map(([key, value]) => [key,
    Array.isArray(value) ? [] : value && typeof value === 'object' ? {} : undefined,
  ])) as unknown as BootstrapData
}

export function workspaceIssuesRefreshView(data: BootstrapData): BootstrapData {
  // The manifest confirmed membership, but the old issue and directory data may no longer be authorized.
  return { ...emptyCollections(data), workspace: data.workspace, viewer: data.viewer, viewerRole: 'guest', issueCollectionPaged: false }
}

function listDirectory(data: BootstrapData) {
  // Keep the shapes of empty collections that the existing list UI expects.
  const directory = emptyCollections(data)
  Object.assign(directory, Object.fromEntries(directoryFields.map(key => [key, data[key]])))
  directory.documents = (data.documents ?? []).map(document => ({ ...document, content: '', contentState: undefined, contentData: undefined }))
  directory.settings = { sla: data.settings?.sla }
  directory.issueSlas = (data.issueSlas ?? []).flatMap((sla): IssueListSLA | [] => {
    if (sla.status === 'removed') return []
    const clock = { issueId: sla.issueId, ruleId: sla.ruleId, ...(sla.breachedAt && { breachedAt: sla.breachedAt }) }
    if (sla.status === 'paused') return { ...clock, status: sla.status, remainingMinutes: sla.remainingMinutes }
    if (sla.status === 'active') return { ...clock, status: sla.status, dueAt: sla.dueAt }
    if (sla.status === 'completed') return { issueId: sla.issueId, ruleId: sla.ruleId, status: 'completed' }
    return { issueId: sla.issueId, ruleId: sla.ruleId, status: 'breached' }
  })
  directory.issueCollectionPaged = false
  return directory
}

function endpoint(scope: Scope, route: string, args: Record<string, string>, signal?: AbortSignal) {
  const params = new URLSearchParams({ surface: 'local-store', mode: 'issues', workspaceId: scope.workspaceId, ...args })
  return {
    url: `/api/sync/${route}?${params}`,
    init: { headers: { 'X-Workspace-Key': scope.workspaceKey, [LOCAL_STORE_HEADER]: scope.viewerId }, signal, quiet: true, cache: 'no-store' as const },
  }
}

function readCheckpoint(value: Partial<Checkpoint>) {
  if (typeof value.revision !== 'string' || !/^\d+:\d+$/.test(value.revision) || !decimal(value.eventCursor)) {
    throw new LocalStoreReset('journal-invalid', 'Missing issue checkpoint')
  }
  return { revision: value.revision, eventCursor: value.eventCursor }
}

export async function readLocalIssueManifest(scope: Scope, counts: boolean | 'startup', signal?: AbortSignal): Promise<IssueManifest> {
  const args: Record<string, string> = counts ? { counts: '1' } : {}
  if (counts === 'startup') args.onStale = 'reset'
  const { url, init } = endpoint(scope, 'manifest', args, signal)
  const manifest = await requestRetryingBusy<Partial<Checkpoint> & { schema?: number; capabilities?: string[]; issueCount?: number; resyncRequired?: boolean }>(url, init)
  if (counts === 'startup' && manifest.resyncRequired === true) throw new LocalStoreRefreshRequired('checkpoint-changed', 'Issue count changed during bootstrap')
  const authority = localStoreAuthority(manifest)
  if (manifest.schema !== 2 || !manifest.capabilities?.includes(LOCAL_STORE_ISSUE_CAPABILITY)) {
    throw new LocalStoreReset('schema-mismatch', 'Issue manifest schema unavailable')
  }
  if (!authority || authority.workspaceId !== scope.workspaceId || authority.viewerId !== scope.viewerId) {
    throw new LocalStoreReset('authority-changed', 'Issue manifest authority changed')
  }
  if (counts && (!Number.isSafeInteger(manifest.issueCount) || manifest.issueCount! < 0)) {
    throw new LocalStoreReset('journal-invalid', 'Missing issue count')
  }
  return { ...authority, ...readCheckpoint(manifest), issueCount: manifest.issueCount, outbox: manifest.capabilities.includes('local-store-outbox-v1') }
}

export async function readLocalIssueChanges(scope: Scope, authority: LocalStoreAuthority, signal?: AbortSignal): Promise<JournalPage> {
  const { url, init } = endpoint(scope, 'changes', { after: authority.head, authzEpoch: authority.authzEpoch }, signal)
  const wire = await requestRetryingBusy<SyncChanges & Checkpoint>(url, init)
  if (!Array.isArray(wire?.transactions)) throw new LocalStoreReset('journal-invalid', 'Invalid issue changes')
  if (wire.authzEpoch !== authority.authzEpoch) throw new LocalStoreRefreshRequired('authority-changed', 'Issue authority changed')
  if (wire.resyncRequired) throw new LocalStoreRefreshRequired('journal-resync', 'Issue retention changed')
  return { ...modelChanges(wire), ...readCheckpoint(wire) }
}

function planIssueChanges(page: JournalPage, meta: LocalMeta) {
  const writes = planLocalChanges(page, meta.head, meta.authzEpoch, true)
  if (!meta.resume || writes.some(change => change.kind !== 'issue')) {
    throw new LocalStoreRefreshRequired('directory-changed', 'Workspace directory changed')
  }
  if (page.next === meta.head && page.revision !== meta.resume.revision) throw new LocalStoreRefreshRequired('directory-changed', 'Issue revision changed outside the journal')
  return writes
}

function onlyDirectoryChanged(page: JournalPage, meta: LocalMeta) {
  // The whole span to the head is in this page: a later page could remove a row.
  if (!meta.resume || page.hasMore !== false || !page.transactions.length) return false
  if (!page.transactions.some(tx => tx.invalidations.some(kind => !issueListSkipsInvalidation(kind)))) return false
  if (!page.transactions.every(({ invalidations, removals }) => !removals.length && invalidations.every(issueListKeepsRowsThrough))) return false
  const [metadata, issues] = page.revision.split(':')
  const [previousMetadata, previousIssues] = meta.resume.revision.split(':')
  if (!decimal(metadata) || !decimal(issues) || !decimal(previousMetadata) || !decimal(previousIssues)) return false
  // A transaction advances each part of the revision at most once. A project or
  // label write advances both: the directory and the issue counts it feeds. A
  // larger advance means a write this page does not show, which may have
  // removed a row.
  const transactions = BigInt(page.transactions.length)
  const advanced = (now: string, before: string) => BigInt(now) >= BigInt(before) && BigInt(now) - BigInt(before) <= transactions
  return advanced(metadata, previousMetadata) && advanced(issues, previousIssues)
}

async function loadIssues(scope: Scope, manifest: IssueManifest, signal?: AbortSignal) {
  const rows = new Map<string, LocalRow>()
  let bytes = 0
  let cursor = ''
  for (let pageNumber = 0; pageNumber < 10_000; pageNumber++) {
    const { url, init } = endpoint(scope, 'records', {
      kind: 'issues', authzEpoch: manifest.authzEpoch, revision: manifest.revision, onStale: 'reset', limit: '100', ...(cursor ? { cursor } : {}),
    }, signal)
    const wire = await requestRetryingBusy<{ resyncRequired: true } | {
      items: SyncWireRecord[]
      authzEpoch: string; revision: string; hasMore: boolean; next: string
      resyncRequired?: false
    }>(url, init)
    // Discard all pages from this checkpoint and reacquire the manifest.
    if (wire.resyncRequired === true) throw new LocalStoreRefreshRequired('checkpoint-changed', 'Issue bootstrap checkpoint changed while paging')
    if (wire.authzEpoch !== manifest.authzEpoch) throw new LocalStoreReset('authority-changed', 'Issue bootstrap authority changed while paging')
    if (!Array.isArray(wire.items) || wire.revision !== manifest.revision) throw new LocalStoreReset('checkpoint-changed', 'Issue bootstrap changed while paging')
    const page = modelRecordPage(wire)
    for (const { key, value, version, completeness } of page.items) {
      if (key.kind !== 'issue' || rows.has(key.id) || !value || completeness !== 'summary') throw new LocalStoreReset('invalid-record', 'Invalid issue bootstrap page')
      const row = projectLocalIssueRecord(key.id, value, manifest.head, version)
      rows.set(key.id, row)
      bytes += localRowBytes(row)
    }
    if (bytes > LOCAL_STORE_BUDGET) throw new LocalStoreReset('quota', 'Issue bootstrap exceeds budget')
    if (!page.hasMore) return rows
    if (!page.next || page.next === cursor) throw new LocalStoreReset('journal-invalid', 'Issue bootstrap did not advance')
    cursor = page.next
  }
  throw new LocalStoreReset('quota', 'Issue bootstrap exceeded page limit')
}

async function renderWorkspace(db: LocalStoreDB, checkpoint: LocalMeta, seeded = false) {
  return workspaceView(db, checkpoint, await db.readIssueWorkspace(checkpoint), seeded)
}

function workspaceView(db: LocalStoreDB, checkpoint: LocalMeta, view: Awaited<ReturnType<LocalStoreDB['readIssueWorkspace']>>, seeded = false) {
  if (!view || !db.valid) return undefined
  const data = { ...view.directory, issues: view.issues }
  data.issueSlasUnavailable = !Object.hasOwn(data.settings ?? {}, 'sla') || (!data.issueSlas.length && slaFeatureEnabled(data))
  confirmed.set(data, { checkpoint, seeded })
  return data
}

async function loadDirectory(scope: Scope, signal?: AbortSignal) {
  const { fetchBootstrap } = await import('./api')
  const data = await fetchBootstrap(scope.workspaceKey, undefined, signal, true)
  const authority = localStoreBootstrap(data)?.authority
  if (!authority || authority.viewerId !== scope.viewerId || authority.workspaceId !== scope.workspaceId) {
    throw new LocalStoreRefreshRequired('authority-changed', 'Directory authority changed')
  }
  return { directory: listDirectory(data), authority }
}

async function seedWorkspace(scope: Scope, started: number, signal?: AbortSignal) {
  const manifest = await readLocalIssueManifest(scope, 'startup', signal)
  signal?.throwIfAborted()
  // The local workspace view materializes every issue. Keep that startup
  // optimization for small collections and use server paging above its limit.
  if (manifest.issueCount! > LOCAL_STARTUP_ISSUE_LIMIT) return undefined
  // Retire the old grant before loading the directory. Its bootstrap also
  // checks authority and would otherwise advance this seed's generation.
  const current = await retainLocalStoreAuthority(manifest, scope.workspaceKey, started)
  if (current === undefined) return undefined
  const { directory, authority } = await loadDirectory(scope, signal)
  signal?.throwIfAborted()
  if (authority.authzEpoch !== manifest.authzEpoch || authority.head !== manifest.head) {
    throw new LocalStoreRefreshRequired('checkpoint-changed', 'Directory checkpoint changed')
  }
  // Complete the browser's initial preference write before paging and
  // presenting a baseline that the write would immediately invalidate.
  const { saveBrowserTimeZone } = await import('@/hooks/use-browser-timezone')
  const settings = await saveBrowserTimeZone(scope.workspaceKey, scope.viewerId, directory.userSettings[scope.viewerId]?.timezone)?.catch(() => undefined)
  if (settings) throw new LocalStoreRefreshRequired('checkpoint-changed', 'Browser timezone saved during bootstrap')
  signal?.throwIfAborted()
  if (current !== localStoreGeneration()) return undefined
  // allow-post-write-read: a saved timezone restarts bootstrap before reaching these baseline reads
  const issues = await loadIssues(scope, manifest, signal)
  directory.issueSlas = directory.issueSlas.filter(sla => issues.has(sla.issueId))
  // allow-post-write-read: only needed to verify the checkpoint of the baseline just loaded
  const page = await readLocalIssueChanges(scope, manifest, signal)
  if (page.next !== manifest.head || page.revision !== manifest.revision) throw new LocalStoreRefreshRequired('checkpoint-changed', 'Workspace changed during bootstrap')
  const db = await LocalStoreDB.open(manifest, scope.workspaceKey, current)
  if (!db) return undefined
  try {
    const collections: LocalCollections = new Map(localKinds.map(kind => [kind,
      kind === 'issue' ? issues : projectLocalCollection(directory, kind, manifest.head),
    ]))
    let bytes = JSON.stringify(directory).length * 2
    let issueFingerprint = 0
    for (const [kind, rows] of collections) for (const row of rows.values()) {
      if (kind === 'issue') {
        const fingerprint = localRowFingerprint(row)
        issueFingerprint ^= fingerprint.hash
        bytes += fingerprint.bytes
      } else bytes += localRowBytes(row)
    }
    if (bytes > LOCAL_STORE_BUDGET) {
      markLocalStoreErase('quota')
      return undefined
    }
    const now = Date.now()
    const previous = await db.readMeta()
    const metadata = {
      build: localStoreBuildId(), baseline: crypto.randomUUID(), workspaceKey: scope.workspaceKey,
      bootstrapAt: now, lastAccessAt: now, fullCollections: ['issue' as const], bytes,
      resume: { schema: 2 as const, revision: page.revision, eventCursor: page.eventCursor, issueCount: issues.size, issueFingerprint },
    }
    const checkpoint = await db.writeWithinBudget(bytes - (previous?.bytes ?? 0), budget => {
      signal?.throwIfAborted()
      return db.seed(manifest, metadata, collections, previous, directory, budget)
    })
    issues.clear()
    if (checkpoint) {
      db.rememberHead(checkpoint)
      return await renderWorkspace(db, checkpoint, true)
    }
  } finally { db.close() }
}

/** Validate the whole change set before either displaying or committing it. */
export async function readLocalIssueDelta(meta: LocalMeta, signal?: AbortSignal, firstPage?: Promise<JournalPage | undefined>) {
  const writes = new Map<string, LocalChange>()
  let checkpoint = meta
  // Each skipped invalidation (a Pulse delivery cursor or a document write)
  // advances the metadata revision by one transaction.
  let skippedMetadataWrites = 0n
  let staleDirectory = meta.resume?.staleDirectory
  for (let pageNumber = 0; pageNumber < 100; pageNumber++) {
    const prefetched = pageNumber === 0 ? await firstPage : undefined
    const page = prefetched ?? await readLocalIssueChanges(meta, checkpoint, signal)
    if (pageNumber === 0 && onlyDirectoryChanged(page, meta)) {
      // Verify the cursors, transaction order and records before retaining the mounted view.
      planLocalChanges({ ...page, transactions: page.transactions.map(tx => ({ ...tx, invalidations: [] })) }, meta.head, meta.authzEpoch, true)
      throw new LocalStoreViewRefresh(page.head, page.revision)
    }
    const delta = planIssueChanges(page, checkpoint)
    // planIssueChanges accepted only invalidations that the issue list skips.
    for (const { invalidations } of page.transactions) {
      if (invalidations.length) skippedMetadataWrites++
      if (invalidations.some(issueListDirectoryOnly)) staleDirectory = true
    }
    for (const change of delta) writes.set(change.id, change)
    const stamp = { revision: page.revision, eventCursor: page.eventCursor, ...(staleDirectory && { staleDirectory }) }
    checkpoint = { ...checkpoint, head: page.next, resume: { ...meta.resume!, ...stamp } }
    if (page.hasMore) continue
    signal?.throwIfAborted()
    const metadataRevision = (revision: string) => BigInt(revision.split(':')[0])
    if (metadataRevision(page.revision) - metadataRevision(meta.resume!.revision) !== skippedMetadataWrites) {
      throw new LocalStoreRefreshRequired('directory-changed', 'Workspace directory changed')
    }
    return { changes: [...writes.values()], head: page.next, stamp }
  }
  throw new LocalStoreRefreshRequired('quota', 'Issue catch-up exceeded page limit')
}

export async function catchUpLocalIssues(db: LocalStoreDB, meta: LocalMeta, signal?: AbortSignal, budget = LOCAL_STORE_BUDGET, firstPage?: Promise<JournalPage | undefined>) {
  const { changes, head, stamp } = await readLocalIssueDelta(meta, signal, firstPage)
  signal?.throwIfAborted()
  if (!changes.length && head === meta.head && stamp.revision === meta.resume?.revision && stamp.eventCursor === meta.resume.eventCursor) {
    db.rememberHead(meta)
    return db.valid ? { checkpoint: meta, changes } : undefined
  }
  const growth = changes.reduce((sum, change) => sum + (change.row ? localRowBytes(change.row) : 0), 0)
  let started = performance.now()
  let committed: LocalMeta | undefined
  try {
    committed = await db.writeWithinBudget(growth, available => {
      signal?.throwIfAborted()
      started = performance.now()
      return db.applyIssues(meta, head, stamp, changes, available)
    }, budget)
  } catch (error) {
    if (!isLocalStoreQuotaError(error)) throw error
    throw new LocalStoreReset('quota', 'Unable to write the local issue store after eviction')
  }
  if (committed) db.rememberHead(committed)
  if (committed && changes.length) performance.measure('flow:local-store:delta-write', { start: started })
  return committed ? { checkpoint: committed, changes } : undefined
}

async function resumeWorkspace(scope: Scope, signal?: AbortSignal) {
  // The localStorage hint may lag a commit. Only use its response when the
  // real IndexedDB checkpoint independently agrees with the requested one.
  const hint = retainedLocalHead(scope.viewerId, scope.workspaceId, scope.workspaceKey)
  const firstPage = hint && readLocalIssueChanges(scope, hint, signal).catch(error => ({ error }))
  const db = await LocalStoreDB.openRetained(scope.viewerId, scope.workspaceId, scope.workspaceKey, localStoreGeneration())
  if (!db) return undefined
  let baseline: LocalMeta | undefined
  try {
    for (let attempt = 0; attempt < 3 && db.valid; attempt++) {
      signal?.throwIfAborted()
      const startup = await db.readIssueStartup()
      baseline = startup?.meta
      if (!baseline?.resume) break
      if (baseline.resume.issueCount > LOCAL_STARTUP_ISSUE_LIMIT) return undefined
      if (baseline.resume.schema !== 2) {
        markLocalStoreErase('schema-mismatch')
        return undefined
      }
      // The stored documents missed changes that only the closed page's realtime stream applied.
      if (baseline.resume.staleDirectory) throw new LocalStoreRefreshRequired('directory-changed', 'Stored directory documents are stale')
      const reused = attempt === 0 && hint?.head === baseline.head && hint.authzEpoch === baseline.authzEpoch ? firstPage?.then(page => {
        if ('error' in page) throw page.error
        return page
      }) : undefined
      const caughtUp = await catchUpLocalIssues(db, baseline, signal, LOCAL_STORE_BUDGET, reused)
      if ((caughtUp?.checkpoint.resume?.issueCount ?? 0) > LOCAL_STARTUP_ISSUE_LIMIT) return undefined
      const restored = caughtUp && (caughtUp.checkpoint === baseline && startup?.view
        ? workspaceView(db, baseline, startup.view) : await renderWorkspace(db, caughtUp.checkpoint))
      if (restored) return restored
    }
    if (baseline?.resume && !signal?.aborted) markLocalStoreErase('checkpoint-changed')
  } catch (error) {
    if (signal?.aborted || error instanceof ApiError && [401, 404].includes(error.status)) throw error
    if (error instanceof LocalStoreReset || isLocalStoreQuotaError(error)) {
      // A new manifest decides whether to replace the baseline or revoke the
      // database. The outbox belongs to the authorization, not the baseline.
      if (baseline && db.valid) await db.invalidateReadModel(baseline, localStoreEraseReason(error))
      performance.mark('flow:local-store:resync')
    } else if (error instanceof ApiError && [400, 403].includes(error.status)) {
      await db.discard(error.status === 403 ? 'access-revoked' : 'journal-invalid')
      performance.mark('flow:local-store:resync')
    } else markLocalStoreErase('network-fallback')
  } finally { db.close() }
}

let startupResume: { scope: Scope; valid: () => boolean; request: Promise<BootstrapData | undefined> } | undefined

export function preloadLocalWorkspace(workspaceKey: string) {
  if (typeof indexedDB === 'undefined') return
  const remembered = readRememberedWorkspace()
  if (remembered?.workspaceKey !== workspaceKey) return
  const workspaceId = retainedLocalWorkspaceId(remembered.viewerId, workspaceKey)
  if (!workspaceId) return
  // The journal authenticates the session and epoch. The account still has
  // to confirm the viewer and workspace before the app can use the view.
  const scope = { viewerId: remembered.viewerId, workspaceId, workspaceKey }
  const index = retainedLocalAuthority(scope.viewerId, workspaceId, workspaceKey)
  if (!index) return
  const generation = localStoreGeneration()
  const valid = () => generation === localStoreGeneration() &&
    retainedLocalAuthority(scope.viewerId, workspaceId, workspaceKey)?.token === index.token
  const controller = new AbortController()
  const timer = setTimeout(() => controller.abort(), 5_000)
  const request = resumeWorkspace(scope, controller.signal).finally(() => clearTimeout(timer))
  void request.catch(() => {})
  startupResume = { scope, valid, request }
  return true
}

export async function authorizedPreload(account: AccountBootstrap, workspaceKey: string) {
  const early = startupResume
  if (!early || early.scope.viewerId !== account.viewer.id || early.scope.workspaceKey !== workspaceKey ||
      !account.workspaces.some(({ workspace }) => workspace.id === early.scope.workspaceId && workspace.urlKey === workspaceKey)) return undefined
  const result = await early.request.catch(() => undefined)
  const checkpoint = result && localStoreLoadedWorkspace(result)?.checkpoint
  if (!result || !checkpoint?.resume || !early.valid()) return undefined
  return { data: result, checkpoint, valid: early.valid, consume: () => {
    if (startupResume !== early || !early.valid()) return false
    startupResume = undefined
    performance.mark('flow:local-store:resume')
    return true
  } }
}

export async function prepareLocalStartup(ready: Promise<{ session: AuthSession; account: AccountBootstrap }>, workspaceKey: string) {
  if (!startupResume) return undefined
  const { session, account } = await ready
  await clearUnlistedLocalStores(session.user.id, account.workspaces.map(item => item.workspace))
  if (session.user.id !== account.viewer.id) return undefined
  const resume = await authorizedPreload(account, workspaceKey)
  return resume && { session, account, ...resume }
}

export type LocalStartup = NonNullable<Awaited<ReturnType<typeof prepareLocalStartup>>>

export function localStoreCursor(checkpoint?: LocalMeta) {
  if (!checkpoint?.resume) return undefined
  return { viewerId: checkpoint.viewerId, workspaceKey: checkpoint.workspaceKey, workspaceId: checkpoint.workspaceId, cursor: checkpoint.resume.eventCursor, baseline: checkpoint.baseline }
}

export async function loadLocalWorkspace(account: AccountBootstrap | null, workspaceKey: string, signal?: AbortSignal) {
  const workspace = account?.workspaces.find(item => item.workspace.urlKey === workspaceKey)?.workspace
  if (!account || !workspace) return undefined
  if (typeof indexedDB === 'undefined') {
    markLocalStoreErase('idb-error')
    return undefined
  }
  const scope = { viewerId: account.viewer.id, workspaceId: workspace.id, workspaceKey }
  const early = startupResume
  startupResume = undefined
  let restored: BootstrapData | undefined
  try {
    if (early && early.scope.viewerId === scope.viewerId && early.scope.workspaceId === scope.workspaceId && early.scope.workspaceKey === workspaceKey) {
      const result = await early.request
      if (early.valid()) restored = result
    } else restored = await resumeWorkspace(scope, signal)
  } catch (error) {
    if (signal?.aborted || error instanceof ApiError && error.status === 401) throw error
    if (error instanceof ApiError && error.status === 404) return undefined
  }
  signal?.throwIfAborted()
  if (restored) {
    performance.mark('flow:local-store:resume')
    return restored
  }
  for (let attempt = 0; attempt < 3; attempt++) {
    try {
      const seeded = await seedWorkspace(scope, localStoreGeneration(), signal)
      if (!seeded) markLocalStoreErase('network-fallback')
      return seeded
    }
    catch (error) {
      if (signal?.aborted || error instanceof ApiError && error.status === 401) throw error
      // An intervening write can invalidate a page without revoking access.
      if (!(error instanceof LocalStoreRefreshRequired || error instanceof ApiError && error.status === 409) || attempt === 2) {
        markLocalStoreErase(error instanceof LocalStoreReset ? error.reason : 'network-fallback')
        return undefined
      }
    }
  }
}
