import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { observe, printing } from './editor-viewport'

/** Keep searchable content in the feed and mount the interactive view once it comes into reach. */
export function NearEditor({ children, preview, eager = false }: {
  eager?: boolean
  children: ReactNode
  preview: ReactNode
}) {
  const ref = useRef<HTMLDivElement>(null)
  const [initial] = useState(printing || typeof IntersectionObserver === 'undefined')
  const [live, setLive] = useState(initial)
  useLayoutEffect(() => {
    if (typeof IntersectionObserver !== 'undefined') return observe(ref.current!, setLive, initial, eager)
  }, [initial, eager])
  return <div ref={ref}>{live ? children : preview}</div>
}
