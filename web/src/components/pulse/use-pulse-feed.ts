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

function sameIds(left: PulseItem[], right: PulseItem[]) {
  return left.length === right.length && left.every((item, index) => item.id === right[index].id)
}

export function usePulseFeed(query: PulseFeedQueryState, options: { enabled?: boolean; workspaceKey: string }) {
  const [items, setItems] = useState<PulseItem[]>([])
  const [nextCursor, setNextCursor] = useState<string>()
  const [loading, setLoading] = useState(true)
  const [loadingMore, setLoadingMore] = useState(false)
  const [error, setError] = useState<string>()
  const [unreadCount, setUnreadCount] = useState(0)
  const [newIds, setNewIds] = useState<string[]>([])
  const [, bump] = useState(0)
  const itemsRef = useLatestRef(items)
  const cursorRef = useLatestRef(nextCursor)
  const generation = useRef(0)
  const probes = useRef(0)
  const [stopped, setStopped] = useState(0)
  const failures = useRef(0)
  const rankedView = query.view === 'popular' || query.view === 'following'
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

  const load = useCallback(async () => {
    const run = ++generation.current
    abortRef.current?.abort()
    const controller = new AbortController()
    abortRef.current = controller
    setLoading(true)
    setLoadingMore(false)
    setError(undefined)
    setStopped(0)
    try {
      const page = await request(undefined, controller.signal)
      if (run !== generation.current) return
      // The stable cursor survives tab switches; the first response of a visit publishes it.
      if (FeedStableLastSeen.published == null) FeedStableLastSeen.publish(page.lastSeenAt ? new Date(page.lastSeenAt).getTime() : 0)
      loaded.current = request
      setItems(page.items.slice(0, PULSE_FEED_MAX_ITEMS))
      setNextCursor(page.nextCursor)
      setUnreadCount(page.unreadCount ?? 0)
      setNewIds([])
    } catch (cause) {
      if (run !== generation.current) return
      setError(cause instanceof Error ? cause.message : 'Could not load Pulse')
      if (loaded.current === request) return
      // The cards belong to another tab or filter. Show the error instead of continuing them.
      setItems([])
      setNextCursor(undefined)
      setNewIds([])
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
    const run = generation.current
    setLoadingMore(true)
    try {
      const seen = new Set(itemsRef.current.map(item => item.id))
      const head = itemsRef.current[0] ? new Date(itemsRef.current[0].update.createdAt).getTime() : Infinity
      const ranked = rankedView && stopped !== 503
      for (let step = 1; step <= 2; step++) {
        const limit = ranked ? windowSize(seen.size + step * PULSE_FEED_PAGE_SIZE) : PULSE_FEED_PAGE_SIZE
        const page = await request(ranked ? undefined : cursor, undefined, limit)
        if (run !== generation.current) return
        const unseen = [...new Map(page.items.map(item => [item.id, item])).values()].filter(item => !seen.has(item.id))
        // For me runs from new to old: what arrived above its head waits behind the pill.
        const added = unseen.filter(item => query.view !== 'following' || new Date(item.update.createdAt).getTime() <= head)
        if (ranked && !added.length && page.nextCursor && limit < PULSE_FEED_MAX_ITEMS && step === 1) continue
        setItems(current => [...current, ...added.filter(item => !current.some(shown => shown.id === item.id))].slice(0, PULSE_FEED_MAX_ITEMS))
        // Arrivals that no longer fit stay counted, also those a realtime read found meanwhile.
        if (ranked) setNewIds(current => {
          const shown = new Set(added.slice(0, PULSE_FEED_MAX_ITEMS - seen.size).map(item => item.id))
          return [...new Set([...current, ...unseen.map(item => item.id)])].filter(id => !shown.has(id))
        })
        setNextCursor(ranked && !added.length ? undefined : page.nextCursor)
        setStopped(0)
        failures.current = 0
        break
      }
    } catch (cause) {
      if (run !== generation.current) return
      if (cause instanceof ApiError) setStopped(cause.status)
      else if (failures.current++) setStopped(-1)
      else await new Promise(resolve => setTimeout(resolve, 5000))
    }
    finally { if (run === generation.current) setLoadingMore(false) }
  }, [stopped, loading, loadingMore, query.view, request, cursorRef, itemsRef, rankedView])

  /** Realtime: re-read the loaded range, refresh shown cards, count (not insert) new ones. */
  const probe = useCallback(async () => {
    const run = generation.current, turn = ++probes.current
    const before = new Set(itemsRef.current.map(item => item.id))
    try {
      const page = await request(undefined, undefined, rankedView ? windowSize(itemsRef.current.length) : PULSE_FEED_PAGE_SIZE)
      if (run !== generation.current || turn !== probes.current) return
      const fresh = new Map(page.items.map(item => [item.id, item]))
      const current = itemsRef.current
      const known = new Set(current.map(item => item.id))
      const newest = current[0] ? new Date(current[0].update.createdAt).getTime() : 0
      const oldestFresh = page.items.length ? new Date(page.items[page.items.length - 1].update.createdAt).getTime() : Infinity
      const next = current
        // Keep cards the reader just unsubscribed from (they turn into the "Unsubscribed" note).
        .filter(item => fresh.has(item.id) || !item.subscribed || !before.has(item.id) || (page.nextCursor !== undefined && (query.view === 'popular' || new Date(item.update.createdAt).getTime() <= oldestFresh)))
        .map(item => fresh.get(item.id) ?? item)
      if (!sameIds(next, current) || next.some((item, index) => item !== current[index])) setItems(next)
      setUnreadCount(page.unreadCount ?? 0)
      setNewIds(page.items.filter(item => !known.has(item.id) && (rankedView || new Date(item.update.createdAt).getTime() > newest)).map(item => item.id))
    } catch { /* the next event retries */ }
  }, [query.view, rankedView, request, itemsRef])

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

  const patchUpdate = useCallback((itemId: string, update: ProjectUpdate | InitiativeUpdate) => {
    setItems(current => current.map(item => item.id === itemId ? { ...item, update } as PulseItem : item))
  }, [])
  const setSubscribed = useCallback((sourceId: string, subscribed: boolean) => {
    setItems(current => current.map(item => item.source.id === sourceId ? { ...item, subscribed } : item))
  }, [])

  /** "New updates available": show them and drop the stable last-seen cursor (the reference app's reset). */
  const showNewItems = useCallback(async () => {
    FeedStableLastSeen.publish(Date.now())
    await load()
  }, [load])

  return {
    items,
    loading,
    loadingMore,
    error,
    stopped,
    hasMore: !stopped && Boolean(nextCursor) && items.length < PULSE_FEED_MAX_ITEMS,
    unreadCount,
    newItemsCount: newIds.length,
    lastSeen,
    lastSeenFeedItemId,
    reload: load,
    loadMore,
    showNewItems,
    patchUpdate,
    setSubscribed,
  }
}

export type PulseFeedState = ReturnType<typeof usePulseFeed>
