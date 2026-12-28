import { useSyncExternalStore } from 'react'
import { flushSync } from 'react-dom'

type Slot = { printHeight?: string; element: HTMLElement; near: boolean; live: boolean; setLive: (live: boolean) => void }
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
    if (!slot.live || selected(slot.element) || slot.element.contains(document.activeElement)) continue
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

const skipPrintSubscription = () => () => {}

export function useEditorPrinting(enabled = true) {
  return useSyncExternalStore(enabled ? subscribeToPrint : skipPrintSubscription, () => enabled && printing)
}

export function observe(element: HTMLElement, setLive: Slot['setLive'], live: boolean, eager: boolean) {
  // Keep structured text searchable until the pane has layout, then show all rich nodes.
  if (eager && element.getClientRects().length) {
    setLive(true)
    return
  }
  const slot: Slot = { element, near: false, live, setLive }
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
    listenForPrint()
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
    stopListeningForPrint()
  }
}
