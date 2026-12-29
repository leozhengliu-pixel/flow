import { summaryIssuesChanged } from '@/store/apply-realtime-patch'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead, transientReadFailure, type ReadPart } from '@/lib/read-retry'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { useEffect, useRef, useState } from 'react'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError, currentReadSession, singleReadAttempt } from '@/lib/api-client'
import { listIssueRecordGroups, type IssueRecordGroup, type IssueRecordGroupsInput } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'

/** Refresh open counts and scoped lists even when the changed issue was outside the cache. */
export function useIssueQueryRefresh(workspaceKey: string, enabled: boolean, patch?: React.RefObject<((ids: string[]) => void) | undefined>, counts?: FilterCounts, summary?: SummaryRefresh) {
  const [refresh, setRefresh] = useState(0)
  const queueCounts = useRef<() => void>(undefined)
  // A full issue patch changes the list without a separate invalidation event.
  useEffect(() => { queueCounts.current?.() }, [counts?.issues, counts?.revision])
  const countScope = counts?.scope
  const reading = counts?.reading
  const { scope, onRemoval, pending } = summary ?? {}
  const queueSummary = useRef<(source: 'revision' | 'patch') => void>(undefined)
  const previous = useRef(summary)
  useEffect(() => {
    const before = previous.current
    previous.current = summary
    if (!before || !summary || before.scope !== scope || before.retry !== summary.retry) return
    if (before.revision !== summary.revision) queueSummary.current?.('revision')
    else if (before.issues && summary.issues && summaryIssuesChanged(before.issues, summary.issues)) queueSummary.current?.('patch')
  }, [summary, scope])
  useEffect(() => {
    if (!enabled) return
    let timer: ReturnType<typeof setTimeout> | undefined
    let cleared = false
    let awaitingRevision = false
    if (countScope) queueCounts.current = () => {
      if (timer !== undefined) return
      timer = setTimeout(() => {
        timer = undefined
        if (reading?.current) return queueCounts.current?.()
        setRefresh(value => value + 1)
      }, 1000)
    }
    let deadline: number | undefined
    const run = () => {
      clearTimeout(timer)
      deadline = undefined
      awaitingRevision = false
      cleared = false
      if (pending?.current) pending.current.schedule = run
      else setRefresh(value => value + 1)
    }
    const schedule = (delay = 300) => {
      clearTimeout(timer)
      timer = setTimeout(run, deadline === undefined ? delay : Math.min(delay, deadline - Date.now()))
    }
    if (pending) queueSummary.current = source => {
      // An off-cache edit announces its IDs before advancing the collection revision.
      if (source === 'revision') {
        if (!awaitingRevision) return run()
        awaitingRevision = false
        if (pending.current?.schedule === schedule) pending.current.schedule = undefined
      }
      if (cleared || pending.current?.schedule === run) return
      deadline ??= Date.now() + 10_000
      schedule(1100)
    }
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail?.workspaceKey !== workspaceKey) return
      if (!detail.force && patch?.current && !detail.labelIds?.length) {
        const ids = [...(detail.issueIds ?? []), ...(detail.removedIssueIds ?? [])]
        if (detail.issueId) ids.push(detail.issueId)
        if (ids.length) return patch.current(ids)
      }
      if (queueCounts.current) return detail.force ? undefined : queueCounts.current()
      // Only a new generation supersedes a queued summary.
      if (detail.force) return pending ? undefined : clearTimeout(timer)
      const removal = Boolean(onRemoval && detail.removedIssueIds?.length)
      if (removal) onRemoval?.current?.()
      // Edits after a removal keep its deadline; only another removal restarts it.
      if (cleared && !removal) return
      cleared = removal
      awaitingRevision = !removal && Boolean(detail.issueIds?.length || detail.issueId)
      if (removal) deadline = undefined
      if (pending?.current) pending.current.schedule ??= schedule
      else schedule()
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      queueCounts.current = queueSummary.current = undefined
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
      clearTimeout(timer)
    }
  }, [enabled, workspaceKey, patch, countScope, reading, onRemoval, pending, scope, summary?.retry])
  return refresh
}

type SummaryRefresh = { issues?: BootstrapData['issues']; revision?: number; retry: number; scope: string; onRemoval: React.RefObject<(() => void) | undefined>; pending: React.RefObject<{ schedule?: () => void } | undefined> }
type FilterCounts = { reading: React.RefObject<boolean>; scope: string; issues: BootstrapData['issues']; revision?: number }

