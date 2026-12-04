import type { FlowDocument } from '@/types/flow'
import { useResourceRevisions, type RevisionSelection } from './use-resource-revisions'

/**
 * The document with its older versions' bodies, for views that compare or show versions (history, author labels).
 * Workspace data carries older versions without their bodies (`_offloaded`); they are fetched once when `enabled`.
 */
export function useLoadedRevisions<T extends Pick<FlowDocument, 'id' | 'revisions'>>(document: T, enabled: boolean, selection?: RevisionSelection): T {
  return useResourceRevisions(document, enabled, selection)
}
