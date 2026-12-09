import { useContext, useEffect, useMemo, useState } from 'react'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { loadResourcePeople, resourceRefreshPending } from '@/lib/resource-window-adapters'
import { syncClientFor, SyncResetRequired } from '@/lib/sync-client'
import { markSuspendedMembersInactive } from '@/lib/people'
import { listProjectRecords, searchDocuments, type ProjectQueryPage } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import type { BootstrapData, FlowDocument, Project, User } from '@/types/flow'

const noPeople: User[] = []
const noDocuments: FlowDocument[] = []
const noProjects: Project[] = []
const accessDenied = (error: unknown) => error instanceof ApiError && [401, 403].includes(error.status)

/** Loaded reference identities stay available even when they are no longer eligible for a new selection. */
export function useResourcePeople(users: User[], active = true): User[] {
  const data = useContext(ApplicationStoreContext)?.data
  // Some controls pass an intentionally restricted set, such as eligible assignees.
  const workspacePool = users === data?.users
  const client = syncClientFor(data)
  const workspace = data?.workspace.urlKey
  const viewer = data?.viewer.id
  const epoch = data?.sync?.authzEpoch
  const [loaded, setLoaded] = useState<{ workspace: string; viewer: string; epoch?: string; users?: User[] }>()
  useEffect(() => {
    if (!active || !workspace || !viewer || !workspacePool || resourceRefreshPending(client)) return
    const controller = new AbortController()
    const signal = client?.requestSignal(controller.signal) ?? controller.signal
    void loadResourcePeople(workspace, signal, client).then(people => {
      if (!signal.aborted) setLoaded({ workspace, viewer, epoch, users: people })
    }).catch(error => {
      if (signal.aborted) return
      const revoked = error instanceof SyncResetRequired || accessDenied(error)
      if (revoked) setLoaded({ workspace, viewer, epoch })
      if (client && !client.disposed && !resourceRefreshPending(client)) client.requestReset(!revoked)
    })
    return () => controller.abort()
  }, [active, client, epoch, viewer, workspace, workspacePool])
  return useMemo(() => {
    if (client?.disposed) return noPeople
    if (!workspacePool) return users
    if (!loaded || loaded.workspace !== workspace || loaded.viewer !== viewer || loaded.epoch !== epoch) return users
    if (!loaded.users) return noPeople
    const eligible = new Map(loaded.users.map(user => [user.id, user]))
    const references = users.map(user => ({ ...user, active: eligible.has(user.id) && user.active !== false && eligible.get(user.id)?.active !== false }))
    return markSuspendedMembersInactive([...new Map([...loaded.users, ...references].map(user => [user.id, user])).values()], data?.members)
  }, [client?.disposed, data?.members, epoch, loaded, users, viewer, workspace, workspacePool])
}

export function useResourceMentionDocuments(data: BootstrapData | undefined, active: boolean, query: string): FlowDocument[] {
  const client = syncClientFor(data)
  const workspace = data?.workspace.urlKey
  const viewer = data?.viewer.id
  const epoch = data?.sync?.authzEpoch
  const [loaded, setLoaded] = useState<{ workspace: string; viewer: string; epoch?: string; query: string; documents?: FlowDocument[] }>()
  useEffect(() => {
    if (!active || !workspace || !viewer) return
    const controller = new AbortController()
    const signal = client?.requestSignal(controller.signal) ?? controller.signal
    const timer = window.setTimeout(() => {
      // searchDocuments is an existing title/content connection, separate from body hydration.
      void searchDocuments({ q: query, first: 20 }, signal, workspace).then(page => {
        if (!signal.aborted && Array.isArray(page.nodes)) setLoaded({ workspace, viewer, epoch, query, documents: page.nodes })
      }).catch(error => {
        if (signal.aborted) return
        const revoked = accessDenied(error)
        if (revoked) setLoaded({ workspace, viewer, epoch, query })
        if (client && !client.disposed) client.requestReset(!revoked)
      })
    }, query.trim() ? 150 : 0)
    return () => { window.clearTimeout(timer); controller.abort() }
  }, [active, client, epoch, query, viewer, workspace])
  return useMemo(() => {
    if (client?.disposed) return noDocuments
    if (!active || !loaded || loaded.workspace !== workspace || loaded.viewer !== viewer || loaded.epoch !== epoch) return data?.documents ?? noDocuments
    if (!loaded.documents) return noDocuments
    if (loaded.query !== query) return data?.documents ?? noDocuments
    return loaded.documents
  }, [active, client?.disposed, data?.documents, epoch, loaded, query, viewer, workspace])
}

/** The document detail surface loads selectable projects only while a picker is open. */
export function useDocumentProjectOptions(data: BootstrapData | undefined, active: boolean, search: string) {
  const client = syncClientFor(data)
  const workspace = data?.workspace.urlKey
  const scope = active && client?.surface === 'document-detail' && !client.disposed && client.manifest.capabilities.includes('resource-windows')
    ? client : undefined
  const query = search.trim()
  const [request, setRequest] = useState<{ scope: typeof scope; query: string; cursor?: string; retry?: number }>()
  const cursor = request?.scope === scope && request?.query === query ? request.cursor : undefined
  const retry = request?.scope === scope && request?.query === query ? request.retry : undefined
  const [result, setResult] = useState<{ scope: typeof scope; query: string; cursor?: string; retry?: number; page?: ProjectQueryPage; failed?: boolean }>()
  useEffect(() => {
    if (!scope || !workspace) return
    const controller = new AbortController()
    const signal = scope.requestSignal(controller.signal)
    const timer = window.setTimeout(() => {
      void listProjectRecords({ q: query, archived: 'false', limit: 50, cursor }, signal, workspace).then(page => {
        if (signal.aborted) return
        setResult(previous => {
          const held = cursor && previous?.scope === scope && previous.query === query ? previous.page?.items : undefined
          const items = held ? [...new Map([...held, ...page.items].map(project => [project.id, project])).values()] : page.items
          return { scope, query, cursor, retry, page: { ...page, items } }
        })
      }, error => {
        if (signal.aborted) return
        // A cursor is bound to the directory revision. Restart its query when it expires.
        if (cursor && error instanceof ApiError && error.status === 409) {
          setRequest({ scope, query })
          return
        }
        setResult(previous => ({ scope, query, cursor, retry, failed: true, page: cursor && previous?.scope === scope && previous.query === query ? previous.page : undefined }))
      })
    }, query && !cursor ? 150 : 0)
    return () => { window.clearTimeout(timer); controller.abort() }
  }, [scope, workspace, query, cursor, retry])
  const current = scope && result?.scope === scope && result.query === query ? result : undefined
  const projects = data?.projects ?? noProjects
  const pending = Boolean(scope && (!current || current.cursor !== cursor || current.retry !== retry))
  const nextCursor = current?.page?.nextCursor
  let action: { label: string; select: () => void } | undefined
  if (!pending && current?.failed) action = { label: 'Retry', select: () => setRequest({ scope, query, cursor, retry: (retry ?? 0) + 1 }) }
  else if (!pending && nextCursor) action = { label: 'Load more', select: () => setRequest({ scope, query, cursor: nextCursor }) }
  return {
    projects: current?.page ? [...projects, ...current.page.items.filter(project => !projects.some(item => item.id === project.id))] : projects,
    pending,
    action,
  }
}
