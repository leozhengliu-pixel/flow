import { useLayoutEffect, useMemo, useRef, useState, type HTMLAttributes, type ReactElement } from 'react'
import { flushSync } from 'react-dom'

type TriggerProps = HTMLAttributes<HTMLElement> & { 'data-state'?: string }

function compose<E>(child: ((event: E) => void) | undefined, handler?: (event: E) => void) {
  return child && handler ? (event: E) => { child(event); handler(event) } : child ?? handler
}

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
  const menu = useMemo(() => active && children(<BindTrigger {...trigger.props}
    onFocus={undefined} onPointerMove={undefined} bind={setBound}/>), [active, children, trigger])
  // Only replay menu handlers, after the real trigger has received its composed ref.
  useLayoutEffect(() => {
    if (!bound) return
    const first = pending.current
    pending.current = undefined
    first?.(bound)
  }, [bound])

  // Mount during capture so the original event bubbles through the menu handlers.
  const start = () => flushSync(() => setStarted(true))
  const cold: TriggerProps = {
    'data-state': 'closed',
    ...(trigger.props['aria-haspopup'] === 'menu' && { 'aria-expanded': false }),
    onClickCapture: compose(trigger.props.onClickCapture, start),
    onKeyDownCapture: compose(trigger.props.onKeyDownCapture, start),
    onContextMenuCapture: compose(trigger.props.onContextMenuCapture, start),
    onPointerDownCapture: compose(trigger.props.onPointerDownCapture, start),
    onPointerMoveCapture: compose(trigger.props.onPointerMoveCapture, start),
    onBlur: event => { pending.current = undefined; trigger.props.onBlur?.(event) },
    onFocus: event => {
      pending.current = props => props.onFocus?.(event)
      setStarted(true)
    },
    onPointerEnter: event => {
      trigger.props.onPointerEnter?.(event)
      // Start the tooltip delay after Strict Mode has replayed mount effects.
      let move: TriggerProps['onPointerMove']
      pending.current = props => { move = props.onPointerMove }
      start()
      move?.(event)
    },
  }
  const Trigger = trigger.type
  const props = bound ?? cold
  return <><Trigger {...trigger.props} {...props}
    onFocus={compose(trigger.props.onFocus, props.onFocus)}
    onPointerMove={compose(trigger.props.onPointerMove, props.onPointerMove)}
    onPointerCancel={compose(props.onPointerCancel ?? trigger.props.onPointerCancel, () => {
      // A closed tooltip otherwise keeps waiting for pointerup after cancellation.
      if (!open && bound?.['data-state'] === 'closed') { setStarted(false); setBound(undefined) }
    })}/>{menu}</>
}
