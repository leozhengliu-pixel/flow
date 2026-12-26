import { afterEach, describe, expect, it, vi } from 'vitest'
import { makeBootstrap, project, teammate, viewer } from '@/test/fixtures'
import { QueryWindowStore } from '@/lib/query-window-store'
import { SyncClient, SyncResetRequired } from '@/lib/sync-client'
import { ApiError } from '@/lib/api-client'
import { applyResourceDocument, documentBodyLoaded, fetchResourceSurfaceBootstrap, loadOpenResourceDocument, loadResourceDocument, loadResourceSummaries, openResourceDocumentMissing, refreshResourceDocument, refreshResourceDocumentBaseline, resourceDocumentForAction, resourceRefreshPending, resourceSelection, resourceSyncSurface, resourceTrashedDocument, resourceWindowDocuments, resourceWindowStale } from '@/lib/resource-window-adapters'
import { fetchResourceDocument } from '@/lib/resource-window-transport'
import type { FlowDocument, SyncManifest, SyncRecord } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchSyncManifest: vi.fn(), fetchSyncChanges: vi.fn(), fetchSyncRecords: vi.fn(), fetchSyncBatch: vi.fn(), fetchBootstrap: vi.fn(), getDocument: vi.fn(), request: vi.fn() }))
vi.mock('@/lib/api', () => api)
vi.mock('@/lib/api-client', async importOriginal => ({ ...await importOriginal<object>(), request: api.request }))
afterEach(() => { vi.resetAllMocks() })

const document = { id: 'doc', slugId: 'current-0123456789ab', title: 'Document', content: 'Saved body', contentState: '{"type":"doc"}', creator: makeBootstrap().viewer, revisions: [], projectIds: [], teamIds: [], subscriberIds: [], favorite: false, createdAt: '2026-11-12', updatedAt: '2026-11-12' } satisfies FlowDocument
function fixture(core = makeBootstrap(), point = false) {
  const manifest: SyncManifest = { schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, core, authzEpoch: 'epoch', head: '1', capabilities: ['sync-v2', 'resource-windows'], collections: { document: { revision: '1', complete: false } } }
  const page = vi.fn(), batch = vi.fn(), changes = vi.fn()
  const client = new SyncClient(manifest, core.workspace.urlKey, { page, batch, changes,
    document: point ? (ref, signal) => fetchResourceDocument(core.workspace.urlKey, ref, signal) : undefined,
  })
  return { client, manifest, page, batch, changes }
}
const row = (id: string, completeness: SyncRecord['completeness'] = 'summary'): SyncRecord => ({ key: { kind: 'document', id }, version: '1', completeness, value: { ...document, id, ...(completeness === 'summary' ? { content: undefined } : {}) } })

