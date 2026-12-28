import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { mixedIssueEdits } from '@/lib/realtime-event-queue'
import { removedIssueIds } from '@/store/apply-realtime-patch'
import { liveReads } from '@/lib/live-reads'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { fetchInboxNotifications, listIssueRecords } from '@/lib/api'
import { INBOX_ACTIVITY_EVENT, INBOX_STATE_EVENT, accessReadWindow, inboxAccessChanged, inboxSummaryBaseline, inboxUnread, type InboxStateActivity } from '@/lib/inbox-unread'
import type { Issue, Notification, RealtimeEvent } from '@/types/flow'

/** Notifications per page (the server caps a page at 500). */
export const INBOX_PAGE_SIZE = 50
const PAGE_ALLOWANCE = 5
const MAX_RELOAD = 500
const ISSUE_BATCH = 100
const EMPTY_NOTIFICATIONS: Notification[] = []

export type InboxFill = { scope: string; pages: number; failed?: boolean }
type PageState = { scope: string; run?: number; pages?: number; items: Notification[]; cursor?: string; hasMore: boolean; loading: boolean; loadingMore: boolean; error: false | 'refresh' | 'more'; settled: boolean }

function upsertAll(current: Notification[], incoming: Notification[]) {
  if (!incoming.length) return current
  const index = new Map(current.map((item, position) => [item.id, position]))
  const next = [...current]
  const added: Notification[] = []
  for (const item of incoming) {
    const position = index.get(item.id)
    if (position === undefined) added.push(item)
    else next[position] = item
  }
  return added.length ? [...added, ...next] : next
}

function query(limit: number, cursor?: string) {
  const params = new URLSearchParams({ limit: String(limit) })
  if (cursor) params.set('cursor', cursor)
  return `?${params}`
}

/**
 * Paged workspaces: the bootstrap ships no notifications, so the inbox reads
 * GET /api/notifications page by page, merges realtime notification patches
 * (`live`, the app's data.notifications) and action responses, re-reads the
 * first page on realtime activity, and loads the summaries of issues the
 * loaded notifications point at that the app does not hold.
 */
