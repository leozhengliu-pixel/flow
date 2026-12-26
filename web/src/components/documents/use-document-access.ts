import { useCallback, useEffect, useRef, useState } from 'react'

import { ApiError } from '@/lib/api-client'
import { DOCUMENT_ACCESS_CHANGED_EVENT, getDocumentAccess, type DocumentAccess } from '@/lib/document-access-api'
import type { BootstrapData, FlowDocument } from '@/types/flow'
import { documentViewerRole, lesserDocumentRole } from './document-role'

export type DocumentAccessState =
  | { status: 'loading'; access?: undefined }
  | { status: 'ready'; access: DocumentAccess }
  | { status: 'error'; access?: DocumentAccess }
  /** The server has no share state for this document (the endpoint is not there): the page shows no Share button. */
  | { status: 'unsupported'; access?: undefined }

const LOADING: DocumentAccessState = { status: 'loading' }

/**
 * The share state of one document (`GET /api/documents/{id}/access`). It reads once when the document opens, again each time the
 * popover opens (`refresh`) and after any permission event for the document, and takes the state a write answered with (`replace`).
 * The state belongs to one document: another document starts loading again.
 */
export function useDocumentAccess(documentId: string, enabled: boolean, page?: { data: BootstrapData; document: FlowDocument }) {
  const document = page?.document
  const [box, setBox] = useState<{ id: string; value: DocumentAccessState; resyncFrom?: FlowDocument }>({ id: documentId, value: LOADING })
  let state = box.id === documentId ? box.value : LOADING
  // The replacement document and the access request can arrive in either order.
  // Until access succeeds, its last answer and the document both limit controls.
  if (box.resyncFrom && page && box.resyncFrom !== document && state.access) {
    const viewerRole = lesserDocumentRole(state.access.viewerRole, documentViewerRole(page.data, page.document))
    if (viewerRole !== state.access.viewerRole) {
      state = { ...state, access: { ...state.access, viewerRole, canManage: false, canRestrict: false } }
    }
  }
  const generation = useRef(0)
  const refresh = useCallback(() => {
    const ticket = ++generation.current
    return getDocumentAccess(documentId).then(
      access => { if (ticket === generation.current) setBox({ id: documentId, value: { status: 'ready', access } }) },
      (error: unknown) => {
        if (ticket !== generation.current) return
        setBox(current => {
          if (current.id === documentId && current.value.access) {
            return { ...current, value: { status: 'error', access: current.value.access } }
          }
          const unsupported = error instanceof ApiError && [404, 405, 501].includes(error.status)
          return { id: documentId, value: unsupported ? { status: 'unsupported' } : { status: 'error' } }
        })
      },
    )
  }, [documentId])
  const replace = useCallback((access: DocumentAccess) => { generation.current += 1; setBox({ id: documentId, value: { status: 'ready', access } }) }, [documentId])
  useEffect(() => {
    if (!enabled) return
    void refresh()
    return () => { generation.current += 1 }
  }, [enabled, refresh])
  useEffect(() => {
    if (!enabled) return
    const onChange = (event: Event) => {
      const detail = (event as CustomEvent<{ documentId?: string; resync?: boolean }>).detail
      if (detail?.resync && document) setBox(current => current.id === documentId && !current.resyncFrom ? { ...current, resyncFrom: document } : current)
      if (!detail?.documentId || detail.documentId === documentId) void refresh()
    }
    window.addEventListener(DOCUMENT_ACCESS_CHANGED_EVENT, onChange)
    return () => window.removeEventListener(DOCUMENT_ACCESS_CHANGED_EVENT, onChange)
  }, [document, documentId, enabled, refresh])
  return { state, refresh, replace }
}
