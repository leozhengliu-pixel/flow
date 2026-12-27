import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead, transientReadFailure } from '@/lib/read-retry'
import { useEffect, useMemo, useState } from 'react'
import { ApiError, fetchIssueRecord } from '@/lib/api'
import { useIssueQueryRefresh } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

/** Issues by id, fetching the ones the (paged) workspace data has not loaded. */
export function useIssuesById(ids: (string | undefined)[], data?: { issues: Issue[]; workspace: Pick<BootstrapData['workspace'], 'urlKey'> & { id?: string }; sync?: { authzEpoch?: string }; viewer?: Pick<BootstrapData['viewer'], 'id'>; issueCollectionPaged?: boolean }, full = false, attempt = 0, onFailure?: (failed: boolean) => void) {
  const idsKey = JSON.stringify([...new Set(ids.filter((id): id is string => Boolean(id)))])
  const workspaceKey = data?.workspace.urlKey ?? ''
  const refresh = useIssueQueryRefresh(workspaceKey, Boolean(data?.issueCollectionPaged) && idsKey !== '[]')
  const [result, setResult] = useState<{ scope: string; issues: Map<string, Issue> }>()
  const [generation, readController] = useIssueReadGeneration(workspaceKey)
  const scope = JSON.stringify([attempt, generation, workspaceKey, data?.workspace.id, data?.sync?.authzEpoch, data?.viewer?.id, data?.issueCollectionPaged, idsKey, full])
  const local = useMemo(() => new Map(data?.issues.flatMap(issue => full && issue.isSummary ? [] : [[issue.id, issue], [issue.identifier, issue]])), [data?.issues, full])
  const missing = JSON.stringify((JSON.parse(idsKey) as string[]).filter(id => !local.has(id)))
  useResetOnChange([scope, missing], () => { setResult(undefined); onFailure?.(false) })
  useEffect(() => {
    if (!workspaceKey || missing === '[]') return
    const controller = readController()
    let pending: string[] = JSON.parse(missing)
    void retryRead(controller.signal, async () => {
      const failed: string[] = []
      let failure: unknown
      await Promise.all(Array.from({ length: Math.min(6, pending.length) }, async () => {
        let id: string | undefined
        while (!controller.signal.aborted && (id = pending.shift())) {
          const key = id
          let issue: Issue | undefined
          try {
            issue = await fetchIssueRecord(key, controller.signal, workspaceKey)
          } catch (error) {
            if (!controller.signal.aborted) onFailure?.(true)
            if (error instanceof ApiError && error.status === 401) {
              if (!controller.signal.aborted) setResult(undefined)
              controller.abort()
              return
            }
            if (transientReadFailure(error)) { failed.push(key); failure = error; continue }
          }
          if (controller.signal.aborted) return
          setResult(current => {
            const issues = new Map(current?.scope === scope ? current.issues : [])
            if (issue) issues.set(key, issue)
            else issues.delete(key)
            return { scope, issues }
          })
        }
      }))
      pending = failed
      if (failed.length) throw failure
    }).catch(() => { if (!controller.signal.aborted) setResult(undefined) })
    return () => controller.abort()
  }, [readController, missing, scope, workspaceKey, refresh, onFailure])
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
