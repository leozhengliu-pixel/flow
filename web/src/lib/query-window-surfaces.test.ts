import { afterEach, describe, expect, it, vi } from 'vitest'
import { queryCoreSupported, queryWindowManifestMatches, projectWindowsEnabled, queryWindowSyncSurface } from './query-window-surfaces'
import { makeBootstrap } from '@/test/fixtures'
import { fetchSurfaceBootstrap, migratedSyncSignal } from '@/lib/sync-client'
import { ApiError } from '@/lib/api-client'
import type { SyncManifest } from '@/types/flow'

const api = vi.hoisted(() => ({ fetchSyncManifest: vi.fn(), fetchSyncChanges: vi.fn() }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))
afterEach(() => vi.resetAllMocks())

describe('surface gates and compatibility', () => {
  it('keeps scheduled Pulse side effects on the bounded catch-up path only for migrated pages', () => {
    expect(migratedSyncSignal('pulse.summary_scheduled', 'projects-page')).toBe(true)
    expect(migratedSyncSignal('pulse.summary_scheduled', 'initiatives-page')).toBe(true)
    expect(migratedSyncSignal('pulse.summary_scheduled', 'issue-detail')).toBe(false)
    expect(migratedSyncSignal('workspace.updated', 'projects-page')).toBe(false)
  })
  it('negotiates project windows by route and falls back if the server lacks the endpoint', async () => {
    const original = makeBootstrap()
    const legacy = vi.fn().mockResolvedValue(original)
    api.fetchSyncManifest.mockRejectedValue(new ApiError('Query windows unavailable', 501))
    expect(queryWindowSyncSurface('team-projects-saved-view')).toBe('projects-page')
    expect(queryWindowSyncSurface('project')).toBeUndefined()
    expect(await fetchSurfaceBootstrap('workspace', queryWindowSyncSurface('projects'), legacy)).toBe(original)
    expect(api.fetchSyncManifest).toHaveBeenCalledWith('workspace', undefined, undefined, 'projects-page')
  })

  it('uses the Projects compatibility bootstrap on the first 503', async () => {
    const data = makeBootstrap({ projects: [] })
    const legacy = vi.fn().mockResolvedValue(data)
    api.fetchSyncManifest.mockRejectedValue(new ApiError('Workspace is busy', 503))
    await expect(fetchSurfaceBootstrap('workspace', 'projects-page', legacy)).resolves.toBe(data)
    expect(api.fetchSyncManifest).toHaveBeenCalledTimes(1)
    expect(legacy).toHaveBeenCalledTimes(1)
    expect(api.fetchSyncChanges).not.toHaveBeenCalled()
  })

  it('propagates a compatibility failure without probing the Projects manifest again', async () => {
    const refused = new ApiError('Compatibility bootstrap unavailable', 503)
    const legacy = vi.fn().mockRejectedValue(refused)
    api.fetchSyncManifest.mockRejectedValue(new ApiError('Workspace is busy', 503))
    await expect(fetchSurfaceBootstrap('workspace', 'projects-page', legacy)).rejects.toBe(refused)
    expect(api.fetchSyncManifest).toHaveBeenCalledTimes(1)
    expect(legacy).toHaveBeenCalledTimes(1)
  })

  it('does not start a compatibility request after the Projects navigation is cancelled', async () => {
    const controller = new AbortController()
    const legacy = vi.fn()
    api.fetchSyncManifest.mockImplementation(async () => {
      controller.abort()
      throw new ApiError('Workspace is busy', 503)
    })
    await expect(fetchSurfaceBootstrap('workspace', 'projects-page', legacy, controller.signal)).rejects.toHaveProperty('name', 'AbortError')
    expect(legacy).not.toHaveBeenCalled()
  })

  it('opens Initiatives from the compatibility bootstrap when the manifest omits windows', async () => {
    const data = makeBootstrap()
    api.fetchSyncManifest.mockResolvedValue({ schema: 2, capabilities: [], collections: {} })
    const legacy = vi.fn().mockResolvedValue(data)
    await expect(fetchSurfaceBootstrap('workspace', 'initiatives-page', legacy)).resolves.toBe(data)
    expect(legacy).toHaveBeenCalledTimes(1)
    expect(api.fetchSyncChanges).not.toHaveBeenCalled()
  })

  it('does not change Initiatives negotiation on 503', async () => {
    api.fetchSyncManifest.mockRejectedValue(new ApiError('Workspace is busy', 503))
    const legacy = vi.fn()
    await expect(fetchSurfaceBootstrap('workspace', 'initiatives-page', legacy)).rejects.toMatchObject({ status: 503 })
    expect(legacy).not.toHaveBeenCalled()
  })

  it('requires the sync capability even when the bootstrap contains project rows', () => {
    expect(projectWindowsEnabled(makeBootstrap())).toBe(false)
    const data = makeBootstrap({ sync: { schema: 2, authzEpoch: 'epoch', head: '1', collections: {}, capabilities: [], revision: 0 } })
    expect(projectWindowsEnabled(data)).toBe(false)
    data.sync!.capabilities.push('sync-v2')
    expect(projectWindowsEnabled(data)).toBe(true)
  })

  it('requires explicit supporting catalogs so omitted templates, relations and customer choices stay on legacy', () => {
    const core = makeBootstrap({ projectTemplates: [], projectRelations: [], favoriteFolders: [], subscriptions: [], savedViews: [], favorites: [], agentSkills: [], invitations: [], customers: [], customerStatuses: [], customerTiers: [], customerRequests: [], userSettings: {}, teamSettings: {}, settings: {} })
    const collections = Object.fromEntries(['user', 'team', 'label', 'initiative', 'savedView', 'favorite'].map(kind => [kind, { revision: '1', complete: true }]))
    expect(queryCoreSupported(core, collections)).toBe(true)
    for (const field of ['projectTemplates', 'projectRelations', 'customers', 'favoriteFolders'] as const) {
      const omitted = { ...core, [field]: undefined }
      expect(queryCoreSupported(omitted, collections)).toBe(false)
    }
  })

  it('rejects cross-workspace, principal and epoch substitutions even when other fields match', () => {
    const manifest = { schema: 2, workspaceId: 'workspace', viewerId: 'member', authzEpoch: 'epoch' } as SyncManifest
    expect(queryWindowManifestMatches(manifest, { ...manifest })).toBe(true)
    for (const replacement of [{ workspaceId: 'other' }, { viewerId: 'admin' }, { authzEpoch: 'revoked' }]) expect(queryWindowManifestMatches(manifest, { ...manifest, ...replacement })).toBe(false)
  })

  it('falls back when the sync core omits required project and initiative catalogs', async () => {
    const core = makeBootstrap()
    const manifest = { schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, authzEpoch: 'epoch', head: '0', capabilities: ['sync-v2'], collections: {}, core: { workspace: core.workspace, viewer: core.viewer, viewerRole: core.viewerRole } } as SyncManifest
    api.fetchSyncManifest.mockResolvedValue(manifest)
    const legacy = vi.fn().mockResolvedValue(core)
    expect(queryCoreSupported(manifest.core)).toBe(false)
    expect(await fetchSurfaceBootstrap('workspace', queryWindowSyncSurface('projects'), legacy)).toBe(core)
    expect(await fetchSurfaceBootstrap('workspace', queryWindowSyncSurface('initiatives'), legacy)).toBe(core)
    expect(legacy).toHaveBeenCalledTimes(2)
    expect(api.fetchSyncChanges).not.toHaveBeenCalled()
  })

  it.each([['projects', 401], ['projects', 403], ['team-initiatives', 403]] as const)('skips compatibility when access to %s is refused with %s', async (kind, status) => {
    const legacy = vi.fn()
    api.fetchSyncManifest.mockRejectedValue(new ApiError('Workspace access revoked', status))
    await expect(fetchSurfaceBootstrap('workspace', queryWindowSyncSurface(kind), legacy)).rejects.toMatchObject({ status })
    expect(legacy).not.toHaveBeenCalled()
  })
})
