import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { localDay } from '@/lib/calendar-day'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { readParts, retryRead, stopWithReadSession } from '@/lib/read-retry'
import { useEffect, useMemo, useRef, useState } from 'react'
import { ApiError } from '@/lib/api-client'
import { buildInsightCounts } from './insight-data'
import type { SavedViewInsightsConfig } from './insight-config'
import { listInsightCounts, listIssueRecords, type InsightCounts, type IssueQueryInput } from '@/lib/api'
import type { BootstrapData, IssueQueryPage } from '@/types/flow'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { onlyRemoteIssues } from '@/store/apply-realtime-patch'
import { issueIndex } from './issue-index'
import { clampPriority, issueToExplorerRow, noteIssueReply } from './issue-explorer-model'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from './paged-issue-invalidation'

export async function readInsightPages(query: IssueQueryInput, signal: AbortSignal, workspace: string, part = readParts(), directory?: () => BootstrapData) {
  const items: IssueQueryPage['items'] = []
  const statusIntervals: NonNullable<IssueQueryPage['statusIntervals']> = Object.create(null)
  const seen = new Set<string>()
  let cursor: string | undefined
  do {
    signal.throwIfAborted()
    if (document.visibilityState === 'hidden') await waitForVisibility(signal)
    const page = await part(cursor ?? '', async () => {
      const snapshot = directory?.()
      const page = await listIssueRecords({ ...query, cursor, limit: 500, includeTotal: false, sort: 'createdAt', direction: 'asc', groupBy: 'none', groupValue: undefined }, signal, workspace)
      if (snapshot) for (const issue of page.items) noteIssueReply(issue, snapshot)
      return page
    })
    signal.throwIfAborted()
    items.push(...page.items)
    Object.assign(statusIntervals, page.statusIntervals)
    if (!page.hasMore) break
    if (!page.nextCursor || seen.has(page.nextCursor)) throw new Error('Invalid insights cursor')
    cursor = page.nextCursor
    seen.add(cursor)
  } while (cursor)
  return { items: [...new Map(items.map(item => [item.id, item])).values()], statusIntervals }
}

// Keep the parent list scoped to the drill until its last page arrives.
export const loadingDrillRows: MyIssuesRowData[] = []
export type InsightQuery = IssueQueryInput | ((now: number) => IssueQueryInput)
type InsightRead = { cutoff?: string; page?: Awaited<ReturnType<typeof readInsightPages>>; answer?: InsightCounts }

async function readCounts(query: IssueQueryInput, config: SavedViewInsightsConfig, data: BootstrapData, signal: AbortSignal) {
  const { slice, segment, hideEmptySlice, hideEmptySegment } = config
  const { q, teamId, includeSubTeams, projectId, stateId, filter, archived } = query
  if (config.measure !== 'issueCount' || (slice !== 'status' && slice !== 'statusType' && slice !== 'priority') ||
    (segment !== 'priority' && segment !== 'none') || query.includeStatusHistory || archived === 'true' ||
    !Object.entries(query).every(([key, value]) => value === undefined || ['q', 'teamId', 'includeSubTeams', 'projectId', 'stateId', 'filter', 'archived', 'includeStatusHistory', 'includeViewerActivity'].includes(key))) return
  const stable = (node: Record<string, unknown>): boolean => {
    if (node.not) return stable(node.not as Record<string, unknown>)
    if (Array.isArray(node.and)) return node.and.every(stable)
    if (Array.isArray(node.or)) return node.or.every(stable)
    return ['id', 'team', 'teamId', 'status', 'statusType', 'priority', 'estimate', 'assignee', 'assigneeId', 'creator', 'creatorId', 'labels', 'labelId',
      'project', 'projectId', 'projectMilestoneId', 'cycle', 'cycleId', 'subscribers', 'subscriberId', 'customerId', 'templateId', 'externalSource',
      'addedToCycle', 'delegateId', 'agentSessionId', 'agentSessionState', 'hasLinks', 'hasSubIssues', 'title', 'relation:blocks', 'relation:blocked_by',
      'relation:related', 'relation:duplicate', 'sharedWith', 'myActivity', 'archived'].includes(String(node.field))
  }
  if (filter && !stable(filter)) return
  try {
    const answer = await listInsightCounts({ q, teamId, includeSubTeams, projectId, stateId, filter, archived }, { slice, segment, hideEmptySlice, hideEmptySegment }, signal, data.workspace.urlKey)
    signal.throwIfAborted()
    if (answer?.complete === true && buildInsightCounts(answer, config, data)) return answer
  } catch (error) {
    if (!(error instanceof ApiError && (error.status === 400 && error.message === 'Unsupported aggregate' || [413, 414].includes(error.status)))) throw error
  }
}

