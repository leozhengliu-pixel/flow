import { pausePaging } from '@/lib/read-retry'
import { useEffect, useRef, useState } from 'react'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { fetchProjectProgressHistory } from '@/lib/api'
import { ApiError, isConnectivityError } from '@/lib/api-client'
import { LoaderResultCache } from '@/lib/loader-result-cache'
import type { ProjectProgressHistory } from '@/types/flow'

/** The progress worker announces each updated project. */
export const PROJECT_PROGRESS_CHANGED = 'flow-project-progress-changed'
export type ProjectProgressChange = { workspaceKey: string; projectId: string }

const cache = new LoaderResultCache<ProjectProgressHistory>(30_000, 32)

export function announceProjectProgress(detail: ProjectProgressChange) {
  // Closed charts have no listener. Expire every cached revision before notifying open charts.
  cache.expireMatching(key => {
    const [workspace, , project] = JSON.parse(key)
    return workspace === detail.workspaceKey && project === detail.projectId
  })
  window.dispatchEvent(new CustomEvent(PROJECT_PROGRESS_CHANGED, { detail }))
}

/** A resync or a sync delta does not name the projects whose histories changed. Closed charts read theirs again. */
export function expireProjectProgress(workspaceKey: string) {
  cache.expireMatching(key => JSON.parse(key)[0] === workspaceKey)
}

type HistoryResult = { key: string; refresh: number } & ({ history: ProjectProgressHistory } | { error: true })

async function loadHistory(workspace: string, project: string, from: string, signal: AbortSignal) {
  const pages: ProjectProgressHistory[] = []
  let before: string | undefined
  do {
    const page = await fetchProjectProgressHistory(workspace, project, from, before, signal)
    if (page.before && before && page.before >= before) throw new Error('Invalid progress history cursor')
    pages.push(page)
    before = page.before
    if (before && !Object.values(page).some(series => Array.isArray(series) && series.length)) await pausePaging(signal)
  } while (before)
  pages.reverse()
  return {
    issueCountHistory: pages.flatMap(page => page.issueCountHistory),
    scopeHistory: pages.flatMap(page => page.scopeHistory),
    completedScopeHistory: pages.flatMap(page => page.completedScopeHistory),
    inProgressScopeHistory: pages.flatMap(page => page.inProgressScopeHistory),
    progressHistory: pages.flatMap(page => page.progressHistory),
  }
}

export function useProjectProgressHistory(workspace: string | undefined, viewer: string, project: string, start: string | undefined, revision: string, paged = false, statusTotals?: string) {
  const key = workspace && start ? JSON.stringify([workspace, viewer, project, start, revision]) : undefined
  const [result, setResult] = useState<HistoryResult>()
  const [refresh, setRefresh] = useState(0)
  const [update, setUpdate] = useState(0)
  // Inline history has no announcement. Give the worker time to refresh the chart first.
  const previous = useRef({ key, refresh, update, statusTotals })
  const fallback = useRef<number | undefined>(undefined)
  useEffect(() => {
    const last = previous.current
    previous.current = { key, refresh, update, statusTotals }
    if (paged && key && last.key === key && last.refresh === refresh && last.update === update && last.statusTotals !== statusTotals) {
      fallback.current ??= window.setTimeout(() => setUpdate(value => value + 1), 3000)
    }
  }, [key, paged, refresh, update, statusTotals])
  useEffect(() => {
    if (!workspace || !key) return
    let lastForce: string | undefined
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail?.workspaceKey !== workspace) return
      const eventId = detail.appliedEventId ?? detail.eventId
      if (detail.force && eventId && eventId === lastForce) return
      if (detail.force) lastForce = eventId
      cache.expire(key)
      setRefresh(value => value + 1)
    }
    // Unlike an invalidation, an update keeps the current chart on screen until the new history arrives.
    const updated = (event: Event) => {
      const detail = (event as CustomEvent<ProjectProgressChange>).detail
      if (detail?.workspaceKey !== workspace || detail.projectId !== project) return
      cache.expire(key)
      setUpdate(value => value + 1)
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    window.addEventListener(PROJECT_PROGRESS_CHANGED, updated)
    return () => {
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
      window.removeEventListener(PROJECT_PROGRESS_CHANGED, updated)
    }
  }, [key, project, workspace])
  useEffect(() => {
    if (!workspace || !key || !start) return
    // Paged revisions omit individual edits. Reopening must recover a missed worker event.
    const cached = paged ? undefined : cache.get(key)
    const controller = new AbortController()
    const request = cached ? Promise.resolve(cached) : loadHistory(workspace, project, start, controller.signal)
    void request.then(history => {
      if (controller.signal.aborted) return
      if (!paged && !cached) cache.set(key, history)
      setResult({ key, refresh, history })
    }).catch(error => {
      if (controller.signal.aborted) return
      // An outage says nothing about access and leaves the chart on screen. After any other failure,
      // such as a refusal, the viewer may have lost the project: its history goes.
      const outage = isConnectivityError(error) || error instanceof ApiError && (error.status === 429 || error.status >= 500)
      if (!outage) cache.expire(key)
      setResult(shown => outage && shown?.key === key && shown.refresh === refresh && 'history' in shown ? shown : { key, refresh, error: true })
    })
    return () => {
      controller.abort()
      window.clearTimeout(fallback.current)
      fallback.current = undefined
    }
  }, [key, paged, project, refresh, start, update, workspace])
  if (!key) return { loading: false }
  if (result?.key !== key || result.refresh !== refresh) return { loading: true }
  return 'history' in result ? { loading: false, history: result.history } : { loading: false, error: true }
}
