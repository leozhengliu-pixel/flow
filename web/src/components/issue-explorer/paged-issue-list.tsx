import { RowMenuContext, type RowMenuMoves, useReloadMenus } from '@/components/property/use-property-command'
import { onlyRemoteListIssues } from '@/store/apply-realtime-patch'
import { confirmedIssueChoices, useLabelPreview } from '@/lib/issue-label-choices'
import { accessReadWindow } from '@/lib/inbox-unread'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { currentReadSession, singleReadAttempt } from '@/lib/api-client'
import { readParts, readRefused, retryRead, waitToRetry, transientReadFailure, type ReadPart } from '@/lib/read-retry'
import { useCallback, useEffect, useId, useInsertionEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from 'react'
import { GroupedVirtuoso, Virtuoso } from 'react-virtuoso'
import { Plus } from 'lucide-react'
import type { BootstrapData, Issue, IssueUpdateInput, ProjectMilestone } from '@/types/flow'
import { fetchIssueRecord, listIssueRecordGroups, listIssueRecords, type IssueQueryInput } from '@/lib/api'
import { useIdentifierColumnWidth } from '@/components/my-issues/identifier-column'
import { MyIssuesGroupHeader, MyIssuesListEmpty, MyIssuesListError, MyIssuesRow, type MyIssuesGroupData, type MyIssuesListProps, type MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { useMilestoneOverdue } from '@/components/my-issues/use-milestone-overdue'
import { useIssueRowShortcuts } from '@/components/my-issues/use-issue-row-actions'
import { issueIndex } from './issue-index'
import { currentIssueDisplay, currentWorkflow, explorerDataIndex, currentStatusTime, explorerRowDependencies, formatTimeInStatus, issueToExplorerRow, noteIssueReply } from './issue-explorer-model'
import { issuePageHierarchy, nestedIssuePage, nestedPageLines, offsetIndex, type IssuePageBlock } from './paged-issue-cache'
import { readIssueHierarchy } from '@/hooks/use-scoped-issue-records'
import { stripDeletedIssueLabels } from '@/lib/issue-detail-cache'
import { teamEquivalentState } from '@/lib/team-workflow'
import { focusGroupDescriptor, groupDescriptors, groupMoveUpdate, groupSummaries, issueGroupLabel, PRIORITY_LABELS, type IssueGroupSummary } from './issue-grouping'
import { pagedGroupFilter, pagedGroupId, pagedGroupQuery, pagedGroupValue, pagedStatusGroups, sortPagedGroups } from './paged-issue-groups'
import { issueListState, pagedIssueListSignature, retainIssueList, trimPagedIssueListCache, type IssueListGroup } from './paged-issue-list-cache'
import { ISSUE_QUERY_INVALIDATED, ISSUE_SELECTION_VERSIONS, issueMayMatchQuery, queryUsesLabels, type IssueQueryInvalidation } from './paged-issue-invalidation'
import styles from '@/components/my-issues/my-issues-list.module.css'
import boardStyles from './issue-board.module.css'
import { BoardPickerProvider, BoardPlusIcon, HiddenBoardColumns, IssueBoardCard, IssueBoardGroupHeader } from './issue-board'
import { LoadingContainer, LoadingListFooter } from '@/components/ui/loading-caret'
import { useOptionalTranslate } from '@/i18n/i18n'
import { useBoardEstimateTotals } from './use-board-estimate-totals'
import { openPagedIssueNavigation } from './paged-issue-navigation'
import { issueNavigationPage, stepIssueNavigation, type IssueNavigationCursor } from '@/lib/paged-issue-navigation'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useLatestRef, useOptionalAction } from '@/hooks/use-latest-ref'
import { toast } from '@/lib/toast'
/** The server's customer group for requests whose customer no longer exists. */
const UNKNOWN_CUSTOMER_GROUP = '__unknown__'

const PAGE_SIZE = 100
type Group = IssueListGroup
/** One load of the list (groups and first page) and the page fetches made under it. */
type ListRequest = { publishing?: Map<string, Promise<void>>; cleared?: boolean; removals: Set<Set<string>>; signature: string; session: AbortSignal; abort: AbortController; pending: Set<string>; pageParts: Map<string, ReadPart>; retryTimer?: AbortController; pageFailures: number; ready: boolean; settled: boolean; outdated: boolean }
const listRequestBusy = (request: ListRequest) => !request.abort.signal.aborted && (!request.settled || request.pending.size > 0)

/** One group page; a nested query's page comes back as rows with each sub-issue under its parent. */
async function fetchIssuePage(request: ListRequest, query: IssueQueryInput, signal: AbortSignal, workspaceKey: string, directory: BootstrapData, includeHierarchy = true, part = readParts()): Promise<{ page: IssuePageBlock; removed: Set<string> }> {
  const { page, removed } = await part(JSON.stringify(query), async () => {
    const removed = new Set<string>()
    request.removals.add(removed)
    const page = await listIssueRecords(query, signal, workspaceKey).catch(error => { request.removals.delete(removed); throw error })
    for (const issue of page.items) noteIssueReply(issue, directory)
    for (const issue of page.descendants ?? []) noteIssueReply(issue, directory)
    return { page, removed }
  })
  const projected = query.nested ? nestedIssuePage(page) : page
  const related = includeHierarchy ? await readIssueHierarchy(projected.items, workspaceKey, signal, false, part) : []
  return { page: related.length ? { ...projected, related } : projected, removed }
}

/** One loaded identifier per team key and digit count: the column is sized from these. */
const EMPTY_IDENTIFIERS: ReadonlyMap<string, string> = new Map()

export function PagedIssueList({ data, query: listQuery, queryAtOpen, collapsedGroupIds, onGroupCollapsedChange, onCreateIssue, onOpenIssueRecord, onTotalChange, readBaseTotal, onLoadedIssuesChange, onGroupSummariesChange, layout = 'list', groupOrder, onMoveIssueRecord, hiddenGroupIds = [], emptyGroups = [], showEmptyGroups = true, onHideGroup, onShowGroup, nestedSubIssues = false, keyboardPreview = false, ...rowProps }: Omit<MyIssuesListProps, 'groups' | 'onOpenIssue'> & {
  data: BootstrapData
  query: IssueQueryInput
  queryAtOpen?: IssueQueryInput
  onOpenIssueRecord: (issue: Issue, sequence?: string[], cursor?: IssueNavigationCursor) => void
  onTotalChange?: (count: number) => void
  readBaseTotal?: (signal: AbortSignal) => Promise<void>
  onPruneIssue?: (id: string) => void
  onLoadedIssuesChange?: (issues: Issue[]) => void
  onGroupSummariesChange?: (groups: IssueGroupSummary[]) => void
  layout?: 'list' | 'board'
  groupOrder?: 'asc' | 'desc'
  hiddenGroupIds?: string[]
  emptyGroups?: MyIssuesGroupData[]
  showEmptyGroups?: boolean
  keyboardPreview?: boolean
  onHideGroup?: (id: string) => void
  onShowGroup?: (id: string) => void
  onMoveIssueRecord?: (issue: Issue, input: IssueUpdateInput) => Promise<unknown>
}) {
  const previewLabels = useLabelPreview(undefined, false)
  const translate = useOptionalTranslate()
  useIssueRowShortcuts(layout === 'list')
  const overdue = useMilestoneOverdue(layout === 'list' && !!rowProps.displayProperties?.has('milestone'))
  const viewerId = data.viewer.id, workspaceKey = data.workspace.urlKey
  // Nested sub-issues (list layout): the server leaves sub-issues whose parent is in the list out of the groups and
  // returns them with the parent's page, wherever their own group is (like the full list). The board stays flat.
  const nested = layout === 'list' && nestedSubIssues
  const query = useMemo(() => nested ? { ...listQuery, nested: true } : listQuery, [listQuery, nested])
  // "No grouping" is a flat list in the reference app: no "All issues" strip.
  const hideGroupHeaders = Boolean(rowProps.hideGroupHeaders) || query.groupBy === 'none'
  const [generation, readController] = useIssueReadGeneration(workspaceKey, false)
  const authority = JSON.stringify([viewerId, workspaceKey, data.workspace.id, data.sync?.authzEpoch, generation])
  // Midnight changes the request, while the same view keeps its pages and mounted rows.
  const requestKey = pagedIssueListSignature(viewerId, authority, query)
  const signature = queryAtOpen ? pagedIssueListSignature(viewerId, authority, nested ? { ...queryAtOpen, nested: true } : queryAtOpen) : requestKey
  const [fullRetry, setRetry] = useState(0)
  const [estimateRevision, setEstimateRevision] = useState(0)
  const [orderRevision, setOrderRevision] = useState(0)
  const retry = fullRetry + orderRevision
  // A later sort edit can replace the trailing callback, but must keep any pending points read.
  const pointsPending = useRef(false)
  const refreshTimer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const active = useRef<ListRequest | undefined>(undefined)
  // A local edit starts its total immediately. Its trailing list reload takes over that read.
  const localTotal = useRef<AbortController>(undefined)
  const cancelLocalTotal = useCallback(() => { localTotal.current?.abort(); localTotal.current = undefined }, [])
  useEffect(() => cancelLocalTotal, [cancelLocalTotal, signature, readBaseTotal])
  // Set once the refresh timer fires, until that reload starts: it reads after any write that lands meanwhile.
  const reloadQueued = useRef(false)
  // A load or page fetch still in flight is never abandoned for a write: on a busy workspace the next write lands
  // before a restarted load returns, so the list would never render. The list reloads once after it settles instead.
  // Keep a steady stream of edits from restarting the quiet period indefinitely.
  const edits = useRef(accessReadWindow(3000, { quiet: 1100, maximum: 5000 }))
  const requestRefresh = useCallback((delay = 80, points = true) => {
    pointsPending.current ||= points
    const request = active.current
    if (reloadQueued.current) { if (pointsPending.current) setEstimateRevision(value => value + 1); return }
    if (request && listRequestBusy(request)) { request.outdated = true; return }
    clearTimeout(refreshTimer.current)
    refreshTimer.current = setTimeout(() => {
      // A page fetch may have started since the write: it finishes first, like the load.
      const current = active.current
      if (current && listRequestBusy(current)) { current.outdated = true; return }
      reloadQueued.current = true
      const reload = pointsPending.current ? setRetry : setOrderRevision
      reload(value => value + 1)
    }, delay)
  }, [setRetry])
  const remoteRefresh = useCallback((points = true, refill = false) => {
    pointsPending.current ||= points
    if (reloadQueued.current) return requestRefresh(80, false)
    edits.current.changed(() => requestRefresh(80, false), refill)
  }, [requestRefresh])
  const settle = useCallback((request: ListRequest) => {
    if (listRequestBusy(request) || request.abort.signal.aborted) return
    if (!request.pageParts.size) request.removals.clear()
    if (!request.outdated) return
    request.outdated = false
    requestRefresh(80, false)
  }, [requestRefresh])
  useEffect(() => () => { edits.current.cancel(); clearTimeout(refreshTimer.current) }, [signature])
  const cachedState = useMemo(() => issueListState(signature, { viewerId, workspaceKey }), [signature, viewerId, workspaceKey])
  const cache = cachedState.cache
  useEffect(() => retainIssueList(cachedState), [cachedState])
  const [groups, setGroups] = useState<Group[]>(() => cachedState.groups)
  const [revision, setRevision] = useState(0)
  // Pages arrive after the entry was created: keep the lists together under the shared byte budget.
  useEffect(() => { trimPagedIssueListCache() }, [revision, groups])
  const [error, setError] = useState<string>()
  const [pageErrors, setPageErrors] = useState(new Map<string, { message: string; onRetry: () => void }>())
  const [loading, setLoading] = useState(() => cachedState.groups.length === 0)
  const [menuRangeReady, setMenuRangeReady] = useState(false)
  if (loading && menuRangeReady) setMenuRangeReady(false)
  const { moves: menus } = useReloadMenus(JSON.stringify([viewerId, workspaceKey, data.workspace.id, query, layout]), loading, id => {
    // The virtual list measures its first range before visible placeholders start their reads.
    if (layout === 'list' && !menuRangeReady && !error && groups.some(group => group.count)) return true
    const [group] = JSON.parse(id)
    const key = cache.readKey(group, 0)
    return !cache.peek(group, 0) && !pageErrors.has(key) && !!active.current?.pending.has(key)
  })
  const loadingRef = useLatestRef(loading)
  const updateGroups = useCallback((next: Group[] | ((current: Group[]) => Group[])) => {
    setGroups(current => {
      const value = typeof next === 'function' ? next(current) : next
      // Written to the state this list renders, so a cache entry dropped behind its back is not resurrected half-filled.
      cachedState.groups = value
      return value
    })
  }, [cachedState, setGroups])
  const [dragging, setDragging] = useState<{ issue: Issue; group: string }>()
  const [revealed, setRevealed] = useState({ setting: showEmptyGroups, ids: [] as string[] })
  const revealedIds = revealed.setting === showEmptyGroups ? revealed.ids : []
  if (revealed.setting !== showEmptyGroups) setRevealed({ setting: showEmptyGroups, ids: [] })
  // Bumped to forget the remembered previous result (see LastContent).
  const [lastContentEpoch, setLastContentEpoch] = useState(0)
  const queryRef = useRef(query)
  const totalRef = useRef(onTotalChange)
  const loadedIssues = cache.records()
  const pruneIssue = rowProps.onPruneIssue ?? ((id: string) => rowProps.onSelectIssue?.(id, false, false))
  const recordsRef = useRef<(records: Issue[], refreshed?: boolean) => void>(onLoadedIssuesChange)
  const groupSelection = useRef({ signature, records: new Map<string, Issue>() })
  const stateOrderRef = useRef(data.states)
  const dataRef = useRef(data)
  const groupsRef = useRef(groups)
  const orderRef = useRef({ groupOrder, layout })
  // Latest-value refs: current before any layout/passive effect or event handler of the same commit.
  useInsertionEffect(() => {
    queryRef.current = query
    totalRef.current = onTotalChange
    if (groupSelection.current.signature !== signature) groupSelection.current = { signature, records: new Map() }
    recordsRef.current = (records, refreshed) => {
      if (refreshed && rowProps.selectedIds?.size) for (const { id } of loadedIssues) if (rowProps.selectedIds.has(id) && !records.some(row => row.id === id)) pruneIssue(id)
      const retained = groupSelection.current.records
      for (const id of retained.keys()) if (!rowProps.selectedIds?.has(id)) retained.delete(id)
      records.forEach(issue => { if (retained.has(issue.id)) retained.set(issue.id, issue) })
      // Selecting an entire group may exceed the viewport cache's capacity.
      onLoadedIssuesChange?.([...new Map([...retained.values(), ...records].map(issue => [issue.id, issue])).values()])
    }
    stateOrderRef.current = data.states
    dataRef.current = data
    groupsRef.current = groups
    orderRef.current = { groupOrder, layout }
  })
  // Cached pages that predate the latest refresh: shown as they are until their rows are on screen, then re-fetched in place.
  const staleKeys = useRef(new Set<string>())
  const rebuilt = useRef(new Set<string>())
  // Row models keep their identity between renders so the memoised rows can be skipped.
  const dependencies = explorerRowDependencies(data, true)
  const rowModels = useRef(new WeakMap<Issue, { dependencies: unknown[]; project: unknown; cycle: unknown; states: BootstrapData['states']; hierarchy?: Issue[]; row: ReturnType<typeof issueToExplorerRow> }>())
  const rowFor = (issue: Issue, items: Issue[]) => {
    issue = currentIssueDisplay(issue, data)
    const index = explorerDataIndex(data), project = index.projectsById.get(issue.project?.id ?? ''), cycle = index.cyclesById.get(issue.cycleId ?? '')
    const cached = rowModels.current.get(issue)
    const hierarchy = issue.parentId || issue.subIssueIds?.length ? items : undefined
    if (cached && cached.project === project && cached.cycle === cycle && cached.hierarchy === hierarchy &&
      (cached.states === data.states || currentWorkflow(cached.row, issue, items, data)) &&
      (layout === 'board' && !rowProps.displayProperties?.has('timeInStatus') || currentStatusTime(cached.row)) &&
      dependencies.every((value, index) => value === cached.dependencies[index])) return cached.row
    const row = issueToExplorerRow(issue, data.workspace.urlKey, items, data)
    rowModels.current.set(issue, { dependencies, project, cycle, states: data.states, hierarchy, row })
    return row
  }
  const renderedSignature = useRef(signature)
  // A new query renders once with the old groups before its load starts: that is loading too.
  const [seenSignature, setSeenSignature] = useState(signature)
  if (seenSignature !== signature) {
    setSeenSignature(signature)
    if (document.visibilityState === 'hidden') setLastContentEpoch(value => value + 1)
    setLoading(true)
  }
  // A load that starts or restarts clears the previous failure.
  const [seenRequest, setSeenRequest] = useState({ signature, retry, cache })
  if (seenRequest.signature !== signature || seenRequest.retry !== retry || seenRequest.cache !== cache) {
    setSeenRequest({ signature, retry, cache })
    setPageErrors(new Map())
    setError(undefined)
  }
  const readFailed = useCallback((request: ListRequest, error: unknown) => {
    if (request.abort.signal.aborted) return
    if (readRefused(error)) {
      cancelLocalTotal()
      request.abort.abort()
      request.retryTimer?.abort()
      edits.current.cancel()
      clearTimeout(refreshTimer.current)
      cache.clear()
      staleKeys.current.clear()
      groupSelection.current.records.clear()
      recordsRef.current?.([])
      updateGroups([])
      setLastContentEpoch(value => value + 1)
      setLoading(false)
    }
    setError(error instanceof Error ? error.message : String(error))
  }, [cache, updateGroups, setLoading, setError, cancelLocalTotal])
  useEffect(() => {
    const request: ListRequest = { removals: new Set(), signature, session: currentReadSession(), abort: readController(), pending: new Set<string>(), pageParts: new Map(), pageFailures: 0, ready: false, settled: false, outdated: false }
    // A forced refresh already cleared the selection, records and groups together.
    const cleared = active.current?.cleared && loadingRef.current && !groupsRef.current.length &&
      !cachedState.groups.length && !cache.retainedEntities && !groupSelection.current.records.size
    const inherited = reloadQueued.current && localTotal.current
    if (inherited) {
      localTotal.current = undefined
      request.abort.signal.addEventListener('abort', () => inherited.abort(), { once: true })
    } else cancelLocalTotal()
    active.current = request
    // An invalidation and its collection revision can both arrive before the same reload.
    edits.current.covered()
    reloadQueued.current = false
    pointsPending.current = false
    const changed = renderedSignature.current !== signature
    renderedSignature.current = signature
    if (!cleared && (changed || !cache.retainedEntities)) {
      recordsRef.current?.([])
      updateGroups(current => current.length ? [] : current)
      setLoading(true)
    }
    const initialQuery = queryRef.current
    // A refresh of a list that is already showing rows keeps them (and the scroll position): see `revalidate`.
    const refreshing = !changed && cache.retainedEntities > 0 && groupsRef.current.length > 0
    const firstGroup = refreshing ? undefined
      : !changed && groupsRef.current.length ? groupsRef.current[0].value
      : initialQuery.groupBy === 'none' ? 'all' : initialQuery.groupBy === 'status' || !initialQuery.groupBy ? pagedStatusGroups(stateOrderRef.current.map(state => ({ value: state.id, count: 1 })), dataRef.current)[0]?.value : undefined
    // A refusal ends the whole read, even if another parallel request is busy.
    const checkRefusal = (error: unknown): never => {
      if (changed && !request.abort.signal.aborted) setLastContentEpoch(value => value + 1)
      if (readRefused(error)) readFailed(request, error)
      throw error
    }
    const firstPage = (value: string, part: ReadPart) => fetchIssuePage(request, { ...pagedGroupQuery(initialQuery, value, dataRef.current), limit: PAGE_SIZE, includeTotal: false }, request.abort.signal, workspaceKey, dataRef.current, true, part).catch(checkRefusal)
    const separateTotal = totalRef.current && (initialQuery.nested || initialQuery.groupBy === 'labels' || initialQuery.groupBy === 'customer' || initialQuery.groupBy === 'labelGroup')
    let haveCounts = false
    void retryRead(request.abort.signal, async part => {
      const pageFor = (value: string) => part('page:' + value, () => firstPage(value, part))
      // Start the likely first page alongside counts. Only successful work is reused.
      const initial = haveCounts || firstGroup === undefined ? undefined : pageFor(firstGroup).then(page => ({ page }), error => ({ error }))
      if (readBaseTotal && !inherited) void part('base', () => readBaseTotal(request.abort.signal)).catch(() => undefined)
      const [result, totals] = await Promise.all([
        part('groups', () => listIssueRecordGroups(initialQuery, request.abort.signal, workspaceKey).catch(checkRefusal)),
        separateTotal ? part('total', () => listIssueRecordGroups({ ...initialQuery, groupBy: 'none', nested: false }, request.abort.signal, workspaceKey).catch(checkRefusal)) : undefined,
      ])
      if (request.abort.signal.aborted) return
      haveCounts = true
      const previous = refreshing ? new Map(groupsRef.current.map(group => [group.value, group])) : undefined
      // Statuses several team workflows share are one group; Focus cases come back in their own order.
      const serverGroups = queryRef.current.groupBy === 'status' || !queryRef.current.groupBy ? pagedStatusGroups(result.groups, dataRef.current) : result.groups
      const groups = sortPagedGroups(serverGroups, initialQuery.groupBy, dataRef.current, orderRef.current.groupOrder, orderRef.current.layout === 'board').map(group => {
        const before = previous?.get(group.value)
        const loaded = before ? Math.min(before.loaded, group.count) : 0
        return { ...group, loaded, hasMore: loaded < group.count && (!loaded || !!before?.hasMore) }
      })
      rebuilt.current = new Set(groups.filter(group => rebuilt.current.has(group.value) && previous?.get(group.value)?.count === group.count).map(group => group.value))
      const count = (totals?.groups ?? groups).reduce((total, group) => total + group.count, 0)
      if (refreshing) {
        cache.retainGroups(new Set(groups.filter(group => group.loaded).map(group => group.value)))
        staleKeys.current = new Set(cache.pageKeys())
        request.ready = true
        recordsRef.current?.(cache.records(), true)
        updateGroups(groups)
        setRevision(value => value + 1)
        totalRef.current?.(count)
        return
      }
      const first = groups.find(group => group.value === firstGroup && group.count > 0) ?? groups.find(group => group.count > 0)
      let page
      if (first) {
        const answer = first.value === firstGroup ? await initial : undefined
        if (answer && 'error' in answer) throw answer.error
        page = answer?.page ?? await pageFor(first.value)
      }
      if (request.abort.signal.aborted) return
      setError(undefined)
      cache.clear(); staleKeys.current.clear()
      if (first && page) { first.loaded = cache.put(first.value, 0, page.page, undefined, page.removed, dataRef.current.issues).items.length; first.hasMore = page.page.hasMore }
      request.ready = true
      recordsRef.current?.(cache.records())
      updateGroups(groups)
      totalRef.current?.(count)
    }, message => {
      if (!refreshing) { setError(message); setLoading(false) }
    }).catch(error => readFailed(request, error))
      .finally(() => {
        if (request.abort.signal.aborted) return
        setLoading(false)
        request.settled = true
        // Writes that arrived while it loaded: one refresh now, which keeps the rows just shown.
        settle(request)
      })
    return () => { request.retryTimer?.abort(); request.abort.abort() }
  }, [cancelLocalTotal, readBaseTotal, readController, requestKey, signature, retry, cache, cachedState, loadingRef, updateGroups, workspaceKey, settle, readFailed])
  const [mounted] = useState(() => new Set<{ id: string }>())
  const invalidateSelection = useLatestRef((target?: string | Issue, removed = false, foreign = true) => {
    const { selectedIds, onSelectIssue } = rowProps
    if (!selectedIds?.size || !onSelectIssue) return
    if (target) {
      const id = typeof target === 'string' ? target : target.id
      if (!selectedIds.has(id)) return
      if (removed) return pruneIssue(id)
      const previous = loadedIssues.find(row => row.id === id) ?? (typeof target !== 'string' && groupSelection.current.records.get(id))
      if (previous) {
        if (typeof target === 'string' || target.isSummary || target.needsDetailRefresh) {
          // Only mounted pages will revalidate an incomplete update.
          if (![...mounted].some(row => row.id === id)) return pruneIssue(id)
          return typeof target === 'string' ? undefined : foreign ? remoteRefresh() : requestRefresh()
        }
        // A selected row can outlive its page. Only carry uncertain matches across unrelated edits.
        const unchanged = () => !issueQueryChanged(previous, target, query, 'filter')
        if ((!query.q || previous.title === target.title && previous.description === target.description) && issueMayMatchQuery(target, query, data, unchanged)) return
      }
      return pruneIssue(id)
    }
    // A general invalidation cannot revalidate selections held only outside the page cache.
    const known = new Set([...cache.records(), ...data.issues.filter(issue => !issue.needsDetailRefresh)].map(issue => issue.id))
    for (const id of selectedIds) if (!known.has(id)) pruneIssue(id)
  })
  const forcedEventId = useRef<string>(undefined), selectionVersions = useRef(new Map<string, number>())
  const observedIssues = useRef(data.issues)
  const collectionRevision = useRef(data.issueCollectionRevision)
  useEffect(() => {
    if (collectionRevision.current === data.issueCollectionRevision) return
    collectionRevision.current = data.issueCollectionRevision
    // Local deletions also replace the issue array. Remote refetch revisions leave it intact.
    if (observedIssues.current !== data.issues && !onlyRemoteListIssues(observedIssues.current, data.issues)) {
      edits.current.cancel()
      requestRefresh()
    } else remoteRefresh()
  }, [data.issueCollectionRevision, data.issues, remoteRefresh, requestRefresh])
  useEffect(() => {
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail.workspaceKey !== dataRef.current.workspace.urlKey) return
      detail.selectionVersions?.forEach((version, id) => selectionVersions.current.set(id, version))
      if (event.type === ISSUE_SELECTION_VERSIONS) return
      cancelLocalTotal()
      // A removal applies to every outstanding page, including a group being selected.
      for (const id of detail.removedIssueIds ?? []) {
        active.current?.removals.forEach(removed => removed.add(id))
        groupSelection.current.records.delete(id)
        invalidateSelection.current(id, true)
      }
      const wasCached = detail.issue && cache.contains(detail.issue.id)
      const removed = detail.removedIssueIds && cache.remove(detail.removedIssueIds)
      if (removed?.size) {
        recordsRef.current?.(cache.records())
        updateGroups(current => current.map(group => ({ ...group, loaded: Math.max(0, group.loaded - (removed.get(group.value) ?? 0)) })))
        setRevision(value => value + 1)
      }
      if (detail.force) edits.current.cancel()
      else if (detail.issueIds) detail.issueIds.forEach(id => { if (!detail.removedIssueIds?.includes(id)) invalidateSelection.current(id) })
      else if (!detail.removedIssueIds?.length && (!detail.labelIds?.length || queryUsesLabels(queryRef.current))) invalidateSelection.current(detail.issue ?? detail.issueId)
      if (detail.labelIds?.length) {
        const deleted = new Set(detail.labelIds)
        for (const issue of cache.records()) {
          const projected = stripDeletedIssueLabels(issue, deleted)
          if (projected !== issue) cache.update(projected)
        }
        for (const [id, issue] of groupSelection.current.records) groupSelection.current.records.set(id, stripDeletedIssueLabels(issue, deleted))
        recordsRef.current?.(cache.records())
        setRevision(value => value + 1)
        const groupBy = queryRef.current.groupBy
        if (groupBy === 'label' || groupBy === 'labels' || groupBy === 'labelGroup') {
          updateGroups(current => current.filter(group => !deleted.has(group.value)))
          setLastContentEpoch(value => value + 1)
        }
        const request = active.current
        if (queryUsesLabels(queryRef.current) || request && (!request.ready || request.pending.size)) {
          request?.abort.abort()
          requestRefresh()
        }
        return
      }
      // The second announcement of a forced event: the load it already restarted reads after that event.
      if (detail.force && detail.eventId && detail.eventId === forcedEventId.current) return
      if (detail.force) forcedEventId.current = detail.eventId
      // A forced (permission) invalidation must not keep showing rows the viewer may have lost.
      if (detail.force) {
        if (active.current) active.current.cleared = true
        groupSelection.current.records.clear()
        cache.clear()
        setLastContentEpoch(value => value + 1)
        recordsRef.current?.([])
        updateGroups([])
        setLoading(true)
        clearTimeout(refreshTimer.current)
        setRetry(value => value + 1)
      } else if (!detail.issue || wasCached || issueMayMatchQuery(detail.issue, queryRef.current, dataRef.current)) {
        remoteRefresh(true, Boolean(removed?.size))
      }
    }
    const events = [ISSUE_QUERY_INVALIDATED, ISSUE_SELECTION_VERSIONS]
    events.forEach(name => window.addEventListener(name, invalidate))
    return () => events.forEach(name => window.removeEventListener(name, invalidate))
  }, [cache, cancelLocalTotal, invalidateSelection, remoteRefresh, requestRefresh, updateGroups])
  useEffect(() => {
    if (observedIssues.current === data.issues) return
    // Merging a summary creates a new object. The whole series still identifies remote edits.
    const foreign = onlyRemoteListIssues(observedIssues.current, data.issues)
    cancelLocalTotal()
    const oldRecords = issueIndex(observedIssues.current)
    observedIssues.current = data.issues
    let refresh = false, updated = false, estimatesChanged = false
    for (const issue of data.issues) {
      const oldRecord = oldRecords.get(issue.id)
      if (oldRecord === issue) continue
      const previous = cache.update(issue)
      const selected = groupSelection.current.records.get(issue.id)
      const before = previous ?? oldRecord ?? (selectionVersions.current.get(issue.id) === issue.version && selected?.version === issue.version ? selected : undefined)
      const changed = !before || issueQueryChanged(before, issue, queryRef.current)
      if (confirmedIssueChoices.has(issue) || selectionVersions.current.get(issue.id) === issue.version) {
        const unchanged = () => !before || !issueQueryChanged(before, issue, queryRef.current, 'filter')
        if (!issueMayMatchQuery(issue, queryRef.current, dataRef.current, unchanged)) invalidateSelection.current(issue.id, true)
      } else if (changed || !oldRecord || issue.version > oldRecord.version || issue.needsDetailRefresh) invalidateSelection.current(issue, false, foreign)
      if ((groupSelection.current.records.get(issue.id)?.version ?? Infinity) < issue.version) { groupSelection.current.records.set(issue.id, issue); updated = true }
      if (previous) updated = true
      const query = queryRef.current
      if (!previous && !issueMayMatchQuery(issue, query, dataRef.current)) {
        // An unseen issue could have left the result. Only a prior exclusion or a
        // complete set of cached rows establishes that it wasn't in this query.
        if (oldRecord && !issueMayMatchQuery(oldRecord, query, dataRef.current)) continue
        if (!oldRecord && active.current?.ready && groupsRef.current.every(group =>
          !group.count || !group.hasMore && cache.peek(group.value, 0)?.items.length === group.count)) continue
      }
      if (changed) refresh = true
      // A late page can predate the most recent edit in the detail cache.
      if (!before || [previous, oldRecord].some(row => row && (row.pendingEstimate && !issue.pendingEstimate || issueQueryChanged(row, issue, query, 'points')))) estimatesChanged = true
    }
    selectionVersions.current.clear()
    // Bootstrap's bounded detail cache can evict unrelated entities. Its absence
    // alone is not a deletion; explicit deletion events invalidate the query.
    // An excluded issue can change the unfiltered count. Never replace a queued list refresh.
    if (readBaseTotal && (!foreign || !refresh && !edits.current.pending())) {
      const read = () => { if (active.current) void readBaseTotal(active.current.abort.signal) }
      if (foreign) edits.current.changed(read)
      else if (refresh || updated && edits.current.pending()) {
        localTotal.current = new AbortController()
        void readBaseTotal(localTotal.current.signal)
      } else read()
    }
    if (refresh && foreign) {
      remoteRefresh(estimatesChanged)
    } else if (refresh || (!foreign && updated && edits.current.pending())) {
      edits.current.cancel()
      requestRefresh(80, estimatesChanged)
      if (updated && rowProps.selectedIds?.size) recordsRef.current?.(cache.records())
      return
    }
    // Publish loaded rows and their actions while the server checks order and membership.
    // oxlint-disable-next-line react/set-state-in-effect -- the effect patches the imperative page cache (an external store) from the new bootstrap rows; the revision bump is its change notification and cannot be derived during render
    if (updated || (!refresh && estimatesChanged)) { recordsRef.current?.(cache.records()); setRevision(value => value + 1); if (estimatesChanged && !pointsPending.current) setEstimateRevision(value => value + 1) }
  }, [cache, cancelLocalTotal, data.issues, invalidateSelection, readBaseTotal, remoteRefresh, requestRefresh, rowProps.selectedIds])
  const acceptPage = useCallback((request: ListRequest, group: string, index: number, cursor: string | undefined,
    { page, removed }: Awaited<ReturnType<typeof fetchIssuePage>>, refreshed?: boolean, publish = true) => {
    request.removals.delete(removed)
    const key = cache.key(group, index)
    if (!cache.hasCursor(group, index) || cursor !== cache.cursors.get(key)) return
    staleKeys.current.delete(key)
    if (!staleKeys.current.size) {
      request.retryTimer?.abort()
      request.retryTimer = undefined
      request.pageFailures = 0
    }
    const start = cache.start(group, index)
    const count = !page.hasMore && index && !queryRef.current.nested ? groupsRef.current.find(item => item.value === group)?.count : undefined
    if (count && start + page.items.length < count && !rebuilt.current.has(group)) {
      rebuilt.current.add(group)
      // An in-flight refresh of the preceding page already supplies the new cursor.
      // Leave the tail on screen and let its probe retry when that refresh lands.
      if (refreshed && request.pending.has(cache.readKey(group, index - 1))) {
        staleKeys.current.add(key)
        return
      }
      cache.truncateAfter(group, index - 2)
    } else {
      page = cache.put(group, index, page, cursor, removed, dataRef.current.issues, staleKeys.current,
        refreshed ? new Set([...mounted].map(row => row.id)) : undefined)
      const end = start + page.items.length
      if (count && end >= count) rebuilt.current.delete(group)
      if (publish) recordsRef.current?.(cache.records(), refreshed)
      updateGroups(current => current.map(item => item.value !== group ? item : {
        ...item, loaded: page.hasMore ? Math.max(item.loaded, end) : end, hasMore: page.hasMore && (end >= item.loaded || item.hasMore),
      }))
    }
    setRevision(value => value + 1)
  }, [cache, mounted, updateGroups])
  const load = useCallback((group: string, pageIndex: number) => {
    const request = active.current, key = cache.readKey(group, pageIndex)
    if (!request || !request.ready || request.signature !== signature || request.abort.signal.aborted || request.pending.has(key) || !cache.hasCursor(group, pageIndex)) return
    if (request.session.aborted) return
    request.pending.add(key)
    const cursor = cache.cursors.get(cache.key(group, pageIndex))
    const controller = new AbortController()
    const signal = AbortSignal.any([request.abort.signal, request.session, controller.signal])
    const clearError = () => setPageErrors(current => {
      if (!current.has(key)) return current
      const next = new Map(current)
      next.delete(key)
      return next
    })
    const onRetry = () => {
      if (signal.aborted) return
      // Remount just this placeholder and cancel its automatic retry.
      controller.abort()
      request.pending.delete(key)
      clearError()
    }
    const showError = (message: string) => {
      if (!signal.aborted && key === cache.readKey(group, pageIndex)) setPageErrors(current => new Map(current).set(key, { message, onRetry }))
    }
    const query = { ...pagedGroupQuery(queryRef.current, group, dataRef.current), cursor, limit: PAGE_SIZE, includeTotal: false }
    void retryRead(signal, part => fetchIssuePage(request, query, signal, workspaceKey, dataRef.current, true, part), showError).then(result => {
      if (signal.aborted) return
      clearError()
      acceptPage(request, group, pageIndex, cursor, result)
    }).catch(error => {
      if (readRefused(signal.reason)) readFailed(request, signal.reason)
      else if (!signal.aborted && readRefused(error)) readFailed(request, error)
      else showError(error instanceof Error ? error.message : String(error))
    }).finally(() => {
      if (signal.aborted) return
      request.pending.delete(key)
      settle(request)
    })
  }, [cache, signature, acceptPage, setPageErrors, readFailed, workspaceKey, settle])
  /** Re-fetches a stale page in place with its current cursor. */
  const revalidate = useCallback((group: string, pageIndex: number) => {
    const request = active.current, key = cache.readKey(group, pageIndex)
    if (!request || !request.ready || request.signature !== signature || request.abort.signal.aborted || request.retryTimer !== undefined || request.pending.has(key) || !staleKeys.current.has(cache.key(group, pageIndex))) return
    if (pageIndex && rebuilt.current.has(group) && request.pending.has(cache.readKey(group, pageIndex - 1))) return
    request.pending.add(key)
    const cursor = cache.cursors.get(cache.key(group, pageIndex))
    const signal = AbortSignal.any([request.abort.signal])
    const part = request.pageParts.get(key) ?? readParts()
    const read = (cursor?: string) => fetchIssuePage(request, { ...pagedGroupQuery(queryRef.current, group, dataRef.current), cursor, limit: PAGE_SIZE, includeTotal: false }, signal, workspaceKey, dataRef.current, true, part)
    const publishing = request.publishing ??= new Map<string, Promise<void>>()
    const refresh = singleReadAttempt(signal, async () => {
      const result = await read(cursor)
      const next = result.page.nextCursor
      // Publish a changed boundary together so a checked row can move between mounted pages.
      const adjacent = next && next !== cache.cursors.get(cache.key(group, pageIndex + 1)) && cache.peek(group, pageIndex + 1)
      const following = adjacent && [...mounted].some(row => adjacent.items.some(issue => issue.id === row.id)) ? await read(next) : undefined
      return { result, following, next }
    }).then(async ({ result, following, next }) => {
      // Only a change in row membership or order needs to wait for the preceding page.
      const previousKey = cache.readKey(group, pageIndex - 1)
      const previous = publishing.get(previousKey)
      if (previous || request.pageParts.has(previousKey)) {
        const cached = cache.peek(group, pageIndex)?.items
        const rows = result.page.items
        if (cached?.length !== rows.length || rows.some((row, index) => row.id !== cached[index].id)) {
          if (previous) await previous
          if (request.retryTimer && request.pageParts.has(previousKey)) {
            request.pageParts.set(key, part)
            return
          }
        }
      }
      if (signal.aborted || key !== cache.readKey(group, pageIndex)) return
      request.pageParts.delete(key)
      acceptPage(request, group, pageIndex, cursor, result, true, !following)
      if (following) acceptPage(request, group, pageIndex + 1, next, following, true)
    }).catch(error => {
      // One wake-up for all stale pages. Only mounted probes read again.
      if (request.abort.signal.aborted) return
      if (readRefused(error)) { readFailed(request, error); return }
      if (key !== cache.readKey(group, pageIndex)) return
      if (!transientReadFailure(error)) { request.pageParts.delete(key); staleKeys.current.delete(cache.key(group, pageIndex)); return }
      request.pageParts.set(key, part)
      if (request.retryTimer !== undefined) return
      const wait = request.retryTimer = new AbortController()
      void waitToRetry(AbortSignal.any([wait.signal, currentReadSession()]), request.pageFailures++, error).then(() => {
        request.retryTimer = undefined
        setRevision(value => value + 1)
      }, () => undefined)
    }).finally(() => { publishing.delete(key); request.pending.delete(key); settle(request) })
    publishing.set(key, refresh)
  }, [cache, mounted, signature, acceptPage, setRevision, readFailed, workspaceKey, settle])
  const milestoneById = useMemo(() => {
    if (query.groupBy !== 'milestone') return
    const index = new Map<string, ProjectMilestone>()
    for (const project of data.projects) {
      for (const item of project.milestones ?? []) if (!index.has(item.id)) index.set(item.id, item)
    }
    return index
  }, [query.groupBy, data.projects])
  const descriptor = ({ value, count }: Group): MyIssuesGroupData => {
    const field = query.groupBy ?? 'status'
    const base = { id: pagedGroupId(field, value), issues: [], totalCount: count }
    const groupTitle = (name: string | undefined, missing: string, empty = missing) => name
      ? { label: name }
      : { label: value ? missing : empty, translatableLabel: true }
    // Nested pages and multi-label groups can include rows from other buckets. Match the entity ID.
    function loadedMetadata<T>(select: (issue: Issue) => T | undefined): T | undefined {
      if (!value) return
      for (const issues of [cache.peek(value, 0)?.items ?? [], loadedIssues]) {
        for (const issue of issues) {
          const metadata = select(issue)
          if (metadata !== undefined) return metadata
        }
      }
    }
    switch (field) {
      case 'cases': {
        const { rank: _rank, ...focus } = focusGroupDescriptor(value, { cycles: data.cycles })
        return { ...focus, ...base }
      }
      case 'statusType': {
        const row = { state: { id: '', name: '', type: value } } as MyIssuesRowData
        const [{ rank: _rank, ...item }] = groupDescriptors(row, field)
        return { ...item, ...base }
      }
      case 'status': {
        const catalogState = data.states.find(state => state.id === value)
        const state = catalogState?.name ? catalogState : loadedMetadata(issue => issue.state?.id === value && issue.state.name ? issue.state : undefined)
        return {
          ...base, ...groupTitle(state?.name, 'Status', 'No status'),
          state, stateType: state?.type, createContext: catalogState ? { stateId: value } : undefined,
        }
      }
      case 'assignee':
      case 'creator': {
        const name = data.users.find(user => user.id === value)?.displayName || loadedMetadata(issue => {
          const user = issue[field]
          return user?.id === value && user.displayName ? user.displayName : undefined
        })
        return field === 'assignee'
          ? { ...base, ...groupTitle(name, 'Assignee', 'No assignee'), createContext: { assigneeId: value } }
          : { ...base, ...groupTitle(name, 'Creator') }
      }
      case 'project':
      case 'team': {
        const catalog = field === 'project' ? data.projects : data.teams
        const name = catalog.find(item => item.id === value)?.name || loadedMetadata(issue => {
          const item = issue[field]
          return item?.id === value && item.name ? item.name : undefined
        })
        return field === 'project'
          ? { ...base, ...groupTitle(name, 'Project', 'No project'), createContext: { projectId: value } }
          : { ...base, ...groupTitle(name, 'Team', 'No team'), createContext: { teamId: value } }
      }
      case 'label':
      case 'labels':
      case 'labelGroup': {
        const label = data.labels.find(item => item.id === value && item.name)
          ?? loadedMetadata(issue => issue.labels?.find(item => item.id === value && item.name))
        const labelPrefix = field === 'labels' && label?.groupId ? data.labelGroups?.find(item => item.id === label.groupId)?.name : undefined
        return {
          ...base, ...groupTitle(label?.name, 'Label', 'No label'),
          labelPrefix, color: field === 'label' ? undefined : label?.color, createContext: { labelIds: value ? [value] : [] },
        }
      }
      // Issue pages carry cycle and milestone IDs only. Customer names also come from a separate catalog.
      case 'cycle': {
        const cycle = data.cycles.find(item => item.id === value)
        return { ...base, ...groupTitle(cycle?.name, 'Cycle', 'No cycle'), createContext: { cycleId: value } }
      }
      case 'milestone': {
        const milestone = milestoneById?.get(value)
        return { ...base, ...groupTitle(milestone?.name, 'Milestone', 'No milestone') }
      }
      case 'customer': {
        if (value === UNKNOWN_CUSTOMER_GROUP) return { ...base, label: 'Unknown customer', translatableLabel: true }
        const customer = data.customers?.find(item => item.id === value)
        return { ...base, ...groupTitle(customer?.name, 'Customer', 'No customer') }
      }
      case 'none': return { ...base, label: 'All issues', translatableLabel: true }
      case 'priority': return { ...base, label: PRIORITY_LABELS[Number(value)] ?? 'No priority', translatableLabel: true, createContext: { priority: Number(value) as 0|1|2|3|4 } }
      case 'estimate': return { ...base, ...groupTitle(value, 'No estimate') }
      default: return { ...base, label: 'Issues', translatableLabel: true }
    }
  }
  const groupId = (group: Group) => pagedGroupId(query.groupBy, group.value)
  const hidden = (group: Group) => hiddenGroupIds.includes(groupId(group)) || hiddenGroupIds.includes(group.value)
  const collapsed = (group: Group) => Boolean(collapsedGroupIds?.has(groupId(group)) || collapsedGroupIds?.has(group.value))
  const absentGroups = emptyGroups.map(group => pagedGroupValue(query.groupBy, group.id)).filter(value => !groups.some(group => group.value === value))
  const orderedGroups = sortPagedGroups([...groups, ...absentGroups.map(value => ({ value, count: 0, loaded: 0, hasMore: false }))], query.groupBy, data, groupOrder, layout === 'board')
  const summaryKey = onGroupSummariesChange ? JSON.stringify(loading ? [] : groupSummaries(orderedGroups.map(descriptor))) : undefined
  useEffect(() => {
    if (summaryKey) onGroupSummariesChange?.(JSON.parse(summaryKey))
  }, [summaryKey, onGroupSummariesChange])
  const listGroups = orderedGroups.filter(group => !hidden(group) && (group.count > 0 || showEmptyGroups))
  const flatList = hideGroupHeaders && listGroups.length === 1
  const showPoints = layout === 'list' ? query.groupBy !== 'none' && !flatList : rowProps.displayProperties?.has('estimate')
  const boardPoints = useBoardEstimateTotals(showPoints ? query : undefined, groups, data, fullRetry + estimateRevision)
  const counts = listGroups.map(group => collapsed(group) ? 0 : group.loaded + (group.hasMore ? 1 : 0))
  const previewCursor = useRef<{ signature: string; issueId: string; cursor?: IssueNavigationCursor }>(undefined)
  const openIssue = (issue: Issue, group: Group, visibleGroups: Group[]) => {
    const queryData = { states: data.states, teams: data.teams, teamSettings: data.teamSettings }
    const cursor = openPagedIssueNavigation({ issue, group: group.value, groups: visibleGroups, cache, workspaceKey, queryFor: id => pagedGroupQuery(query, id, queryData), limit: PAGE_SIZE })
    if (keyboardPreview) previewCursor.current = { signature, issueId: issue.id, cursor }
    onOpenIssueRecord(issue, cache.sequence(group.value, issue.id), cursor)
  }
  const openPageIssue = (id: string, page: IssuePageBlock, group: Group, visibleGroups: Group[]) => {
    const issue = page.items.find(item => item.id === id)
    if (issue) openIssue(issue, group, visibleGroups)
    else {
      const related = page.related?.find(item => item.id === id)
      if (related) onOpenIssueRecord(related)
    }
  }
  const previewGroups = keyboardPreview ? listGroups.filter(group => group.count && !collapsed(group)) : []
  const firstGroup = previewGroups[0]
  const firstIssue = firstGroup ? cache.peek(firstGroup.value, 0)?.items[0] : undefined
  const onPreview = useLatestRef(onOpenIssueRecord)
  const initialPreview = useLatestRef(() => {
    if (firstGroup && firstIssue) openIssue(firstIssue, firstGroup, previewGroups)
  })
  useEffect(() => {
    if (!keyboardPreview || loading || !firstIssue) return
    if (previewCursor.current?.signature !== signature || !rowProps.activeIssueId) initialPreview.current()
  }, [keyboardPreview, loading, signature, firstIssue, rowProps.activeIssueId, initialPreview])
  useEffect(() => {
    if (!keyboardPreview || loading || !rowProps.activeIssueId) return
    let pending: AbortController | undefined
    const handleKey = async (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.metaKey || event.ctrlKey || event.altKey || event.target instanceof Element && event.target.closest('input,textarea,[contenteditable=true],[role=textbox],[role=dialog],[role=menu]')) return
      const key = event.key.toLowerCase()
      const direction = key === 'j' || key === 'arrowdown' ? 'next' : key === 'k' || key === 'arrowup' ? 'previous' : undefined
      if (!direction) return
      const active = previewCursor.current
      if (active?.signature !== signature || !active.cursor) return
      const frame = issueNavigationPage(active.cursor, workspaceKey, active.issueId)
      if (!frame) return
      event.preventDefault()
      pending?.abort()
      const request = new AbortController()
      pending = request
      try {
        const next = await stepIssueNavigation(frame, active.cursor, direction, request.signal)
        if (!next || request.signal.aborted) return
        const issue = cache.records().find(issue => issue.id === next.id) ?? await fetchIssueRecord(next.id, request.signal, workspaceKey)
        if (request.signal.aborted || previewCursor.current !== active) return
        previewCursor.current = { signature, issueId: issue.id, cursor: next.cursor }
        onPreview.current(issue, next.ids, next.cursor)
      } catch (error) {
        if (!request.signal.aborted) toast.error(String(error instanceof Error ? error.message : error))
      }
    }
    addEventListener('keydown', handleKey)
    return () => { pending?.abort(); removeEventListener('keydown', handleKey) }
  }, [cache, keyboardPreview, loading, onPreview, rowProps.activeIssueId, signature, workspaceKey])
  const selectGroup = async (group: Group) => {
    const request = active.current
    if (!request || !rowProps.onSelectIssue) return
    const selection = `select:${group.value}`
    if (request.pending.has(selection)) return
    request.pending.add(selection)
    const ids = new Set<string>()
    const pages: (Awaited<ReturnType<typeof fetchIssuePage>> & { cursor?: string })[] = []
    let cursor: string | undefined
    try {
      do {
        const { page, removed } = await fetchIssuePage(request, { ...pagedGroupQuery(query, group.value, data), limit: PAGE_SIZE, includeTotal: false, cursor }, request.abort.signal, workspaceKey, dataRef.current, false)
        pages.push({ page, cursor, removed })
        cursor = page.hasMore ? page.nextCursor : undefined
      } while (cursor)
      if (!request.abort.signal.aborted) {
        const unique = new Map<string, Issue>()
        for (const { page, removed } of pages) for (const issue of page.items) {
          if (!removed.has(issue.id) && (unique.get(issue.id)?.version ?? -1) < (issue.version ?? 0)) unique.set(issue.id, issue)
        }
        const current = dataRef.current
        const refreshed = new Map(cache.records(true).map(issue => [issue.id, issue]))
        for (const issue of current.issues) if ((issue.version ?? 0) >= (refreshed.get(issue.id)?.version ?? 0)) refreshed.set(issue.id, issue)
        const filter = { and: [query.filter ?? {}, pagedGroupFilter(query, group.value, current)] }
        const scope = { ...query, filter }
        const nestedIds = query.nested ? new Set(unique.keys()) : undefined
        for (const [id, issue] of refreshed) {
          const original = unique.get(id)
          if (!original || (issue.version ?? 0) <= (original.version ?? 0)) continue
          const nestedChild = issue.parentId && nestedIds?.has(issue.parentId)
          if (!issueMayMatchQuery(issue, nestedChild ? query : scope, current)) unique.delete(id)
        }
        pages.forEach(({ page, cursor, removed }, index) => {
          const items = page.items.flatMap(({ id }) => {
            const issue = unique.get(id)
            return issue && !removed.has(id) && unique.delete(id) ? [issue] : []
          })
          const saved = cache.put(group.value, index, { ...page, items }, cursor, removed, dataRef.current.issues)
          for (const issue of saved.items) {
            ids.add(issue.id)
            groupSelection.current.records.set(issue.id, issue)
          }
        })
        onLoadedIssuesChange?.([...new Map([...cache.records(), ...groupSelection.current.records.values()].map(issue => [issue.id, issue])).values()])
        updateGroups(current => current.map(item => item.value === group.value ? { ...item, loaded: ids.size, hasMore: false } : item))
        if (rowProps.onSelectIssues) rowProps.onSelectIssues([...ids])
        else ids.forEach(id => rowProps.onSelectIssue?.(id, true, false))
      }
    } catch (error) {
      if (!request.abort.signal.aborted) setError(String(error instanceof Error ? error.message : error))
    } finally {
      for (const { removed } of pages) request.removals.delete(removed)
      request.pending.delete(selection)
      settle(request)
    }
  }
  // The identifier column fits the widest identifier loaded for this query (like the full list), and only grows
  // while pages load so rows do not shift as the list scrolls.
  const [identifierSamples, setIdentifierSamples] = useState<{ signature: string; samples: ReadonlyMap<string, string> }>({ signature, samples: EMPTY_IDENTIFIERS })
  let identifiers = identifierSamples.signature === signature ? identifierSamples.samples : EMPTY_IDENTIFIERS
  let grown: Map<string, string> | undefined
  for (const issue of loadedIssues) {
    const template = issue.identifier.replace(/\d/g, '0')
    if ((grown ?? identifiers).has(template)) continue
    grown ??= new Map(identifiers)
    grown.set(template, issue.identifier)
  }
  if (grown || identifierSamples.signature !== signature) { identifiers = grown ?? identifiers; setIdentifierSamples({ signature, samples: identifiers }) }
  const id = useId()
  // Reattach the width observer when the scroller appears or changes kind.
  // Keep the probe in windowed mode while LastContent retains a previous list.
  const listId = layout === 'list' && !loading && groups.some(group => group.count) ? id + (flatList ? '-flat' : '-grouped') : ''
  const identifierColumn = useIdentifierColumnWidth(identifiers.values(), listId)
  const listStyle = { '--issue-identifier-width': identifierColumn.width === undefined ? 'max-content' : `${identifierColumn.width}px` } as CSSProperties
  const offsets: number[] = []; let offset = 0
  // Virtuoso includes headers in key indices but excludes them from content indices.
  for (const count of counts) { offsets.push(offset); offset += count + 1 }
  const itemKey = (value: string, index: number) => {
    const page = cache.pageAt(value, index)
    const issue = cache.peek(value, page)?.items[index - cache.start(value, page)]
    if (!issue) return JSON.stringify([value, index]) // Header (-1) or unloaded slot.
    return JSON.stringify(cache.repeated(value, page, issue.id) ? [value, issue.id, page] : [value, issue.id])
  }
  const renderList = (): ReactNode => {
    const missingPage = (group: string, pageIndex: number) => {
      const failure = pageErrors.get(cache.readKey(group, pageIndex))
      return failure ? <MyIssuesListError {...failure}/> : <IssuePagePlaceholder load={() => load(group, pageIndex)}/>
    }
    const retryLoad = () => { active.current?.abort.abort(); setRetry(value => value + 1) }
    if (error && !cache.retainedEntities) return <MyIssuesListError message={error} onRetry={retryLoad}/>
    const emptyBoard = layout === 'board' && emptyGroups.length > 0
    if (rowProps.emptyState && groups.every(group => !group.count) && !emptyBoard) return rowProps.emptyState
    if (groups.every(group => !group.count) && !emptyBoard) return <MyIssuesListEmpty/>
    if (layout === 'board') {
      const boardGroups = orderedGroups
      const labelGrouping = query.groupBy === 'labels' || query.groupBy === 'labelGroup'
      const isHidden = (group: Group) => hidden(group) || (!showEmptyGroups && !group.count && !revealedIds.includes(groupId(group)))
      const visibleBoardGroups = boardGroups.filter(group => !isHidden(group))
      const drop = (group: Group, before?: Issue) => {
        if (!dragging || !onMoveIssueRecord) return
        const { issue } = dragging
        setDragging(undefined)
        const move = (input: IssueUpdateInput) => {
          if (before) input.sortOrder = (before.sortOrder ?? 0) - .5
          void onMoveIssueRecord(issue, input).then(() => setRetry(value => value + 1)).catch(error => setError(String(error.message ?? error)))
        }
        if (dragging.group === group.value) {
          if (before) return before.id === issue.id ? undefined : move({})
          const last = !group.hasMore && cache.peek(group.value, cache.pageAt(group.value, group.loaded - 1))?.items.at(-1)
          if (last && last.id !== issue.id) move({ sortOrder: (last.sortOrder ?? 0) + 1 })
          return
        }
        if (labelGrouping) {
          // A single-select group swaps the issue's label from that group; a multi-select group adds the label.
          const grouping = query.groupBy === 'labels' ? 'label' : 'labelGroup'
          const row = { labels: previewLabels(issue) } as unknown as MyIssuesRowData
          const update = groupMoveUpdate(row, grouping, `${grouping === 'label' ? 'label' : 'labelgroup'}-${group.value || 'none'}`, { data, labelGroupId: query.labelGroupId })
          if (update) move(update)
          return
        }
        const property = query.groupBy === 'status' ? 'stateId' : query.groupBy === 'priority' ? 'priority' : query.groupBy === 'assignee' ? 'assigneeId' : query.groupBy === 'project' ? 'projectId' : query.groupBy === 'cycle' ? 'cycleId' : undefined
        if (!property) return
        const input: IssueUpdateInput = { [property]: property === 'priority' ? Number(group.value) : group.value }
        // A status column of another team's workflow moves the issue to its own team's equivalent status.
        if (property === 'stateId') {
          const target = data.states.find(state => state.id === group.value)
          const next = target ? teamEquivalentState(data, issue.team.id, target) : undefined
          if (target && !next) return
          if (next) input.stateId = next.id
        }
        move(input)
      }
      const options = rowProps.propertyOptions ?? { status: [], priority: [], assignee: [], dueDate: [], labels: [], project: [] }
      return <BoardPickerProvider value={options}><div className={boardStyles.board} role="list" aria-label={translate('Issue board')} data-dragging={Boolean(dragging)}>
        {visibleBoardGroups.map((group, index) => {
          const groupData = descriptor(group)
          const titleId = `${id}-column-${index}`
          return <VisibleIssueColumn key={group.value} titleId={titleId} label={issueGroupLabel(groupData, translate)} generated={groupData.translatableLabel}>
          <IssueBoardGroupHeader titleId={titleId} group={groupData} estimateSum={boardPoints?.[group.value]} onCreateIssue={onCreateIssue} onHideGroup={onHideGroup} onSelectAll={rowProps.onSelectIssue ? () => void selectGroup(group) : undefined}/>
          <div className={boardStyles.cards} data-virtualized={group.count > 0 || undefined} style={{ display: 'flex', flexDirection: 'column' }} onDragOver={event => event.preventDefault()} onDrop={event => { event.preventDefault(); drop(group) }}>
            {group.count > 0 && <Virtuoso className={boardStyles.virtualCards} style={{ flex: '1 1 auto', minHeight: 120 }} totalCount={group.loaded + (group.hasMore ? 1 : 0)} defaultItemHeight={120} initialItemCount={group.loaded || group.hasMore ? 1 : 0} context={revision} increaseViewportBy={240} computeItemKey={index => itemKey(group.value, index)} itemContent={index => {
              const pageIndex = cache.pageAt(group.value, index), page = cache.get(group.value, pageIndex), issue = page?.items[index - cache.start(group.value, pageIndex)]
              if (!issue) return missingPage(group.value, pageIndex)
              const items = issuePageHierarchy(page!), row = rowFor(issue, items)
              const inputs = [issue, issue.parentId || issue.subIssueIds?.length ? items : undefined, ...dependencies]
              const open = (id: string) => openPageIssue(id, page!, group, visibleBoardGroups.filter(item => item.count > 0))
              return <div className={boardStyles.pagedCard}><StalePageProbe id={issue.id} mounted={mounted} stale={staleKeys.current.has(cache.key(group.value, pageIndex))} revision={revision} run={() => revalidate(group.value, pageIndex)}/><PagedCard menuId={JSON.stringify([group.value, issue.id])} menuMoves={menus} inputs={inputs} issue={row} properties={rowProps.displayProperties ?? new Set(['id','status','priority','assignee'])} propertyOptions={options} selected={Boolean(rowProps.selectedIds?.has(issue.id))} dragging={dragging?.issue.id === issue.id} dropBefore={false} onDragStart={() => setDragging({ issue, group: group.value })} onDragEnd={() => setDragging(undefined)} onDragOver={event => event.preventDefault()} onDrop={event => { event.preventDefault(); event.stopPropagation(); drop(group, issue) }} onOpen={() => open(issue.id)} onOpenSubIssue={child => open(child.id)} onPropertyChange={(property, value) => rowProps.onPropertyChange?.(row, property, value)} onSelect={(selected, range) => rowProps.onSelectIssue?.(issue.id, selected, range)}/></div>
            }}/>}
            <button className={boardStyles.addIssue} data-board-add-issue type="button" onClick={() => onCreateIssue?.(groupData)}><span className={boardStyles.desktopIcon}><Plus size={14}/></span><span className={boardStyles.phoneIcon}><BoardPlusIcon size={16}/></span>{translate('Add new issue')}</button>
          </div>
        </VisibleIssueColumn>
        })}
        <HiddenBoardColumns groups={boardGroups.filter(isHidden).map(descriptor)} onShowGroup={id => { setRevealed(current => ({ setting: showEmptyGroups, ids: [...current.ids, id] })); onShowGroup?.(id) }}/>
      </div></BoardPickerProvider>
    }
    const renderRow = (index: number, groupIndex: number) => {
        const group = listGroups[groupIndex], localIndex = index + groupIndex - offsets[groupIndex]
        const pageIndex = cache.pageAt(group.value, localIndex), page = cache.get(group.value, pageIndex)
        const issue = page?.items[localIndex - cache.start(group.value, pageIndex)]
        if (!issue) return missingPage(group.value, pageIndex)
        const row = rowFor(issue, issuePageHierarchy(page!))
        return <PagedRow menuId={JSON.stringify([group.value, issue.id])} menuMoves={cache.repeated(group.value, pageIndex, issue.id) ? undefined : menus} id={issue.id} mounted={mounted} stale={staleKeys.current.has(cache.key(group.value, pageIndex))}
          revision={revision} run={() => revalidate(group.value, pageIndex)} issue={row} milestoneOverdue={overdue(row.rawMilestoneDate)}
          active={rowProps.activeIssueId === issue.id} selected={rowProps.selectedIds?.has(issue.id)} displayProperties={rowProps.displayProperties}
          nestedLines={nested ? nestedPageLines(page!.items).get(issue.id) : undefined} propertyOptions={rowProps.propertyOptions}
          mutationError={rowProps.mutationErrors?.get(issue.id)} onOpen={target => openPageIssue(target.id, page!, group, listGroups.filter(item => item.count > 0 && !collapsed(item)))}
          onPropertyChange={rowProps.onPropertyChange} onSelect={rowProps.onSelectIssue} onContextAction={rowProps.onContextAction} onRetryMutation={rowProps.onRetryMutation}/>
    }
    const rangeChanged = menus.size && !menuRangeReady ? () => setMenuRangeReady(true) : undefined
    const listProps = { rangeChanged, id: listId, className: styles.virtualList, role: 'list', 'aria-label': translate('Issues'), style: listStyle, context: revision, defaultItemHeight: 44, increaseViewportBy: { top: 176, bottom: 264 } }
    return <>{identifierColumn.probe}{error && <MyIssuesListError message={error} onRetry={retryLoad}/>}{flatList
      ? <Virtuoso {...listProps} totalCount={counts[0]} computeItemKey={index => itemKey(listGroups[0].value, index)} itemContent={index => renderRow(index, 0)}/>
      : <GroupedVirtuoso {...listProps} groupCounts={counts} computeItemKey={index => {
          const group = offsetIndex(offsets, index)
          return itemKey(listGroups[group].value, index - offsets[group] - 1)
        }}
        groupContent={index => {
          const group = listGroups[index]
          const isCollapsed = collapsed(group)
          return <div className={styles.group} data-collapsed={isCollapsed || undefined}>
            <MyIssuesGroupHeader group={descriptor(group)} estimateSum={boardPoints?.[group.value]} collapsed={isCollapsed} createIssueLabel="Create new issue" onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} onCollapseAll={onGroupCollapsedChange ? () => listGroups.forEach(item => onGroupCollapsedChange(groupId(item), true)) : undefined} onSelectAll={rowProps.onSelectIssue ? () => void selectGroup(group) : undefined} onHideGroup={onHideGroup ? () => onHideGroup(groupId(group)) : undefined}/>
          </div>
        }}
        itemContent={renderRow}/>}</>
  }
  return <LastContent key={authority + (hideGroupHeaders ? 'flat' : 'grouped')} content={loading ? null : renderList()} loading={loading} epoch={lastContentEpoch}/>
}

