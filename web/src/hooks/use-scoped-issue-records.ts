import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { readParts, readRefused, retryRead } from '@/lib/read-retry'
import { useEffect, useMemo, useReducer, useRef, useState } from 'react'
import { listIssueRecords, type IssueQueryInput } from '@/lib/api'
import { useIssueQueryRefresh } from './use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

const PAGE_SIZE = 500
const MAX_PENDING_ISSUES = 2000
const allIssues = () => true
const EMPTY_ISSUES: Issue[] = []

export async function readScopedIssueRecords(query: IssueQueryInput, workspaceKey: string, signal?: AbortSignal, part = readParts()) {
  const items = new Map<string, Issue>()
  let cursor: string | undefined
  do {
    const page = await part(JSON.stringify([query, cursor]), () => listIssueRecords({ ...query, limit: PAGE_SIZE, cursor, includeTotal: false }, signal, workspaceKey))
    for (const issue of [...page.items, ...(page.descendants ?? [])]) items.set(issue.id, issue)
    if (page.nextCursor && page.nextCursor === cursor) throw new Error('Issue cursor did not advance')
    if (page.hasMore && !page.nextCursor) throw new Error('Issue page is missing its next cursor')
    cursor = page.hasMore ? page.nextCursor : undefined
  } while (cursor && !signal?.aborted)
  return [...items.values()]
}

// Both responses are in ascending sort order, with the issue ID breaking ties.
function mergeCycleRows(current: Issue[], requested: string[], incoming: Issue[]) {
  const replaced = new Set([...requested, ...incoming.map(issue => issue.id)])
  const merged: Issue[] = []
  let i = 0
  for (const issue of current) {
    if (replaced.has(issue.id)) continue
    while (i < incoming.length && (incoming[i].sortOrder < issue.sortOrder ||
      incoming[i].sortOrder === issue.sortOrder && incoming[i].id < issue.id)) merged.push(incoming[i++])
    merged.push(issue)
  }
  return merged.concat(incoming.slice(i))
}

/** Load relatives by ID so a filtered page still has parent trails and child progress. */
export async function readIssueHierarchy(issues: readonly Issue[], workspaceKey: string, signal: AbortSignal, includeDescendants = false, part = readParts()) {
  const requested = new Set(issues.map(issue => issue.id))
  const related: Issue[] = []
  const descendantIds = new Set(issues.flatMap(issue => issue.subIssueIds ?? []))
  let pending = [...descendantIds, ...issues.flatMap(issue => issue.parentId ? [issue.parentId] : [])]
  while (pending.length) {
    signal.throwIfAborted()
    const missing = [...new Set(pending)].filter(id => !requested.has(id))
    pending = []
    for (let start = 0; start < missing.length; start += 100) {
      const values = missing.slice(start, start + 100)
      values.forEach(id => requested.add(id))
      const records = await readScopedIssueRecords({ archived: 'all', filter: { field: 'id', values } }, workspaceKey, signal, part)
      for (const issue of records) {
        related.push(issue)
        if (issue.parentId) pending.push(issue.parentId)
        if (includeDescendants && descendantIds.has(issue.id) && !issue.archivedAt) {
          for (const id of issue.subIssueIds ?? []) {
            descendantIds.add(id)
            pending.push(id)
          }
        }
      }
    }
  }
  return related
}

/**
 * Issues for a scoped surface (cycle, triage…). With a complete bootstrap collection the local
 * predicate is used; in server-paged workspaces the scope is loaded from `/api/issue-records`
 * in cursor order. This is for a specific scope that needs all its matches at once.
 */