type IssueGroupScope = Pick<BootstrapData, 'viewer' | 'workspace' | 'issueCollectionPaged' | 'issueCollectionRevision' | 'sync'>

export function useIssueQueryGeneration(workspaceKey: string, filterCounts: boolean) {
  const [filterKey, setFilterKey] = useState(filterCounts ? workspaceKey : '')
  if (filterCounts && workspaceKey && workspaceKey !== filterKey) setFilterKey(workspaceKey)
  return useIssueReadGeneration(workspaceKey || filterKey)
}
export function useIssueRecordGroups(data: IssueGroupScope | undefined, query?: IssueRecordGroupsInput, retryKey?: string, refreshKey?: string) {
  return useIssueRecordGroupBatch(data, query && [query], undefined, retryKey, undefined, refreshKey)?.[0]
}

export function useIssueFilterGroups(data: BootstrapData | undefined, query?: IssueRecordGroupsInput) {
  return useIssueRecordGroupBatch(data, query && [query], undefined, undefined, data?.issues)?.[0]
}

export function useIssueRecordGroupBatch(data: IssueGroupScope | undefined, queries?: IssueRecordGroupsInput[], windowRefresh?: { revision: number; onError: (error: unknown) => void }, retryKey?: string, filterIssues?: BootstrapData['issues'], refreshKey?: string) {
  const workspaceKey = data?.workspace.urlKey ?? ''
  const queryKey = data?.issueCollectionPaged && queries ? JSON.stringify(queries) : undefined
  const failed = useRef(false)
  const [retry, setRetry] = useState(0)
  const [result, setResult] = useState<{ scope: string; groups: IssueRecordGroup[][] }>()
  const [generation, readController] = useIssueQueryGeneration(workspaceKey, filterIssues !== undefined)
  const scope = JSON.stringify([generation, data?.viewer.id, data?.workspace.id, workspaceKey, data?.sync?.authzEpoch, queryKey])
  const reading = useRef(false)
  const counts = filterIssues && queryKey ? { reading, scope, issues: filterIssues, revision: data?.issueCollectionRevision } : undefined
  const refresh = useIssueQueryRefresh(workspaceKey, Boolean(queryKey), undefined, counts)
  const revision = counts ? undefined : data?.issueCollectionRevision
  useEffect(() => {
    failed.current = false
    if (!queryKey) return
    const abort = readController()
    const lifetime = AbortSignal.any([abort.signal, currentReadSession()])
    // A 401 ends the read session before the response reaches the batch.
    lifetime.addEventListener('abort', () => {
      if (lifetime.reason instanceof ApiError && lifetime.reason.status === 401) {
        setResult(undefined)
        windowRefresh?.onError(lifetime.reason)
      }
    }, { once: true })
    const requests: IssueRecordGroupsInput[] = JSON.parse(queryKey)
    const batch = async (part?: ReadPart) => {
      const results = await Promise.allSettled(requests.map(async (query, index) => {
        try {
          if (query.groupBy === 'milestone' && document.visibilityState === 'hidden') await waitForVisibility(lifetime)
          const read = () => listIssueRecordGroups(query, lifetime, workspaceKey)
          return (await (part ? part(String(index), read) : read())).groups
        } catch (error) {
          // Live project windows own their retry timer and need each refusal immediately.
          if (!lifetime.aborted) windowRefresh?.onError(error)
          throw error
        }
      }))
      const failures = results.filter(result => result.status === 'rejected')
      if (failures.length) throw (failures.find(failure => !transientReadFailure(failure.reason)) ?? failures[0]).reason
      return results.flatMap(result => result.status === 'fulfilled' ? [result.value] : [])
    }
    const attempt = (part?: ReadPart) => singleReadAttempt(lifetime, () => batch(part))
    reading.current = true
    void (windowRefresh ? attempt() : retryRead(abort.signal, attempt)).then(groups => {
      if (!lifetime.aborted) setResult({ scope, groups })
    }, error => {
      if (lifetime.aborted) return
      failed.current = true
      if (!windowRefresh || error instanceof ApiError && [401, 403].includes(error.status)) setResult(undefined)
    }).finally(() => { if (!abort.signal.aborted) reading.current = false })
    return () => abort.abort()
  }, [readController, scope, workspaceKey, queryKey, refresh, revision, refreshKey, windowRefresh, retry])
  useEffect(() => {
    if (failed.current && retryKey) setRetry(count => count + 1)
  }, [retryKey])
  return queryKey && result?.scope === scope ? result.groups : undefined
}
