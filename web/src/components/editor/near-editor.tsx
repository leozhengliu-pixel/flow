import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { flushSync } from 'react-dom'

type Slot = { element: HTMLElement; near: boolean; live: boolean; setLive: (live: boolean) => void }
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

function selected(element: Element) {
  const selection = document.getSelection()
  return selection && !selection.isCollapsed && selection.rangeCount && selection.getRangeAt(0).intersectsNode(element)
}

function trim() {
  if (printing) return
  const live = Array.from(slots.values()).filter(slot => slot.live)
  if (live.length <= 60) return
  const idle = live.filter(({ element, near }) => {
    const card = element.closest('article') ?? element
    return !near && !card.contains(document.activeElement)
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

function beforePrint() {
  printing = true
  flushSync(() => slots.forEach(activate))
}
function afterPrint() {
  printing = false
  trim()
}

function observe(element: HTMLElement, setLive: Slot['setLive']) {
  const slot = { element, near: false, live: false, setLive }
  if (!observer) {
    observer = new IntersectionObserver(entries => {
      for (const entry of entries) {
        const current = slots.get(entry.target)
        if (!current) continue
        current.near = entry.isIntersecting
        if (current.near) activate(current)
      }
      trim()
    }, { rootMargin: '300px', scrollMargin: '300px' })
    document.addEventListener('selectionchange', resume)
    window.addEventListener('beforeprint', beforePrint)
    window.addEventListener('afterprint', afterPrint)
  }
  slots.set(element, slot)
  observer.observe(element)
  // The observer runs after paint. Fill the first screen before then.
  const rect = element.getBoundingClientRect()
  if (rect.height && rect.bottom >= 0 && rect.top <= window.innerHeight) activate(slot)
  return () => {
    observer?.unobserve(element)
    slots.delete(element)
    if (slots.size) return
    observer?.disconnect()
    observer = undefined
    document.removeEventListener('selectionchange', resume)
    window.removeEventListener('beforeprint', beforePrint)
    window.removeEventListener('afterprint', afterPrint)
    printing = false
  }
}

/** Keep searchable content in the feed and mount the interactive view once it comes into reach. */
export function NearEditor({ children, preview }: { children: ReactNode; preview: ReactNode }) {
  const ref = useRef<HTMLDivElement>(null)
  const [live, setLive] = useState(typeof IntersectionObserver === 'undefined')
  useLayoutEffect(() => {
    if (typeof IntersectionObserver !== 'undefined') return observe(ref.current!, setLive)
  }, [])
  return <div ref={ref} onBlur={resume}>{live ? children : preview}</div>
}
