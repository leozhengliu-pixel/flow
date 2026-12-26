import { fetchBootstrap, getDocument } from '@/lib/api'
import { ApiError, request, withReadCancellation } from '@/lib/api-client'
import { findTrashedDocument } from '@/components/documents/document-trash'
import { fetchSurfaceBootstrap, syncClientFor, SyncProtocolUnavailable, SyncResetRequired, type SyncClient, type SyncSurface } from '@/lib/sync-client'
import type { AppRoute } from '@/lib/app-routes'
import type { BootstrapData, Comment, DocumentRevision, FlowDocument, Project, SyncManifest, SyncPageRequest, TrashEntry, User, WorkspaceMember } from '@/types/flow'
import type { QueryWindow } from '@/lib/query-window-store'
import { findDocumentBySlugSuffix } from '@/lib/document-slug'
import { modelRecordKind } from '@/lib/sync-wire'
import { openResourceClient, readResourceCollection, readResourceDirectory, resourceEndpointUnavailable } from '@/lib/resource-window-transport'
import { removeDocument, upsertDocument } from '@/lib/realtime-entity-sync'
import { documentContentPending } from '@/lib/resource-bodies'

type DocumentRoute = Extract<AppRoute, { kind: 'document' }>
const missingDocumentRoute = Symbol('missingDocumentRoute')
type ResourceBootstrapData = BootstrapData & { [missingDocumentRoute]?: DocumentRoute }

export function openResourceDocumentMissing(data: ResourceBootstrapData | null | undefined, route: AppRoute) {
  return data?.[missingDocumentRoute] === route
}

const documentRefreshes = new WeakMap<SyncClient, Map<string, Promise<LoadedResourceDocument>>>()

export function resourceRefreshPending(client?: SyncClient): boolean {
  return Boolean(client && documentRefreshes.has(client))
}

export function resourceSyncSurface(route: AppRoute): SyncSurface | undefined {
  if (route.kind === 'document') return 'document-detail'
  if (route.kind === 'issue') return 'issue-detail'
  if (route.kind === 'team-documents') return 'document-directory'
  if (route.kind === 'team-archive' && route.tab.startsWith('recently-deleted')) return 'trash-directory'
  if (route.kind === 'workspace-members' || route.kind === 'settings' && route.page === 'members') return 'people-directory'
  return undefined
}

/** A loaded page is not an authoritative set of everything matching a query. */
export function resourceSelection(window: QueryWindow | undefined, selectedIds?: readonly string[]) {
  const loadedIds = (window?.keys ?? []).map(key => (JSON.parse(key) as [string, string])[1])
  const selected = selectedIds ? [...new Set(selectedIds)] : undefined
  return {
    loadedIds,
    selectedIds: selected,
    completeIds: window?.completeness === 'complete' ? loadedIds : undefined,
    allSelected: selected !== undefined && window?.completeness === 'complete' && loadedIds.length > 0 && loadedIds.every(id => selected.includes(id)),
  }
}

export function resourceWindowDocuments(data: BootstrapData, documents: FlowDocument[]): FlowDocument[] {
  const client = syncClientFor(data)
  const window = client?.surface === 'document-directory' ? client.windows.get({ kind: 'document' }) : undefined
  if (window?.completeness !== 'complete') return documents
  const ids = new Set(resourceSelection(window).loadedIds)
  return documents.filter(document => ids.has(document.id))
}

/** Local grouping, counts and select-all require the complete summary set, not just the first page. */
export async function loadResourceSummaries(data: BootstrapData, query: SyncPageRequest, signal?: AbortSignal): Promise<BootstrapData> {
  const client = syncClientFor(data)
  if (!client) return data
  let cursor: string | undefined
  for (let pages = 0; pages < 100; pages++) {
    signal?.throwIfAborted()
    const window = await client.readWindow({ ...query, limit: 100, maxBytes: 256 * 1024, cursor }, signal)
    signal?.throwIfAborted()
    for (const token of window.keys) {
      const [kind, id] = JSON.parse(token) as [string, string]
      if (kind !== modelRecordKind(query.kind)) throw new SyncProtocolUnavailable('Resource page returned another collection')
      const record = client.get({ kind, id })
      if (!record?.value || record.completeness === 'omitted' || record.completeness === 'deleted') throw new SyncProtocolUnavailable('Resource summary requires the legacy adapter')
    }
    if (window.completeness === 'complete') return client.adapt(data)
    if (!window.next || window.next === cursor) throw new SyncProtocolUnavailable('Resource window did not advance')
    cursor = window.next
  }
  throw new SyncProtocolUnavailable('Complete selection exceeds the resource window budget')
}

