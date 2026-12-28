import { useLayoutEffect, useRef, useState, type ChangeEvent, type KeyboardEvent } from 'react'

type Field = HTMLInputElement | HTMLTextAreaElement
type Options = { allowEmpty?: boolean; blurOnEnter?: boolean; escape?: 'save' | 'cancel'; done?: () => void }

/** Only a matching saved value acknowledges a submission. A newer edit may already be in the field. */
export function useBlurDraft(value: string, commit: (next: string) => unknown, trim = true, setEdit?: (text: string | undefined) => void) {
  const blurDraft = useRef<string | undefined>(undefined)
  const submitted = useRef<{ text: string } | undefined>(undefined)
  useLayoutEffect(() => {
    if (submitted.current?.text !== value) return
    submitted.current = undefined
    if (blurDraft.current === value) {
      blurDraft.current = undefined
      setEdit?.(undefined)
    }
  }, [value, setEdit])
  return {
    blurDraft,
    onChange: (text?: string) => {
      blurDraft.current = trim ? text?.trim() : text
      setEdit?.(text)
    },
    onBlur: () => {
      const text = blurDraft.current
      if (text === undefined || text === submitted.current?.text) return
      if (!submitted.current && text === value) { blurDraft.current = undefined; return }
      const request = { text }
      submitted.current = request
      void Promise.resolve(commit(text)).catch(() => {
        if (submitted.current === request) submitted.current = undefined
      })
    },
  }
}

export function useBlurText(value: string, commit: (next: string) => unknown, { allowEmpty, blurOnEnter, escape, done }: Options = {}) {
  const [edit, setEdit] = useState<string>()
  const draft = useBlurDraft(value, commit, true, setEdit)
  const cancelled = useRef(false)
  return {
    value: edit ?? value,
    onChange: (event: ChangeEvent<Field>) => draft.onChange(event.currentTarget.value.replace(/\n/g, ' ')),
    onBlur: () => {
      if (cancelled.current || (!allowEmpty && draft.blurDraft.current === '')) draft.onChange(undefined)
      draft.onBlur()
      if (edit !== draft.blurDraft.current) setEdit(draft.blurDraft.current)
      cancelled.current = false
      done?.()
    },
    onKeyDown: (event: KeyboardEvent<Field>) => {
      if (event.nativeEvent.isComposing) return
      if (event.key === 'Enter' && blurOnEnter) {
        if (event.currentTarget instanceof HTMLTextAreaElement) event.preventDefault()
        event.currentTarget.blur()
      }
      if (event.key === 'Escape' && escape) {
        cancelled.current = escape === 'cancel'
        event.currentTarget.blur()
        setEdit(undefined)
      }
    },
  }
}
