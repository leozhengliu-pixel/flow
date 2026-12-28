import { createContext, useContext, useLayoutEffect, useRef, useState, type ChangeEvent, type KeyboardEvent } from 'react'
import { beginOverviewSave, discardOverviewRecovery, readOverviewRecovery } from '@/lib/issue-title-recovery'

export const OverviewRecovery = createContext<{ scope?: string; updatedAt?: string }>({})
const recoveries = new Set<(key: string, text: string) => void>()
type Field = HTMLInputElement | HTMLTextAreaElement
type Options = { allowEmpty?: boolean; blurOnEnter?: boolean; escape?: 'save' | 'cancel'; done?: () => void }

/** A completed save can precede the record refresh. Show its text until the next server revision. */
export function useBlurDraft(value: string, commit: (next: string) => Promise<unknown>, format = (text: string) => text.trim(), setEdit?: (text: string | undefined) => void, field?: string) {
  const { scope, updatedAt } = useContext(OverviewRecovery)
  const key = scope && field ? 'overview:' + scope + ':' + field : undefined
  const [recovered, setRecovered] = useState(() => key && readOverviewRecovery(key))
  const raw = useRef(recovered)
  const revision = useRef(0)
  const refused = useRef(recovered === undefined ? undefined : 0)
  const pending = useRef<{ text: string; revision: number } | undefined>(undefined)
  const [accepted, setAccepted] = useState<{ source: string; updatedAt?: string; text: string }>()
  const current = accepted?.source === value && accepted.updatedAt === updatedAt
  if (accepted && !current) setAccepted(undefined)
  const saved = current ? accepted.text : value

  useLayoutEffect(() => {
    if (!key) return
    const recover = (changed: string, text: string) => {
      if (changed !== key || revision.current || raw.current !== undefined) return
      raw.current = text; refused.current = 0; setRecovered(text)
    }
    recoveries.add(recover)
    return () => { recoveries.delete(recover) }
  }, [key])
  const onChange = (text?: string) => {
    if (recovered !== undefined) setRecovered(undefined)
    if (key && text === undefined) discardOverviewRecovery(key)
    revision.current++
    raw.current = text
    setEdit?.(text)
  }
  const onBlur = () => {
    if (raw.current === undefined) return
    const text = format(raw.current)
    if (pending.current?.text === text) {
      // The running save covers this edit too, so its answer releases the text.
      pending.current.revision = revision.current
      return
    }
    if (!pending.current && refused.current !== revision.current && text === saved) return onChange(undefined)
    const request = { text, revision: revision.current }
    const finish = key ? beginOverviewSave(key, request, raw.current) : undefined
    pending.current = request
    void Promise.resolve(commit(text)).then(result => {
      if (pending.current !== request) return
      finish?.(true)
      setRecovered(undefined)
      pending.current = undefined
      // Team writes return the accepted field before the directory refresh.
      setAccepted({ source: value, updatedAt, text: typeof result === 'string' ? result : text })
      if (revision.current === request.revision) raw.current = undefined
      setEdit?.(raw.current)
    }, () => {
      if (pending.current !== request) return
      pending.current = undefined
      const lost = finish?.(false)
      if (key && lost !== undefined && revision.current === request.revision) for (const recover of recoveries) recover(key, lost)
      refused.current = request.revision
      setEdit?.(raw.current)
    })
  }
  return { value: recovered ?? saved, blurDraft: () => recovered !== undefined && !setEdit && !revision.current ? null : raw.current, onChange, onBlur }
}

export function useBlurText(value: string, commit: (next: string) => Promise<unknown>, { allowEmpty, blurOnEnter, escape, done }: Options = {}) {
  const [edit, setEdit] = useState<string>()
  const draft = useBlurDraft(value, commit, text => text.replace(/\n/g, ' ').trim(), setEdit, done ? undefined : allowEmpty ? 'summary' : 'name')
  const cancelled = useRef(false)
  return {
    value: edit ?? draft.value,
    onChange: (event: ChangeEvent<Field>) => draft.onChange(event.currentTarget.value),
    onBlur: () => {
      if (cancelled.current || (!allowEmpty && draft.blurDraft()?.trim() === '')) draft.onChange(undefined)
      draft.onBlur()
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