function PagedCard({ inputs, menuId, menuMoves, ...props }: React.ComponentProps<typeof IssueBoardCard> & {
  inputs: unknown[]
  menuId: string
  menuMoves: RowMenuMoves
}) {
  const latest = useLatestRef(props)
  const menu = useMemo(() => ({ id: menuId, moves: menuMoves }), [menuId, menuMoves])
  // The record and hierarchy cover edits. Directory changes only affect the fields shown on the card.
  const { issue, properties } = props
  const project = properties.has('project') && issue.project
  const card = useDepsSnapshot([...inputs, props.selected, props.dragging, props.dropBefore, ...properties, ...(issue.subIssues?.map(child => child.state) ?? []),
    ...(properties.has('labels') ? issue.labels ?? [] : []), properties.has('status') && issue.state, properties.has('cycle') && issue.cycleName,
    project && project.name, project && project.icon, project && project.color, properties.has('timeInStatus') && issue.timeInStatusMinutes != null && formatTimeInStatus(issue.timeInStatusMinutes),
    ...(properties.has('assignee') ? [issue.assignee?.name, issue.assignee?.avatarUrl, issue.delegate?.name, issue.delegate?.avatarUrl] : [])], () =>
    <IssueBoardCard {...props} onOpen={() => latest.current.onOpen()} onOpenSubIssue={child => latest.current.onOpenSubIssue(child)}
      onDragStart={() => latest.current.onDragStart()} onDrop={event => latest.current.onDrop(event)} onSelect={(selected, range) => latest.current.onSelect(selected, range)} onPropertyChange={(key, value) => latest.current.onPropertyChange(key, value)}/>)
  return <RowMenuContext value={menu}>{card}</RowMenuContext>
}

