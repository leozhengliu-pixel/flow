import type { BootstrapData } from '@/types/flow'
import { roleAllowed } from './settings-access'

/**
 * Whether the viewer may edit initiatives, which includes linking a project to
 * one: Settings › Security (the API's "initiative" permission; unset means
 * every member).
 */
export function canEditInitiatives(data: Pick<BootstrapData, 'viewerRole' | 'workspaceSettings'>): boolean {
  return roleAllowed(data.viewerRole, data.workspaceSettings?.initiativePermission, 'members')
}

let viewerMayEditInitiatives = true

/** The app sets the signed-in viewer's permission whenever the workspace bootstrap changes, as for invitations. */
export function setViewerCanEditInitiatives(value: boolean) {
  viewerMayEditInitiatives = value
}

export function viewerCanEditInitiatives() {
  return viewerMayEditInitiatives
}
