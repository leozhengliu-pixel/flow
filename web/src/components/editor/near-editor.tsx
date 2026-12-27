import { useLayoutEffect, useRef, useState, useSyncExternalStore, type ReactNode } from 'react'
import { flushSync } from 'react-dom'

type Slot = { printHeight?: string; direct?: boolean; timer?: number; element: HTMLElement; near: boolean; live: boolean; setLive: (live: boolean) => void }
const slots = new Map<Element, Slot>()
let observer: IntersectionObserver | undefined
let printing = false

function activate(slot: Slot) {
  // Keep the browser's selection intact even if it spans a distant preview.
  if (slot.live || selected(slot.element) || slot.element.contains(document.activeElement)) return
  slot.element.style.minHeight = ''
  slot.live = true
  slot.setLive(true)
}

// Editable entries need native pointer selection from the start of the gesture.
// Keep the first screen ready and fill in the rest without replacing a mounted editor.
export function prepareDiaryFields(page: HTMLElement) {
  const fields = Array.from(page.querySelectorAll('.diary-entry__editor'), el => slots.get(el))
    .filter((slot): slot is Slot => !!slot)
  const host = page.parentElement ?? page
  let frame = 0
  const prepare = () => {
    cancelAnimationFrame(frame)
    const pending = fields.filter(slot => !slot.live).map(slot => {
      const rect = slot.element.getBoundingClientRect()
      return { slot, height: rect.height, distance: Math.max(-rect.bottom, rect.top - window.innerHeight) }
    }).filter(item => item.height && !selected(item.slot.element)).sort((a, b) => a.distance - b.distance)
    if (!pending.length) return
    flushSync(() => {
      for (const item of pending) {
        if (item !== pending[0] && item.distance > 0) break
        activate(item.slot)
      }
    })
    if (pending.some(({ slot }) => !slot.live)) frame = requestAnimationFrame(prepare)
  }
  for (const slot of fields) slot.direct = !!slot.element.getBoundingClientRect().height
  frame = requestAnimationFrame(prepare)
  host.addEventListener('scroll', prepare, true)
  return () => {
    cancelAnimationFrame(frame)
    host.removeEventListener('scroll', prepare, true)
  }
}

function selected(element: Element) {
  const selection = document.getSelection()
  return selection && !selection.isCollapsed && selection.rangeCount && selection.getRangeAt(0).intersectsNode(element)
}

function trim() {
  if (printing) return
  const live = Array.from(slots.values()).filter(slot => slot.live && !slot.direct)
  if (live.length <= 60) return
  const idle = live.filter(({ element, near }) => {
    const card = element.closest('article') ?? element
    return !near && !element.hasAttribute('data-keep-editor') && !card.contains(document.activeElement)
      && !selected(element) && !card.querySelector('[aria-expanded="true"], [data-state="open"]')
  }).map(slot => {
    const rect = slot.element.getBoundingClientRect()
    return { slot, distance: Math.max(-rect.bottom, rect.top - window.innerHeight), height: rect.height }
  })
  for (const { slot, height } of idle.sort((a, b) => b.distance - a.distance).slice(0, live.length - 60)) {
    slot.element.style.minHeight = `${height}px`
    slot.live = false
    slot.setLive(false)
  }
}

function resume() {
  if (!document.getSelection()?.isCollapsed) return
  for (const slot of slots.values()) if (slot.near && !slot.live) activate(slot)
  trim()
}

const printListeners = new Set<() => void>()

function beforePrint() {
  printing = true
  flushSync(() => {
    for (const slot of slots.values()) {
      if (slot.live) continue
      slot.printHeight = slot.element.style.minHeight
      activate(slot)
    }
    printListeners.forEach(notify => notify())
  })
}

function afterPrint() {
  printing = false
  for (const slot of slots.values()) {
    if (slot.printHeight === undefined) continue
    const height = slot.printHeight
    delete slot.printHeight
    if (!slot.live || slot.element.hasAttribute('data-keep-editor') || selected(slot.element) || slot.element.contains(document.activeElement)) continue
    slot.element.style.minHeight = height
    slot.live = false
    slot.setLive(false)
  }
  printListeners.forEach(notify => notify())
  trim()
}

