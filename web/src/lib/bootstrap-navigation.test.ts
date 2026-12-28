import { describe, expect, it } from 'vitest'
import type { BootstrapProjection } from './api'
import { bootstrapNavigationDecision, bootstrapRefreshProjection, bootstrapRequestKey, canReuseWorkspaceBootstrap, loadedProjectListProjection } from './bootstrap-navigation'

// A full workspace bootstrap from the server pages its issue collection.
const current = {
  workspace: { urlKey: 'acme' },
  viewer: { id: 'viewer-1' },
  resourceDetailsOmitted: false,
  issueCollectionPaged: true,
}
const fullKey = bootstrapRequestKey('viewer-1', 'acme')

describe('canReuseWorkspaceBootstrap', () => {
  it('opens Projects on a full server snapshot, also one loaded for a local-store route', () => {
    const projects = { requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection: 'project-list' as const }
    expect(canReuseWorkspaceBootstrap({ ...projects, current, loadedRequestKey: fullKey })).toBe(true)
    expect(canReuseWorkspaceBootstrap({ ...projects, current, loadedRequestKey: `${fullKey}:local-store` })).toBe(true)
    // A directory restored from the local store is not complete (not paged).
    expect(canReuseWorkspaceBootstrap({ ...projects, current: { ...current, issueCollectionPaged: false }, loadedRequestKey: `${fullKey}:local-store` })).toBe(false)
    // A sync surface snapshot (another page's) is not the full workspace.
    expect(canReuseWorkspaceBootstrap({ ...projects, current: { ...current, sync: { schema: 2, surface: 'document-directory', authzEpoch: '1', head: '1', capabilities: ['sync-v2'], collections: {}, revision: 0 } }, loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...projects, current: { ...current, resourceDetailsOmitted: true }, loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...projects, current, loadedRequestKey: bootstrapRequestKey('viewer-1', 'acme', 'issue-detail') })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...projects, current, loadedRequestKey: '' })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...projects, current, viewerId: 'viewer-2', loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...projects, current, requestedWorkspaceKey: 'other', loadedRequestKey: fullKey })).toBe(false)
  })

  it('reuses a complete workspace snapshot for an issue opened in place', () => {
    expect(canReuseWorkspaceBootstrap({ current, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection: 'issue-detail', loadedRequestKey: fullKey })).toBe(true)
  })

  it('requires the same viewer and a complete snapshot', () => {
    expect(canReuseWorkspaceBootstrap({ current, requestedWorkspaceKey: 'other', viewerId: 'viewer-1', projection: 'issue-detail', loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ current, requestedWorkspaceKey: 'acme', viewerId: 'viewer-2', projection: 'issue-detail', loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ current: { ...current, resourceDetailsOmitted: true }, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection: 'issue-detail', loadedRequestKey: fullKey })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ current, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', loadedRequestKey: fullKey })).toBe(false)
  })

  it('requires a confirmed workspace directory', () => {
    const issue = { current, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection: 'issue-detail' as const }
    // Hydrated from the navigation cache, the page's own bootstrap still in flight.
    expect(canReuseWorkspaceBootstrap({ ...issue, loadedRequestKey: '' })).toBe(false)
    expect(canReuseWorkspaceBootstrap(issue)).toBe(false)
    // The project-list projection empties states, projects and templates.
    expect(canReuseWorkspaceBootstrap({ ...issue, loadedRequestKey: bootstrapRequestKey('viewer-1', 'acme', 'project-list') })).toBe(false)
    // Another workspace or viewer finished last.
    expect(canReuseWorkspaceBootstrap({ ...issue, loadedRequestKey: bootstrapRequestKey('viewer-1', 'other') })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...issue, loadedRequestKey: bootstrapRequestKey('viewer-2', 'acme') })).toBe(false)
  })
})

/** Replays the bootstrap effect: the loaded key only moves when a fetch finishes. */
function navigate(routes: Array<BootstrapProjection | undefined>, start?: { data: typeof current | null; loaded: string }) {
  let data = start?.data ?? null
  let loaded = start?.loaded ?? ''
  return routes.map(projection => {
    const decision = bootstrapNavigationDecision({ current: data, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection, loadedRequestKey: loaded, inFlightKey: null })
    if (decision === 'fetch') {
      loaded = bootstrapRequestKey('viewer-1', 'acme', projection)
      data = { ...current, resourceDetailsOmitted: projection === 'issue-detail' }
    }
    return decision
  })
}

