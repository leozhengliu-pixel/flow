import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { readParts, retryRead } from '@/lib/read-retry'
import { useEffect, useInsertionEffect, useMemo, useRef, useState } from 'react'
import { listIssueRecords, type IssueQueryInput } from '@/lib/api'
import type { BootstrapData, IssueQueryPage } from '@/types/flow'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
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
  const enabled = Boolean(query)
  const [revision, setRevision] = useState(0)
  const [state, setState] = useState<{ key: string; page?: Awaited<ReturnType<typeof readInsightPages>>; error?: string }>()
  const [generation, readController] = useIssueReadGeneration(data.workspace.urlKey)
  const key = JSON.stringify([generation, data.workspace.urlKey, data.workspace.id, data.viewer.id, data.sync?.authzEpoch, query])
  useResetOnChange([refresh], () => { if (state?.error) setState(undefined) })
  const queryRef = useRef(query)
  useInsertionEffect(() => { queryRef.current = query })
  const held = useRef({ key, issues: data.issues, revision: data.issueCollectionRevision })
  useEffect(() => {
    const previous = held.current
    held.current = { key, issues: data.issues, revision: data.issueCollectionRevision }
    if (!enabled) return
    let timer: ReturnType<typeof setTimeout> | undefined
    const schedule = () => setTimeout(() => setRevision(value => value + 1), 120)
    // Full live patches can replace the held issues without invalidating the query.
    if (previous.key === key && previous.revision === data.issueCollectionRevision && previous.issues !== data.issues) timer = schedule()
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail.workspaceKey !== data.workspace.urlKey) return
      clearTimeout(timer)
      if (detail.force) return
      timer = schedule()
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => { clearTimeout(timer); window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate) }
  }, [enabled, data.workspace.urlKey, key, data.issues, data.issueCollectionRevision])
  useEffect(() => {
    const query = queryRef.current
    if (!query) return
    const abort = readController()
    void retryRead(abort.signal, part => readInsightPages(query, abort.signal, data.workspace.urlKey, part), error => {
      setState(current => current?.key === key ? current : { key, error })
    })
      .then(page => { if (!abort.signal.aborted) setState({ key, page }) })
      .catch(error => { if (!abort.signal.aborted) setState({ key, error: String(error.message ?? error) }) })
    return () => abort.abort()
  }, [readController, key, revision, refresh, data.issueCollectionRevision, data.workspace.urlKey])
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
