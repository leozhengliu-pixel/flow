import type { ComponentProps } from 'react'
import { flushSync } from 'react-dom'
import type { Trigger } from '@radix-ui/react-dropdown-menu'
const clickKeys = new WeakSet<Event>()
const released = new WeakSet<EventTarget>()
const spaceReleased = new WeakSet<EventTarget>()
export function withTriggerClick(Primitive: typeof Trigger, select = false) {
  return function ClickTrigger({ onClick, ...props }: ComponentProps<typeof Primitive>) {
    return <Primitive {...props} onKeyDown={event => {
      if (clickKeys.has(event.nativeEvent)) event.stopPropagation()
      props.onKeyDown?.(event)
    }} onKeyUp={select ? event => {
      const button = event.currentTarget
      // A typeahead space can produce a button click as the default action of keyup.
      if (event.target === button && event.key === ' ') { spaceReleased.add(button); setTimeout(() => spaceReleased.delete(button), 0) }
      props.onKeyUp?.(event)
    } : props.onKeyUp} onPointerUp={event => {
      const button = event.currentTarget
      if (button.labels?.length) { released.add(button); setTimeout(() => released.delete(button), 0) }
      props.onPointerUp?.(event)
    }} onClick={event => {
      const button = event.currentTarget
      if (!event.nativeEvent.composedPath().includes(button)) { onClick?.(event); if (select) event.preventDefault(); return }
      if (event.detail === 0 && spaceReleased.delete(button)) return onClick?.(event)
      if (event.detail !== 0 && (!button.labels?.length || released.has(button))) return onClick?.(event)
      // Let the trigger's own click (including an asChild handler) open a controlled menu first.
      const closed = button.matches('[aria-expanded="false"], [data-state="closed"]:not([aria-expanded])')
      flushSync(() => onClick?.(event))
      // Select's native click path depends on the last pointer type. Use only Enter for this click.
      if (select && event.defaultPrevented) return
      if (select) event.preventDefault()
      if (!closed || !button.isConnected || button.matches(':disabled, [data-disabled], [aria-disabled="true"], [aria-expanded="true"], [data-state="open"]')) return
      // The menu tracks keyboard input during capture to decide where to move focus.
      const enter = new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true })
      flushSync(() => { clickKeys.add(enter); button.dispatchEvent(enter) })
      const menu = button.ownerDocument.getElementById(button.getAttribute('aria-controls') ?? '')
      if (menu?.querySelector('.is-hidden :focus:not([data-keep-focus])')) menu.querySelector<HTMLElement>('[role^=menuitem]:not([data-disabled])')?.focus({ preventScroll: true })
    }}/>
  }
}