describe('resource windows', () => {
  const expired = { next: '2', head: '2', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: true }
  const directories = ['people-directory', 'document-directory', 'trash-directory'] as const
  it.each(directories)('keeps %s only for a bare, same-epoch head advance', async surface => {
    const { client, changes } = fixture()
    client.surface = surface
    client.onBaselineExpired = vi.fn(() => true)
    changes.mockResolvedValue(expired)
    await client.catchUp()
    expect(client.onBaselineExpired).toHaveBeenCalledOnce()
    expect(client.disposed).toBe(false)
    expect(client.head).toBe('1')
    expect(client.replacingBaseline).toBe(true)
    changes.mockResolvedValue({ ...expired, authzEpoch: 'changed' })
    await expect(client.catchUp()).rejects.toThrow(SyncResetRequired)
    expect(client.disposed).toBe(true)
  })

  it.each(['document-detail', 'issue-detail', 'projects-page', 'initiatives-page'] as const)(
    'never offers a directory replacement on %s', async surface => {
      const { client, changes } = fixture()
      client.surface = surface
      client.onBaselineExpired = vi.fn(() => true)
      changes.mockResolvedValue(expired)
      await expect(client.catchUp()).rejects.toThrow(SyncResetRequired)
      expect(client.disposed).toBe(true)
      expect(client.onBaselineExpired).not.toHaveBeenCalled()
    })

  for (const surface of directories) {
    it.each([
      ['other transport', {}], ['different epoch', { authzEpoch: 'changed' }], ['missing epoch', { authzEpoch: undefined }],
      ['backwards head', { head: '0', next: '0' }], ['unchanged head', { head: '1', next: '1' }],
      ['partial page', { next: '1' }], ['more pages', { hasMore: true }], ['transaction', { transactions: [{}] }],
    ] as const)(`drops ${surface} on %s`, async (reason, fields) => {
      const { client, changes } = fixture()
      client.surface = surface
      if (reason === 'other transport') client.manifest.capabilities = ['sync-v2']
      client.onBaselineExpired = vi.fn(() => true)
      changes.mockResolvedValue({ ...expired, ...fields })
      await expect(client.catchUp()).rejects.toThrow(SyncResetRequired)
      expect(client.disposed).toBe(true)
      expect(client.onBaselineExpired).not.toHaveBeenCalled()
    })

    it.each([401, 403, 404])(`drops ${surface} on a %s changes response`, async status => {
      const { client, changes } = fixture()
      client.surface = surface
      client.onBaselineExpired = vi.fn(() => true)
      changes.mockRejectedValue(new ApiError('Refused', status))
      await expect(client.catchUp()).rejects.toThrow(SyncResetRequired)
      expect(client.disposed).toBe(true)
      expect(client.onBaselineExpired).not.toHaveBeenCalled()
    })
  }

  it('does not retain a directory on a live frame', () => {
    const { client } = fixture()
    client.surface = 'people-directory'
    client.onBaselineExpired = vi.fn(() => true)
    expect(() => client.applyFrame(expired)).toThrow(SyncResetRequired)
    expect(client.disposed).toBe(true)
  })

  it('restarts initialization with fresh authority after a directory epoch changes', async () => {
    let manifests = 0
    let staleSignal: AbortSignal | undefined
    api.request.mockImplementation(async (path: string, options: { signal?: AbortSignal }) => {
      if (path.startsWith('/api/sync/manifest')) return { ...fixture().manifest, authzEpoch: `epoch-${++manifests}`, capabilities: ['resource-windows'] }
      if (path.startsWith('/api/resource-windows/') && manifests === 1) {
        staleSignal = options.signal
        throw new ApiError('Sync access changed; reload the manifest', 403)
      }
      if (path.startsWith('/api/sync/changes')) return { next: '1', head: '1', authzEpoch: `epoch-${manifests}`, transactions: [], hasMore: false, resyncRequired: false }
      return { items: [], next: '', hasMore: false, revision: '1', authzEpoch: `epoch-${manifests}` }
    })
    const legacy = vi.fn()
    const data = await fetchResourceSurfaceBootstrap('workspace', 'document-detail', legacy)
    expect(manifests).toBe(2)
    expect(staleSignal?.aborted).toBe(true)
    expect(data.sync?.authzEpoch).toBe('epoch-2')
    expect(legacy).not.toHaveBeenCalled()
  })

  it.each([401, 403])('never falls back to a compatibility people directory after authority denial %s', async status => {
    api.request.mockRejectedValue(new ApiError('Sync access changed; reload the manifest', status))
    const legacy = vi.fn()
    await expect(fetchResourceSurfaceBootstrap('workspace', 'people-directory', legacy)).rejects.toMatchObject({ status })
    expect(api.request).toHaveBeenCalledTimes(status === 401 ? 1 : 3)
    expect(legacy).not.toHaveBeenCalled()
  })

  it.each([401, 403, 409])('bounds recovery after a record read returns %s', async status => {
    const { manifest } = fixture()
    let manifests = 0
    api.request.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/sync/manifest')) return { ...manifest, authzEpoch: `epoch-${++manifests}`, capabilities: ['resource-windows'] }
      if (path.startsWith('/api/sync/records')) throw new ApiError('Read refused', status)
      return { items: [], next: '', hasMore: false, revision: '1', authzEpoch: `epoch-${manifests}` }
    })
    const legacy = vi.fn().mockResolvedValue(manifest.core)
    const request = fetchResourceSurfaceBootstrap('workspace', 'people-directory', legacy)
    if (status === 409) {
      expect(await request).toBe(manifest.core)
      expect(legacy).toHaveBeenCalledOnce()
    } else {
      await expect(request).rejects.toMatchObject({ status })
      expect(legacy).not.toHaveBeenCalled()
    }
    expect(manifests).toBe(status === 401 ? 1 : 3)
    expect(api.request.mock.calls.filter(([path]) => path.startsWith('/api/sync/records'))).toHaveLength(manifests)
  })

  it('selects authorized windows for document, trash and people directories', () => {
    expect(resourceSyncSurface({ kind: 'team-documents', workspaceSlug: 'workspace', teamKey: 'ENG' })).toBe('document-directory')
    expect(resourceSyncSurface({ kind: 'team-archive', workspaceSlug: 'workspace', teamKey: 'ENG', tab: 'recently-deleted-documents' })).toBe('trash-directory')
    expect(resourceSyncSurface({ kind: 'workspace-members', workspaceSlug: 'workspace' })).toBe('people-directory')
  })

  it('uses the versioned detail batch on servers that only support the original sync protocol', async () => {
    const manifest = { ...fixture(makeBootstrap()).manifest, capabilities: ['sync-v2'] }
    api.request.mockResolvedValue(manifest)
    api.fetchSyncManifest.mockResolvedValue(manifest)
    api.fetchSyncChanges.mockResolvedValue({ next: '1', head: '1', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false })
    api.getDocument.mockResolvedValue(document)
    api.fetchSyncBatch.mockResolvedValue({ items: [row(document.id, 'detail')], authzEpoch: 'epoch' })

    const legacy = vi.fn()
    const data = await fetchResourceSurfaceBootstrap('workspace', 'document-detail', legacy)
    await expect(loadResourceDocument(data, document.slugId, new AbortController().signal)).resolves.toMatchObject({ document })
    expect(api.fetchSyncBatch).toHaveBeenCalledOnce()
    expect(legacy).not.toHaveBeenCalled()
  })

  it('coalesces a save and its realtime refresh without sharing another document\'s replacement', async () => {
    const { client, manifest } = fixture(makeBootstrap(), true)
    api.request.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/sync/manifest')) return manifest
      if (path.startsWith('/api/sync/changes')) return { next: '1', head: '1', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false }
      if (path.endsWith('/comments')) return []
      const id = /^\/api\/documents\/([^?]+)\?/.exec(path)?.[1]
      if (id) return { ...document, id, recordRevision: '1', authzEpoch: 'epoch' }
      return { items: [], hasMore: false, revision: '1', authzEpoch: 'epoch' }
    })
    const data = client.adapt()
    const signal = client.requestSignal()
    const saved = refreshResourceDocument(data, 'first', signal)
    expect(refreshResourceDocument(data, 'first', signal)).toBe(saved)
    const other = refreshResourceDocument(data, 'second', signal)
    expect(resourceRefreshPending(client)).toBe(true)
    const [first, second] = await Promise.all([saved, other])
    expect(resourceRefreshPending(client)).toBe(false)
    expect(first.document.id).toBe('first')
    expect(second.document.id).toBe('second')
    expect(api.request.mock.calls.map(([path]) => path)).toEqual([
      '/api/documents/first?history=summary&checkpoint=latest',
      '/api/documents/second?history=summary&checkpoint=latest',
    ])
    expect(api.request.mock.calls.map(([, options]) => options.signal.aborted)).toEqual([true, true])
    expect(signal.aborted).toBe(false)
    const refreshed = refreshResourceDocument(data, 'first', signal)
    expect(refreshed).not.toBe(saved)
    await refreshed
  })

  it('publishes the complete authorized people directory at the manifest cursor', async () => {
    const data = makeBootstrap({ users: [] })
    const members = [viewer, teammate].map(user => ({ user, role: 'member', status: 'active' }))
    const reads: string[] = []
    api.request.mockImplementation(async (path: string) => {
      reads.push(path)
      const url = new URL(path, 'http://localhost')
      if (url.pathname.endsWith('/manifest')) return { ...fixture(data).manifest, capabilities: ['resource-windows'] }
      if (url.pathname.endsWith('/changes')) return { next: '1', head: '1', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false }
      const values = url.searchParams.get('collection') === 'members' ? members : url.searchParams.get('kind') === 'users' ? [viewer, teammate] : []
      return { items: values.map(value => ({ key: { kind: 'users', id: 'user' in value ? value.user.id : value.id }, version: '1', data: value })), next: '', hasMore: false, revision: '1', authzEpoch: 'epoch' }
    })
    const compatibility = vi.fn()
    const result = await fetchResourceSurfaceBootstrap('workspace', 'people-directory', compatibility)
    expect(result.members).toEqual(members)
    expect(result.users).toEqual([viewer, teammate])
    expect(result.sync).toMatchObject({ surface: 'people-directory', authzEpoch: 'epoch', head: '1' })
    expect(reads.at(-1)).toBe('/api/sync/changes?surface=resource-window&after=1')
    expect(compatibility).not.toHaveBeenCalled()
  })

  it('publishes the open body with its visible project without paging the project directory', async () => {
    const core = makeBootstrap({ projects: [] })
    const { manifest } = fixture(core)
    api.request.mockImplementation(async (path: string) => {
      const url = new URL(path, 'http://localhost')
      if (url.pathname.endsWith('/manifest')) return manifest
      if (url.pathname.endsWith('/changes')) return { next: '1', head: '1', authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false }
      if (url.pathname.startsWith('/api/documents/')) return { ...document, projectIds: [project.id, project.id, 'private'], recordRevision: '1', authzEpoch: 'epoch' }
      if (url.pathname === `/api/projects/${project.id}`) return project
      if (url.pathname === '/api/projects/private') throw new ApiError('Forbidden', 403)
      expect(url.searchParams.get('kind')).not.toBe('projects')
      return { items: [], next: '', hasMore: false, revision: '1', authzEpoch: 'epoch' }
    })
    const legacy = vi.fn()
    const route = { kind: 'document', workspaceSlug: 'workspace', documentSlugId: document.slugId } as const
    const data = await fetchResourceSurfaceBootstrap('workspace', 'document-detail', legacy, undefined, undefined, () => route)
    expect(data.projects).toEqual([project])
    expect(data.documents[0].content).toBe(document.content)
    expect(api.request.mock.calls.filter(([path]) => path.startsWith('/api/projects/')).map(([path]) => path)).toEqual([
      `/api/projects/${project.id}`, '/api/projects/private',
    ])
    expect(legacy).not.toHaveBeenCalled()
  })

  it.each([403, 404])('carries a refused open-document read only for the navigation that made it (%s)', async status => {
    const snapshot = makeBootstrap({ documents: [document] })
    const route = { kind: 'document', workspaceSlug: 'workspace', documentSlugId: document.slugId } as const
    api.getDocument.mockRejectedValue(new ApiError('Read refused', status))
    const data = await loadOpenResourceDocument(snapshot, () => route)

    expect(data.documents).toEqual([])
    expect(openResourceDocumentMissing({ ...data }, route)).toBe(true)
    expect(openResourceDocumentMissing(data, { ...route })).toBe(false)
  })

  it('refuses a replacement baseline if the open document is no longer authorized', async () => {
    const { client, manifest } = fixture()
    client.install([row(document.id, 'detail')])
    const authzEpoch = 'new-epoch'
    api.request.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/sync/manifest')) return { ...manifest, head: '2', authzEpoch }
      if (path.startsWith('/api/sync/changes')) return { next: '2', head: '2', authzEpoch, transactions: [], hasMore: false, resyncRequired: false }
      if (path.startsWith('/api/documents/')) throw new ApiError('Document not found', 404)
      return { items: [], next: '', hasMore: false, revision: '2', authzEpoch }
    })
    try {
      await expect(refreshResourceDocumentBaseline(client.adapt(), document.id, client.requestSignal())).rejects.toMatchObject({ status: 404 })
      expect(api.request.mock.lastCall?.[0]).toBe(`/api/documents/${document.id}?history=summary&checkpoint=latest`)
    } finally { client.dispose() }
  })

  it('preserves the authorized compatibility directory when the resource capability is absent', async () => {
    const data = makeBootstrap()
    api.request.mockResolvedValue({ ...fixture(data).manifest, capabilities: ['sync-v2'] })
    expect(await fetchResourceSurfaceBootstrap('workspace', 'people-directory', async () => data)).toBe(data)
    expect(api.request).toHaveBeenCalledOnce()
  })

  it('distinguishes explicit selection, loaded keys, and a complete query selection', () => {
    const windows = new QueryWindowStore()
    const query = { kind: 'document' }
    windows.apply(query, { items: [row('one')], hasMore: true, next: 'two', revision: '1', authzEpoch: 'epoch' })
    expect(resourceSelection(windows.get(query), ['one', 'unloaded'])).toEqual({ loadedIds: ['one'], selectedIds: ['one', 'unloaded'], completeIds: undefined, allSelected: false })
    windows.apply({ ...query, cursor: 'two' }, { items: [row('two')], hasMore: false, next: '', revision: '1', authzEpoch: 'epoch' })
    expect(resourceSelection(windows.get(query), ['one', 'two']).allSelected).toBe(true)
    windows.invalidate('document')
    expect(resourceSelection(windows.get(query)).completeIds).toBeUndefined()
  })

  it('loads bounded summary pages before supplying complete local counts and filters', async () => {
    const { client, page } = fixture()
    page.mockResolvedValueOnce({ items: [row('one')], hasMore: true, next: 'cursor', revision: '1', authzEpoch: 'epoch' })
      .mockResolvedValueOnce({ items: [row('two')], hasMore: false, next: '', revision: '1', authzEpoch: 'epoch' })
    const data = await loadResourceSummaries(client.adapt(), { kind: 'document' })
    expect(data.documents.map(item => item.id)).toEqual(['one', 'two'])
    expect(page.mock.calls.map(([query]) => query)).toEqual([{ kind: 'document', limit: 100, maxBytes: 262144, cursor: undefined }, { kind: 'document', limit: 100, maxBytes: 262144, cursor: 'cursor' }])
    expect(resourceSelection(client.windows.get({ kind: 'document' })).completeIds).toEqual(['one', 'two'])
    client.dispose()
  })

  it('does not silently drop an omitted row from a complete directory', async () => {
    const { client, page } = fixture()
    page.mockResolvedValue({ items: [{ key: { kind: 'document', id: 'large' }, version: '1', completeness: 'omitted' }], hasMore: false, next: '', revision: '1', authzEpoch: 'epoch' })
    await expect(loadResourceSummaries(client.adapt(), { kind: 'document' })).rejects.toThrow('legacy adapter')
    client.dispose()
  })

  it('stops paging when the caller leaves the surface', async () => {
    const { client, page } = fixture()
    const controller = new AbortController()
    page.mockImplementation(async () => {
      controller.abort()
      return { items: [row('one')], hasMore: true, next: 'more', revision: '1', authzEpoch: 'epoch' }
    })
    await expect(loadResourceSummaries(client.adapt(), { kind: 'document' }, controller.signal)).rejects.toThrow()
    expect(page).toHaveBeenCalledTimes(1)
    client.dispose()
  })

  it('keeps directory summaries when the detail LRU evicts bodies', () => {
    const { client } = fixture()
    client.surface = 'document-directory'
    const summaries = Array.from({ length: 150 }, (_, index) => row(`cache-${index}`))
    client.install(summaries)
    const body = 'x'.repeat(128 * 1024)
    client.install(summaries.map(item => ({ ...item, version: '2', completeness: 'detail', value: { ...document, id: item.key.id, content: body } })))
    const data = client.adapt()
    expect(data.documents).toHaveLength(150)
    expect(data.documents.filter(item => Object.hasOwn(item, 'content')).length).toBeLessThan(150)
    expect(summaries.some(item => client.get(item.key)?.completeness === 'omitted')).toBe(false)
    client.dispose()
  })

  it('distinguishes directory membership from entities loaded for another reference', async () => {
    const { client, page } = fixture()
    client.surface = 'document-directory'
    page.mockResolvedValue({ items: [row('in-window')], hasMore: false, next: '', revision: '1', authzEpoch: 'epoch' })
    const initial = await loadResourceSummaries(client.adapt(), { kind: 'document' })
    client.install([row('reference', 'detail')])
    const data = client.adapt(initial)
    expect(data.documents).toHaveLength(2)
    expect(resourceWindowDocuments(data, data.documents).map(item => item.id)).toEqual(['in-window'])
    expect(client.get({ kind: 'document', id: 'reference' })?.completeness).toBe('detail')
    client.dispose()
  })

  it('refuses to treat a missing or summary body as an empty editable body', () => {
    const { client } = fixture()
    client.install([row(document.id)])
    expect(documentBodyLoaded(client.adapt(), { ...document, content: '' })).toBe(false)
    client.install([{ ...row(document.id, 'detail'), version: '2' }])
    expect(documentBodyLoaded(client.adapt(), document)).toBe(true)
    client.install([{ ...row(document.id), version: '3' }])
    expect(documentBodyLoaded(client.adapt(), document)).toBe(true)
    expect(client.getDetail({ kind: 'document', id: document.id })?.content).toBe(document.content)
    client.dispose()
  })

  it('hydrates a summary for copy, duplicate and template actions through the shared loader', async () => {
    const { client, batch } = fixture()
    client.install([row(document.id)])
    batch.mockResolvedValue({ items: [row(document.id, 'detail')], authzEpoch: 'epoch' })
    const data = client.adapt()
    const results = await Promise.all([resourceDocumentForAction(data, data.documents[0]), resourceDocumentForAction(data, data.documents[0])])
    expect(results.map(item => item.content)).toEqual(['Saved body', 'Saved body'])
    expect(batch).toHaveBeenCalledTimes(1)
    expect(batch.mock.calls[0][0]).toEqual([{ kind: 'document', id: document.id }])
    client.dispose()
  })

  it('uses the complete detail endpoint when a legal body is omitted from a bounded batch', async () => {
    const { client, batch } = fixture()
    client.install([row(document.id)])
    batch.mockResolvedValue({ items: [{ key: { kind: 'document', id: document.id }, version: '1', completeness: 'omitted' }], authzEpoch: 'epoch' })
    const body = 'x'.repeat(300000)
    api.getDocument.mockResolvedValue({ ...document, content: body })
    const data = client.adapt()
    expect((await resourceDocumentForAction(data, data.documents[0])).content).toBe(body)
    expect(api.getDocument.mock.calls[0][2]).toBe('workspace')
    expect(client.disposed).toBe(false)
    expect(client.get({ kind: 'document', id: document.id })?.completeness).toBe('summary')
    expect(client.adapt(data).documents).toHaveLength(1)
    client.dispose()
  })

  it('falls back against old servers without inventing an empty directory', async () => {
    const legacy = vi.fn().mockResolvedValue(makeBootstrap())
    const { manifest } = fixture()
    api.request.mockResolvedValue({ ...manifest, capabilities: [] })
    expect(await fetchResourceSurfaceBootstrap('workspace', 'document-directory', legacy)).toBe(await legacy.mock.results[0].value)
    expect(api.fetchSyncRecords).not.toHaveBeenCalled()
  })

  it('requires complete relationship sets before using the new directory', async () => {
    const { manifest } = fixture()
    api.request.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/sync/manifest')) return { ...manifest, capabilities: ['resource-windows'] }
      return { items: [{ omitted: true }], revision: '1', authzEpoch: 'epoch' }
    })
    const legacy = vi.fn().mockResolvedValue(makeBootstrap())
    await fetchResourceSurfaceBootstrap('workspace', 'document-directory', legacy)
    expect(legacy).toHaveBeenCalledTimes(1)
    expect(api.fetchSyncRecords).not.toHaveBeenCalled()
  })

  it('reads only the targeted trash entry for a deleted document without clearing its body', async () => {
    const { client } = fixture(makeBootstrap(), true)
    const deleted = { ...document, deletedAt: '2026-11-12' }
    const entry = { id: 'trash', resourceType: 'document', resourceId: document.id, title: document.title, payload: deleted, deletedBy: document.creator, deletedAt: '2026-11-12', expiresAt: '2026-12-12', links: { favorites: ['keep'] } }
    api.request.mockResolvedValueOnce(deleted).mockResolvedValueOnce(entry)
    const result = await loadResourceDocument(client.adapt(), 'old-0123456789ab', new AbortController().signal)
    expect(result.document.content).toBe('Saved body')
    expect(result.entry).toEqual(entry)
    expect(api.fetchBootstrap).not.toHaveBeenCalled()
    expect(api.request.mock.calls[1][0]).toBe('/api/resource-windows/trash?resourceId=doc')
    expect(client.disposed).toBe(false)
    client.dispose()
  })

  it('recognizes a trash payload body even when the stored snapshot predates its deletedAt marker', () => {
    const { client } = fixture()
    const entry = { id: 'trash', resourceType: 'document', resourceId: document.id, title: document.title, payload: document, deletedBy: document.creator, deletedAt: '2026-11-12', expiresAt: '2026-12-12' }
    const data = { ...client.adapt(), trash: [entry] }
    const trashed = resourceTrashedDocument(data.trash, document.id)!
    expect(trashed.document.deletedAt).toBe(entry.deletedAt)
    expect(documentBodyLoaded(data, trashed.document)).toBe(true)
    expect(documentBodyLoaded({ ...data, trash: [{ ...entry, payload: { id: document.id, title: document.title } }] }, trashed.document)).toBe(false)
    client.dispose()
  })

  it('hydrates a partial trash payload rather than leaving a deleted direct link loading', async () => {
    const { client } = fixture(makeBootstrap(), true)
    const entry = { id: 'trash', resourceType: 'document', resourceId: document.id, title: document.title, payload: { id: document.id, slugId: document.slugId }, deletedBy: document.creator, deletedAt: '2026-11-12', expiresAt: '2026-12-12' }
    api.request.mockResolvedValueOnce({ ...document, deletedAt: entry.deletedAt }).mockResolvedValueOnce({ ...entry, payload: document })
    const result = await loadResourceDocument({ ...client.adapt(), trash: [entry] }, document.slugId, new AbortController().signal)
    expect(result.document.content).toBe(document.content)
    expect(api.fetchBootstrap).not.toHaveBeenCalled()
    client.dispose()
  })

  it('does not replace a confirmed lifecycle state with an older response', () => {
    const live = { ...document, version: 2 }
    const entry = { id: 'trash', resourceType: 'document', resourceId: live.id, title: live.title, payload: live, deletedBy: live.creator, deletedAt: '2026-11-12', expiresAt: '2026-12-12' }
    const trashed = applyResourceDocument(makeBootstrap({ documents: [live] }), { document: { ...live, deletedAt: entry.deletedAt }, entry })
    expect(trashed.documents).toEqual([])
    expect(applyResourceDocument(trashed, { document: live })).toBe(trashed)
    const restored = applyResourceDocument(trashed, { document: { ...live, version: 3 } })
    expect(restored.trash).toEqual([])
    expect(applyResourceDocument(restored, { document: live, entry })).toBe(restored)
  })

  it('rejects a queued page after revocation, without publishing old rows', async () => {
    const { client, page } = fixture()
    let finish!: (value: unknown) => void
    page.mockImplementation(() => new Promise(resolve => { finish = resolve }))
    const loading = loadResourceSummaries(client.adapt(), { kind: 'document' })
    client.requestReset()
    finish({ items: [row('secret')], next: '', hasMore: false, revision: '1', authzEpoch: 'epoch' })
    await expect(loading).rejects.toThrow()
    expect(client.get({ kind: 'document', id: 'secret' })).toBeUndefined()
  })

  it.each([
    { head: '1', epoch: 'epoch', surface: 'document-directory', reset: false },
    { head: '2', epoch: 'epoch', surface: 'document-directory', reset: true },
    { head: '1', epoch: 'revoked', surface: 'document-directory', reset: true },
    { head: '2', epoch: 'epoch', surface: 'document-detail', reset: false },
    { head: '2', epoch: 'revoked', surface: 'document-detail', reset: true },
    { head: '0', epoch: 'epoch', surface: 'document-detail', reset: true },
  ] as const)('checks a $surface resource window at head $head and epoch $epoch', async ({ head, epoch, surface, reset }) => {
    const { client, changes } = fixture()
    client.surface = surface
    const record = row(document.id, 'detail')
    const refreshDocument = vi.fn()
    client.install([record])
    changes.mockResolvedValue({ next: head, head, authzEpoch: epoch, transactions: [], hasMore: false, resyncRequired: head !== '1' })
    if (reset) {
      await expect(client.catchUp(refreshDocument)).rejects.toThrow(SyncResetRequired)
      expect(client.get(record.key)).toBeUndefined()
    } else {
      await client.catchUp(refreshDocument)
      expect(client.get(record.key)?.value?.content).toBe(document.content)
    }
    expect(refreshDocument).toHaveBeenCalledTimes(surface === 'document-detail' && !reset ? 1 : 0)
    expect(changes).toHaveBeenCalledExactlyOnceWith('1', expect.any(AbortSignal))
    expect(client.disposed).toBe(reset)
    client.dispose()
  })

  it('invalidates complete directory selections when a live row changes membership', async () => {
    const { client, page } = fixture()
    client.surface = 'document-directory'
    page.mockResolvedValue({ items: [row('one')], hasMore: false, next: '', revision: '1', authzEpoch: 'epoch' })
    await loadResourceSummaries(client.adapt(), { kind: 'document' })
    expect(resourceWindowStale(client)).toBe(false)
    client.applyChanges({ next: '2', head: '2', authzEpoch: 'epoch', transactions: [{ txId: '2', seq: '2', upserts: [{ ...row('two'), version: '2' }], removals: [], invalidations: [] }], hasMore: false, resyncRequired: false })
    expect(resourceWindowStale(client)).toBe(true)
    expect(resourceSelection(client.windows.get({ kind: 'document' })).completeIds).toBeUndefined()
    client.dispose()
  })

  it('rides through multiple concurrent head advances without dropping a document baseline load', async () => {
    const { manifest } = fixture()
    let manifests = 0
    api.request.mockImplementation(async (path: string) => {
      if (path.startsWith('/api/sync/manifest')) return { ...manifest, head: String(++manifests), authzEpoch: 'epoch', capabilities: ['resource-windows'] }
      if (path.startsWith('/api/sync/changes')) {
        if (manifests < 5) return { next: String(manifests + 1), head: String(manifests + 1), authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: true }
        return { next: String(manifests), head: String(manifests), authzEpoch: 'epoch', transactions: [], hasMore: false, resyncRequired: false }
      }
      return { items: [], next: '', hasMore: false, revision: String(manifests), authzEpoch: 'epoch' }
    })
    const legacy = vi.fn()
    const data = await fetchResourceSurfaceBootstrap('workspace', 'document-detail', legacy)
    expect(manifests).toBe(5)
    expect(data.sync?.head).toBe('5')
    expect(legacy).not.toHaveBeenCalled()
  })
})
