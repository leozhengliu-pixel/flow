const compositionKeys = new Set(['Enter', 'ArrowUp', 'ArrowDown', 'ArrowLeft', 'ArrowRight', 'Tab', 'Escape', 'Backspace'])
// Safari sends the confirming keydown right after compositionend.
const trailingKeyMs = 50

// Capture before window shortcuts, document dismissal and portaled menu handlers.
// Keep the browser's default action so the input method can finish the edit.
export function listenForCompositionKeys() {
  let active: EventTarget | null = null, ended: EventTarget | null = null, endedAt = 0
  const start = (event: Event) => { active = event.target; ended = null }
  const end = (event: Event) => { active = null; ended = event.target; endedAt = event.timeStamp }
  const leave = () => { active = ended = null }
  function keepCompositionKeys(event: KeyboardEvent) {
    const target = event.target
    // Phone keyboards can report 229 for every key, also outside a composition: those keys are ordinary ones.
    const composing = event.isComposing || event.keyCode === 229
      && (target === active || target === ended && event.timeStamp - endedAt <= trailingKeyMs)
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
  const listeners = [['compositionstart', start], ['compositionend', end], ['focusout', leave], ['keydown', keepCompositionKeys]] as [string, EventListener][]
  for (const [name, listener] of listeners) window.addEventListener(name, listener, true)
  return () => { for (const [name, listener] of listeners) window.removeEventListener(name, listener, true) }
}
