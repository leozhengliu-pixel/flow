import { sameJsonValue } from '@/lib/same-json-value'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, fetchPulseFeed, markPulseSeen } from '@/lib/api'
import type { InitiativeUpdate, ProjectUpdate, PulseFeedView, PulseItem } from '@/types/flow'
import { FeedStableLastSeen } from './feed-stable-last-seen'
import { nextPulseSeen, pulseFilterParam, pulseLastSeenItemId, type PulseViewConfig } from './pulse-model'
import { pulseUnread } from './pulse-unread'

/** The reference app shows the first 100 feed items. */
export const PULSE_FEED_MAX_ITEMS = 100
export const PULSE_FEED_PAGE_SIZE = 30
const windowSize = (count: number) => Math.min(PULSE_FEED_MAX_ITEMS, Math.max(1, Math.ceil(count / PULSE_FEED_PAGE_SIZE)) * PULSE_FEED_PAGE_SIZE)

export type PulseFeedQueryState = {
  view: Exclude<PulseFeedView, 'created'>
  viewId?: string
  config: PulseViewConfig
}

let lastPostedSeen = 0

/** POST /api/pulse/seen, never moving the cursor backwards (the server enforces it too). */
export function recordPulseSeen(at: number = Date.now(), options?: { keepalive?: boolean; force?: boolean }) {
  const next = nextPulseSeen(lastPostedSeen, at)
  if (!next) return false
  // While reading, one write per 15s is plenty; leaving the page always writes.
  if (!options?.force && lastPostedSeen && next - lastPostedSeen < 15_000) return false
  lastPostedSeen = next
  const iso = new Date(next).toISOString()
  pulseUnread.markSeen(iso)
  void markPulseSeen(iso, { keepalive: options?.keepalive }).catch(() => undefined)
  return true
}

/** Test hook. */
export function resetPulseSeenForTests() { lastPostedSeen = 0 }

