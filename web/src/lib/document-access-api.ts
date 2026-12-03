import { jsonRequest, request } from '@/lib/api-client'
import type { DocumentPermission } from '@/types/flow'

/** Who can open a document besides the people it is shared with. */
export type DocumentAccessLevel = 'workspace' | 'team' | 'restricted'
export type DocumentShareRole = 'editor' | 'commenter' | 'viewer'

/** `GET /api/documents/{id}/access`: the share state the Share popover shows. */
export interface DocumentAccess {
  documentId: string
  level: DocumentAccessLevel
  /** The general access role; absent while the document is restricted. */
  role?: DocumentShareRole
  viewerRole: 'owner' | DocumentShareRole | string
  canManage: boolean
  /** Whether general access may be made restricted: false for a team document until the server's team restrictions are on. */
  canRestrict?: boolean
  teamIds: string[]
  /** Path of the document, joined to the origin for the copied link. */
  path: string
  permissions: DocumentPermission[]
}

export interface DocumentAccessGrant {
  subjectType: 'user' | 'team'
  subjectId: string
  role: 'owner' | DocumentShareRole
}

/** `PATCH /api/documents/{id}/access`: a level change, direct grants, or both. */
export interface DocumentAccessChange {
  level?: DocumentAccessLevel
  role?: DocumentShareRole
  grants?: DocumentAccessGrant[]
}

export function getDocumentAccess(documentId: string, signal?: AbortSignal): Promise<DocumentAccess> {
  return request(`/api/documents/${encodeURIComponent(documentId)}/access`, { signal })
}

export function changeDocumentAccess(documentId: string, input: DocumentAccessChange): Promise<DocumentAccess> {
  return request(`/api/documents/${encodeURIComponent(documentId)}/access`, jsonRequest('PATCH', input))
}

/** Removes one person's or team's direct grant (`DELETE /api/documents/{id}/permissions/{permissionId}`); the caller drops the row. */
export async function removeDocumentAccessGrant(documentId: string, permissionId: string): Promise<void> {
  await request<void>(`/api/documents/${encodeURIComponent(documentId)}/permissions/${encodeURIComponent(permissionId)}`, { method: 'DELETE' })
}

/** The absolute link that opens the document: the access path under this origin. */
export function documentAccessLink(access: Pick<DocumentAccess, 'path'>) {
  return new URL(access.path, window.location.origin).href
}

/** Dispatched when a realtime document permission event (or a membership change) arrives, so open pages re-read the share state. */
export const DOCUMENT_ACCESS_CHANGED_EVENT = 'flow:document-access-changed'