export function useScopedIssueRecords(data: BootstrapData | undefined, query: IssueQueryInput, predicate: (issue: Issue) => boolean = allIssues, enabled = true, includeHierarchy: boolean | 'tree' = false, filterCounts = false) {
  const paged = Boolean(data?.issueCollectionPaged) && enabled
  const workspaceKey = data?.workspace.urlKey ?? ''
  const localIssues = data?.issues ?? EMPTY_ISSUES
  const queryKey = paged ? JSON.stringify(query) : ''
  const cycleArrival = useRef<((ids: string[]) => void) | undefined>(undefined)
  const [attempt, restart] = useReducer((value: number) => value + 1, 0)
  const [remote, setRemote] = useState<{ scope: string; issues: Issue[]; related?: Issue[]; refused?: boolean; error?: string }>()
  const [generation, readController] = useIssueReadGeneration(workspaceKey)
  const scope = JSON.stringify([generation, data?.viewer.id, data?.workspace.id, workspaceKey, data?.sync?.authzEpoch, queryKey, includeHierarchy])
  const reading = useRef(false)
  const counts = filterCounts && paged ? { scope, reading, issues: localIssues, revision: data?.issueCollectionRevision } : undefined
  const refresh = useIssueQueryRefresh(workspaceKey, paged, counts ? undefined : cycleArrival, counts)
  const revision = counts ? undefined : data?.issueCollectionRevision
  useEffect(() => {
    if (!paged) return
    const controller = readController()
    const request: IssueQueryInput = JSON.parse(queryKey)
    const pending = new Set<string>()
    let timer: number | undefined
    let members: Issue[] | undefined
    const schedule = (ids: string[]) => {
      // Beyond the detail cache capacity, one cycle refresh covers the backlog.
      if (ids.length && pending.size > MAX_PENDING_ISSUES) return
      for (const id of ids) if (pending.add(id).size > MAX_PENDING_ISSUES) break
      if (reading.current || !pending.size || controller.signal.aborted) return
      window.clearTimeout(timer)
      timer = window.setTimeout(load, 300)
    }
    if (request.filter?.field === 'cycle' && !request.sort && !request.direction && !includeHierarchy) cycleArrival.current = schedule
    function load() {
      reading.current = true
      if (pending.size > MAX_PENDING_ISSUES) members = undefined
      if (!members) pending.clear()
      const values = [...pending].slice(0, 100)
      for (const id of values) pending.delete(id)
      const filter = { and: [request.filter, { field: 'id', operator: 'in', values }] }
      void retryRead(controller.signal, async part => {
        const rows = await readScopedIssueRecords(members ? { ...request, filter } : request, workspaceKey, controller.signal, part)
        const issues = members ? mergeCycleRows(members, values, rows) : rows
        const related = includeHierarchy ? await readIssueHierarchy(issues, workspaceKey, controller.signal, includeHierarchy === 'tree', part) : undefined
        return { scope, issues, related }
      }, error => {
        setRemote(current => current?.scope === scope ? current : { scope, issues: [], error })
      }).then(result => {
        members = result.issues
        if (!controller.signal.aborted) setRemote(result)
      }).catch(error => {
        members = undefined
        if (!controller.signal.aborted) setRemote({ scope, issues: [], refused: readRefused(error), error: String(error.message ?? error) })
      }).finally(() => { if (!controller.signal.aborted) reading.current = false; schedule([]) })
    }
    load()
    return () => { cycleArrival.current = undefined; controller.abort(); window.clearTimeout(timer) }
  }, [readController, workspaceKey, scope, queryKey, paged, refresh, attempt, includeHierarchy, revision])
  const result = remote?.scope === scope ? remote : undefined
  const priorIssues = useRef(localIssues)
  useEffect(() => {
    const previous = priorIssues.current
    priorIssues.current = localIssues
    if (previous === localIssues || !paged || query.filter?.field !== 'cycle' || predicate === allIssues) return
    const known = new Map(result?.issues.map(issue => [issue.id, true]))
    for (const issue of previous) known.set(issue.id, predicate(issue))
    const arrivals = localIssues.filter(issue => predicate(issue) && !known.get(issue.id))
    if (!arrivals.length) return
    if (cycleArrival.current) cycleArrival.current(arrivals.map(issue => issue.id))
    else restart()
  }, [localIssues, paged, predicate, query.filter?.field, result])
  const { issues, hierarchy } = useMemo(() => {
    if (!paged || !result) return { issues: !paged && enabled ? localIssues.filter(predicate) : EMPTY_ISSUES, hierarchy: paged ? EMPTY_ISSUES : localIssues }
    const cached = new Map(localIssues.map(issue => [issue.id, issue]))
    const latest = (issue: Issue) => {
      const local = cached.get(issue.id)
      return local && local.version > issue.version ? local : issue
    }
    const issues = result.issues.map(latest).filter(predicate)
    return { issues, hierarchy: [...issues, ...(result.related ?? []).map(latest)] }
  }, [localIssues, enabled, paged, predicate, result])
  const retry = () => {
    setRemote(undefined)
    restart()
  }
  return { issues, hierarchy, loading: paged && !result, error: result?.error, refused: result?.refused, retry }
}
