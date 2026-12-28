const compositionKeys = new Set(['Enter', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Tab', 'Escape', 'Backspace'])

// Capture before window shortcuts, document dismissal and portaled menu handlers.
// Keep the browser's default action so the input method can finish the edit.
export function listenForCompositionKeys() {
  function keepCompositionKeys(event: KeyboardEvent) {
    if (!event.isComposing && event.keyCode !== 229) return
    if (!compositionKeys.has(event.key) && !/^\d$/.test(event.key) && !/^Digit\d$/.test(event.code)) return

    const target = event.target
    if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement) {
      if (target.readOnly || target.disabled) return
      if (target instanceof HTMLInputElement && !['text', 'search', 'number', 'email', 'url', 'tel', 'password'].includes(target.type)) return
    } else {
      const editor = target instanceof Element && target.closest('[contenteditable]')
      if (!editor || editor.getAttribute('contenteditable') === 'false') return
    }
    event.stopImmediatePropagation()
  }
  window.addEventListener('keydown', keepCompositionKeys, true)
  return () => window.removeEventListener('keydown', keepCompositionKeys, true)
}