export async function fetchResourceSurfaceBootstrap(workspaceKey: string, surface: SyncSurface | undefined, legacy: () => Promise<BootstrapData>, signal?: AbortSignal, quiet?: boolean, openDocument?: () => DocumentRoute | undefined, onManifest?: (manifest?: SyncManifest) => void): Promise<BootstrapData> {
  const withDocument = (data: BootstrapData) => loadOpenResourceDocument(data, openDocument, signal)
  if (surface === 'people-directory' || surface === 'document-detail' || surface === 'document-directory' || surface === 'trash-directory') {
    for (let accessAttempt = 0, headAdvanceRetry = 0; ; ) {
      let client: SyncClient | undefined
      try {
        client = await openResourceClient(workspaceKey, surface, signal, quiet)
        onManifest?.(client.manifest)
        const activeSignal = client.requestSignal(signal)
        let data = client.adapt()
        const directory = await readResourceDirectory(data, activeSignal)
        data = { ...data, ...directory }
        // Users include presentation fields not carried by membership records.
        const collections = surface === 'document-detail' ? ['user', 'initiative', 'cycle'] : ['user', 'project', 'initiative', 'cycle']
        for (const kind of collections) data = await loadResourceSummaries(data, { kind }, activeSignal)
        if (surface === 'document-directory') data = await loadResourceSummaries(data, { kind: 'document' }, activeSignal)
        if (surface === 'trash-directory') data = { ...data, trash: await readResourceCollection<TrashEntry>(workspaceKey, 'trash', activeSignal, '', client.manifest.authzEpoch) }
        await client.catchUp(undefined, activeSignal)
        data = client.adapt(data)
        return surface === 'document-detail' ? await withDocument(data) : data
      } catch (error) {
        client?.dispose()
        if (signal?.aborted) throw error
        const response = error instanceof SyncResetRequired ? error.cause : error
        const status = response instanceof ApiError ? response.status : undefined
        if (status === 401) throw response
        // Concurrent writes within the same epoch advance head without revoking access; keep retrying
        // until the burst settles, while bounding 403/409/epoch denials at three attempts.
        const headAdvanceOnly = error instanceof SyncResetRequired && !(error instanceof SyncProtocolUnavailable) && status === undefined && error.message === 'Sync baseline expired'
        // A retry or compatibility read can take time. Retire the previous
        // view immediately unless the server only advanced the same epoch.
        if (!headAdvanceOnly) onManifest?.()
        if (headAdvanceOnly) {
          if (++headAdvanceRetry < 8) continue
        } else if ((status === 403 || status === 409 || error instanceof SyncResetRequired && !(error instanceof SyncProtocolUnavailable)) && ++accessAttempt < 3) {
          continue
        }
        if (status === 403) throw response
        if (status !== 409 && !(error instanceof SyncProtocolUnavailable) && !resourceEndpointUnavailable(error)) throw error
        if (surface === 'document-detail' && !client && status !== 409) {
          const data = await fetchSurfaceBootstrap(workspaceKey, surface, legacy, signal, quiet)
          try { return await withDocument(data) }
          catch (readError) {
            syncClientFor(data)?.dispose()
            if (signal?.aborted || !(readError instanceof SyncResetRequired)) throw readError
          }
        }
        return legacy().then(withDocument)
      }
    }
  }
  return fetchSurfaceBootstrap(workspaceKey, surface, legacy, signal, quiet).then(withDocument)
}

