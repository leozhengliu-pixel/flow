import { useState } from 'react'

// Switching list trees unmounts the row, including editors and menus rendered through portals.
export function useWindowedRows(preferred: boolean) {
  const [held, setHeld] = useState<boolean>()
  const windowed = held ?? preferred
  const focus = {
    onFocusCapture: () => setHeld(windowed),
    onBlurCapture: () => setHeld(undefined),
  }
  return { windowed, focus }
}
