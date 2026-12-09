import { useEffect, useState, type Dispatch, type SetStateAction } from 'react'
import { ApiError } from '@/lib/api-client'
import { findDocumentBySlugSuffix } from '@/lib/document-slug'
import { syncClientFor, SyncResetRequired } from '@/lib/sync-client'
import { applyResourceDocument, loadResourceComments, loadResourceDocument, refreshResourceDocument, resourceTrashedDocument } from '@/lib/resource-window-adapters'
import { useLatestRef } from '@/hooks/use-latest-ref'
import type { BootstrapData, FlowDocument } from '@/types/flow'

export type RouteDocumentState = 'loading' | 'missing' | undefined

// A successful route read can return an empty body, just like a stripped workspace snapshot.
const loadedRouteBodies = new WeakSet<FlowDocument>()
export const hasLoadedRouteDocumentBody = (document: FlowDocument) => loadedRouteBodies.has(document)

/**
 * A document link can name a document the loaded workspace data does not hold yet: one an Agent reply just wrote, or
 * one another person or tab created a moment ago. The page then fetches it by its slug (or id) and adds it to the
 * workspace data instead of showing nothing; only a document the server does not know (or the viewer may not open)
 * reads as not found.
 */
export function useRouteDocument({ data, slugId, found, missingFromBootstrap, setData }: {
  data: BootstrapData | null | undefined
  /** The document route's slug, or undefined on any other route. */
  slugId: string | undefined
  /** The page already has the document (or its trash entry). */
  found: boolean
  missingFromBootstrap?: boolean
  setData: Dispatch<SetStateAction<BootstrapData | null>>
}): RouteDocumentState {
  const workspaceKey = data?.workspace.urlKey
  const latestData = useLatestRef(data)
  const client = syncClientFor(data)
  const trashed = slugId ? resourceTrashedDocument(data?.trash, slugId) : undefined
  const candidate = trashed?.document ?? data?.documents?.find(item => item.id === slugId || item.slugId === slugId) ?? (slugId ? findDocumentBySlugSuffix(data?.documents ?? [], slugId) : undefined)
  const candidateId = candidate?.id
  const record = candidate && client?.get({ kind: 'document', id: candidate.id })
  const commentScope = found && candidateId && !trashed && !candidate?.deletedAt ? JSON.stringify([data?.workspace.id, data?.viewer.id, data?.sync?.authzEpoch, candidateId]) : undefined
  useEffect(() => {
    if (!commentScope || !workspaceKey || !candidateId) return
    const snapshot = latestData.current!
    const controller = new AbortController()
    const signal = client?.requestSignal(controller.signal) ?? controller.signal
    const inScope = (current: BootstrapData | null): current is BootstrapData => current?.workspace.id === snapshot.workspace.id && current.viewer.id === snapshot.viewer.id && (!client || !client.disposed && syncClientFor(current) === client)
    void loadResourceComments(workspaceKey, candidateId, signal).then(comments => {
      if (signal.aborted) return
      setData(current => inScope(current) && !current.trash?.some(entry => entry.resourceType === 'document' && entry.resourceId === candidateId)
        ? { ...current, comments: { ...current.comments, [candidateId]: comments } } : current)
    }).catch(async error => {
      if (signal.aborted || !client || client.disposed) return
      const refused = error instanceof ApiError && [403, 404].includes(error.status)
      if (refused && client.manifest.capabilities.includes('resource-windows')) {
        // Trash can commit after a live read. Check the document before treating a refused thread as lost access.
        try {
          const loaded = await refreshResourceDocument(snapshot, candidateId, client.requestSignal())
          if (!signal.aborted) setData(current => inScope(current) ? applyResourceDocument(current, loaded) : current)
        } catch (readError) {
          if (!signal.aborted && readError instanceof ApiError && [401, 403, 404].includes(readError.status)) client.requestReset()
        }
      } else if (refused || error instanceof ApiError && error.status === 401) {
        client.requestReset()
      }
    })
    return () => controller.abort()
  }, [candidateId, client, commentScope, latestData, setData, workspaceKey])
  const missing = slugId && missingFromBootstrap
  const wanted = slugId && workspaceKey && data && (!data.resourceDetailsOmitted || client) && !found && !missing ? JSON.stringify([data.workspace.id, data.viewer.id, data.sync?.authzEpoch, slugId, record?.version, record?.completeness]) : undefined
  const [result, setResult] = useState<{ key: string; state: 'missing' }>()
  useEffect(() => {
    if (!wanted) return
    const slug = slugId!
    const snapshot = latestData.current!
    const viewerId = snapshot.viewer.id
    const workspaceId = snapshot.workspace.id
    const controller = new AbortController()
    let active = true
    const { signal } = controller
    loadResourceDocument(snapshot, slug, signal).then(loaded => {
      if (!active || client?.disposed) return
      const { document, entry } = loaded
      if (document.deletedAt && !entry) { setResult({ key: wanted, state: 'missing' }); return }
      setData(current => {
        if (!current || current.workspace.id !== workspaceId || current.viewer.id !== viewerId || client && (client.disposed || syncClientFor(current) !== client)) return current
        const next = applyResourceDocument(current, loaded)
        if (!client && !entry && typeof document.content === 'string') {
          const installed = next.documents.find(item => item.id === document.id)
          if (installed && installed.version === document.version) loadedRouteBodies.add(installed)
        }
        return next
      })
    }, error => {
      if (active && client && !client.disposed && error instanceof ApiError && [401, 403, 404].includes(error.status) && (error.status === 401 || candidateId)) { client.requestReset(); return }
      if (active && client && !client.disposed && (error instanceof SyncResetRequired || !(error instanceof ApiError && [403, 404].includes(error.status)))) { client.requestReset(true); return }
      if (active && !controller.signal.aborted && !client?.disposed) setResult({ key: wanted, state: 'missing' })
    })
    return () => { active = false; controller.abort() }
  }, [wanted, setData, client, slugId, candidateId, data?.workspace.id, data?.viewer.id, latestData])
  if (missing) return 'missing'
  if (!wanted) return undefined
  return result?.key === wanted ? result.state : 'loading'
}