export function usePagedInbox({ enabled, workspaceKey, viewerId = '', live, loadedIssues, selectedId, activeId }: { enabled: boolean; workspaceKey: string; viewerId?: string; live: Notification[]; loadedIssues: Issue[]; selectedId?: string | null; activeId?: string | null }) {
  const scopeKey = `${workspaceKey}\0${viewerId}`
  const scopeRef = useLatestRef(scopeKey)
  const [page, setPage] = useState<PageState>(() => ({ scope: scopeKey, items: EMPTY_NOTIFICATIONS, hasMore: false, loading: enabled, loadingMore: false, error: false, settled: false }))
  const activePage = useMemo<PageState>(
    () => page.scope === scopeKey ? page : { scope: scopeKey, items: EMPTY_NOTIFICATIONS, cursor: undefined, hasMore: false, loading: enabled, loadingMore: false, error: false, settled: false },
    [enabled, page, scopeKey],
  )
  const pageRef = useLatestRef(activePage)
  const active = useLatestRef(activeId)
  const [link] = useState({ scope: scopeKey, id: selectedId })
  const generation = useRef(0)
  // Keep newer page-one replies separate from the rows a reload can remove.
  const duringReload = useRef<Set<string> | undefined>(undefined)
  const firstPageChanges = useRef<Set<string> | null>(null)
  const visibility = useRef<AbortController | null>(null)
  const morePending = useRef(false)

  const applyCount = useCallback((unreadCount: number | undefined) => {
    if (typeof unreadCount === 'number') inboxUnread.set(unreadCount, workspaceKey)
  }, [workspaceKey])

  const reload = useCallback(async () => {
    firstPageChanges.current = null
    const newer = duringReload.current = new Set<string>()
    visibility.current?.abort()
    visibility.current = new AbortController()
    const run = ++generation.current
    const targetScope = scopeKey
    setPage(current => current.scope === targetScope
      ? { ...current, loading: true, error: false }
      : { scope: targetScope, items: [], hasMore: false, loading: true, loadingMore: false, error: false, settled: false })
    try {
      const requested = Math.max(INBOX_PAGE_SIZE, pageRef.current.scope === targetScope ? pageRef.current.items.length : 0)
      const recipientOverlay = inboxUnread.overlayEnabled(workspaceKey)
      const target = recipientOverlay ? requested : Math.min(MAX_RELOAD, requested)
      const items: Notification[] = []
      let cursor: string | undefined
      let hasMore = false
      let pages = 0, empty = 0
      do {
        if (cursor && document.visibilityState === 'hidden') await waitForVisibility(visibility.current.signal)
        if (run !== generation.current) return
        const result = await fetchInboxNotifications(query(Math.min(MAX_RELOAD, target - items.length), cursor))
        if (run !== generation.current || scopeRef.current !== targetScope) return
        pages++
        if (!newer.size) applyCount(result.unreadCount)
        items.push(...(result.notifications ?? []))
        hasMore = Boolean(result.hasMore ?? result.nextCursor)
        if (!result.nextCursor || cursor === result.nextCursor) hasMore = false
        cursor = result.nextCursor
        if (!result.notifications?.length && ++empty === PAGE_ALLOWANCE) break
      } while (hasMore && cursor && (recipientOverlay ? items.length < target : !items.length))
      if (run !== generation.current || scopeRef.current !== targetScope) return
      const id = link.scope === targetScope && hasMore ? link.id : undefined
      if (id && active.current === id && !items.some(item => item.id === id)) {
        const params = new URLSearchParams({ id, limit: '1' })
        const row = await fetchInboxNotifications(`?${params}`, undefined, workspaceKey)
          .then(result => result.notifications[0]).catch(() => undefined)
        if (run !== generation.current || scopeRef.current !== targetScope) return
        if (active.current === id && row?.id === id && !row.deletedAt && !row.archivedAt &&
            !(row.snoozedUntil && Date.parse(row.snoozedUntil) > Date.now())) items.push(row)
      }
      setPage(current => ({ scope: targetScope, run, pages: Math.max(current.pages ?? 0, pages), cursor, hasMore,
        items: newer.size ? upsertAll(items, current.items.filter(item => newer.has(item.id))) : items,
        loading: false, loadingMore: false, error: false, settled: true }))
    } catch {
      if (run === generation.current && scopeRef.current === targetScope) {
        morePending.current = false
        setPage(current => ({ ...current, run, loading: false, loadingMore: false, error: 'refresh', settled: true }))
      }
    } finally {
      if (run === generation.current) duringReload.current = undefined
    }
  }, [active, applyCount, link, pageRef, scopeKey, scopeRef, workspaceKey])

  const cancel = useCallback(() => { generation.current++; visibility.current?.abort() }, [])
  useEffect(() => {
    seenLive.current.clear()
    requested.current.clear()
    if (!enabled) return
    // reload() flips the loading state up front; start it from a microtask so the effect itself never sets state.
    const refresh = () => { void reload() }
    let closed = false
    queueMicrotask(() => { if (!closed) refresh() })
    window.addEventListener('online', refresh)
    return () => {
      closed = true
      window.removeEventListener('online', refresh)
      morePending.current = false
      cancel()
    }
  }, [cancel, enabled, reload, scopeKey])

  const loadMore = useCallback(async (automatic = false) => {
    const { cursor: start, loadingMore, loading, run } = pageRef.current
    if (!start || loadingMore || morePending.current) return
    // Keep the request pending until its page lands or a refresh supplies a new cursor.
    morePending.current = true
    // A refresh can start before its loading state renders. Wait for its cursor to commit.
    if (loading || run !== generation.current) return
    const targetScope = scopeKey
    setPage(current => current.scope === targetScope ? { ...current, loadingMore: true } : current)
    let pages = 0, cursor: string | undefined = start
    try {
      let result: Awaited<ReturnType<typeof fetchInboxNotifications>>
      do {
        if (document.visibilityState === 'hidden' && visibility.current) await waitForVisibility(visibility.current.signal)
        if (run !== generation.current) return
        const read: string = cursor
        result = await fetchInboxNotifications(query(INBOX_PAGE_SIZE, read))
        if (run !== generation.current || scopeRef.current !== targetScope) return
        pages++
        cursor = result.nextCursor === read || result.hasMore === false ? undefined : result.nextCursor
      } while (!result.notifications?.length && cursor && !automatic && pages < PAGE_ALLOWANCE)
      setPage(current => current.scope === targetScope
        ? { ...current, items: [...current.items, ...(result.notifications ?? []).filter(item => !current.items.some(existing => existing.id === item.id))], pages: (current.pages ?? 0) + pages, cursor, hasMore: Boolean(cursor), error: false, loadingMore: false }
        : current)
    } catch {
      if (run === generation.current && scopeRef.current === targetScope) {
        setPage(current => current.scope === targetScope ? { ...current, cursor, pages: (current.pages ?? 0) + pages, error: 'more', loadingMore: false } : current)
      }
    } finally {
      if (run === generation.current && scopeRef.current === targetScope) morePending.current = false
    }
  }, [pageRef, scopeKey, scopeRef])

  // Scroll and endReached may fire only once while the list stays at the end.
  useEffect(() => {
    if (!enabled || activePage.loading || activePage.loadingMore || activePage.error || !morePending.current) return
    queueMicrotask(() => {
      if (!morePending.current || activePage.run !== generation.current) return
      morePending.current = false
      if (activePage.hasMore) void loadMore()
    })
  }, [activePage, enabled, loadMore])

  /** Re-reads the first page and merges it in (new rows on top, older pages kept). */
  const refreshFirstPage = useCallback(async (signal?: AbortSignal) => {
    const run = generation.current
    const changed = firstPageChanges.current = new Set<string>()
    try {
      const result = await fetchInboxNotifications(query(INBOX_PAGE_SIZE))
      if (signal?.aborted || changed !== firstPageChanges.current || run !== generation.current || scopeRef.current !== scopeKey) return
      if (!changed.size) applyCount(result.unreadCount)
      const incoming = (result.notifications ?? []).filter(item => !changed.has(item.id))
      for (const item of incoming) duringReload.current?.add(item.id)
      setPage(current => current.scope === scopeKey ? { ...current, items: upsertAll(current.items, incoming) } : current)
    } catch { /* the next event retries */ }
    finally { if (changed === firstPageChanges.current) firstPageChanges.current = null }
  }, [applyCount, scopeKey, scopeRef])

  const upsert = useCallback((notification: Notification | undefined) => {
    if (!notification || typeof notification !== 'object' || !('id' in notification)) return
    firstPageChanges.current?.add(notification.id)
    const targetScope = scopeKey
    setPage(current => current.scope === targetScope ? { ...current, items: upsertAll(current.items, [notification]) } : current)
  }, [scopeKey])

  /** Applies the answer to an action on a row that is still listed. */
  const replace = useCallback((notification: Notification | undefined) => {
    if (!notification || typeof notification !== 'object' || !('id' in notification)) return
    firstPageChanges.current?.add(notification.id)
    setPage(current => current.scope === scopeKey ? { ...current, items: current.items.map(item => item.id === notification.id ? notification : item) } : current)
  }, [scopeKey])

  const [missing, setMissing] = useState<{ scope: string; id: string }>()
  const selectedLoaded = Boolean(selectedId && activePage.items.some(item => item.id === selectedId))
  useEffect(() => {
    if (!enabled || !selectedId || selectedLoaded || !activePage.settled) return
    const abort = new AbortController()
    const params = new URLSearchParams({ id: selectedId, includeSnoozed: 'true', limit: '1' })
    const read = () => {
      const run = generation.current
      void fetchInboxNotifications(`?${params}`, abort.signal, workspaceKey).then(page => {
        if (abort.signal.aborted) return
        // A reload that started meanwhile may have taken the row away.
        if (run !== generation.current) read()
        else if (page.notifications[0]?.id === selectedId) upsert(page.notifications[0])
        else setMissing({ scope: scopeKey, id: selectedId })
      }).catch(() => { /* Keep the link for reload until navigation or a confirmed absence. */ })
    }
    read()
    return () => abort.abort()
  }, [activePage.settled, enabled, scopeKey, selectedLoaded, selectedId, upsert, workspaceKey])

  // Realtime notification patches land in the app's data.notifications.
  const seenLive = useRef(new Map<string, Notification>())
  useEffect(() => {
    if (!enabled) return
    const changed = live.filter(item => seenLive.current.get(item.id) !== item)
    for (const item of changed) {
      firstPageChanges.current?.add(item.id)
      seenLive.current.set(item.id, item)
    }
    if (changed.length) setPage(current => current.scope === scopeKey ? { ...current, items: upsertAll(current.items, changed) } : current)
  }, [enabled, live, scopeKey])

  // Other realtime activity: access changes and batch updates re-read what is loaded, so rows can go;
  // anything else re-reads the first page.
  useEffect(() => {
    if (!enabled) return
    let timer: ReturnType<typeof setTimeout> | undefined
    let full = false
    const access = accessReadWindow()
    const activity = liveReads(refreshFirstPage)
    let direct = false
    const schedule = () => {
      if (direct || full) activity.cancel()
      if (timer) return
      timer = setTimeout(() => {
        timer = undefined
        if (full) void reload()
        else if (direct) void refreshFirstPage()
        else activity.refresh(true)
        direct = full = false
      }, 500)
    }
    const onActivity = (event: Event) => {
      if (inboxUnread.overlayEnabled(workspaceKey)) return
      const detail = (event as CustomEvent<RealtimeEvent>).detail
      const entity = detail?.payload?.entity as Notification | undefined
      const removed = detail?.type ? removedIssueIds(detail) : []
      const edited = detail?.payload?.issue?.id ?? (detail?.type?.startsWith('issue.') ? detail.aggregateId : undefined)
      for (const id of [edited, ...removed, ...(detail?.payload?.issueIds ?? [])]) {
        if (id && requested.current.get(id) !== 'answered') requested.current.delete(id)
      }
      if (detail?.type?.startsWith('notification.') && entity && 'recipientId' in entity) { upsert(entity); return }
      if (detail?.type && inboxAccessChanged(detail, viewerId)) {
        access.changed(() => {
          activity.cancel()
          // Only carry pending reads begun after this same reconnect was announced.
          const baseline = inboxSummaryBaseline(workspaceKey)
          if (detail.type === 'resync' && detail.id && detail.id === baseline?.eventId) {
            for (const batch of requested.current.values()) {
              if (batch !== 'answered' && batch.pending && batch.baseline === baseline && batch.run === generation.current) batch.run++
            }
          }
          void reload()
        })
        return
      }
      if (detail?.type?.startsWith('notifications.')
        || removed.length && (firstPageChanges.current || pageRef.current.loading || pageRef.current.loadingMore || pageRef.current.items.some(item => item.issueId && removed.includes(item.issueId)))) full = true
      direct ||= detail?.actorId === viewerId || mixedIssueEdits.has(detail) || removed.length > 0 || Boolean(detail?.type?.startsWith('notification.'))
      schedule()
    }
    const onState = (event: Event) => {
      const detail = (event as CustomEvent<InboxStateActivity>).detail
      if (detail?.workspaceKey !== workspaceKey || !inboxUnread.overlayEnabled(workspaceKey, detail.viewerId)) return
      const { state } = detail
      if (!state.invalidated && !state.changedIds?.length) return
      // A changed row can be on an older loaded page. Re-read that window;
      // fetching just page one would leave mark/read/archive state stale.
      full = full || state.invalidated || Boolean(state.changedIds?.some(id => pageRef.current.items.some(item => item.id === id)))
      direct = true
      schedule()
    }
    window.addEventListener(INBOX_ACTIVITY_EVENT, onActivity)
    window.addEventListener(INBOX_STATE_EVENT, onState)
    return () => {
      if (timer) clearTimeout(timer)
      activity.cancel()
      access.cancel()
      window.removeEventListener(INBOX_ACTIVITY_EVENT, onActivity)
      window.removeEventListener(INBOX_STATE_EVENT, onState)
    }
  }, [enabled, pageRef, refreshFirstPage, reload, upsert, viewerId, workspaceKey])

  // Issue summaries for notifications whose issue the app has not loaded.
  const [fetchedIssues, setFetchedIssues] = useState<{ scope: string; items: Map<string, Issue> }>(() => ({ scope: scopeKey, items: new Map() }))
  // Only returned issues count across reloads. An omitted id waits until the next generation.
  const requested = useRef(new Map<string, { run: number; done: Promise<void>; pending: boolean; baseline: ReturnType<typeof inboxSummaryBaseline> } | 'answered'>())
  const loadedIds = useMemo(() => new Set(loadedIssues.map(issue => issue.id)), [loadedIssues])
  useEffect(() => {
    if (!enabled) return
    const targetScope = scopeKey
    const run = generation.current
    const missing = [...new Set(activePage.items.map(item => item.issueId))].filter((id): id is string => {
      if (!id || loadedIds.has(id)) return false
      const request = requested.current.get(id)
      return request !== 'answered' && request?.run !== run
    })
    if (!missing.length) return
    for (let start = 0; start < missing.length; start += ISSUE_BATCH) {
      const ids = missing.slice(start, start + ISSUE_BATCH)
      const baseline = inboxSummaryBaseline(workspaceKey)
      const done: Promise<void> = listIssueRecords({ filter: { field: 'id', operator: 'in', values: ids }, archived: 'all', limit: ids.length }, undefined, workspaceKey)
        .then(result => {
          if (batch.run !== generation.current || scopeRef.current !== targetScope || baseline !== inboxSummaryBaseline(workspaceKey)) return
          const items = (result.items ?? []).filter(issue => requested.current.get(issue.id) === batch)
          if (!items.length) return
          for (const issue of items) requested.current.set(issue.id, 'answered')
          setFetchedIssues(current => {
            const next = current.scope === targetScope ? new Map(current.items) : new Map<string, Issue>()
            for (const issue of items) next.set(issue.id, issue)
            return { scope: targetScope, items: next }
          })
        })
        .catch(() => {
          for (const id of ids) if (requested.current.get(id) === batch) requested.current.delete(id)
        }).finally(() => { batch.pending = false })
      const batch = { run, done, pending: true, baseline }
      ids.forEach(id => requested.current.set(id, batch))
    }
  }, [activePage.items, enabled, loadedIds, scopeKey, scopeRef, workspaceKey])
  const issues = useMemo(() => {
    if (!enabled || fetchedIssues.scope !== scopeKey || !fetchedIssues.items.size) return loadedIssues
    return [...loadedIssues, ...[...fetchedIssues.items.values()].filter(issue => !loadedIds.has(issue.id))]
  }, [enabled, fetchedIssues, loadedIds, loadedIssues, scopeKey])

  const waitForSummary = useCallback((id: string, finish: () => void) => {
    const batch = requested.current.get(id)
    if (!batch || batch === 'answered') return queueMicrotask(finish)
    void batch.done.then(() => { if (batch.run === generation.current) finish() })
  }, [])
  return {
    notifications: activePage.items, waitForSummary,
    pages: activePage.pages ?? 0,
    issues,
    loading: activePage.loading,
    settled: activePage.settled,
    selecting: Boolean(selectedId && !selectedLoaded && !(missing?.scope === scopeKey && missing.id === selectedId)),
    loadingMore: activePage.loadingMore,
    hasMore: activePage.hasMore,
    error: Boolean(activePage.error),
    refreshFailed: activePage.error === 'refresh',
    reload,
    loadMore,
    replace,
  }
}

export function useInboxContinuation(list: React.RefObject<HTMLElement | null>, fill: InboxFill | undefined, count: number, load?: (automatic: boolean) => void) {
  const { scope, pages = 0, failed } = fill ?? {}
  const [start, setStart] = useState({ scope, page: count ? pages : 0 })
  if (scope !== start.scope) setStart({ scope, page: pages })
  const action = failed ? 'Retry' : pages - start.page >= PAGE_ALLOWANCE ? 'Load more' : undefined
  useEffect(() => {
    const element = list.current
    if (!load || !element || !scope || action) return
    const check = () => {
      if (document.visibilityState !== 'hidden' && (!count || element.clientHeight && element.scrollHeight <= element.clientHeight)) load(true)
    }
    check()
    const abort = new AbortController()
    window.addEventListener('resize', check, { signal: abort.signal })
    document.addEventListener('visibilitychange', check, { signal: abort.signal })
    return () => abort.abort()
  }, [action, count, list, load, pages, scope])
  return load && action
}
