import type { BootstrapProjection } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'
import { workspaceBootstrapPhase } from '@/lib/navigation-cache'

/** Identifies one bootstrap request: viewer, workspace and the projection that was asked for ('full' when none). */
export function bootstrapRequestKey(viewerId: string, workspaceKey: string, projection?: BootstrapProjection): string {
  return `${viewerId}:${workspaceKey}:${projection ?? 'full'}`
}

type CurrentWorkspace = {
  resourceDetailsOmitted?: BootstrapData['resourceDetailsOmitted']
  workspace: Pick<BootstrapData['workspace'], 'urlKey'>
  viewer: Pick<BootstrapData['viewer'], 'id'>
}

/** True when the active workspace snapshot only holds the project-list bootstrap projection (viewer-only memberships, empty members). */
export function loadedProjectListProjection(viewerId?: string, workspaceKey?: string, loadedRequestKey?: string): boolean {
  if (!viewerId || !workspaceKey || !loadedRequestKey) return false
  const key = bootstrapRequestKey(viewerId, workspaceKey, 'project-list')
  return loadedRequestKey === key || loadedRequestKey.startsWith(`${key}:`)
}

/**
 * Issue detail and history load separately. Retaining a confirmed workspace
 * directory keeps planning data available for Back.
 */
export function canReuseWorkspaceBootstrap({
  current,
  requestedWorkspaceKey,
  viewerId,
  projection,
  loadedRequestKey,
}: {
  current?: CurrentWorkspace | null
  requestedWorkspaceKey?: string
  viewerId?: string
  projection?: BootstrapProjection
  loadedRequestKey?: string
}): boolean {
  if (projection !== 'issue-detail' || !current || !requestedWorkspaceKey || !viewerId || current.resourceDetailsOmitted ||
      current.workspace.urlKey !== requestedWorkspaceKey || current.viewer.id !== viewerId) return false
  return loadedRequestKey === bootstrapRequestKey(viewerId, requestedWorkspaceKey)
}

/**
 * What the workspace bootstrap effect does for the current route:
 * - 'reuse': keep a confirmed workspace directory and its loaded request key.
 * - 'skip': the snapshot already satisfies this request.
 * - 'fetch': load (or share the in-flight load of) the requested projection.
 */
export function bootstrapNavigationDecision({
  current,
  requestedWorkspaceKey,
  viewerId,
  projection,
  loadedRequestKey,
  inFlightKey,
}: {
  current?: CurrentWorkspace | null
  requestedWorkspaceKey: string
  viewerId: string
  projection?: BootstrapProjection
  loadedRequestKey?: string
  inFlightKey?: string | null
}): 'reuse' | 'skip' | 'fetch' {
  if (canReuseWorkspaceBootstrap({ current, requestedWorkspaceKey, viewerId, projection, loadedRequestKey })) return 'reuse'
  const requestKey = bootstrapRequestKey(viewerId, requestedWorkspaceKey, projection)
  return workspaceBootstrapPhase(current?.workspace.urlKey, requestedWorkspaceKey, inFlightKey, requestKey) === 'skip' && loadedRequestKey === requestKey
    ? 'skip'
    : 'fetch'
}

/**
 * A realtime resync preserves the scope of a reused directory, so returning
 * to the page that loaded it still has the data it needs.
 */
export function bootstrapRefreshProjection({
  routeProjection,
  loadedRequestKey,
  viewerId,
  workspaceKey,
}: {
  routeProjection?: BootstrapProjection
  loadedRequestKey?: string
  viewerId: string
  workspaceKey: string
}): BootstrapProjection | undefined {
  if (routeProjection === 'issue-detail' && loadedRequestKey === bootstrapRequestKey(viewerId, workspaceKey)) return undefined
  return routeProjection
}
