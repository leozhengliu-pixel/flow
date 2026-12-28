import type { IssueUpdateInput } from '@/types/flow'
import { useCallback, useEffect, useRef, useState } from 'react'
import { recordTitleDuringLogout } from '@/lib/api'
import { keepTitleRecovery, readTitleRecovery } from '@/lib/issue-title-recovery'
import { ApiError, currentWriteSession, sessionWrite } from '@/lib/api-client'
import { newWriteHold, registerSessionEditor } from '@/lib/session-cache-registry'
import { useLatestRef } from '@/hooks/use-latest-ref'
import type { IssueSaveState } from '../issue-header'

const titleDrafts = new WeakMap<AbortSignal, Map<string, Pending['send']>>()
type Pending = { input: IssueUpdateInput; session: AbortSignal; send: () => Promise<void>; hold?: Promise<void>; admitted?: Pending }

export function useIssueAutosave(onSave: (input: IssueUpdateInput) => Promise<void>, delay = 600, recoveryKey?: string, visibleTitle?: () => string | undefined) {
  const [state, setState] = useState<IssueSaveState>('idle')
  const visible = useLatestRef(visibleTitle)
  const saveRef = useLatestRef(onSave)
  const pendingRef = useRef<Pending | null>(null)
  const stage = useCallback((input: IssueUpdateInput) => {
    const session = currentWriteSession()
    const pending: Pending = { input, session, send: sessionWrite(() => saveRef.current(input), session, true), hold: newWriteHold() }
    // A held edit can replace other held typing, but the queued save still has to finish.
    const previous = pendingRef.current
    if (pending.hold && previous) pending.admitted = previous.hold ? previous.admitted : previous
    if (recoveryKey && input.title !== undefined) {
      const drafts = titleDrafts.get(session) ?? new Map<string, Pending['send']>()
      titleDrafts.set(session, drafts.set(recoveryKey, pending.send))
    }
    pendingRef.current = pending
    void pending.hold?.then(() => { pending.hold = undefined })
  }, [saveRef, recoveryKey])
  const timerRef = useRef<number | undefined>(undefined)
  const drainRef = useRef<Promise<boolean> | null>(null)
  const mountedRef = useRef(true)
  const endedRef = useRef(false)
  const idleTimerRef = useRef<number | undefined>(undefined)

  const flush = useCallback(function flush(): Promise<boolean> {
    window.clearTimeout(timerRef.current)
    if (endedRef.current) return Promise.resolve(false)
    if (drainRef.current) return drainRef.current
    if (!pendingRef.current) return Promise.resolve(true)

    const drain = (async () => {
      while (!endedRef.current && pendingRef.current) {
        const pending: Pending = pendingRef.current
        const { input, send, hold, session } = pending.admitted ?? pending
        if (hold) {
          // A later edit resumes after Cancel, outside the drain sign-out is awaiting.
          void hold.then(() => { if (pendingRef.current?.send === send) void flush() })
          return false
        }
        if (pending.admitted) pending.admitted = undefined
        else pendingRef.current = null
        if (mountedRef.current) setState('saving')
        const key = input.title !== undefined ? recoveryKey : undefined
        const drafts = titleDrafts.get(session)
        // A reopened preview can supersede this draft before either debounce fires.
        if (key && drafts?.get(key) !== send) continue
        const previous = key && readTitleRecovery(key)
        try {
          await send()
        } catch (error) {
          const newer = pendingRef.current as Pending | null
          if (endedRef.current || session.aborted || (key && drafts?.get(key) !== (newer?.send ?? send))) return false
          const conflict = error instanceof ApiError && error.status === 409
          if (input.title !== undefined && (conflict || !mountedRef.current)) {
            const latest = newer?.input.title ?? input.title
            if (mountedRef.current && latest !== input.title && latest === visible.current?.()) {
              window.clearTimeout(timerRef.current)
              timerRef.current = window.setTimeout(() => void flush(), delay)
              return false
            }
            pendingRef.current = null
            if (key) drafts?.delete(key)
            const saved = conflict ? (error.current as { title?: string })?.title : undefined
            const current = key && readTitleRecovery(key)
            if (key && latest !== saved && (!current || current === previous)) keepTitleRecovery(key, latest)
            if (mountedRef.current) setState('idle')
            return false
          }
          stage({ ...input, ...newer?.input })
          if (mountedRef.current) setState('error')
          return false
        } finally {
          if (key && drafts?.get(key) === send) drafts.delete(key)
        }
      }

      if (mountedRef.current) {
        setState('saved')
        window.clearTimeout(idleTimerRef.current)
        idleTimerRef.current = window.setTimeout(() => setState('idle'), 900)
      }
      return true
    })().finally(() => {
      drainRef.current = null
    })
    drainRef.current = drain
    return drain
  }, [stage, recoveryKey, visible, delay])

  const schedule = useCallback((input: IssueUpdateInput) => {
    if (endedRef.current) return
    if (recoveryKey && input.title !== undefined) recordTitleDuringLogout(recoveryKey, input.title)
    stage({ ...pendingRef.current?.input, ...input })
    window.clearTimeout(timerRef.current)
    window.clearTimeout(idleTimerRef.current)
    setState('saving')
    timerRef.current = window.setTimeout(() => void flush(), delay)
  }, [delay, flush, stage, recoveryKey])

  useEffect(() => {
    mountedRef.current = true
    const unregister = registerSessionEditor(flush, () => {
      endedRef.current = true
      const pending = pendingRef.current
      if (pending && recoveryKey && titleDrafts.get(pending.session)?.get(recoveryKey) === pending.send) titleDrafts.get(pending.session)?.delete(recoveryKey)
      window.clearTimeout(timerRef.current)
      pendingRef.current = null
    }, undefined, () => !!(pendingRef.current || drainRef.current))
    return () => {
      unregister()
      mountedRef.current = false
      window.clearTimeout(timerRef.current)
      window.clearTimeout(idleTimerRef.current)
      void flush()
    }
  }, [flush, recoveryKey])

  return { state, schedule, flush, retry: flush }
}