/** Keeps the previous list during a reload until the result or authority changes. */
function LastContent({ content, loading, epoch }: { content: ReactNode; loading: boolean; epoch: number }) {
  const [remembered, setRemembered] = useState<{ node: ReactNode; epoch: number }>({ node: loading ? null : content, epoch })
  let node = remembered.epoch === epoch ? remembered.node : null
  if (!loading && node !== content) node = content
  if (remembered.node !== node || remembered.epoch !== epoch) setRemembered({ node, epoch })
  const focus = useRef<{ target: Element; frame: HTMLElement } | null>(null)
  // Virtual rows and their portalled menus can detach after the parent layout effect.
  useLayoutEffect(() => queueMicrotask(() => {
    const last = focus.current
    if (last && !last.target.isConnected && document.activeElement === document.body) last.frame.focus({ preventScroll: true })
  }))
  // A blank first page needs immediate feedback.
  return <LoadingContainer tabIndex={-1} style={{ outline: 'none' }} data-row-focus-fallback onBlurCapture={() => { focus.current = null }} onFocusCapture={({ target, currentTarget }) => { focus.current = { target, frame: currentTarget } }}
    loading={loading} label="Loading issues" caretDelay={node === null ? 0 : undefined}>{node}</LoadingContainer>
}

function VisibleIssueColumn({ label, titleId, generated, children }: { label: string; titleId: string; generated?: boolean; children: ReactNode }) {
  const ref = useRef<HTMLElement>(null)
  const [visible, setVisible] = useState(typeof IntersectionObserver === 'undefined')
  useLayoutEffect(() => {
    const column = ref.current
    if (!column?.parentElement || typeof IntersectionObserver === 'undefined') return
    // Start the first card or page placeholder at the board's actual scroll position before observation.
    const board = column.parentElement.getBoundingClientRect()
    const rect = column.getBoundingClientRect()
    if (Math.max(rect.left, board.left, 0) < Math.min(rect.right, board.right, window.innerWidth)
      && Math.max(rect.top, board.top, 0) < Math.min(rect.bottom, board.bottom, window.innerHeight)) setVisible(true)
    const observer = new IntersectionObserver(entries => setVisible(entries.some(entry => entry.isIntersecting)), { rootMargin: '0px 348px' })
    observer.observe(column)
    return () => observer.disconnect()
  }, [])
  return <section ref={ref} className={boardStyles.column} role="listitem" aria-label={generated ? label : undefined} aria-labelledby={titleId} data-board-column style={{ height: '100%', minHeight: 0, display: 'flex', flexDirection: 'column' }}>{visible ? children : <header className={boardStyles.columnHeader}><strong id={titleId} data-i18n-ignore>{label}</strong></header>}</section>
}

