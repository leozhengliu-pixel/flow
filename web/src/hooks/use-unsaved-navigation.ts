import { useCallback, useEffect, useRef } from 'react'
import { useBeforeUnload, useBlocker, type BlockerFunction } from 'react-router-dom'
import { useLatestRef } from './use-latest-ref'

/** Keep router links and native Back/Forward behind the editor's discard dialog. */
export function useUnsavedNavigation(dirty: boolean | (() => boolean), confirm: () => Promise<boolean>, leavesEditor?: BlockerFunction) {
  const allowed = useRef(false)
  const pending = useRef(false)
  const ask = useLatestRef(confirm)
  const shouldBlock = useCallback(() => !allowed.current && (typeof dirty === 'function' ? dirty() : dirty), [dirty])
  const blocker = useBlocker(useCallback<BlockerFunction>(transition =>
    shouldBlock() && (!leavesEditor || leavesEditor(transition)), [shouldBlock, leavesEditor]))
  useEffect(() => {
    if (blocker.state !== 'blocked' || pending.current) return
    pending.current = true
    void ask.current().then(discard => {
      if (discard) blocker.proceed()
      else blocker.reset()
    }).finally(() => { pending.current = false })
  }, [blocker, ask])
  useBeforeUnload(useCallback(event => {
    if (!shouldBlock()) return
    event.preventDefault()
    event.returnValue = ''
  }, [shouldBlock]))
  return () => { allowed.current = true }
}
