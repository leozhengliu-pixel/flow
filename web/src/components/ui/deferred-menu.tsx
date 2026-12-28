import { useLayoutEffect, useMemo, useRef, useState, type HTMLAttributes, type ReactElement } from 'react'
import { flushSync } from 'react-dom'

type TriggerProps = HTMLAttributes<HTMLElement> & { 'data-state'?: string }

// Receive the merged asChild handlers, ref and accessibility attributes without
// moving the real trigger under a new parent during a tap or keyboard focus.
function BindTrigger({ bind, ...props }: TriggerProps & { bind: (props: TriggerProps) => void }) {
  useLayoutEffect(() => { bind(props) })
  return null
}

export function DeferredMenu({ trigger, open, contextMenu, hintOnly, onFirstClick, children }: {
  trigger: ReactElement<TriggerProps>
  open?: boolean
  contextMenu?: boolean
  hintOnly?: boolean
  /** A plain button can open its controlled popover directly, including via Enter or Space. */
  onFirstClick?: () => void
  children: (slot: ReactElement) => ReactElement
}) {
  const [started, setStarted] = useState(false)
  const [bound, setBound] = useState<TriggerProps>()
  const pending = useRef<(props: TriggerProps) => void>(undefined)
  const pointerFocus = useRef(false)
  const active = started || open || !!bound
  // Binding updates the trigger alone. Keep the menu element stable across that update.
  const menu = useMemo(() => active && children(<BindTrigger {...trigger.props} bind={props => {
    setBound(props)
    const first = pending.current
    pending.current = undefined
    first?.(props)
  }}/>), [active, children, trigger])

  // Mount during capture so the original event bubbles through the menu handlers.
  const start = () => flushSync(() => setStarted(true))
  const cold: TriggerProps = onFirstClick ? {
    'data-state': 'closed',
    onClick: event => { if (!event.defaultPrevented) onFirstClick() },
  } : contextMenu ? {
    'data-state': 'closed',
    // Start before the opening keystroke so the menu can choose keyboard focus.
    onFocus: event => { if (!pointerFocus.current && event.target.matches('a:focus-visible')) setStarted(true) },
    onKeyDownCapture: event => { if (event.key === 'Shift') start() },
    onPointerDownCapture: event => {
      if (event.pointerType !== 'mouse' || event.button === 2) start()
      else pointerFocus.current = true
    },
    onPointerUpCapture: () => { pointerFocus.current = false },
    onPointerCancelCapture: () => { pointerFocus.current = false },
    onContextMenuCapture: start,
  } : {
    'data-state': 'closed',
    ...(hintOnly ? {
      onPointerDownCapture: event => { pointerFocus.current = event.pointerType === 'touch' },
    } : {
      onClickCapture: start, onKeyDownCapture: start, onContextMenuCapture: start,
      onPointerDownCapture: start, onPointerMoveCapture: start,
    }),
    onBlur: () => { pointerFocus.current = false; pending.current = undefined },
    onFocus: event => {
      // Touch focus follows pointerup, just before the click would dismiss the hint.
      if (pointerFocus.current && !event.currentTarget.matches(':focus-visible')) return
      pending.current = props => props.onFocus?.(event)
      setStarted(true)
    },
    onPointerEnter: event => {
      if (hintOnly && event.pointerType === 'touch') return
      // Start the tooltip delay after Strict Mode has replayed mount effects.
      let move: TriggerProps['onPointerMove']
      pending.current = props => { move = props.onPointerMove }
      start()
      move?.(event)
    },
  }
  const Trigger = trigger.type
  return <><Trigger {...trigger.props} {...(bound ?? cold)}/>{menu}</>
}
