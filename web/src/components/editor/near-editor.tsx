import { useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { focusField, observe, printing, showFullView } from './editor-viewport'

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
    if (full) showFullView(ref.current!)
  }, [full])
  return <div ref={ref} className={field?.className} data-keep-editor={field?.keep || undefined}
    data-plain-field={field?.plain || undefined} tabIndex={field && !live ? 0 : undefined} onFocusCapture={event => {
      if (!field) return
      field.onFocus()
      if (!live && event.target === event.currentTarget) {
        setFocus(true)
        focusField(event.currentTarget)
      }
    }}>
    {live ? typeof children === 'function' ? children(focus) : children : preview}
  </div>
}