function issueQueryChanged(before: Issue, after: Issue, query: IssueQueryInput, mode: 'rows' | 'points' | 'filter' = 'rows') {
  const points = mode === 'points'
  const fields = new Set(mode === 'filter' ? [] : [query.groupBy ?? 'status', ...(points ? ['estimate', 'status', 'project', 'cycle', 'labels', 'projectMilestoneId'] : [query.sort ?? 'sortOrder'])])
  if (points && (query.releaseId || JSON.stringify(before.permissions) !== JSON.stringify(after.permissions))) return true
  // Nested lists place a sub-issue by its parent.
  if (mode !== 'filter' && query.nested) fields.add('parent')
  const visit = (node: unknown) => {
    if (!node || typeof node !== 'object') return
    const filter = node as Record<string, unknown>
    if (typeof filter.field === 'string') fields.add(({ assigneeId: 'assignee', creatorId: 'creator', projectId: 'project', labelId: 'labels', cycleId: 'cycle', subscribers: 'subscriberIds', stateId: 'status' } as Record<string, string>)[filter.field] ?? filter.field)
    for (const key of ['and','or']) { const children = filter[key]; if (Array.isArray(children)) children.forEach(visit) }
    visit(filter.not)
  }
  visit(query.filter)
  // Focus cases: a change of what decides an issue's bucket moves it to another group.
  if (query.groupBy === 'cases') { fields.delete('cases'); for (const item of query.groupCases ?? []) visit(item.filter) }
  // Server-only predicates cannot be compared on the cached row.
  if (points && fields.has('subscriberIds')) return true
  if (points && [...fields].some(field => !['status', 'statusType', 'team', 'project', 'cycle', 'labels', 'label', 'labelGroup', 'assignee', 'creator', 'parent', 'estimate', 'none', 'milestone', 'projectMilestoneId'].includes(field) && !(field in before || field in after))) return true
  if (mode !== 'filter' && (before.archivedAt !== after.archivedAt || before.team.id !== after.team.id)) return true
  if (query.projectId && before.project?.id !== after.project?.id || query.stateId && before.state.id !== after.state.id) return true
  const value = (issue: Issue, field: string | undefined) => field === 'status' ? issue.state.id : field === 'statusType' ? issue.state.type : field === 'team' ? issue.team.id : field === 'delegateId' ? issue.delegate?.id : field?.startsWith('relation:') ? (issue.relations ?? []).filter(relation => relation.type === field.slice(9)).length : field === 'project' ? issue.project?.id : field === 'assignee' ? issue.assignee?.id : field === 'creator' ? issue.creator.id : field === 'cycle' ? issue.cycleId : field === 'label' || field === 'labels' || field === 'labelGroup' ? (issue.labels ?? []).map(label => label.id).sort().join(',') : field === 'parent' ? issue.parentId : field ? issue[field as keyof Issue] : undefined
  return [...fields].some(field => value(before, field) !== value(after, field)) || Boolean(query.q && (before.title !== after.title || before.description !== after.description))
}