/** Publish the directory with the authorized body so replacing a snapshot keeps the editor mounted. */
export async function loadOpenResourceDocument(data: BootstrapData, openDocument?: () => DocumentRoute | undefined, signal = new AbortController().signal): Promise<ResourceBootstrapData> {
  const route = openDocument?.()
  if (!route) return data
  const ref = route.documentSlugId
  try {
    const loaded = await loadResourceDocument(data, ref, signal)
    return route === openDocument?.() ? applyResourceDocument(data, loaded) : data
  } catch (error) {
    if (!(error instanceof ApiError && [403, 404].includes(error.status))) throw error
    if (route !== openDocument?.()) return data
    const trashed = resourceTrashedDocument(data.trash, ref)
    const document = trashed?.document ?? data.documents.find(item => item.slugId === ref || item.id === ref) ?? findDocumentBySlugSuffix(data.documents, ref)
    const next = document ? removeDocument(data, document.id) : data
    // Carry the authoritative refusal with the snapshot for this navigation.
    return { ...next, [missingDocumentRoute]: route, ...(trashed && { trash: next.trash.filter(entry => entry.id !== trashed.entry.id) }) }
  }
}

/** Rebuild an expired baseline with the open document and its authorized comments. */
export async function refreshResourceDocumentBaseline(data: BootstrapData, ref: string, signal: AbortSignal): Promise<BootstrapData> {
  const workspace = data.workspace.urlKey
  const next = await fetchResourceSurfaceBootstrap(workspace, 'document-detail', () => fetchBootstrap(workspace, undefined, signal, true), signal, true)
  const client = syncClientFor(next)
  try {
    if (next.viewer.id !== data.viewer.id || next.workspace.id !== data.workspace.id) throw new SyncResetRequired('Document scope changed during refresh')
    const loaded = await loadResourceDocument(next, ref, signal)
    if (loaded.entry) return applyResourceDocument(next, loaded)
    const comments = await loadResourceComments(workspace, loaded.document.id, signal)
    signal.throwIfAborted()
    const refreshed = applyResourceDocument(next, loaded)
    return { ...refreshed, comments: { ...refreshed.comments, [loaded.document.id]: comments } }
  } catch (error) {
    client?.dispose()
    throw error
  }
}

/** Revalidate the open document in its current scope without reloading the directory. */
export function refreshResourceDocument(data: BootstrapData, documentId: string, signal: AbortSignal): Promise<LoadedResourceDocument> {
  const previous = syncClientFor(data)
  if (!previous) return loadResourceDocument(data, documentId, signal, true)
  const refreshes = documentRefreshes.get(previous) ?? new Map<string, Promise<LoadedResourceDocument>>()
  const existing = refreshes.get(documentId)
  if (existing) return existing
  const controller = new AbortController()
  const pending = loadResourceDocument(data, documentId, withReadCancellation(signal, controller.signal), true).finally(() => {
    controller.abort()
    refreshes.delete(documentId)
    if (refreshes.size === 0) documentRefreshes.delete(previous)
  })
  refreshes.set(documentId, pending)
  documentRefreshes.set(previous, refreshes)
  return pending
}

type LoadedResourceDocument = { document: FlowDocument; entry?: TrashEntry; projects?: Project[] }

export function applyResourceDocument(data: BootstrapData, { document, entry, projects }: LoadedResourceDocument): BootstrapData {
  const mergeProjects = (next: BootstrapData) => projects?.length
    ? { ...next, projects: [...next.projects, ...projects.filter(project => !next.projects.some(item => item.id === project.id))] }
    : next
  if (entry) {
    const live = data.documents?.find(item => item.id === document.id)
    if ((live?.version ?? 0) > (document.version ?? 0)) return data
    const trash = (data.trash ?? []).filter(item => item.resourceType !== 'document' || item.resourceId !== document.id)
    return mergeProjects({ ...removeDocument(data, document.id), trash: [entry, ...trash] })
  }
  const deleted = resourceTrashedDocument(data.trash, document.id)
  if (deleted && (deleted.document.version ?? 0) >= (document.version ?? 0)) return data
  const client = syncClientFor(data)
  const current = mergeProjects(client ? client.adapt(data) : upsertDocument(data, document))
  if (!deleted) return current
  return { ...current, trash: data.trash.filter(item => item.resourceType !== 'document' || item.resourceId !== document.id) }
}

export function resourceWindowStale(client: SyncClient): boolean {
  const kind = client.surface === 'document-directory' ? 'document' : client.surface === 'people-directory' ? 'user' : undefined
  return Boolean(kind && client.windows.get({ kind })?.completeness === 'stale')
}

