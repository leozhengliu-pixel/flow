import { useLayoutEffect, useMemo, useRef, useState, type HTMLAttributes, type ReactElement } from 'react'
import { flushSync } from 'react-dom'

type TriggerProps = HTMLAttributes<HTMLElement> & { 'data-state'?: string }

// Receive the merged asChild handlers, ref and accessibility attributes without
// moving the real trigger under a new parent during a tap or keyboard focus.
function BindTrigger({ bind, ...props }: TriggerProps & { bind: (props: TriggerProps) => void }) {
  useLayoutEffect(() => { bind(props) })
  return null
}

export function DeferredMenu({ trigger, open, children }: {
  trigger: ReactElement<TriggerProps>
  open?: boolean
  children: (slot: ReactElement) => ReactElement
}) {
  const [started, setStarted] = useState(false)
  const [bound, setBound] = useState<TriggerProps>()
  const pending = useRef<(props: TriggerProps) => void>(undefined)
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
  const cold: TriggerProps = {
    'data-state': 'closed',
    onClickCapture: start, onKeyDownCapture: start, onContextMenuCapture: start,
    onPointerDownCapture: start, onPointerMoveCapture: start,
    onBlur: () => { pending.current = undefined },
    onFocus: event => {
      // React clears the current target after dispatch, before the bound handler runs.
      const target = event.currentTarget
      pending.current = props => {
        event.currentTarget = target
        props.onFocus?.(event)
      }
      setStarted(true)
    },
    onPointerEnter: event => {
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
