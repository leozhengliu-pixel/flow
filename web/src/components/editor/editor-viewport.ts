import { useSyncExternalStore } from 'react'
import { flushSync } from 'react-dom'

type Slot = { printHeight?: string; direct?: boolean; timer?: number; element: HTMLElement; near: boolean; live: boolean; setLive: (live: boolean) => void }
const slots = new Map<Element, Slot>()
let observer: IntersectionObserver | undefined
export let printing = false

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
  if (!fields.length) return
  let frame = 0
  const prepare = (initial = false) => {
    cancelAnimationFrame(frame)
    const pending = fields.filter(slot => !slot.live || !slot.direct).map(slot => {
      const rect = slot.element.getBoundingClientRect()
      if (rect.height) slot.direct = true
      return { slot, height: rect.height, distance: Math.max(-rect.bottom, rect.top - window.innerHeight) }
    }).filter(item => item.height && !item.slot.live).sort((a, b) => a.distance - b.distance)
    let index = 0
    const advance = () => {
      while (index < pending.length && pending[index].slot.live) index++
      if (index === pending.length) return
      // Finish the visible screen together, then prepare a pair per frame.
      const end = index + 2
      flushSync(() => {
        while (index < pending.length && (index < end || pending[index].distance <= 0)) {
          activate(pending[index++].slot)
        }
      })
      if (index < pending.length) frame = requestAnimationFrame(advance)
    }
    if (initial) {
      // Start the nearest visible field now and finish the screen before paint.
      if (pending[0]?.distance <= 0) activate(pending[index++].slot)
      if (index < pending.length) frame = requestAnimationFrame(advance)
    } else advance()
  }
  const refresh = () => prepare()
  const resize = new ResizeObserver(refresh)
  resize.observe(page)
  prepare(true)
  page.addEventListener('scroll', refresh)
  return () => {
    cancelAnimationFrame(frame)
    resize.disconnect()
    page.removeEventListener('scroll', refresh)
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

export function observe(element: HTMLElement, setLive: Slot['setLive'], live: boolean) {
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
  if (!element.classList.contains('diary-entry__editor')) {
    const rect = element.getBoundingClientRect()
    if (rect.height && rect.bottom >= 0 && rect.top <= window.innerHeight) activate(slot)
  }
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

export function showFullView(element: HTMLElement) {
  // Rich blocks establish their own geometry, including above the viewport.
  const slot = slots.get(element)
  if (slot && (element.getBoundingClientRect().height || element.getClientRects().length)) {
    slot.direct = true
    activate(slot)
  }
}

export function focusField(element: HTMLElement) {
  const slot = slots.get(element)
  if (slot) {
    slot.live = true
    slot.setLive(true)
  }
}