export function documentBodyLoaded(data: BootstrapData, document: FlowDocument): boolean {
  if (!Object.hasOwn(document, 'content') || typeof document.content !== 'string') return false
  if (document.deletedAt) {
    const entry = data.trash.find(item => item.resourceType === 'document' && item.resourceId === document.id)
    let payload = entry?.payload
    if (typeof payload === 'string') { try { payload = JSON.parse(payload) } catch { return false } }
    return Boolean(payload && typeof payload === 'object' && 'content' in payload && typeof payload.content === 'string')
  }
  const client = syncClientFor(data)
  if (!client) return !data.resourceDetailsOmitted && !documentContentPending(document)
  const key = { kind: 'document', id: document.id }
  const record = client.get(key)
  return record?.completeness === 'detail' || record?.completeness === 'stale' && Boolean(client.getDetail(key))
}

export function resourceTrashedDocument(trash: TrashEntry[] | undefined, slug: string) {
  let match = findTrashedDocument(trash, slug)
  if (!match) {
    const candidates = (trash ?? []).flatMap(entry => {
      const candidate = findTrashedDocument([entry], entry.resourceId)
      return candidate ? [candidate] : []
    })
    const document = findDocumentBySlugSuffix(candidates.map(item => item.document), slug)
    match = document ? candidates.find(item => item.document.id === document.id) : undefined
  }
  return match && { ...match, document: { ...match.document, deletedAt: match.entry.deletedAt } }
}

export async function resourceDocumentForAction(data: BootstrapData, document: FlowDocument): Promise<FlowDocument> {
  if (documentBodyLoaded(data, document)) return document
  const controller = new AbortController()
  const client = syncClientFor(data)
  const signal = client?.requestSignal(controller.signal) ?? controller.signal
  try {
    if (document.deletedAt) return (await loadResourceDocument(data, document.id, signal)).document
    const record = client ? await client.readDetail({ kind: 'document', id: document.id }, signal, true) : undefined
    if (client && (!record || record.completeness === 'deleted')) throw new ApiError('Document not found', 404)
    // A legal body can exceed the batch budget; its existing detail endpoint remains complete.
    const loaded = record?.completeness === 'detail' ? record.value as unknown as FlowDocument : await getDocument(document.id, signal, data.workspace.urlKey)
    signal.throwIfAborted()
    if (!Object.hasOwn(loaded, 'content') || loaded.deletedAt) throw new Error('Document body is unavailable')
    return loaded
  } catch (error) {
    if (client && !client.disposed && error instanceof ApiError && [401, 403, 404].includes(error.status)) client.requestReset()
    // The action supplies its existing translated failure message.
    throw new Error('', { cause: error })
  } finally { controller.abort() }
}

/** Resolve the document first, then select its single trash entry when deleted. */
export async function loadResourceDocument(data: BootstrapData, slug: string, signal: AbortSignal, refresh = false): Promise<LoadedResourceDocument> {
  const client = syncClientFor(data)
  const activeSignal = client?.requestSignal(signal) ?? signal
  const document = client ? await client.loadDocument(slug, activeSignal, refresh) : await getDocument(slug, activeSignal, data.workspace.urlKey)
  if (document.deletedAt) {
    const candidate = resourceTrashedDocument(data.trash, document.id)
    const known = candidate && candidate.entry.deletedAt === document.deletedAt && documentBodyLoaded(data, candidate.document) ? candidate : undefined
    const trash = known ? undefined : await loadResourceTrash(data.workspace.urlKey, activeSignal, document.id, !client?.manifest.capabilities.includes('resource-windows'))
    const trashed = known ?? resourceTrashedDocument(trash, document.id)
    if (!trashed) throw new ApiError('Document not found', 404)
    if (!documentBodyLoaded({ ...data, trash: [trashed.entry] }, trashed.document)) throw new ApiError('Document not found', 404)
    const projects = await loadDocumentProjects(data, trashed.document, activeSignal)
    return { document: trashed.document, entry: trashed.entry, projects }
  }
  const projects = await loadDocumentProjects(data, document, activeSignal)
  return { document, projects }
}

async function loadDocumentProjects(data: BootstrapData, document: FlowDocument, signal: AbortSignal): Promise<Project[] | undefined> {
  if (syncClientFor(data)?.surface !== 'document-detail') return
  const projects: Project[] = []
  for (const id of new Set(document.projectIds)) {
    if (data.projects.some(project => project.id === id)) continue
    try {
      projects.push(await request<Project>(`/api/projects/${encodeURIComponent(id)}`, { signal, headers: { 'X-Workspace-Key': data.workspace.urlKey } }))
    } catch (error) {
      if (!(error instanceof ApiError && [403, 404].includes(error.status))) throw error
    }
  }
  return projects
}

