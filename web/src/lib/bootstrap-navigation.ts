import type { BootstrapProjection } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'
import { workspaceBootstrapPhase } from '@/lib/navigation-cache'

/** Identifies one bootstrap request: viewer, workspace and the projection that was asked for ('full' when none). */
export function bootstrapRequestKey(viewerId: string, workspaceKey: string, projection?: BootstrapProjection): string {
  return `${viewerId}:${workspaceKey}:${projection ?? 'full'}`
}

type CurrentWorkspace = {
  resourceDetailsOmitted?: BootstrapData['resourceDetailsOmitted']
  issueCollectionPaged?: BootstrapData['issueCollectionPaged']
  sync?: BootstrapData['sync']
  workspace: Pick<BootstrapData['workspace'], 'urlKey'>
  viewer: Pick<BootstrapData['viewer'], 'id'>
}

/**
 * The project list reads its rows from the paged project directory. A full
 * workspace bootstrap from the server (also one loaded for a local-store
 * route) holds everything the project-list projection does, so Projects opens
 * on it in place. A directory restored from the local store is not complete:
 * it is not paged.
 */
function fullServerSnapshot(current: CurrentWorkspace, viewerId: string, workspaceKey: string, loadedRequestKey?: string) {
  const full = bootstrapRequestKey(viewerId, workspaceKey)
  return (loadedRequestKey === full || loadedRequestKey === `${full}:local-store`) && !current.sync && current.issueCollectionPaged === true
}

/** True when the active workspace snapshot only holds the project-list bootstrap projection (viewer-only memberships, empty members). */
export function loadedProjectListProjection(viewerId?: string, workspaceKey?: string, loadedRequestKey?: string): boolean {
  if (!viewerId || !workspaceKey || !loadedRequestKey) return false
  const key = bootstrapRequestKey(viewerId, workspaceKey, 'project-list')
  return loadedRequestKey === key || loadedRequestKey.startsWith(`${key}:`)
}

/**
 * Issue detail and history load separately, and the project list pages its
 * rows from the project directory. Retaining a confirmed workspace directory
 * keeps planning data available for Back, without a workspace reload.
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
  if (projection !== 'issue-detail' && projection !== 'project-list' || !current || !requestedWorkspaceKey || !viewerId || current.resourceDetailsOmitted ||
      current.workspace.urlKey !== requestedWorkspaceKey || current.viewer.id !== viewerId) return false
  if (projection === 'project-list') return fullServerSnapshot(current, viewerId, requestedWorkspaceKey, loadedRequestKey)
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
  const full = bootstrapRequestKey(viewerId, workspaceKey)
  if (routeProjection === 'issue-detail' && loadedRequestKey === full) return undefined
  if (routeProjection === 'project-list' && (loadedRequestKey === full || loadedRequestKey === `${full}:local-store`)) return undefined
  return routeProjection
}
