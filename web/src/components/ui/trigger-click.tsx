import type { ComponentProps } from 'react'
import { flushSync } from 'react-dom'
import type { Trigger } from '@radix-ui/react-dropdown-menu'
export function withTriggerClick(Primitive: typeof Trigger, select = false) {
  return function ClickTrigger({ onClick, ...props }: ComponentProps<typeof Primitive>) {
    return <Primitive {...props} onClick={event => {
      const button = event.currentTarget
      if (event.detail !== 0) return onClick?.(event)
      // Let the trigger's own click (including an asChild handler) open a controlled menu first.
      const closed = button.matches('[aria-expanded="false"], [data-state="closed"]:not([aria-expanded])')
      flushSync(() => onClick?.(event))
      // Select's native click path depends on the last pointer type. Use only Enter for this click.
      if (select) event.preventDefault()
      if (!closed || !button.isConnected || button.matches(':disabled, [data-disabled], [aria-disabled="true"], [aria-expanded="true"], [data-state="open"]')) return
      // The menu tracks keyboard input during capture to decide where to move focus.
      button.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }))
    }}/>
  }
}
