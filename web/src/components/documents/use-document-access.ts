import { useCallback, useEffect, useRef, useState } from 'react'

import { ApiError } from '@/lib/api-client'
import { DOCUMENT_ACCESS_CHANGED_EVENT, getDocumentAccess, type DocumentAccess } from '@/lib/document-access-api'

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
export function useDocumentAccess(documentId: string, enabled: boolean) {
  const [box, setBox] = useState<{ id: string; value: DocumentAccessState }>({ id: documentId, value: LOADING })
  const state = box.id === documentId ? box.value : LOADING
  const generation = useRef(0)
  const refresh = useCallback(() => {
    const ticket = ++generation.current
    return getDocumentAccess(documentId).then(
      access => { if (ticket === generation.current) setBox({ id: documentId, value: { status: 'ready', access } }) },
      (error: unknown) => {
        if (ticket !== generation.current) return
        if (error instanceof ApiError && (error.status === 404 || error.status === 405 || error.status === 501)) setBox({ id: documentId, value: { status: 'unsupported' } })
        else setBox(current => ({ id: documentId, value: { status: 'error', access: current.id === documentId ? current.value.access : undefined } }))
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
      // A replacement document carries its own grants even if the access read fails.
      if (detail?.resync) setBox({ id: documentId, value: LOADING })
      if (!detail?.documentId || detail.documentId === documentId) void refresh()
    }
    window.addEventListener(DOCUMENT_ACCESS_CHANGED_EVENT, onChange)
    return () => window.removeEventListener(DOCUMENT_ACCESS_CHANGED_EVENT, onChange)
  }, [documentId, enabled, refresh])
  return { state, refresh, replace }
}
