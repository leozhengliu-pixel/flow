import { useCallback, useRef, useSyncExternalStore } from 'react'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { formatTimeInStatus, timeInStatusMinutes } from './issue-explorer-model'

const statusBadges = new Map<Element, () => void>()
const visibleBadges = new Set<() => void>()
let badgeTimer = 0, badgeObserver: IntersectionObserver | undefined
function tickBadges() { visibleBadges.forEach(update => update()) }
function syncBadgeClock() {
  if (document.hidden || !visibleBadges.size) { window.clearInterval(badgeTimer); badgeTimer = 0 }
  else if (!badgeTimer) { badgeTimer = window.setInterval(tickBadges, 60_000); tickBadges() }
}
export function useStatusTime<T extends HTMLElement>(issue: MyIssuesRowData) {
  const ref = useRef<T>(null)
  const subscribe = useCallback((update: () => void) => {
    const el = ref.current!
    if (!statusBadges.size) document.addEventListener('visibilitychange', syncBadgeClock)
    if (typeof IntersectionObserver !== 'undefined') badgeObserver ??= new IntersectionObserver(entries => {
      for (const entry of entries) {
        const notify = statusBadges.get(entry.target)
        if (!notify) continue
        if (entry.isIntersecting) { visibleBadges.add(notify); if (badgeTimer) notify() }
        else visibleBadges.delete(notify)
      }
      syncBadgeClock()
    })
    statusBadges.set(el, update)
    if (badgeObserver) badgeObserver.observe(el)
    else { visibleBadges.add(update); syncBadgeClock() }
    return () => {
      badgeObserver?.unobserve(el); statusBadges.delete(el); visibleBadges.delete(update)
      if (!statusBadges.size) { document.removeEventListener('visibilitychange', syncBadgeClock); badgeObserver = undefined }
      syncBadgeClock()
    }
  }, [])
  const text = useSyncExternalStore(subscribe, () => formatTimeInStatus(Math.max(issue.timeInStatusMinutes!, timeInStatusMinutes(issue.statusIntervals ?? []) ?? 0)))
  return [ref, text] as const
}