export function useInsightSource(data: BootstrapData, query: InsightQuery | undefined, refresh: number, countsOnly = false, config?: SavedViewInsightsConfig, drilled = false, viewId?: string, onReconnect?: () => void) {
  const [state, setState] = useState<InsightRead & { key: string; error?: string }>()
  const [cutoff, setCutoff] = useState<string>()
  const [generation, readController] = useIssueReadGeneration(data.workspace.urlKey, true, data.sync?.authzEpoch ? onReconnect : undefined)
  const [scope, moving] = useMemo(() => {
    if (typeof query !== 'function') return [JSON.stringify(query), false] as const
    // Freeze the identity independently of each read’s clock. A changed day also detects calendar filters.
    const stable = JSON.stringify(query(0))
    return [stable, stable !== JSON.stringify(query(86400001))] as const
  }, [query])
  const axes = config && [config.slice, config.segment, config.hideEmptySlice, config.hideEmptySegment]
  const key = JSON.stringify([generation, data.workspace.urlKey, data.workspace.id, data.viewer.id, data.viewerRole, data.sync?.authzEpoch, viewId, scope, moving, axes])
  // A completed walk also answers the chart. Only drill from counts when pages are absent.
  const opening = Boolean(drilled && state?.key === key && state.answer)
  useResetOnChange([key], () => setState(undefined))
  useResetOnChange([refresh], () => { if (state?.error) setState(undefined) })
  const queryRef = useLatestRef({ query, data, config, drilled })
  const previous = useRef(data.issues)
  const request = useRef<(reason: 'edit' | 'clock' | 'explicit', remote?: boolean) => void>(undefined)
  useEffect(() => {
    if (!queryRef.current.query) return
    const resolve = () => {
      const query = queryRef.current.query!
      return typeof query === 'function' ? query(Date.now()) : query
    }
    let lastQuery: string | undefined, readDay: string | undefined
    let timer: ReturnType<typeof setTimeout> | undefined
    let active: AbortController | undefined
    let removalQueued = false, reconciling = false
    let earliest = 0, finished = -Infinity
    // Only explicit reads bypass the quiet period and the last completion.
    const immediate = -Infinity
    let due: number | undefined, deadline = 0, remoteOnly = false
    const lifetime = new AbortController()
    const run = () => {
      clearTimeout(timer)
      if (due === undefined || document.visibilityState === 'hidden' || active) return
      const start = performance.now()
      // If the running read consumed the deadline, start as soon as the three-second gap permits.
      const delay = due === immediate ? 0 : Math.max(finished + 3000, Math.min(deadline, Math.max(earliest, due))) - start
      if (delay > 0) { timer = setTimeout(run, delay); return }
      due = undefined
      reconciling = removalQueued
      removalQueued = false
      const controller = readController()
      active = controller
      const abort = () => controller.abort()
      lifetime.signal.addEventListener('abort', abort)
      const query = resolve()
      const resolved = moving ? JSON.stringify(query) : undefined
      if (moving) { lastQuery = resolved; readDay = localDay(); setCutoff(resolved) }
      const { data: snapshot, config, drilled } = queryRef.current
      const count = config && !drilled && !moving ? readCounts.bind(null, query, config, snapshot, controller.signal) : undefined
      void retryRead<InsightRead>(controller.signal, async part => {
        const answer = count && await part('counts', count)
        if (answer) return { answer }
        return { page: await readInsightPages(query, controller.signal, data.workspace.urlKey, (cursor, read) => part('page:' + cursor, read), () => queryRef.current.data) }
      }, error => {
        if (active === controller) setState(current => current?.key === key ? current : { key, error })
      }).then(result => {
        if (active !== controller || removalQueued) return
        setState({ key, ...result, cutoff: resolved })
      }).catch(error => {
        if (active === controller) setState({ key, error: String(error.message ?? error) })
      }).finally(() => {
        lifetime.signal.removeEventListener('abort', abort)
        if (active !== controller) return
        active = undefined
        finished = performance.now()
        earliest = finished + Math.min(10_000, 5 * (finished - start))
        run()
      })
    }
    request.current = (reason, remote) => {
      const now = performance.now()
      if (now < finished) { finished = -Infinity; earliest = 0 }
      if (due === undefined) {
        // A new burst after an idle gap only needs the normal edit debounce.
        if (!active && now >= finished + 3000) earliest = 0
        deadline = now + 10_000
        remoteOnly = true
      }
      // Local edits shorten the quiet period but keep the first edit's deadline.
      if (!remote) remoteOnly = false
      if (reason === 'explicit') {
        active?.abort()
        active = undefined
        due = immediate
      } else if (reason === 'clock') due = Math.min(due ?? now, now)
      else if (due !== immediate && (!remote || remoteOnly)) due = Math.min(deadline, now + (remote ? 1100 : 120))
      run()
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, event => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail.force || detail.workspaceKey !== data.workspace.urlKey) return
      if (detail.removedIssueIds?.length) {
        // Drop the old selection immediately. Let a trailing read finish so further
        // removals share one deadline, but never publish its superseded snapshot.
        if (!reconciling) { active?.abort(); active = undefined }
        removalQueued = true
        setState({ key })
      }
      request.current?.('edit')
    }, { signal: lifetime.signal })
    const tick = () => {
      // The next minute after completion covers elapsed ticks. Midnight changes the calendar scope.
      if (document.visibilityState === 'hidden' || active && readDay === localDay()) return
      const next = JSON.stringify(resolve())
      if (lastQuery === next) return
      setCutoff(next)
      request.current?.('clock')
    }
    let clock: ReturnType<typeof setTimeout>
    const schedule = () => { clock = setTimeout(() => { tick(); schedule() }, 60000 - Date.now() % 60000) }
    if (moving) schedule()
    document.addEventListener('visibilitychange', () => {
      if (document.visibilityState === 'hidden' && active) {
        active.abort(); active = undefined; due = immediate
      } else if (document.visibilityState !== 'hidden') {
        if (moving) tick()
        if (!active) run()
      }
    }, { signal: lifetime.signal })
    return stopWithReadSession((sessionEnded, reason) => {
      if (sessionEnded) setState({ key, error: reason instanceof Error ? reason.message : String(reason) })
      request.current = undefined
      active = undefined
      clearTimeout(timer)
      clearTimeout(clock)
      lifetime.abort()
    })
  }, [readController, key, queryRef, data.workspace.urlKey, refresh, moving])
  useEffect(() => {
    request.current?.('edit', onlyRemoteIssues(previous.current, data.issues))
    previous.current = data.issues
  }, [data.issues, data.projects, data.states, data.teams, data.teamSettings, data.cycles, data.releases, data.customerRequests, data.labels, data.users, data.issueCollectionRevision])
  useEffect(() => request.current?.('explicit'), [key, refresh])
  useEffect(() => {
    if (opening) request.current?.('explicit')
  }, [opening])
  // Reapply workflow membership and order when the directory catches up with the counts.
  const answer = state?.answer
  const insight = useMemo(() => answer && config && buildInsightCounts(answer, config, data), [answer, config, data])
  const ready = state?.key === key && Boolean(state.page || insight && !opening || state.error)
  const { rows, detail } = useMemo(() => {
    const page = ready && state.page
    if (!page) return { rows: [] }
    const fullRow = (issue: typeof page.items[number]) => {
      const row = issueToExplorerRow(issue, data.workspace.urlKey, page.items, data)
      const intervals = page.statusIntervals[issue.id]
      return intervals ? { ...row, statusIntervals: intervals } : row
    }
    if (!countsOnly) return { rows: page.items.map(fullRow) }
    // Count charts need only the grouping fields. Resolve selected issues from
    // the same snapshot, including status history, without another page read.
    return {
      rows: page.items.map(({ id, identifier, title, state, priority, createdAt, updatedAt }) => ({
        id, identifier, title, state, priority: clampPriority(priority), createdAt, updatedAt,
      })),
      detail: (row: MyIssuesRowData) => fullRow(issueIndex(page.items).get(row.id)!),
    }
  }, [ready, state, data, countsOnly])
  const stale = Boolean(moving && ready && state.page && state.cutoff !== cutoff)
  return { rows, detail, stale, insight: state?.key === key ? insight : undefined, loading: Boolean(query) && (!ready || stale), error: ready ? state.error : undefined }
}
