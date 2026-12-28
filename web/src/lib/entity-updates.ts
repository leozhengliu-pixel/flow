import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { createContext, useCallback, useContext, useEffect, useRef, useState } from 'react'
import { listInitiativeUpdates, listProjectUpdates } from '@/lib/api'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { currentReadSession, singleReadAttempt } from '@/lib/api-client'
import { readQueryWindow, type ProjectServerWindowPage } from '@/lib/query-window-api'
import { accessReadWindow } from '@/lib/inbox-unread'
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

const VISIBLE_EVENT = 'flow:visible-update-histories'
const TEAM_CHANGED = 'flow:team-history-changed'
function visibleHistories() {
  const visible: Request[] = []
  window.dispatchEvent(new CustomEvent(VISIBLE_EVENT, { detail: visible }))
  return visible
}

function useVisibleHistory(kind: EntityUpdatesKind, key?: string, mode?: 'team' | 'request') {
  useEffect(() => {
    if (!key) return
    const ids = key.split(',')
    const include = (event: Event) => (event as CustomEvent<Request[]>).detail.push({ kind, ids, mode: mode === 'team' ? mode : undefined })
    window.addEventListener(VISIBLE_EVENT, include)
    if (mode === 'request') requestEntityUpdates(kind, ids)
    if (mode === 'team') window.dispatchEvent(new Event(TEAM_CHANGED))
    return () => {
      window.removeEventListener(VISIBLE_EVENT, include)
      if (mode === 'team') window.dispatchEvent(new Event(TEAM_CHANGED))
    }
  }, [key, kind, mode])
}

/** Requests updates for the given entities whenever the id list changes. */
export function useRequestEntityUpdates(kind: EntityUpdatesKind, ids: readonly (string | undefined)[], mode?: 'team') {
  useVisibleHistory(kind, ids.filter(Boolean).join(','), kind === 'project' && mode === 'team' ? mode : 'request')
}

export function useProjectHistory(id?: string, kind: EntityUpdatesKind = 'project') {
  const data = useContext(ApplicationStoreContext)?.data
  useVisibleHistory(kind, id)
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
  const pending = useRef<AbortController | undefined>(undefined)
  const [{ dates, resume }, reset] = useState<{ dates: UpdateDates; resume: Request[] }>(() => ({ dates: new Map(), resume: [] }))
  useResetOnChange([data?.workspace.id, workspaceKey, viewerId, data?.sync?.authzEpoch, paged], () => reset({ dates: new Map(), resume: [] }))

  useEffect(() => {
    if (!paged || !workspaceKey || !viewerId) return
    const reads = accessReadWindow()
    const onReconnect = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail?.workspaceKey !== workspaceKey || !detail.reconnect) return
      reads.changed(() => {
        pending.current?.abort()
        const visible = visibleHistories()
        const keep = new Set(visible.flatMap(({ kind, ids }) => ids.map(id => `${kind}:${id}`)))
        const retain = <T,>(kind: EntityUpdatesKind, rows: Record<string, T> = {}) =>
          Object.fromEntries(Object.entries(rows).filter(([id]) => keep.has(`${kind}:${id}`)))
        // Keep displayed rows during the read. A fresh loader retires pending reads and loaded IDs together.
        setData(current => current?.workspace.urlKey === workspaceKey && current.viewer.id === viewerId && current.issueCollectionPaged
          ? { ...current, projectUpdates: retain('project', current.projectUpdates), initiativeUpdates: retain('initiative', current.initiativeUpdates) } : current)
        reset({ dates: new Map(), resume: visible })
      })
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, onReconnect)
    return () => { reads.cancel(); window.removeEventListener(ISSUE_QUERY_INVALIDATED, onReconnect) }
  }, [paged, workspaceKey, viewerId, data?.sync?.authzEpoch, setData])

  useEffect(() => {
    if (!paged || !workspaceKey || !viewerId) return
    const controller = pending.current = new AbortController()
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
    let team: AbortController | undefined
    let projects = new Set<string>()
    const checkTeam = async () => {
      team?.abort()
      projects = new Set(visibleHistories().flatMap(row => row.mode === 'team' ? row.ids : []))
      const ids = [...projects]
      for (const id of ids) loaded.delete('project:' + id)
      if (ids.length < 2) return requestEntityUpdates('project', ids, 'team')
      team = new AbortController()
      const signal = AbortSignal.any([team.signal, controller.signal, currentReadSession()])
      let epoch = latest.current?.sync?.authzEpoch
      const populated = new Set<string>()
      try {
        for (let i = 0; i < ids.length; i += 100) {
          const values = ids.slice(i, i + 100)
          const query = { schema: 1 as const, display: { grouping: 'No grouping', subGrouping: 'No grouping', showClosed: 'All' },
            filters: [{ field: 'project', operator: 'is', values }] }
          const page = await singleReadAttempt(signal, () => readQueryWindow<ProjectServerWindowPage>(workspaceKey, 'projects', query, undefined, signal))
          if (signal.aborted) return
          epoch ??= page.authzEpoch
          const returned = new Set(page.items.map(row => row.id))
          const dates = Object.entries(page.latestUpdates ?? {})
          if (page.hasMore || page.offset || page.total !== values.length || page.items.length !== values.length ||
              page.authzEpoch !== epoch || values.some(id => !returned.has(id)) ||
              dates.some(([id, at]) => !returned.has(id) || !Number.isFinite(Date.parse(at)))) return requestEntityUpdates('project', ids, 'team')
          for (const [id] of dates) populated.add(id)
        }
      } catch { populated.clear() }
      // A server without update dates and an entirely empty team look alike.
      if (!signal.aborted) requestEntityUpdates('project', populated.size
        ? ids.filter(id => populated.has(id) || latest.current?.projectUpdates[id]?.length) : ids, 'team')
    }
    const onActivity = (event: Event) => {
      const target = entityUpdatesEventTarget((event as CustomEvent<RealtimeEvent>).detail ?? { type: '' })
      if (!target) return
      if (target.kind === 'project') dates.delete(target.id)
      const key = `${target.kind}:${target.id}`
      if (!loaded.has(key) && !inflight.has(key) && !(target.kind === 'project' && projects.has(target.id))) return
      enqueue(target.kind, target.id, 'refresh')
      pump()
    }
    window.addEventListener(REQUEST_EVENT, onRequest)
    window.addEventListener('flow:pulse-activity', onActivity)
    window.addEventListener(TEAM_CHANGED, checkTeam)
    for (const { kind, ids, mode } of resume) if (mode !== 'team') requestEntityUpdates(kind, ids, mode)
    void checkTeam()
    return () => {
      controller.abort()
      window.clearTimeout(timer)
      ready.clear()
      window.removeEventListener(TEAM_CHANGED, checkTeam)
      window.removeEventListener(REQUEST_EVENT, onRequest)
      window.removeEventListener('flow:pulse-activity', onActivity)
    }
  }, [dates, latest, paged, resume, setData, viewerId, workspaceKey])
  return dates
}
