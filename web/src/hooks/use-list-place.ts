import { useContext, useId, useLayoutEffect, useMemo, useRef } from 'react'
import { UNSAFE_LocationContext } from 'react-router-dom'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'
type Place = { top: number; left: number; anchors: { id: string; index?: string; group?: string; offset: number }[] }
const visits = new Map<string, { places: Map<string, Place>; depth: number }>()
const mounted = new Set<string>()
let session = new AbortController()
export function clearListPlaces() { session.abort(); session = new AbortController(); visits.clear() }
registerSessionCacheClearer((_, workspace) => { if (!workspace) clearListPlaces() })
const item = (a: HTMLElement) => a.closest<HTMLElement>('[data-index]') ?? a
const identity = (a: HTMLElement) => a.dataset.issueRowId ?? a.dataset.placeId!
const column = (el: HTMLElement) => el.closest('[data-board-column]')?.getAttribute('aria-label') ?? (el.hasAttribute('data-dragging') ? 'board' : '')
const rows = (el: HTMLElement) => el.hasAttribute('data-dragging') ? [] : [...el.querySelectorAll<HTMLElement>('a[data-issue-row-id], a[data-place-id]')]
const position = (el: HTMLElement) => [el.scrollTop, el.scrollLeft].join(',')

// The owner identifies a mounted pane. Only its history entry, query and slot survive navigation.
export function useListPlace(scope: string, query = '') {
  const location = useContext(UNSAFE_LocationContext)?.location, owner = useId(), depth = useRef(1)
  const key = JSON.stringify([location?.key, location?.pathname, location?.search, scope, query])
  const visit = useMemo(() => ({ key, owner, depth }), [key, owner])
  useLayoutEffect(() => {
    let slot = visit.key
    while (mounted.has(slot)) slot += '+'
    const lifetime = session.signal, saved = visits.get(slot)
    depth.current = saved?.depth ?? 1
    if (!location) return
    mounted.add(slot)
    const root = `[data-list-owner="${visit.owner}"]`
    const lists = () => document.querySelectorAll<HTMLElement>(`span${root} + [data-virtuoso-scroller], ${root}[data-dragging], ${root} [data-board-column] [data-virtuoso-scroller], ${root} .lp-project-table__virtual [data-virtuoso-scroller]`)
    const pending = new Map(saved?.places), written = new WeakMap<HTMLElement, string>()
    const controller = new AbortController(), signal = AbortSignal.any([controller.signal, lifetime])
    const stop = () => controller.abort()
    const moved = (el: HTMLElement) => position(el) !== (written.get(el) ?? '0,0')
    function restore() {
      for (const el of lists()) {
        const id = column(el), place = pending.get(id)
        if (!place) continue
        if (moved(el)) return stop()
        const body = el.querySelector<HTMLElement>('[data-viewport-type] > :first-child')
        if (query && !id && place.top && body && !body.children.length && !body.style.minHeight) {
          body.style.minHeight = `${place.top + el.clientHeight}px`
          signal.addEventListener('abort', () => { body.style.minHeight = '' })
        }
        if (body?.firstElementChild?.matches('[data-known-size="0"]')) continue
        if (body?.children.length && body.style.minHeight) body.style.minHeight = ''
        const probe = query ? null : body?.querySelector<HTMLElement>('[data-known-size]:has(a[data-issue-row-id])')
        if (probe?.offsetHeight && Number(probe.dataset.knownSize) !== probe.offsetHeight) continue
        el.scrollLeft = place.left
        el.scrollTop = place.top
        written.set(el, position(el))
        const links = rows(el)
        if (el.scrollTop < place.top && (!links.length || el.querySelector('.flow-loading-footer'))) continue
        if (el.scrollTop === place.top && place.anchors.length) {
          const top = el.getBoundingClientRect().top
          if (!links.length || item(links.at(-1)!).getBoundingClientRect().bottom <= top) continue
          for (const anchor of place.anchors) {
            const row = links.find(a => identity(a) === anchor.id && item(a).dataset.itemGroupIndex === anchor.group)
            if (!row) continue
            if (item(row).dataset.index !== anchor.index) el.scrollTop += item(row).getBoundingClientRect().top - top - anchor.offset
            break
          }
        }
        pending.delete(id)
      }
      if (!pending.size) stop()
    }
    if (pending.size) {
      const observer = new MutationObserver(restore), timer = setTimeout(stop, 10_000)
      signal.addEventListener('abort', () => { observer.disconnect(); clearTimeout(timer) })
      for (const type of ['wheel', 'touchstart', 'pointerdown', 'keydown']) window.addEventListener(type, stop, { capture: true, signal })
      window.addEventListener('scroll', ({ target }) => { if (target instanceof HTMLElement && written.has(target) && moved(target)) stop() }, { capture: true, signal })
      observer.observe(document.body, { childList: true, subtree: true, attributeFilter: ['data-known-size'] })
      restore()
    }
    return () => {
      stop()
      mounted.delete(slot)
      if (lifetime.aborted) return
      const places = new Map<string, Place>()
      for (const el of lists()) {
        if (!el.scrollTop && !el.scrollLeft) continue
        const { top, bottom } = el.getBoundingClientRect()
        const anchors = rows(el).flatMap(a => {
          const row = item(a), rect = row.getBoundingClientRect()
          return rect.bottom > top && rect.top < bottom ? [{ id: identity(a), index: row.dataset.index, group: row.dataset.itemGroupIndex, offset: rect.top - top }] : []
        })
        places.set(column(el), { top: el.scrollTop, left: el.scrollLeft, anchors })
      }
      visits.delete(slot)
      if (places.size) visits.set(slot, { places, depth: depth.current })
      if (visits.size > 50) visits.delete(visits.keys().next().value!)
    }
  }, [location, query, visit])
  return visit
}
