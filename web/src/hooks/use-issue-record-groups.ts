import { useEffect, useState } from 'react'
import { useResyncRead } from './use-resync-read'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { listIssueRecordGroups, type IssueRecordGroup, type IssueRecordGroupsInput } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'

/** Refresh open counts and scoped lists even when the changed issue was outside the cache. */
export function useIssueQueryRefresh(workspaceKey: string, enabled: boolean, read?: ReturnType<typeof useResyncRead>) {
  const [refresh, setRefresh] = useState(0)
  useEffect(() => {
    if (!enabled) return
    let timer: ReturnType<typeof setTimeout> | undefined
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail?.workspaceKey !== workspaceKey) return
      read?.invalidate(detail)
      clearTimeout(timer)
      if (detail.force) setRefresh(value => value + 1)
      else timer = setTimeout(() => setRefresh(value => value + 1), 300)
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
      clearTimeout(timer)
    }
  }, [enabled, workspaceKey, read])
  return refresh
}

type IssueGroupScope = Pick<BootstrapData, 'viewer' | 'workspace' | 'issueCollectionPaged' | 'issueCollectionRevision'>

export function useIssueRecordGroups(data: IssueGroupScope | undefined, query?: IssueRecordGroupsInput) {
  const workspaceKey = data?.workspace.urlKey ?? ''
  const queryKey = data?.issueCollectionPaged && query ? JSON.stringify(query) : undefined
  const scope = JSON.stringify([data?.viewer.id, data?.workspace.id, workspaceKey, queryKey])
  const read = useResyncRead(scope)
  const refresh = useIssueQueryRefresh(workspaceKey, Boolean(queryKey), read)
  const [result, setResult] = useState<{ scope: string; refresh: number; groups: IssueRecordGroup[] }>()
  useEffect(() => {
    if (!queryKey) return
    const abort = new AbortController()
    const done = read.start()
    void listIssueRecordGroups(JSON.parse(queryKey), abort.signal, workspaceKey).then(({ groups }) => {
      if (!abort.signal.aborted) { setResult({ scope, refresh, groups }); done() }
    }).catch(() => undefined)
    return () => abort.abort()
  }, [scope, workspaceKey, queryKey, refresh, data?.issueCollectionRevision, read])
  return queryKey && result?.scope === scope && result.refresh === refresh ? result.groups : undefined
}
