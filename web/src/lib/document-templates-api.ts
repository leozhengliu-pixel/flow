import { request } from '@/lib/api-client'

/** One row of the template picker (`GET /api/document-templates`): what the viewer may start a document from. */
export interface DocumentTemplateChoice {
  id: string
  /** Empty for a workspace-wide template. */
  teamId: string
  name: string
  description?: string
  title?: string
  icon?: string
  color?: string
}

/** The templates the viewer can use for a document in `teamId` (the workspace's plus that team's); the workspace's alone without one. */
export function listDocumentTemplateChoices(teamId?: string, signal?: AbortSignal): Promise<DocumentTemplateChoice[]> {
  return request(`/api/document-templates${teamId ? `?teamId=${encodeURIComponent(teamId)}` : ''}`, { signal })
}

/** Dispatched when a `document_template.*` realtime event arrives, so an open picker re-reads what is available. */
export const DOCUMENT_TEMPLATES_CHANGED_EVENT = 'flow:document-templates-changed'
