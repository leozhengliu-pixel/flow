import { useCallback, useEffect, useRef } from 'react'
import { currentWriteSession } from '@/lib/api-client'

export function useLocalDraftSave() {
  const pending = useRef<{ timer: number; flush: () => void }>(undefined)
  useEffect(() => () => pending.current?.flush(), [])
  return useCallback((write?: () => void) => {
    window.clearTimeout(pending.current?.timer)
    if (!write) { pending.current = undefined; return }
    const session = currentWriteSession()
    const flush = () => { window.clearTimeout(pending.current?.timer); pending.current = undefined; if (!session.aborted) write() }
    pending.current = { timer: window.setTimeout(flush, 250), flush }
  }, [])
}