function recentOrder(a: PulseItem, b: PulseItem) {
  const time = (item: PulseItem) => item.createdAt ?? item.update.createdAt
  const fraction = (item: PulseItem) => Number((time(item).match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0'))
  return Date.parse(time(b)) - Date.parse(time(a)) || fraction(b) - fraction(a) || (a.id < b.id ? 1 : a.id > b.id ? -1 : 0)
}

export function usePulseFeed(query: PulseFeedQueryState, options: { enabled?: boolean; workspaceKey: string }) {
  const [items, setItems] = useState<(PulseItem & { unsubscribedHere?: boolean })[]>([])
  const [nextCursor, setNextCursor] = useState<string>()
  const [loading, setLoading] = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState<string>()
  const [unreadCount, setUnreadCount] = useState(0)
  const [pending, setPending] = useState<PulseItem[]>([])
  const [waiting, setWaiting] = useState(false)
  const [held, setHeld] = useState(() => new Map<string, boolean>())
  const active = useLatestRef(held)
  const [drafts, setDrafts] = useState({ held, cards: items }), gap = useRef<boolean | 'loading'>(false)
  if (held !== drafts.held) setDrafts({ held, cards: [...new Map([...drafts.cards, ...items].filter(item => held.has(item.id)).map(item => [item.id, item])).values()] })
  const [, bump] = useState(0)
  const itemsRef = useLatestRef(items)
  const cursorRef = useLatestRef(nextCursor)
  const generation = useRef(0)
  const probes = useRef(0), applied = useRef(0)
  const [stopped, setStopped] = useState(0)
  const failures = useRef(0)
  const abortRef = useRef<AbortController | undefined>(undefined)
  const filter = useMemo(() => pulseFilterParam(query.config), [query.config])
  const filterKey = JSON.stringify(filter ?? null)
  const enabled = options.enabled !== false
  const request = useCallback((cursor?: string, signal?: AbortSignal, limit = PULSE_FEED_PAGE_SIZE) => fetchPulseFeed({
    view: query.view,
    viewId: query.viewId,
    filter,
    cursor,
    limit,
  }, signal), [filter, query.view, query.viewId])

  const loaded = useRef(request)

  useEffect(() => FeedStableLastSeen.subscribe(() => bump(value => value + 1)), [])

  const load = useCallback(async (full = false) => {
    const run = ++generation.current
    abortRef.current?.abort()
    const controller = new AbortController()
    abortRef.current = controller
    setLoading(true)
    setLoadingMore(false)
    setError(undefined)
    setStopped(0)
    if (full) gap.current = 'loading'; else { gap.current = false; setPending([]) }
    try {
      const page = await request(undefined, controller.signal, full ? PULSE_FEED_MAX_ITEMS : PULSE_FEED_PAGE_SIZE)
      if (run !== generation.current) return
      // The stable cursor survives tab switches; the first response of a visit publishes it.
      if (FeedStableLastSeen.published == null) FeedStableLastSeen.publish(page.lastSeenAt ? new Date(page.lastSeenAt).getTime() : 0)
      loaded.current = request
      if (full) { gap.current = false; setPending([]); FeedStableLastSeen.publish(Date.now()) }
      setWaiting(false)
      // Another view keeps cards with unsent text, a refresh also keeps open threads.
      setDrafts(old => ({ ...old, cards: old.cards.flatMap(card => page.items.find(item => item.id === card.id) ?? (full || old.held.get(card.id) ? card : [])) }))
      setItems(page.items.slice(0, PULSE_FEED_MAX_ITEMS))
      setNextCursor(page.nextCursor)
      setUnreadCount(page.unreadCount ?? 0)
    } catch (cause) {
      if (run !== generation.current) return
      if (full) { gap.current = true; return }
      setError(cause instanceof Error ? cause.message : 'Could not load Pulse')
      if (loaded.current === request) return
      // The cards belong to another tab or filter. Show the error instead of continuing them.
      setItems([])
      setNextCursor(undefined)
    } finally {
      if (run === generation.current) setLoading(false)
    }
  }, [request])

  const cancel = useCallback(() => { generation.current++; abortRef.current?.abort() }, [])
  useEffect(() => {
    if (!enabled) return
    // load() flips the loading state up front; start it from a microtask so the effect itself never sets state.
    queueMicrotask(() => { void load() })
    return cancel
  }, [cancel, enabled, filterKey, load])

  const loadMore = useCallback(async () => {
    const cursor = cursorRef.current
    if (!cursor || loading || loadingMore || itemsRef.current.length >= PULSE_FEED_MAX_ITEMS) return
    const run = generation.current, refreshed = applied.current
    setLoadingMore(true)
    try {
      const seen = new Set(itemsRef.current.map(item => item.id))
      const tail = itemsRef.current.at(-1)
      const ranked = query.view !== 'all' && stopped !== 503
      for (let step = 1; step <= 2; step++) {
        const limit = ranked ? windowSize(seen.size + step * PULSE_FEED_PAGE_SIZE) : PULSE_FEED_PAGE_SIZE
        const page = await request(ranked ? undefined : cursor, undefined, limit)
        if (run !== generation.current) return
        const unseen = [...new Map(page.items.map(item => [item.id, item])).values()].filter(item => !seen.has(item.id))
        const added = unseen.filter(item => query.view !== 'following' || !tail || recentOrder(item, tail) > 0)
        if (ranked && !added.length && page.nextCursor && limit < PULSE_FEED_MAX_ITEMS && step === 1) continue
        setItems(current => [...current, ...added.filter(item => !current.some(shown => shown.id === item.id))].slice(0, PULSE_FEED_MAX_ITEMS))
        const late = applied.current !== refreshed
        if (ranked) setPending(previous => late ? [...unseen, ...previous] : page.items)
        setWaiting(ranked && !added.length && unseen.length > 0)
        setNextCursor(ranked && !unseen.length ? undefined : page.nextCursor)
        setStopped(0)
        failures.current = 0
        break
      }
    } catch (cause) {
      if (run !== generation.current) return
      if (cause instanceof ApiError || failures.current) return setStopped(cause instanceof ApiError ? cause.status : -1)
      await new Promise(resolve => setTimeout(resolve, Math.min(60_000, 5000 * 2 ** failures.current++)))
    }
    finally { if (run === generation.current) setLoadingMore(false) }
  }, [stopped, loading, loadingMore, query.view, request, cursorRef, itemsRef])

  /** Realtime: re-read the loaded range, refresh shown cards, count (not insert) new ones. */
  const probe = useCallback(async () => {
    if (gap.current === 'loading') return
    const run = generation.current, turn = ++probes.current
    const before = new Set(itemsRef.current.map(item => item.id))
    try {
      const page = await request(undefined, undefined, query.view !== 'all' ? windowSize(itemsRef.current.length) : PULSE_FEED_PAGE_SIZE)
      if (run !== generation.current || turn !== probes.current) return
      const fresh = new Map(page.items.map(item => [item.id, item]))
      const current = itemsRef.current
      const tail = page.items.at(-1)
      gap.current = Boolean(page.nextCursor && (!current.some(item => fresh.has(item.id)) || (query.view === 'following' && tail && recentOrder(tail, current[0]) < 0)))
      const refresh = (item: PulseItem & { unsubscribedHere?: boolean }) => {
        const incoming = fresh.get(item.id)
        if (!incoming) return item
        const value = item.unsubscribedHere && !incoming.subscribed ? { ...incoming, unsubscribedHere: true } : incoming
        return sameJsonValue(item, value) ? item : value
      }
      const next = current
        // Keep cards the reader just unsubscribed from (they turn into the "Unsubscribed" note).
        .filter(item => fresh.has(item.id) || !before.has(item.id) || active.current.has(item.id) ||
          (query.view === 'following' && item.unsubscribedHere) ||
          (page.nextCursor && (!tail || query.view === 'popular' || recentOrder(item, tail) > 0)))
        .map(refresh)
      setDrafts(old => old.cards.length ? { ...old, cards: old.cards.map(refresh) } : old)
      applied.current++
      setNextCursor(cursor => cursor ?? page.nextCursor)
      setItems(next)
      setUnreadCount(page.unreadCount ?? 0)
      setPending(previous => current.length === before.size ? page.items : [...page.items, ...previous.filter(item => !before.has(item.id))])
    } catch { /* the next event retries */ }
  }, [active, query.view, request, itemsRef])

  useEffect(() => {
    if (!enabled) return
    let timer: ReturnType<typeof setTimeout> | undefined
    const onActivity = () => {
      if (timer) clearTimeout(timer)
      timer = setTimeout(() => void probe(), 500)
    }
    window.addEventListener('flow:pulse-activity', onActivity)
    window.addEventListener('flow:pulse-subscriptions-changed', onActivity)
    return () => {
      if (timer) clearTimeout(timer)
      window.removeEventListener('flow:pulse-activity', onActivity)
      window.removeEventListener('flow:pulse-subscriptions-changed', onActivity)
    }
  }, [enabled, probe])

  const lastSeen = FeedStableLastSeen.effectiveLastSeenTime(0)
  const lastSeenFeedItemId = useMemo(
    () => (query.view === 'popular' ? undefined : pulseLastSeenItemId(items, lastSeen)),
    [items, lastSeen, query.view],
  )

  const patchCards = useCallback((patch: (item: PulseItem) => PulseItem) => {
    setItems(current => current.map(patch))
    setDrafts(old => old.cards.length ? { ...old, cards: old.cards.map(patch) } : old)
  }, [])
  const patchUpdate = useCallback((itemId: string, update: ProjectUpdate | InitiativeUpdate) => {
    patchCards(item => item.id === itemId ? { ...item, update } as PulseItem : item)
  }, [patchCards])
  const setSubscribed = useCallback((sourceId: string, subscribed: boolean) => {
    patchCards(item => item.source.id === sourceId ? { ...item, subscribed, unsubscribedHere: !subscribed } : item)
  }, [patchCards])

  const merged = [...new Map([...pending, ...items].map(item => [item.id, item])).values()]
  if (query.view !== 'popular') merged.sort(recentOrder)
  const offered = merged.slice(0, PULSE_FEED_MAX_ITEMS)
  const newItemsCount = offered.filter(item => !items.some(current => current.id === item.id)).length
  const showNewItems = useCallback(async () => {
    if (gap.current) return gap.current === true ? load(true) : undefined
    FeedStableLastSeen.publish(Date.now())
    setWaiting(false)
    setItems(offered)
  }, [load, offered])

  return {
    items: drafts.cards.length ? [...items, ...drafts.cards.filter(draft => !items.some(item => item.id === draft.id))] : items,
    loading,
    loadingMore,
    error,
    hasMore: !stopped && !(waiting && newItemsCount) && Boolean(nextCursor) && items.length < PULSE_FEED_MAX_ITEMS,
    unreadCount,
    stopped, held, setHeld,
    newItemsCount,
    lastSeen,
    lastSeenFeedItemId,
    reload: items.length ? probe : load,
    loadMore,
    showNewItems,
    patchUpdate,
    setSubscribed,
  }
}

export type PulseFeedState = ReturnType<typeof usePulseFeed>
