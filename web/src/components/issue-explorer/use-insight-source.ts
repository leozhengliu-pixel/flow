import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { readParts, retryRead, stopWithReadSession } from '@/lib/read-retry'
import { useEffect, useMemo, useRef, useState } from 'react'
import { listIssueRecords, type IssueQueryInput } from '@/lib/api'
import type { BootstrapData, IssueQueryPage } from '@/types/flow'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { onlyRemoteIssues } from '@/store/apply-realtime-patch'
import { issueIndex } from './issue-index'
import { clampPriority, issueToExplorerRow } from './issue-explorer-model'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from './paged-issue-invalidation'

export async function readInsightPages(query: IssueQueryInput, signal: AbortSignal, workspace: string, part = readParts()) {
  const items: IssueQueryPage['items'] = []
  const statusIntervals: NonNullable<IssueQueryPage['statusIntervals']> = Object.create(null)
  const seen = new Set<string>()
  let cursor: string | undefined
  do {
    signal.throwIfAborted()
    if (document.visibilityState === 'hidden') await waitForVisibility(signal)
    const page = await part(cursor ?? '', () => listIssueRecords({ ...query, cursor, limit: 500, includeTotal: false, sort: 'createdAt', direction: 'asc', groupBy: 'none', groupValue: undefined }, signal, workspace))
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

export function useInsightSource(data: BootstrapData, query: IssueQueryInput | undefined, refresh: number, countsOnly = false) {
  const [state, setState] = useState<{ key: string; page?: Awaited<ReturnType<typeof readInsightPages>>; error?: string }>()
  const [generation, readController] = useIssueReadGeneration(data.workspace.urlKey)
  const key = JSON.stringify([generation, data.workspace.urlKey, data.workspace.id, data.viewer.id, data.sync?.authzEpoch, query])
  useResetOnChange([refresh], () => { if (state?.error) setState(undefined) })
  const queryRef = useLatestRef(query)
  const previous = useRef(data.issues)
  const request = useRef<(immediate: boolean, remote?: boolean) => void>(undefined)
  useEffect(() => {
    const query = queryRef.current
    if (!query) return
    let timer: ReturnType<typeof setTimeout> | undefined
    let active: AbortController | undefined
    let earliest = 0
    // Zero means an explicit read. Edits during a read share one trailing deadline.
    let due: number | undefined, remoteDeadline = 0
    const lifetime = new AbortController()
    const run = () => {
      clearTimeout(timer)
      if (due === undefined || document.visibilityState === 'hidden' || (active && due !== 0)) return
      const start = Date.now()
      const delay = due && Math.max(earliest, due) - start
      if (delay > 0) { timer = setTimeout(run, delay); return }
      due = undefined
      remoteDeadline = 0
      const controller = readController()
      active = controller
      const abort = () => controller.abort()
      lifetime.signal.addEventListener('abort', abort)
      void retryRead(controller.signal, part => readInsightPages(query, controller.signal, data.workspace.urlKey, part), error => {
        if (active === controller) setState(current => current?.key === key ? current : { key, error })
      }).then(page => {
        if (active !== controller) return
        const end = Date.now()
        earliest = end + Math.max(3000, 5 * (end - start))
        setState({ key, page })
      }).catch(error => {
        if (active === controller) setState({ key, error: String(error.message ?? error) })
      }).finally(() => {
        lifetime.signal.removeEventListener('abort', abort)
        if (active === controller) { active = undefined; run() }
      })
    }
    request.current = (immediate, remote) => {
      if (remote && (due === undefined || remoteDeadline)) {
        remoteDeadline ||= Date.now() + 10_000
        due = Math.min(remoteDeadline, Date.now() + 1100)
      } else if (!remote && due !== 0) {
        remoteDeadline = 0
        due = immediate ? 0 : Date.now() + 120
      }
      run()
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, event => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (!detail.force && detail.workspaceKey === data.workspace.urlKey) request.current?.(false)
    }, { signal: lifetime.signal })
    document.addEventListener('visibilitychange', run, { signal: lifetime.signal })
    return stopWithReadSession(() => {
      request.current = undefined
      active = undefined
      clearTimeout(timer)
      lifetime.abort()
    })
  }, [readController, key, queryRef, data.workspace.urlKey])
  useEffect(() => {
    request.current?.(false, onlyRemoteIssues(previous.current, data.issues))
    previous.current = data.issues
  }, [data.issues])
  useEffect(() => request.current?.(true), [key, refresh, data.issueCollectionRevision])
  const ready = state?.key === key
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
  return { rows, detail, loading: Boolean(query) && !ready, error: ready ? state.error : undefined }
}
