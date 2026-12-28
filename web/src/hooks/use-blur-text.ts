import { useRef, useState, type ChangeEvent, type KeyboardEvent } from 'react'

type Field = HTMLInputElement | HTMLTextAreaElement

/** Keep edits through refreshes. After blur, let the next saved value replace the submitted text. */
export function useBlurText(value: string, commit: (next: string) => void, allowEmpty = false, done?: () => void) {
  const [edit, setEdit] = useState<{ text: string; submittedAgainst?: string }>()
  const cancelled = useRef(false)
  if (edit && (edit.text === value || (edit.submittedAgainst !== undefined && edit.submittedAgainst !== value))) setEdit(undefined)
  return {
    value: edit?.text ?? value,
    onChange: (event: ChangeEvent<Field>) => setEdit({ text: event.currentTarget.value.replace(/\n/g, ' ') }),
    onBlur: () => {
      const next = edit?.text.trim()
      if (cancelled.current || next === value || (!allowEmpty && !next)) setEdit(undefined)
      else if (next !== undefined) { setEdit({ text: next, submittedAgainst: value }); commit(next) }
      cancelled.current = false
      done?.()
    },
    onKeyDown: (event: KeyboardEvent<Field>) => {
      if (event.nativeEvent.isComposing || (event.key !== 'Enter' && event.key !== 'Escape')) return
      event.preventDefault()
      cancelled.current = event.key === 'Escape'
      event.currentTarget.blur()
    },
  }
}