type PageProbe = { id: string; mounted: Set<{ id: string }>; stale: boolean; revision: number; run: () => void }

function StalePageProbe(props: PageProbe) {
  useStalePage(props)
  return null
}

function PagedRow({ id, mounted, stale, revision, run, ...props }: PageProbe & React.ComponentProps<typeof MyIssuesRow>) {
  useStalePage({ id, mounted, stale, revision, run })
  const onOpen = useOptionalAction(props.onOpen), onSelect = useOptionalAction(props.onSelect)
  const onPropertyChange = useOptionalAction(props.onPropertyChange), onContextAction = useOptionalAction(props.onContextAction)
  const onRetryMutation = useOptionalAction(props.onRetryMutation)
  const { issue, active, selected, milestoneOverdue, displayProperties, nestedLines, propertyOptions, mutationError, menuId, menuMoves } = props
  return useMemo(() => <MyIssuesRow {...{ issue, active, selected, milestoneOverdue, displayProperties, nestedLines,
    propertyOptions, mutationError, menuId, menuMoves, onOpen, onSelect, onPropertyChange, onContextAction, onRetryMutation }}/>,
  [issue, active, selected, milestoneOverdue, displayProperties, nestedLines, propertyOptions, mutationError, menuId, menuMoves,
    onOpen, onSelect, onPropertyChange, onContextAction, onRetryMutation])
}

/** Starts a stale page's re-fetch once one of its rows is rendered, and again whenever a refresh lands (`revision`). */
function useStalePage({ id, mounted, stale, revision, run }: PageProbe) {
  useInsertionEffect(() => {
    const row = { id }
    mounted.add(row)
    return () => { mounted.delete(row) }
  }, [id, mounted])
  const runRef = useRef(run)
  useInsertionEffect(() => { runRef.current = run })
  useEffect(() => { if (stale) runRef.current() }, [stale, revision])
}

/** A not-yet-fetched page: fetches it and shows the list-footer caret meanwhile. */
function IssuePagePlaceholder({ load }: { load: () => void }) {
  const loadRef = useRef(load)
  useInsertionEffect(() => { loadRef.current = load })
  useEffect(() => { loadRef.current() }, [load])
  return <LoadingListFooter label="Loading issues"/>
}
