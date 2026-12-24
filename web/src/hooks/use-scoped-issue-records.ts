import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead } from '@/lib/read-retry'
import { useEffect, useMemo, useReducer, useState } from 'react'
import { listIssueRecords, type IssueQueryInput } from '@/lib/api'
import { useIssueQueryRefresh } from './use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

const PAGE_SIZE = 250
const allIssues = () => true
const EMPTY_ISSUES: Issue[] = []

export async function readScopedIssueRecords(query: IssueQueryInput, workspaceKey: string, signal?: AbortSignal) {
  const items = new Map<string, Issue>()
  let cursor: string | undefined
  do {
    const page = await listIssueRecords({ ...query, limit: PAGE_SIZE, cursor, includeTotal: false }, signal, workspaceKey)
    for (const issue of [...page.items, ...(page.descendants ?? [])]) items.set(issue.id, issue)
    if (page.nextCursor && page.nextCursor === cursor) throw new Error('Issue cursor did not advance')
    if (page.hasMore && !page.nextCursor) throw new Error('Issue page is missing its next cursor')
    cursor = page.hasMore ? page.nextCursor : undefined
  } while (cursor && !signal?.aborted)
  return [...items.values()]
}

/** Load relatives by ID so a filtered page still has parent trails and child progress. */
export async function readIssueHierarchy(issues: readonly Issue[], workspaceKey: string, signal: AbortSignal, includeDescendants = false) {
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
      const records = await readScopedIssueRecords({ archived: 'all', filter: { field: 'id', values } }, workspaceKey, signal)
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
export function useScopedIssueRecords(data: BootstrapData | undefined, query: IssueQueryInput, predicate: (issue: Issue) => boolean = allIssues, enabled = true, includeHierarchy: boolean | 'tree' = false) {
  const paged = Boolean(data?.issueCollectionPaged) && enabled
  const workspaceKey = data?.workspace.urlKey ?? ''
  const localIssues = data?.issues ?? EMPTY_ISSUES
  const queryKey = paged ? JSON.stringify(query) : ''
  const refresh = useIssueQueryRefresh(workspaceKey, paged)
  const [attempt, retry] = useReducer((value: number) => value + 1, 0)
  const [remote, setRemote] = useState<{ scope: string; issues: Issue[]; related?: Issue[]; error?: string }>()
  const generation = useIssueReadGeneration(Boolean(remote && !remote.error), [refresh, data?.issueCollectionRevision, queryKey, attempt])
  const scope = JSON.stringify([generation, data?.viewer.id, data?.workspace.id, workspaceKey, data?.sync?.authzEpoch, queryKey, includeHierarchy])
  useEffect(() => {
    if (!paged) return
    const controller = new AbortController()
    void retryRead(controller.signal, async () => {
      const issues = await readScopedIssueRecords(JSON.parse(queryKey), workspaceKey, controller.signal)
      const related = includeHierarchy ? await readIssueHierarchy(issues, workspaceKey, controller.signal, includeHierarchy === 'tree') : undefined
      return { scope, issues, related }
    }, error => {
      setRemote(current => current?.scope === scope ? current : { scope, issues: [], error })
    }).then(result => {
      if (!controller.signal.aborted) setRemote(result)
    }).catch(error => {
      if (!controller.signal.aborted) setRemote({ scope, issues: [], error: String(error.message ?? error) })
    })
    return () => controller.abort()
  }, [workspaceKey, scope, queryKey, paged, refresh, attempt, includeHierarchy, data?.issueCollectionRevision])
  const result = remote?.scope === scope ? remote : undefined
  const issues = useMemo(() => {
    if (!enabled || (paged && !result)) return EMPTY_ISSUES
    if (!paged) return localIssues.filter(predicate)
    const cached = new Map(localIssues.map(issue => [issue.id, issue]))
    return (result?.issues ?? []).map(issue => {
      const local = cached.get(issue.id)
      return local && local.version > issue.version ? local : issue
    }).filter(predicate)
  }, [localIssues, enabled, paged, predicate, result])
  const hierarchy = useMemo(() => !paged ? localIssues : [...issues, ...(result?.related ?? [])], [paged, localIssues, issues, result?.related])
  return { issues, hierarchy, loading: paged && !result, error: result?.error, retry }
}
