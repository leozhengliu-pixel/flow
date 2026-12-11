import { useCallback, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import { useLatestRef } from '@/hooks/use-latest-ref'

/**
 * The app's open state for the issue composer.
 *
 * The composer closes itself at the create receipt as a transition (the app redraw must not hold the toast or the
 * composer's removal). Until that transition commits, the committed state still says "open". A reopen in that
 * window (V, C, Q, a command) must not be dropped as "already open", and must not be folded into the pending close
 * either: the composer only starts a fresh session when it sees `open` go false then true. So a reopen during a
 * pending close commits the close first.
 *
 * Returns `[open, setOpen, isOpen]`; `isOpen()` is false once a close has been requested, even before it commits.
 */
export function useComposerOpen(): [boolean, (next: boolean) => void, () => boolean] {
  const [open, setOpenState] = useState(false)
  const openRef = useLatestRef(open)
  const closing = useRef(false)
  const setOpen = useCallback((next: boolean) => {
    if (next && closing.current && openRef.current) flushSync(() => setOpenState(false))
    closing.current = !next
    setOpenState(next)
  }, [openRef])
  const isOpen = useCallback(() => openRef.current && !closing.current, [openRef])
  return [open, setOpen, isOpen]
}