describe('bootstrapNavigationDecision', () => {
  it('keeps a full paged fallback through issue navigation and repeated Projects visits', () => {
    const loaded = `${fullKey}:local-store`
    expect(navigate(['issue-detail', 'issue-detail', 'project-list', 'project-list'], { data: current, loaded }))
      .toEqual(['reuse', 'reuse', 'reuse', 'reuse'])
    const issue = { requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', projection: 'issue-detail' as const, loadedRequestKey: loaded }
    expect(canReuseWorkspaceBootstrap({ ...issue, current: { ...current, issueCollectionPaged: false } })).toBe(false)
    expect(canReuseWorkspaceBootstrap({ ...issue, current: { ...current, resourceDetailsOmitted: true } })).toBe(false)
  })

  it('keeps the directory across project tabs, an issue, Back and an initiative', () => {
    // Project Overview, project Issues, issue detail, Back, initiative Projects.
    expect(navigate([undefined, undefined, 'issue-detail', undefined, undefined])).toEqual(['fetch', 'skip', 'reuse', 'skip', 'skip'])
  })

  it('list page -> issue -> another page loads once, and an issue -> issue hop reuses again', () => {
    expect(navigate([undefined, 'issue-detail', 'issue-detail', undefined])).toEqual(['fetch', 'reuse', 'reuse', 'skip'])
  })

  it('cold load of an issue by URL fetches the issue projection, then the full one for other pages', () => {
    expect(navigate(['issue-detail', 'issue-detail', undefined, 'issue-detail', undefined])).toEqual(['fetch', 'skip', 'fetch', 'reuse', 'skip'])
  })

  it('opens Projects on a loaded full snapshot and keeps it for Back and project detail', () => {
    // Workspace page, Projects, Back, Projects, a project's detail.
    expect(navigate([undefined, 'project-list', undefined, 'project-list', undefined])).toEqual(['fetch', 'reuse', 'skip', 'reuse', 'skip'])
    // Full snapshot -> issue -> project list -> issue: the directory is kept throughout.
    expect(navigate([undefined, 'issue-detail', 'project-list', 'issue-detail'])).toEqual(['fetch', 'reuse', 'reuse', 'reuse'])
  })

  it('a different projection than the reused snapshot satisfies still loads', () => {
    // Project list snapshot -> issue is not reused (states and projects are empty) -> back to the list reloads it.
    expect(navigate(['project-list', 'issue-detail', 'project-list'])).toEqual(['fetch', 'fetch', 'fetch'])
    // Back on a full page after that issue-detail snapshot.
    expect(navigate(['project-list', 'issue-detail', undefined])).toEqual(['fetch', 'fetch', 'fetch'])
  })

  it('does not reuse a cache-hydrated snapshot whose own bootstrap has not finished', () => {
    const hydrated = { data: current, loaded: '' }
    expect(navigate(['issue-detail'], hydrated)).toEqual(['fetch'])
  })

  it('keeps sharing an in-flight request for the same key', () => {
    expect(bootstrapNavigationDecision({ current, requestedWorkspaceKey: 'acme', viewerId: 'viewer-1', loadedRequestKey: '', inFlightKey: fullKey })).toBe('fetch')
  })
})

describe('bootstrapRefreshProjection', () => {
  const base = { viewerId: 'viewer-1', workspaceKey: 'acme' }

  it('refetches the full projection while an issue sits on a reused full snapshot', () => {
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'issue-detail', loadedRequestKey: fullKey })).toBeUndefined()
  })

  it('keeps the full paged fallback when refreshing an open issue', () => {
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'issue-detail', loadedRequestKey: `${fullKey}:local-store` })).toBeUndefined()
  })

  it('refetches the full projection while Projects sits on a reused full snapshot', () => {
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'project-list', loadedRequestKey: fullKey })).toBeUndefined()
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'project-list', loadedRequestKey: `${fullKey}:local-store` })).toBeUndefined()
  })

  it('requires an issue detail refresh when the directory belongs to another viewer or workspace', () => {
    expect(bootstrapRefreshProjection({ ...base, viewerId: 'viewer-2', routeProjection: 'issue-detail', loadedRequestKey: fullKey })).toBe('issue-detail')
    expect(bootstrapRefreshProjection({ ...base, workspaceKey: 'other', routeProjection: 'issue-detail', loadedRequestKey: fullKey })).toBe('issue-detail')
  })

  it('keeps the route projection otherwise', () => {
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'issue-detail', loadedRequestKey: bootstrapRequestKey('viewer-1', 'acme', 'issue-detail') })).toBe('issue-detail')
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'issue-detail', loadedRequestKey: '' })).toBe('issue-detail')
    expect(bootstrapRefreshProjection({ ...base, routeProjection: 'project-list', loadedRequestKey: bootstrapRequestKey('viewer-1', 'acme', 'project-list') })).toBe('project-list')
    expect(bootstrapRefreshProjection({ ...base, loadedRequestKey: fullKey })).toBeUndefined()
  })
})

describe('loadedProjectListProjection', () => {
  it('identifies active project-list snapshots and clears once full bootstrap lands', () => {
    const projectListKey = bootstrapRequestKey('viewer-1', 'acme', 'project-list')
    expect(loadedProjectListProjection('viewer-1', 'acme', projectListKey)).toBe(true)
    expect(loadedProjectListProjection('viewer-1', 'acme', `${projectListKey}:sync:projects`)).toBe(true)
    expect(loadedProjectListProjection('viewer-1', 'acme', fullKey)).toBe(false)
    expect(loadedProjectListProjection('viewer-1', 'acme', bootstrapRequestKey('viewer-1', 'acme', 'issue-detail'))).toBe(false)
    expect(loadedProjectListProjection('viewer-1', 'other', projectListKey)).toBe(false)
    expect(loadedProjectListProjection('viewer-2', 'acme', projectListKey)).toBe(false)
    expect(loadedProjectListProjection('viewer-1', 'acme', '')).toBe(false)
  })
})
