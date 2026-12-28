import { useContext, useLayoutEffect, useMemo } from 'react'
import { UNSAFE_LocationContext } from 'react-router-dom'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'
type Place = { index?: string; top: number; left: number; anchors: string[]; offset: number }
const visits = new Map<string, { places: Map<string, Place>; depth: number }>()
registerSessionCacheClearer((_, workspace) => { if (!workspace) visits.clear() })
const rows = (el: HTMLElement) => el.hasAttribute('data-dragging') ? [] : [...el.querySelectorAll<HTMLAnchorElement>('a[data-issue-row-id], a[data-place-id]')]
const box = (a: HTMLElement) => (a.closest('[data-index]') ?? a).getBoundingClientRect()
const identity = (a: HTMLElement) => a.dataset.issueRowId ?? a.dataset.placeId!
const index = (a?: HTMLElement) => a?.closest<HTMLElement>('[data-index]')?.dataset.index
const column = (el: HTMLElement) => el.closest('[data-board-column]')?.getAttribute('aria-label') ?? (el.hasAttribute('data-dragging') ? 'board' : '')
// Keep geometry, never row data or cursors. The list still decides which rows it can show.
export function useListPlace(scope: string, query = '') {
  const location = useContext(UNSAFE_LocationContext)?.location
  const key = JSON.stringify([location?.key, location?.pathname, location?.search, scope, query])
  const visit = useMemo(() => visits.get(key) ?? { places: new Map<string, Place>(), depth: 1 }, [key])
  useLayoutEffect(() => {
    if (!location) return
    const lists = () => document.querySelectorAll<HTMLElement>(scope === 'projects'
      ? '.lp-project-table__virtual [data-virtuoso-scroller]'
      : '[role=list][data-virtuoso-scroller], [role=list][data-dragging], [data-board-column] [data-virtuoso-scroller]')
    const pending = new Map(visit.places)
    const controller = new AbortController(), observer = new MutationObserver(restore)
    function stop() { controller.abort(); observer.disconnect() }
    function restore() {
      for (const el of lists()) {
        const id = column(el), place = pending.get(id)
        if (!place) continue
        // Cards and unpaged groups need their first measured sizes before scrolling.
        const body = el.querySelector<HTMLElement>('[data-viewport-type] > :first-child')
        if (query && !id && place.top && body && !body.children.length && !body.style.minHeight) {
          body.style.minHeight = `${place.top + el.clientHeight}px`
          controller.signal.addEventListener('abort', () => { body.style.minHeight = '' })
        }
        if (body && body.children.length > 1 && body.style.minHeight) body.style.minHeight = ''
        const probe = query ? null : body?.querySelector<HTMLElement>('[data-known-size]:has(a[data-issue-row-id])')
        if (probe?.offsetHeight && Number(probe.dataset.knownSize) !== probe.offsetHeight) continue
        el.scrollLeft = place.left
        el.scrollTop = place.top
        if (place.top && el.scrollTop < place.top) continue
        const links = rows(el)
        const anchor = place.anchors.map(row => links.find(a => identity(a) === row)).find(Boolean)
        if (place.anchors.length && !anchor && (!links.length || box(links.at(-1)!).bottom <= el.getBoundingClientRect().top)) continue
        if (anchor && index(anchor) !== place.index) el.scrollTop += box(anchor).top - el.getBoundingClientRect().top - place.offset
        pending.delete(id)
      }
      if (!pending.size) stop()
    }
    if (pending.size) {
      for (const type of ['wheel', 'touchstart', 'pointerdown', 'keydown']) window.addEventListener(type, stop, { capture: true, signal: controller.signal })
      observer.observe(document.body, { childList: true, subtree: true, attributeFilter: ['data-known-size'] })
      restore()
    }
    return () => {
      stop()
      const saved = new Map<string, Place>()
      for (const el of lists()) {
        if (!el.scrollTop && !el.scrollLeft) continue
        const top = el.getBoundingClientRect().top
        const visible = rows(el).filter(a => box(a).bottom > top)
        saved.set(column(el), { index: index(visible[0]), top: el.scrollTop, left: el.scrollLeft, anchors: visible.map(identity), offset: visible.length ? box(visible[0]).top - top : 0 })
      }
      visits.delete(key)
      if (saved.size) visits.set(key, { places: saved, depth: visit.depth })
    }
  }, [key, location, query, scope, visit])
  return visit
}
