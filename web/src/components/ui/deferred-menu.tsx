import { useLayoutEffect, useMemo, useRef, useState, type HTMLAttributes, type ReactElement } from 'react'
import { flushSync } from 'react-dom'

const startupEvents = ['onClick', 'onClickCapture', 'onContextMenuCapture', 'onKeyDownCapture', 'onKeyUpCapture',
  'onPointerDownCapture', 'onPointerMoveCapture', 'onPointerEnter', 'onBlur'] as const
type TriggerProps = HTMLAttributes<HTMLElement> & { 'data-state'?: string }

type TriggerEvent = React.SyntheticEvent<HTMLElement>
const dispatch = (event: TriggerEvent, child?: React.EventHandler<TriggerEvent>, handler?: React.EventHandler<TriggerEvent>) => { child?.(event); handler?.(event) }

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
  const endPress = useRef<() => void>(undefined)
  useLayoutEffect(() => () => endPress.current?.(), [])
  const keyboardMenu = useRef(false)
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
  const cold: TriggerProps = onFirstClick ? {
    'data-state': 'closed',
    onClick: event => { if (!event.defaultPrevented) onFirstClick() },
  } : contextMenu ? {
    'data-state': 'closed',
    onFocus: ({ target }) => {
      if (target.matches('button:not([aria-haspopup])') || (!pointerFocus.current && target.matches('a:focus-visible'))) setStarted(true)
    },
    onKeyDownCapture: ({ key, shiftKey }) => { keyboardMenu.current = key === 'ContextMenu' || (shiftKey && key === 'F10') },
    // The browser can dispatch contextmenu as the default action of keyup.
    onKeyUpCapture: () => { if (keyboardMenu.current) setTimeout(() => { keyboardMenu.current = false }, 0) },
    onBlur: () => { keyboardMenu.current = false },
    onPointerDownCapture: ({ currentTarget, pointerType, button }) => {
      keyboardMenu.current = false
      if (pointerType !== 'mouse' || button === 2) return start()
      endPress.current?.()
      pointerFocus.current = true
      const press = new AbortController()
      const release = () => { pointerFocus.current = false; press.abort(); endPress.current = undefined }
      endPress.current = release
      currentTarget.ownerDocument.defaultView?.addEventListener('blur', release, { signal: press.signal })
      const options = { capture: true, signal: press.signal }
      currentTarget.ownerDocument.addEventListener('pointerup', release, options)
      currentTarget.ownerDocument.addEventListener('pointercancel', release, options)
    },
    onContextMenuCapture: ({ currentTarget: row }) => {
      start()
      // The opening key passed document capture before this menu mounted.
      if (!keyboardMenu.current) return
      keyboardMenu.current = false
      row.ownerDocument.addEventListener('focusin', ({ target }) => {
        if (row.dataset.state !== 'open' || !(target instanceof HTMLElement) || target.role !== 'menu') return
        target.querySelector<HTMLElement>('[role^=menuitem]:not([data-disabled])')?.focus({ preventScroll: true })
      }, { once: true, signal: AbortSignal.timeout(0) })
    },
  } : {
    'data-state': 'closed',
    ...(trigger.props['aria-haspopup'] === 'menu' && { 'aria-expanded': false }),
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
  const startup: TriggerProps = {}
  if (!bound) for (const key of startupEvents) if (trigger.props[key]) {
    startup[key] = (event: TriggerEvent) => dispatch(event, trigger.props[key], cold[key])
  }
  const Trigger = trigger.type
  return <><Trigger {...trigger.props} {...(bound ?? cold)} {...startup}
    onFocus={(event: React.FocusEvent<HTMLElement>) => dispatch(event, trigger.props.onFocus, (bound ?? cold).onFocus)}
    onPointerMove={trigger.props.onPointerMove ? (event: React.PointerEvent<HTMLElement>) => dispatch(event, trigger.props.onPointerMove, bound?.onPointerMove) : bound?.onPointerMove}
    onPointerCancel={(event: React.PointerEvent<HTMLElement>) => {
      (bound ?? trigger.props).onPointerCancel?.(event)
      if (hintOnly) pointerFocus.current = false
      // A closed tooltip otherwise keeps waiting for pointerup after cancellation.
      if (!contextMenu && !open && bound?.['data-state'] === 'closed') { setStarted(false); setBound(undefined) }
    }}/>{menu}</>
}
