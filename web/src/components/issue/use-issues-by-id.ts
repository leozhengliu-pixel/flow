import { useEffect, useMemo, useState } from 'react'
import { fetchIssueRecord } from '@/lib/api'
import { useIssueQueryRefresh } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

/** Issues by id, fetching the ones the (paged) workspace data has not loaded. */
export function useIssuesById(ids: (string | undefined)[], data?: { issues: Issue[]; workspace: Pick<BootstrapData['workspace'], 'urlKey'>; viewer?: Pick<BootstrapData['viewer'], 'id'>; issueCollectionPaged?: boolean }, full = false) {
  const idsKey = JSON.stringify([...new Set(ids.filter((id): id is string => Boolean(id)))])
  const workspaceKey = data?.workspace.urlKey ?? ''
  const refresh = useIssueQueryRefresh(workspaceKey, Boolean(data?.issueCollectionPaged) && idsKey !== '[]')
  const scope = JSON.stringify([workspaceKey, data?.viewer?.id, refresh, idsKey, full])
  const [result, setResult] = useState<{ scope: string; issues: Map<string, Issue> }>()
  const local = useMemo(() => new Map(data?.issues.flatMap(issue => full && issue.isSummary ? [] : [[issue.id, issue], [issue.identifier, issue]])), [data?.issues, full])
  const missing = JSON.stringify((JSON.parse(idsKey) as string[]).filter(id => !local.has(id)))
  useEffect(() => {
    if (!workspaceKey || missing === '[]') return
    const controller = new AbortController()
    const pending: string[] = JSON.parse(missing)
    void Promise.all(Array.from({ length: Math.min(6, pending.length) }, async () => {
      let id: string | undefined
      while (!controller.signal.aborted && (id = pending.shift())) {
        const key = id
        const issue = await fetchIssueRecord(key, controller.signal, workspaceKey).catch(() => undefined)
        if (!controller.signal.aborted && issue) setResult(current => ({ scope, issues: new Map(current?.scope === scope ? current.issues : []).set(key, issue) }))
      }
    }))
    return () => controller.abort()
  }, [missing, scope, workspaceKey])
  return useMemo(() => {
    const map = new Map<string, Issue>()
    for (const id of JSON.parse(idsKey) as string[]) {
      const issue = local.get(id) ?? (result?.scope === scope ? result.issues.get(id) : undefined)
      if (issue) map.set(id, issue)
    }
    return map
  }, [result, local, idsKey, scope])
}

export function useLinkedIssue(id: string | undefined, data: Parameters<typeof useIssuesById>[1], full = false) {
  return useIssuesById([id], data, full).get(id ?? '')
}
