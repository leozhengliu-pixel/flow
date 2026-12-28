import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { createContext, useCallback, useContext, useEffect, useState } from 'react'
import { listInitiativeUpdates, listProjectUpdates } from '@/lib/api'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { useLatestRef } from '@/hooks/use-latest-ref'
import type { BootstrapData, InitiativeUpdate, ProjectUpdate, RealtimeEvent } from '@/types/flow'

/**
 * Paged workspaces no longer receive project/initiative updates in the
 * bootstrap. Surfaces that show them ask for the entities they render
 * (`useRequestEntityUpdates`); the app fetches those from
 * GET /api/{projects|initiatives}/{id}/updates and folds them into
 * `data.projectUpdates` / `data.initiativeUpdates`, so every existing
 * consumer and mutation handler keeps working. Non-paged workspaces keep the
 * bootstrap copy and requests are ignored.
 */
export type EntityUpdatesKind = 'project' | 'initiative'
const failureEvent = (kind: EntityUpdatesKind) => `flow:${kind}-history-failed`
const REQUEST_EVENT = 'flow:entity-updates-request'
type Request = { kind: EntityUpdatesKind; ids: string[]; mode?: 'refresh' | 'team' }

/** Asks the app to load updates for these entities (no-op outside paged mode). */
export function requestEntityUpdates(kind: EntityUpdatesKind, ids: readonly (string | undefined)[], mode?: Request['mode']) {
  const unique = [...new Set(ids.filter((id): id is string => Boolean(id)))]
  for (let i = 0; i < unique.length; i += MAX_PER_REQUEST) {
    window.dispatchEvent(new CustomEvent<Request>(REQUEST_EVENT, { detail: { kind, mode, ids: unique.slice(i, i + MAX_PER_REQUEST) } }))
  }
}

/** Requests updates for the given entities whenever the id list changes. */
export function useRequestEntityUpdates(kind: EntityUpdatesKind, ids: readonly (string | undefined)[], mode?: 'team') {
  const key = ids.filter(Boolean).join(',')
  useEffect(() => {
    if (key) requestEntityUpdates(kind, key.split(','), mode)
  }, [key, kind, mode])
}

export function useProjectHistory(id?: string, kind: EntityUpdatesKind = 'project') {
  const data = useContext(ApplicationStoreContext)?.data
  const missing = Boolean(id && data?.issueCollectionPaged && !entityUpdates(data, kind, id))
  const [failed, setFailed] = useState<string>()
  const error = missing && failed === id
  const reload = useCallback(() => missing && !error ? requestEntityUpdates(kind, [id], 'refresh') : setFailed(undefined), [error, id, kind, missing])
  useEffect(() => {
    if (!missing) return
    const onFailure = (event: Event) => { if ((event as CustomEvent).detail === id) setFailed(id) }
    window.addEventListener(failureEvent(kind), onFailure)
    if (error) window.addEventListener('online', reload)
    else requestEntityUpdates(kind, [id])
    return () => {
      window.removeEventListener(failureEvent(kind), onFailure)
      window.removeEventListener('online', reload)
    }
  }, [error, id, kind, missing, reload])
  return { loading: missing && !error, error, reload }
}

/** Realtime update events name the project/initiative they belong to. */
export function entityUpdatesEventTarget(event: Pick<RealtimeEvent, 'type' | 'aggregateId' | 'payload'>): { kind: EntityUpdatesKind; id: string } | undefined {
  const match = event.type.match(/^(project|initiative)\.update_|^(project|initiative)_update\./)
  if (!match) return undefined
  const kind = (match[1] ?? match[2]) as EntityUpdatesKind
  const payload = (event.payload ?? {}) as Record<string, unknown>
  const id = (kind === 'project' ? payload.projectId : payload.initiativeId) ?? event.aggregateId
  return typeof id === 'string' && id ? { kind, id } : undefined
}

const MAX_CONCURRENT = 4
const MAX_PER_REQUEST = 60

