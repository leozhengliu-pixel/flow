const compositionKeys = new Set(['Enter', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Tab', 'Escape', 'Backspace'])
// Safari sends the confirming keydown right after compositionend.
const trailingKeyMs = 50

// Capture before window shortcuts, document dismissal and portaled menu handlers.
// Keep the browser's default action so the input method can finish the edit.
export function listenForCompositionKeys() {
  let active: EventTarget | null = null, ended: WeakRef<EventTarget> | null = null, endedAt = 0
  const start = (event: Event) => {
    active = event.target; ended = null
    window.addEventListener('compositionend', leave, true)
    window.addEventListener('focusout', leave, true)
  }
  const leave = (event?: Event) => {
    active = ended = null
    if (event?.type === 'compositionend' && event.target) {
      const field = new WeakRef(event.target)
      ended = field; endedAt = event.timeStamp
      event.target.addEventListener('focusout', () => { if (ended === field) ended = null },
        { capture: true, once: true, signal: AbortSignal.timeout(trailingKeyMs) })
    }
    window.removeEventListener('compositionend', leave, true)
    window.removeEventListener('focusout', leave, true)
  }
  function keepCompositionKeys(event: KeyboardEvent) {
    const target = event.target
    // Phone keyboards can report 229 for every key, also outside a composition: those keys are ordinary ones.
    const composing = event.isComposing || event.keyCode === 229
      && (target === active || target === ended?.deref() && event.timeStamp - endedAt <= trailingKeyMs)
    ended = null
    if (!composing) return
    if (!compositionKeys.has(event.key) && !/^\d$/.test(event.key) && !/^Digit\d$/.test(event.code)) return

    if (target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement) {
      if (target.readOnly || target.disabled) return
      if (target instanceof HTMLInputElement && !['text', 'search', 'number', 'email', 'url', 'tel', 'password'].includes(target.type)) return
    } else {
      const editor = target instanceof Element && target.closest('[contenteditable]')
      if (!editor || editor.getAttribute('contenteditable') === 'false') return
    }
    event.stopImmediatePropagation()
  }
  const listeners = [['compositionstart', start], ['keydown', keepCompositionKeys]] as [string, EventListener][]
  for (const [name, listener] of listeners) window.addEventListener(name, listener, true)
  return () => { leave(); for (const [name, listener] of listeners) window.removeEventListener(name, listener, true) }
}
