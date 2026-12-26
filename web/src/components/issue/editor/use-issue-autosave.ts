import type { IssueUpdateInput } from '@/types/flow'
import { useCallback, useEffect, useRef, useState } from 'react'
import { sessionWrite } from '@/lib/api-client'
import { newWriteHold, registerSessionEditor } from '@/lib/session-cache-registry'
import { useLatestRef } from '@/hooks/use-latest-ref'
import type { IssueSaveState } from '../issue-header'

type Pending = { input: IssueUpdateInput; send: () => Promise<void>; hold?: Promise<void> }

export function useIssueAutosave(onSave: (input: IssueUpdateInput) => Promise<void>, delay = 600) {
  const [state, setState] = useState<IssueSaveState>('idle')
  const saveRef = useLatestRef(onSave)
  const pendingRef = useRef<Pending | null>(null)
  const stage = useCallback((input: IssueUpdateInput) => {
    const pending: Pending = { input, send: sessionWrite(() => saveRef.current(input), undefined, true), hold: newWriteHold() }
    pendingRef.current = pending
    void pending.hold?.then(() => { pending.hold = undefined })
  }, [saveRef])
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
        const { input, send, hold } = pendingRef.current
        if (hold) {
          // A later edit resumes after Cancel, outside the drain sign-out is awaiting.
          void hold.then(() => { if (pendingRef.current?.send === send) void flush() })
          return false
        }
        pendingRef.current = null
        if (mountedRef.current) setState('saving')
        try {
          await send()
        } catch {
          if (endedRef.current) return false
          const newer = pendingRef.current as Pending | null
          stage({ ...input, ...newer?.input })
          if (mountedRef.current) setState('error')
          return false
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
  }, [stage])

  const schedule = useCallback((input: IssueUpdateInput) => {
    if (endedRef.current) return
    stage({ ...pendingRef.current?.input, ...input })
    window.clearTimeout(timerRef.current)
    window.clearTimeout(idleTimerRef.current)
    setState('saving')
    timerRef.current = window.setTimeout(() => void flush(), delay)
  }, [delay, flush, stage])

  useEffect(() => {
    mountedRef.current = true
    const unregister = registerSessionEditor(flush, () => {
      endedRef.current = true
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
  }, [flush])

  return { state, schedule, flush, retry: flush }
}