type SetData = (update: (current: BootstrapData | null) => BootstrapData | null) => void

export function mergeEntityUpdates(current: BootstrapData, kind: EntityUpdatesKind, id: string, updates: ProjectUpdate[] | InitiativeUpdate[]): BootstrapData {
  return kind === 'project'
    ? { ...current, projectUpdates: { ...(current.projectUpdates ?? {}), [id]: updates as ProjectUpdate[] } }
    : { ...current, initiativeUpdates: { ...(current.initiativeUpdates ?? {}), [id]: updates as InitiativeUpdate[] } }
}

type EntityUpdate = ProjectUpdate | InitiativeUpdate

function entityUpdates(data: BootstrapData | null, kind: EntityUpdatesKind, id: string): EntityUpdate[] | undefined {
  return kind === 'project' ? data?.projectUpdates?.[id] : data?.initiativeUpdates?.[id]
}

/** Apply only the changes that arrived locally while this particular read was pending. */
function rebaseEntityUpdates<T extends EntityUpdate>(before: T[] | undefined, current: T[] | undefined, incoming: T[]): T[] {
  if (before === current) return incoming
  const expected = new Map(before?.map(update => [update.id, update]))
  const held = new Set(current?.map(update => update.id))
  const merged = new Map(incoming.filter(update => !expected.has(update.id) || held.has(update.id)).map(update => [update.id, update]))
  for (const update of current ?? []) {
    if (expected.get(update.id) !== update) merged.set(update.id, update)
  }
  return [...merged.values()].sort((a, b) => b.createdAt.localeCompare(a.createdAt))
}

export function projectUpdatesSnapshot(data: BootstrapData | null) {
  if (!data || data.issueCollectionPaged) return undefined
  return { workspaceId: data.workspace.id, viewerId: data.viewer.id, updates: data.projectUpdates }
}

/** Full bootstraps also carry updates and can complete after a confirmed write. */
export function rebaseBootstrapProjectUpdates(before: ReturnType<typeof projectUpdatesSnapshot>, current: BootstrapData | null, next: BootstrapData): BootstrapData {
  if (!before || !current || next.issueCollectionPaged || current.issueCollectionPaged ||
      current.workspace.id !== next.workspace.id || current.viewer.id !== next.viewer.id ||
      before.workspaceId !== next.workspace.id || before.viewerId !== next.viewer.id || before.updates === current.projectUpdates) return next
  const projectUpdates = { ...next.projectUpdates }
  for (const { id } of next.projects) {
    const baseline = before.updates?.[id]
    const latest = current.projectUpdates?.[id]
    if (baseline !== latest) projectUpdates[id] = rebaseEntityUpdates(baseline, latest, projectUpdates[id] ?? [])
  }
  return { ...next, projectUpdates }
}

type UpdateDates = Map<string, { date: string | null; version: string }>
export const ProjectUpdateDates = createContext<UpdateDates | undefined>(undefined)

