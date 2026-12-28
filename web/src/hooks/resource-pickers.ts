import { useCallback, useContext, useEffect, useMemo, useState } from 'react'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { loadResourcePeople, resourceRefreshPending } from '@/lib/resource-window-adapters'
import { syncClientFor, SyncResetRequired } from '@/lib/sync-client'
import { markSuspendedMembersInactive } from '@/lib/people'
import { listProjectRecords, searchDocuments, type ProjectQueryPage } from '@/lib/api'
import { toast } from '@/lib/toast'
import { ApiError } from '@/lib/api-client'
import type { BootstrapData, FlowDocument, Project, User } from '@/types/flow'

const noPeople: User[] = []
const noDocuments: FlowDocument[] = []
const noProjects: Project[] = []
const accessDenied = (error: unknown) => error instanceof ApiError && [401, 403].includes(error.status)

export function useResourcePeople(users: User[], active = true): User[] {
  const { people, retry } = useResourcePeoplePicker(users, active)
  useEffect(() => {
    if (retry) toast.error('Could not load people', { action: { label: 'Retry', onClick: retry } })
  }, [retry])
  return people
}

/** Loaded reference identities stay available even when they are no longer eligible for a new selection. */
export function useResourcePeoplePicker(users: User[], active = true) {
  const data = useContext(ApplicationStoreContext)?.data
  const workspacePool = users === data?.users
  const client = syncClientFor(data)
  const workspace = data?.workspace.urlKey
  const viewer = data?.viewer.id
  const epoch = data?.sync?.authzEpoch
  const members = data?.members
  // Workspace bootstraps carry the viewer's directory. Sync can also hold just referenced users,
  // and the project-list projection leaves out who is suspended.
  const complete = data?.sync
    ? data.sync.collections.user?.complete || client?.windows.get({ kind: 'user' })?.completeness === 'complete'
    : Boolean(members?.length)
  const scope = useMemo(() => active && workspacePool && !complete && workspace && viewer
    ? { workspace, viewer, epoch, client, users, members } : undefined,
  [active, client, complete, epoch, members, users, viewer, workspace, workspacePool])
  const [loaded, setLoaded] = useState<{ scope: typeof scope; users?: User[]; failed?: boolean }>()
  const [attempt, setAttempt] = useState(0)
  const retry = useCallback(() => { setLoaded(undefined); setAttempt(value => value + 1) }, [])
  useEffect(() => {
    if (!scope || client?.disposed || resourceRefreshPending(client)) return
    const controller = new AbortController()
    const signal = client?.requestSignal(controller.signal) ?? controller.signal
    void loadResourcePeople(scope.workspace, signal, client).then(people => {
      if (!signal.aborted) setLoaded({ scope, users: people })
    }).catch(error => {
      if (signal.aborted) return
      const revoked = error instanceof SyncResetRequired || accessDenied(error)
      setLoaded({ scope, failed: !revoked })
      if (revoked && client && !client.disposed && !resourceRefreshPending(client)) client.requestReset()
    })
    return () => controller.abort()
  }, [attempt, client, scope])
  const current = scope && loaded?.scope === scope ? loaded : undefined
  const people = useMemo(() => {
    if (client?.disposed) return noPeople
    // Some controls pass an intentionally restricted set, such as eligible assignees.
    if (!workspacePool || !active) return users
    if (complete) return markSuspendedMembersInactive(users, members)
    if (!current || current.failed) return users
    if (!current.users) return noPeople
    const eligible = new Map(current.users.map(user => [user.id, user]))
    const references = users.map(user => ({ ...user, active: eligible.has(user.id) && user.active !== false && eligible.get(user.id)?.active !== false }))
    return markSuspendedMembersInactive([...new Map([...current.users, ...references].map(user => [user.id, user])).values()], members)
  }, [active, client?.disposed, complete, current, members, users, workspacePool])
  return { people, retry: current?.failed ? retry : undefined }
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
