import { createContext, useContext, useLayoutEffect, useRef } from 'react'
import { currentWorkspaceKey, currentWriteSession } from '@/lib/api-client'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useServerDraft } from '@/hooks/use-server-draft'

type Edit = { text: string; changed: boolean; accepted?: boolean; preceding?: string }
export const SettingsTeamScope = createContext<() => boolean>(() => true)
type Session = { pending?: string; queued?: () => void; saved?: string }

// An edit has its own identity even when it restores the snapshot preceding a pending write.
export function useSettingsText(server: string, scope: string, save: (text: string) => Promise<unknown>, trim = false) {
  const [draft, setDraft] = useServerDraft<string | Edit>(server)
  const sameTeam = useContext(SettingsTeamScope)
  const active = useRef<Session>({})
  useResetOnChange([scope], () => setDraft(server))
  useResetOnChange([server], () => {
    if (typeof draft === 'string') return
    // A matching reply for an earlier blur does not confirm a new edit.
    if (draft.changed && draft.preceding === server) return
    if (draft.text === server || draft.accepted && server !== draft.preceding) setDraft(server)
  })
  useLayoutEffect(() => { active.current = {} }, [scope])
  useLayoutEffect(() => () => {
    // Let navigation commit the new scope before sending the last blur.
    const next = active.current.queued
    active.current.queued = undefined
    if (next) queueMicrotask(next)
  }, [])
  useLayoutEffect(() => { active.current.saved = server }, [server, scope])
  const value = typeof draft === 'string' ? draft : draft.text
  const onChange = (text: string) => setDraft({ text, changed: true, preceding: active.current.pending })
  const onBlur = () => {
    if (typeof draft === 'string' || !draft.changed) return
    const text = trim ? value.trim() : value
    const sent = { text: value, changed: false }
    setDraft(sent)
    const session = active.current, owner = currentWriteSession(), workspace = currentWorkspaceKey()
    const preceding = session.pending
    const submit = async () => {
      if (preceding !== undefined && (owner.aborted || currentWorkspaceKey() !== workspace || !sameTeam())) return
      const unchanged = text === (session.pending ?? session.saved)
      session.pending = text
      const ok = unchanged || await save(text)
      if (active.current !== session) return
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
