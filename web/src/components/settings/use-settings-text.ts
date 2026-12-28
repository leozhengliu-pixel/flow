import { useLayoutEffect, useRef } from 'react'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useServerDraft } from '@/hooks/use-server-draft'

type Edit = { text: string; changed: boolean; accepted?: boolean; preceding?: string }
type Session = { active: boolean; pending?: string; queued?: () => void; saved?: string }

// An edit has its own identity even when it restores the snapshot preceding a pending write.
export function useSettingsText(server: string, scope: string, save: (text: string) => Promise<unknown>, trim = false) {
  const [draft, setDraft] = useServerDraft<string | Edit>(server)
  const active = useRef<Session>({ active: true })
  useResetOnChange([scope], () => setDraft(server))
  useResetOnChange([server], () => {
    if (typeof draft !== 'string' && (draft.text === server || draft.accepted && server !== draft.preceding)) setDraft(server)
  })
  useLayoutEffect(() => {
    const session = active.current = { active: true } as Session
    return () => { session.active = false }
  }, [scope])
  useLayoutEffect(() => { active.current.saved = server }, [server, scope])
  const value = typeof draft === 'string' ? draft : draft.text
  const onChange = (text: string) => setDraft({ text, changed: true })
  const onBlur = () => {
    if (typeof draft === 'string' || !draft.changed) return
    const text = trim ? value.trim() : value
    const sent = { text: value, changed: false }
    setDraft(sent)
    const session = active.current
    const preceding = session.pending
    const submit = async () => {
      if (text === session.saved) {
        setDraft(current => current === sent ? text : current)
        return
      }
      session.pending = text
      const ok = await save(text)
      if (!session.active) return
      if (ok !== false) {
        session.saved = text
        setDraft(current => current === sent ? { ...sent, text, accepted: true, preceding } : current)
      }
      session.pending = undefined
      const next = session.queued
      session.queued = undefined
      next?.()
    }
    if (session.pending !== undefined) session.queued = submit
    else void submit()
  }
  return { value, onChange, onBlur, confirmed: typeof draft === 'string' || draft.accepted === true }
}