export function loadResourceComments(workspaceKey: string, documentId: string, signal: AbortSignal): Promise<Comment[]> {
  return request(`/api/documents/${encodeURIComponent(documentId)}/comments`, { signal, headers: { 'X-Workspace-Key': workspaceKey } })
}

export async function loadResourceTrash(workspaceKey: string, signal: AbortSignal, resourceId?: string, allowLegacy = true): Promise<TrashEntry[]> {
  try {
    if (resourceId) return [await request<TrashEntry>(`/api/resource-windows/trash?resourceId=${encodeURIComponent(resourceId)}`, { signal, headers: { 'X-Workspace-Key': workspaceKey } })]
    return await readResourceCollection<TrashEntry>(workspaceKey, 'trash', signal)
  } catch (error) {
    if (!allowLegacy || !resourceEndpointUnavailable(error)) throw error
    return (await fetchBootstrap(workspaceKey, undefined, signal)).trash
  }
}

export async function loadResourceMembers(data: BootstrapData, signal: AbortSignal): Promise<WorkspaceMember[]> {
  const client = syncClientFor(data)
  if (client?.manifest.capabilities.includes('resource-windows') || client && Array.isArray(client.manifest.core.members)) return data.members
  try { return await readResourceCollection<WorkspaceMember>(data.workspace.urlKey, 'members', signal, '', data.sync?.authzEpoch) }
  catch (error) { if (!resourceEndpointUnavailable(error)) throw error; return (await fetchBootstrap(data.workspace.urlKey, undefined, signal)).members }
}

export function loadResourceRevisions(workspaceKey: string, documentId: string, signal: AbortSignal): Promise<DocumentRevision[]> {
  return request<{ nodes: DocumentRevision[] }>(`/api/documents/${encodeURIComponent(documentId)}/history?projection=summary&limit=200`, { signal, headers: { 'X-Workspace-Key': workspaceKey } }).then(page => page.nodes ?? [])
}

export function loadResourceRevision(workspaceKey: string, documentId: string, revisionId: string, signal: AbortSignal): Promise<DocumentRevision> {
  return request(`/api/documents/${encodeURIComponent(documentId)}/history/${encodeURIComponent(revisionId)}`, { signal, headers: { 'X-Workspace-Key': workspaceKey } })
}

export type PeopleWindow = { nodes: User[]; pageInfo: { hasNextPage: boolean; endCursor?: string | null } }

/** Authorized REST connections remain the compatibility transport for people. */
export function searchResourcePeople(workspaceKey: string, query: string, signal: AbortSignal, after?: string): Promise<PeopleWindow> {
  const params = new URLSearchParams({ first: '50' })
  if (after) params.set('after', after)
  if (query.trim()) params.set('filter', JSON.stringify({ or: ['name', 'displayName', 'username', 'email'].map(field => ({ [field]: { containsIgnoreCase: query.trim() } })) }))
  return request(`/api/users?${params}`, { signal, headers: { 'X-Workspace-Key': workspaceKey } })
}

export async function loadResourcePeople(workspaceKey: string, signal: AbortSignal, client?: SyncClient): Promise<User[]> {
  try { return await readResourceCollection<User>(workspaceKey, 'users', signal, '', client?.manifest.authzEpoch) }
  catch (error) { if (!resourceEndpointUnavailable(error)) throw error }
  if (client?.manifest.collections.user) return (await loadResourceSummaries(client.adapt(), { kind: 'user' }, signal)).users
  const people = new Map<string, User>()
  let after: string | undefined
  for (let pages = 0; pages < 100; pages++) {
    const page = await searchResourcePeople(workspaceKey, '', signal, after)
    for (const user of page.nodes) people.set(user.id, user)
    if (!page.pageInfo.hasNextPage) return [...people.values()]
    if (!page.pageInfo.endCursor || page.pageInfo.endCursor === after) throw new Error('People window did not advance')
    after = page.pageInfo.endCursor
  }
  // Do not turn a capped search pool into a complete people directory.
  const data = await fetchBootstrap(workspaceKey, undefined, signal)
  return data.users
}
