import { act } from '@testing-library/react'
import { vi } from 'vitest'

/** Drive intersections explicitly, including jumps past whole screens. */
export function editorViewport() {
  const targets = new Map<Element, IntersectionObserverCallback>()
  vi.stubGlobal('IntersectionObserver', class {
    callback: IntersectionObserverCallback
    constructor(callback: IntersectionObserverCallback) { this.callback = callback }
    observe(element: Element) { targets.set(element, this.callback) }
    unobserve(element: Element) { targets.delete(element) }
    disconnect() {
      for (const [element, callback] of targets) {
        if (callback === this.callback) targets.delete(element)
      }
    }
  })
  return (visible: Element[]) => act(() => {
    for (const callback of new Set(targets.values())) {
      const entries = Array.from(targets.keys()).filter(el => targets.get(el) === callback)
        .map(target => ({ target, isIntersecting: visible.some(el => el.contains(target)) }) as IntersectionObserverEntry)
      callback(entries, {} as IntersectionObserver)
    }
  })
}
