import { useCallback, useLayoutEffect, useRef, useState, type RefObject } from 'react'
import { flushSync } from 'react-dom'

const STEP = 128

/**
 * Measure the scroll window in 128px steps. `measured` turns true in the mount layout effect, before
 * the first paint, so callers can skip windowed content until the viewport is known.
 */
export function useTimelineViewport(ref: RefObject<HTMLElement | null>) {
  const [viewport, setViewport] = useState({ left: 0, top: 0, width: 1600, height: 900 })
  const [measured, setMeasured] = useState(false)
  const lastMeasurement = useRef(viewport)
  const frame = useRef(0)
  const measure = useCallback((sync = false) => {
    const node = ref.current
    if (!node) return
    const { clientWidth: width, clientHeight: height, scrollLeft, scrollTop } = node
    if (!width || !height) return
    const next = {
      left: Math.max(0, Math.floor(scrollLeft / STEP) * STEP),
      top: Math.max(0, Math.floor(scrollTop / STEP) * STEP),
      width,
      height,
    }
    const last = lastMeasurement.current
    if (last.left === next.left && last.top === next.top && last.width === next.width && last.height === next.height) return
    lastMeasurement.current = next
    if (sync) flushSync(() => setViewport(next))
    else setViewport(next)
  }, [ref])

  useLayoutEffect(() => {
    const node = ref.current
    if (!node) return
    // A native scroll can jump past the rendered rows. Commit the new window before the frame paints.
    const onScroll = () => measure(true)
    const onResize = () => {
      if (!frame.current) frame.current = requestAnimationFrame(() => {
        frame.current = 0
        measure()
      })
    }
    measure()
    setMeasured(true)
    node.addEventListener('scroll', onScroll, { passive: true })
    const observer = typeof ResizeObserver === 'undefined' ? undefined : new ResizeObserver(onResize)
    observer?.observe(node)
    return () => {
      node.removeEventListener('scroll', onScroll)
      observer?.disconnect()
      cancelAnimationFrame(frame.current)
      frame.current = 0
    }
  }, [measure, ref])

  return { viewport, measure, measured }
}
