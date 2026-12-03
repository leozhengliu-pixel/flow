import { useContext, useEffect, useMemo, useState } from 'react'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { loadResourcePeople, resourceRefreshPending } from '@/lib/resource-window-adapters'
import { syncClientFor, SyncResetRequired } from '@/lib/sync-client'
import { markSuspendedMembersInactive } from '@/lib/people'
import { searchDocuments } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import type { BootstrapData, FlowDocument, User } from '@/types/flow'

const noPeople: User[] = []
const noDocuments: FlowDocument[] = []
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
