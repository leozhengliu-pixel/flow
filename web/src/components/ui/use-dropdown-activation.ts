import { useState, type MouseEvent } from 'react'

export function useDropdownActivation() {
  const [open, setOpen] = useState(false)
  // Pointer and key presses already open the menu before click.
  const onClick = ({ detail }: MouseEvent) => { if (detail === 0 && !open) setOpen(true) }
  return [open, setOpen, onClick] as const
}
