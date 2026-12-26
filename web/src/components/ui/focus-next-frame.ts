/** Keep a newer focus choice. Replacing a field can leave focus on the body or the dialog itself. */
export function focusNextFrame(target: () => HTMLElement | null | undefined, trigger?: HTMLElement | null) {
  const previous = document.activeElement
  const frame = requestAnimationFrame(() => {
    const next = target()
    if (!next?.isConnected) return
    const active = document.activeElement
    const dialog = next.closest('[role="dialog"]')
    if (dialog?.getAttribute('data-state') === 'closed') return
    if (active === previous || active === trigger || active === dialog || (active === document.body && !previous?.isConnected)) next.focus()
  })
  return () => cancelAnimationFrame(frame)
}