function listenForPrint() {
  window.addEventListener('beforeprint', beforePrint)
  window.addEventListener('afterprint', afterPrint)
}

function stopListeningForPrint() {
  if (slots.size || printListeners.size) return
  window.removeEventListener('beforeprint', beforePrint)
  window.removeEventListener('afterprint', afterPrint)
  printing = false
}

function subscribeToPrint(notify: () => void) {
  printListeners.add(notify)
  listenForPrint()
  return () => {
    printListeners.delete(notify)
    stopListeningForPrint()
  }
}

export function useEditorPrinting() {
  return useSyncExternalStore(subscribeToPrint, () => printing)
}

function observe(element: HTMLElement, setLive: Slot['setLive'], live: boolean) {
  const slot: Slot = { element, near: false, live, setLive }
  if (!observer) {
    observer = new IntersectionObserver(entries => {
      let delay = 200
      for (const entry of entries) {
        const current = slots.get(entry.target)
        if (!current) continue
        current.near = entry.isIntersecting
        clearTimeout(current.timer)
        if (!current.near || current.live || current.direct) continue
        // Let plain previews pass through during a fling. Focus and print still mount immediately.
        if (current.element.hasAttribute('data-plain-field')) {
          current.timer = window.setTimeout(() => { activate(current); trim() }, delay)
          delay += 16
        } else activate(current)
      }
      trim()
    }, { rootMargin: '300px', scrollMargin: '300px' })
    document.addEventListener('selectionchange', resume)
    listenForPrint()
  }
  slots.set(element, slot)
  observer.observe(element)
  // The observer runs after paint. Fill the first screen before then.
  const rect = element.getBoundingClientRect()
  if (rect.height && rect.bottom >= 0 && rect.top <= window.innerHeight) activate(slot)
  return () => {
    clearTimeout(slot.timer)
    observer?.unobserve(element)
    slots.delete(element)
    if (slots.size) return
    observer?.disconnect()
    observer = undefined
    document.removeEventListener('selectionchange', resume)
    stopListeningForPrint()
  }
}

/** Keep searchable content in the feed and mount the interactive view once it comes into reach. */
export function NearEditor({ children, preview, field, full = false }: {
  full?: boolean
  children: ReactNode | ((focus: boolean) => ReactNode)
  preview: ReactNode
  field?: { plain: boolean; eager: boolean; keep: boolean; className: string; onFocus: () => void }
}) {
  const ref = useRef<HTMLDivElement>(null)
  const [initial] = useState(printing || !!field?.eager || typeof IntersectionObserver === 'undefined')
  const [live, setLive] = useState(initial)
  const [focus, setFocus] = useState(false)
  useLayoutEffect(() => {
    if (typeof IntersectionObserver !== 'undefined') return observe(ref.current!, next => {
      setLive(next)
      if (!next) setFocus(false)
    }, initial)
  }, [initial])
  useLayoutEffect(() => {
    // Rich blocks establish their own geometry, including above the viewport.
    const slot = slots.get(ref.current!)
    if (!slot || !full) return
    if (slot.element.getBoundingClientRect().height || slot.element.getClientRects().length) {
      slot.direct = true
      activate(slot)
    }
  }, [full])
  return <div ref={ref} className={field?.className} data-keep-editor={field?.keep || undefined}
    data-plain-field={field?.plain || undefined} tabIndex={field && !live ? 0 : undefined} onFocusCapture={event => {
      if (!field) return
      field.onFocus()
      if (!live && event.target === event.currentTarget) {
        setFocus(true)
        const slot = slots.get(event.currentTarget)!
        slot.live = true
        setLive(true)
      }
    }}>
    {live ? typeof children === 'function' ? children(focus) : children : preview}
  </div>
}
