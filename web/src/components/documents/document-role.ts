import type { BootstrapData, FlowDocument } from '@/types/flow'

export type DocumentRole = 'owner' | 'editor' | 'commenter' | 'viewer' | 'none'

const rank: Record<DocumentRole, number> = { none: 0, viewer: 1, commenter: 2, editor: 3, owner: 4 }

function normalizeRole(value: string | undefined): DocumentRole {
  const role = (value ?? '').trim().toLowerCase()
  return role === 'owner' || role === 'editor' || role === 'commenter' || role === 'viewer' ? role : 'none'
}

export function lesserDocumentRole(confirmed: string, embedded: DocumentRole): DocumentRole {
  const role = normalizeRole(confirmed)
  return rank[role] <= rank[embedded] ? role : embedded
}

// Use the server's decision when available. Older servers only send
// the permissions embedded in the document.
export function documentViewerRole(data: Pick<BootstrapData, 'viewer' | 'viewerRole' | 'workspace' | 'teamMembers'>, document: Pick<FlowDocument, 'creator' | 'permissions' | 'teamIds'>, currentRole?: string): DocumentRole {
  if (currentRole !== undefined) return normalizeRole(currentRole)
  const viewerRole = String(data.viewerRole ?? '')
  if (viewerRole === 'admin' || viewerRole === 'owner' || document.creator.id === data.viewer.id) return 'owner'
  const memberOf = (teamId: string) => (data.teamMembers ?? []).some(member => member.userId === data.viewer.id && member.teamId === teamId)
  let best: DocumentRole = 'none'
  for (const permission of document.permissions ?? []) {
    const matched = permission.subjectType === 'user' ? permission.subjectId === data.viewer.id
      : permission.subjectType === 'workspace' ? !permission.subjectId || permission.subjectId === data.workspace.id || permission.subjectId === data.workspace.urlKey
        : permission.subjectType === 'team' ? memberOf(permission.subjectId) : false
    const role = normalizeRole(permission.role)
    if (matched && rank[role] > rank[best]) best = role
  }
  if (best !== 'none') return best
  // Team members can always read a team document; grants decide the rest.
  if ((document.permissions ?? []).length) return document.teamIds.some(memberOf) ? 'viewer' : 'none'
  if (!document.teamIds.length || document.teamIds.some(memberOf)) return 'viewer'
  return 'none'
}

export const canEditDocument = (role: DocumentRole) => rank[role] >= rank.editor
export const canCommentOnDocument = (role: DocumentRole) => rank[role] >= rank.commenter