/** App-level loader: fetches requested entities' updates in paged mode. */
export function useEntityUpdatesLoader(data: BootstrapData | null, setData: SetData) {
  const workspaceKey = data?.workspace.urlKey
  const viewerId = data?.viewer.id
  const paged = Boolean(data?.issueCollectionPaged)
  const latest = useLatestRef(data)
  const [dates, setDates] = useState<UpdateDates>(() => new Map())
  useResetOnChange([data?.workspace.id, workspaceKey, viewerId, data?.sync?.authzEpoch, paged], () => setDates(new Map()))

  useEffect(() => {
    if (!paged || !workspaceKey || !viewerId) return
    const controller = new AbortController()
    const loaded = new Set<string>()
    const inflight = new Map<string, Request['mode']>()
    const ready = new Map<string, (current: BootstrapData) => BootstrapData>()
    let timer: number | undefined
    function flush(key?: string) {
      const changes = key ? [ready.get(key)!] : [...ready.values()]
      if (key) ready.delete(key)
      else {
        ready.clear()
        window.clearTimeout(timer)
        timer = undefined
      }
      if (changes.length) setData(current => {
        if (controller.signal.aborted || !current || current.workspace.urlKey !== workspaceKey || current.viewer.id !== viewerId) return current
        return changes.reduce((data, apply) => apply(data), current)
      })
    }
    const superseded = new Set<string>()
    const queue: { kind: EntityUpdatesKind; id: string }[] = []
    let active = 0
    const pump = () => {
      while (!controller.signal.aborted && active < MAX_CONCURRENT && queue.length) {
        const next = queue.shift()!
        const key = `${next.kind}:${next.id}`
        superseded.delete(key)
        active += 1
        const before = entityUpdates(latest.current, next.kind, next.id)
        const load = next.kind === 'project'
          ? listProjectUpdates(next.id, controller.signal, workspaceKey)
          : listInitiativeUpdates(next.id, controller.signal, workspaceKey)
        void load.then(updates => {
          if (controller.signal.aborted || superseded.has(key)) return
          loaded.add(key)
          ready.set(key, current => {
            const rebased = rebaseEntityUpdates(before, entityUpdates(current, next.kind, next.id), Array.isArray(updates) ? updates : [])
            return mergeEntityUpdates(current, next.kind, next.id, rebased as ProjectUpdate[] | InitiativeUpdate[])
          })
          if (inflight.get(key) === 'team') timer ??= window.setTimeout(flush, 100)
          else flush(key)
        }).catch(() => {
          if (!controller.signal.aborted && !superseded.has(key)) window.dispatchEvent(new CustomEvent(failureEvent(next.kind), { detail: next.id }))
        }).finally(() => {
          if (superseded.delete(key)) queue.push(next)
          else inflight.delete(key)
          active -= 1
          if (!active && !queue.length && timer !== undefined) flush()
          pump()
        })
      }
    }
    const enqueue = (kind: EntityUpdatesKind, id: string, mode?: Request['mode']) => {
      const key = `${kind}:${id}`
      if (mode === 'refresh') {
        ready.delete(key)
        if (inflight.has(key)) superseded.add(key)
      } else if (!mode && ready.has(key)) flush(key)
      if (inflight.has(key)) {
        if (mode !== 'team') inflight.set(key, mode)
        return
      }
      if (mode !== 'refresh' && loaded.has(key)) return
      inflight.set(key, mode)
      queue.push({ kind, id })
    }
    const onRequest = (event: Event) => {
      const detail = (event as CustomEvent<Request>).detail
      if (!detail) return
      detail.ids.slice(0, MAX_PER_REQUEST).forEach(id => enqueue(detail.kind, id, detail.mode))
      pump()
    }
    const onActivity = (event: Event) => {
      const target = entityUpdatesEventTarget((event as CustomEvent<RealtimeEvent>).detail ?? { type: '' })
      if (!target) return
      if (target.kind === 'project') dates.delete(target.id)
      const key = `${target.kind}:${target.id}`
      if (!loaded.has(key) && !inflight.has(key)) return
      enqueue(target.kind, target.id, 'refresh')
      pump()
    }
    window.addEventListener(REQUEST_EVENT, onRequest)
    // Updates posted while the connection was down were never announced here.
    const onReconnect = (event: Event) => { if ((event as CustomEvent<IssueQueryInvalidation>).detail?.reconnect) dates.clear() }
    window.addEventListener('flow:pulse-activity', onActivity)
    window.addEventListener(ISSUE_QUERY_INVALIDATED, onReconnect)
    return () => {
      controller.abort()
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, onReconnect)
      window.clearTimeout(timer)
      ready.clear()
      window.removeEventListener(REQUEST_EVENT, onRequest)
      window.removeEventListener('flow:pulse-activity', onActivity)
    }
  }, [dates, latest, paged, setData, viewerId, workspaceKey])
  return dates
}
