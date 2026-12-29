import { useLayoutEffect, useRef, type ReactNode } from 'react'
const targets = new WeakMap<Element, HTMLSpanElement>()
const pending = new Set<HTMLSpanElement>()
let checkFonts = false
let observer: ResizeObserver | undefined
const resize: ResizeObserverCallback = entries => entries.forEach(e => schedule(targets.get(e.target)))
// Flush before paint. Reset every transform before reading any geometry, including in animated menus.
function schedule(text?: HTMLSpanElement) {
  if (!text || !targets.has(text)) return
  if (!pending.size) queueMicrotask(() => {
    const texts = Array.from(pending)
    pending.clear()
    for (const el of texts) el.style.removeProperty('transform')
    // Reading ready can force layout. Share it across the batch that mounted.
    if (checkFonts) {
      checkFonts = false
      void document.fonts?.ready.then(() => texts.forEach(el => schedule(el)))
    }
    const scales = texts.map(el => {
      const slot = el.parentElement!
      const range = document.createRange()
      range.selectNodeContents(el)
      const bounds = range.getBoundingClientRect()
      const box = slot.getBoundingClientRect()
      return Math.min(1, box.width * slot.clientWidth / slot.offsetWidth / bounds.width,
        box.height * slot.clientHeight / slot.offsetHeight / bounds.height)
    })
    scales.forEach((scale, i) => { if (scale > 0 && scale < 1) texts[i].style.transform = `scale(${scale})` })
  })
  pending.add(text)
}
export function FittedInitials({ children, className, wide }: { children: ReactNode; className: string; wide?: boolean }) {
  const ref = useRef<HTMLSpanElement>(null)
  useLayoutEffect(() => {
    const text = ref.current, slot = text?.parentElement
    if (!text || !slot || typeof Range.prototype.getBoundingClientRect !== 'function') return
    if (typeof ResizeObserver !== 'undefined') observer ??= new ResizeObserver(resize)
    for (const el of [text, slot]) { targets.set(el, text); observer?.observe(el) }
    checkFonts = true
    schedule(text)
    return () => {
      pending.delete(text)
      for (const el of [text, slot]) { targets.delete(el); observer?.unobserve(el) }
    }
  }, [children])
  return <span ref={ref} className={className} data-wide={wide ? 'true' : undefined}>{children}</span>
}
