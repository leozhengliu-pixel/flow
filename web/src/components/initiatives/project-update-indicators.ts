import { createContext, useContext, useEffect, useMemo, useState } from 'react'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { ApiError, currentReadSession, singleReadAttempt } from '@/lib/api-client'
import { entityUpdatesEventTarget, ProjectUpdateDates, requestEntityUpdates } from '@/lib/entity-updates'
import { firstById } from '@/lib/first-by-id'
import { syncClientFor } from '@/lib/sync-client'
import { projectHasUpdates } from '@/lib/project-has-updates'
import { readQueryWindow, type ProjectServerWindowPage } from '@/lib/query-window-api'
import type { BootstrapData, RealtimeEvent } from '@/types/flow'

const empty = new Map<string, boolean>()
export const ProjectUpdateIndicators = createContext<ReadonlyMap<string, boolean> | undefined>(undefined)

export function useProjectHasUpdates(rows?: ReadonlyMap<string, boolean>, complete = false): typeof projectHasUpdates {
  const dates = useContext(ProjectUpdateDates)
  const shared = useContext(ProjectUpdateIndicators)
  const indicators = rows ?? shared
  return (project, updates) => {
    if (complete || updates?.[project.id]) return Boolean(updates?.[project.id]?.length)
    if (dates?.has(project.id)) return Boolean(dates.get(project.id)?.date)
    return indicators?.get(project.id) ?? projectHasUpdates(project, updates)
  }
}

// Keep existence separate from history. Only an opened preview needs bodies,
// and a later edit or a loaded empty history takes precedence over this read.
export function useProjectUpdateIndicators(data: BootstrapData, ids: string[]) {
  const dates = useContext(ProjectUpdateDates)
  const histories = useLatestRef(data.projectUpdates)
  const workspace = data.workspace.urlKey
  const epoch = data.sync?.authzEpoch
  const enabled = Boolean(data.issueCollectionPaged && ids.length)
  const projects = useMemo(() => enabled ? firstById(data.projects) : undefined, [data.projects, enabled])
  const client = syncClientFor(data)
  // Directory snapshots carry updatedAt. A synced record can advance independently.
  const key = enabled ? JSON.stringify({ workspace, viewer: data.viewer.id, epoch, rows: ids.map(id => [
    id, `${projects?.get(id)?.updatedAt ?? ''}/${client?.get({ kind: 'project', id })?.version ?? ''}`,
  ]) }) : ''
  const [state, setState] = useState<{ key: string; values: Map<string, boolean> }>()
  useEffect(() => {
    if (!key) return
    const requested = new Map<string, string>(JSON.parse(key).rows)
    const controller = new AbortController()
    const signal = AbortSignal.any([controller.signal, currentReadSession()])
    const pending = new Set(requested.keys())
    const failed = new Set<string>()
    const active = new Map<string, string[]>()
    async function load(values: string[]) {
      for (const id of values) active.set(id, values)
      const query = { schema: 1 as const, display: { grouping: 'No grouping', subGrouping: 'No grouping', showClosed: 'All' },
        filters: [{ field: 'project', operator: 'is', values }] }
      let cursor: string | undefined
      let offset = -1
      do {
        const page = await singleReadAttempt(signal, () => readQueryWindow<ProjectServerWindowPage>(workspace, 'projects', query, cursor, signal))
        if (signal.aborted || (epoch && page.authzEpoch !== epoch)) return
        if (page.hasMore && page.offset <= offset) return
        offset = page.offset
        const entries = page.items.filter(({ id }) => active.get(id) === values)
        for (const { id } of entries) {
          active.delete(id)
          dates?.set(id, { date: page.latestUpdates?.[id] ?? null, version: requested.get(id)! })
        }
        if (entries.length) setState(previous => {
          const next = new Map(previous?.key === key ? previous.values : undefined)
          for (const { id } of entries) next.set(id, Boolean(page.latestUpdates?.[id]))
          return { key, values: next }
        })
        if (!page.hasMore) break
        cursor = page.nextCursor
      } while (offset + 1 < values.length)
    }
    // Coalesce activity received during a read. A newer event takes
    // precedence over the outstanding answer for just that project.
    let running = 0
    function drain() {
      while (pending.size && running < 2 && !signal.aborted) {
        const values: string[] = []
        for (const id of pending) {
          pending.delete(id)
          if (histories.current?.[id] || dates?.get(id)?.version === requested.get(id)) continue
          dates?.delete(id)
          values.push(id)
          if (values.length === 100) break
        }
        if (!values.length) continue
        running++
        void load(values).catch(error => {
          if (signal.aborted) return
          const missing = values.filter(id => active.get(id) === values)
          if (error instanceof ApiError && [400, 404, 405, 501].includes(error.status)) requestEntityUpdates('project', missing)
          else for (const id of missing) failed.add(id)
        }).finally(() => { running--; drain() })
      }
    }
    const onActivity = (event: Event) => {
      const target = entityUpdatesEventTarget((event as CustomEvent<RealtimeEvent>).detail ?? { type: '' })
      if (target?.kind !== 'project' || !requested.has(target.id)) return
      dates?.delete(target.id)
      failed.delete(target.id)
      active.delete(target.id)
      pending.add(target.id)
      queueMicrotask(drain)
    }
    const retry = () => {
      for (const id of failed) pending.add(id)
      failed.clear()
      drain()
    }
    window.addEventListener('online', retry)
    window.addEventListener('flow:pulse-activity', onActivity)
    drain()
    return () => {
      controller.abort()
      window.removeEventListener('online', retry)
      window.removeEventListener('flow:pulse-activity', onActivity)
    }
  }, [dates, epoch, histories, key, workspace])
  return key ? state?.key === key ? state.values : empty : undefined
}
