import { holdRealtimeLease, storageChannel } from './realtime-storage'
import type { LocksLike, SharedRealtimeEnv } from './shared-realtime'

/** Try once at startup, then queue for promotion. Always stop work before unlocking. */
export function holdRealtimeLock(locks: LocksLike, name: string, onChange: (owned: boolean) => void, fallback: () => void) {
  const controller = new AbortController()
  const { signal } = controller
  let retry: ReturnType<typeof setTimeout> | undefined
  let release: (() => void) | undefined
  const hold = () => {
    if (signal.aborted) return
    return new Promise<void>(resolve => {
      release = resolve
      onChange(true)
    })
  }
  const relinquish = () => {
    if (!release) return
    onChange(false)
    release()
    release = undefined
  }
  const elect = async () => {
    try {
      await locks.request(name, { ifAvailable: true }, async lock => {
        if (signal.aborted) return
        if (lock) return hold()
        onChange(false)
        await locks.request(name, { signal }, hold)
      })
    } catch (error) {
      if (signal.aborted) return
      relinquish()
      // A stolen lock still has a working lock manager. Rejoin its queue
      // instead of starting an independent election.
      if (error instanceof DOMException && error.name === 'AbortError') retry = setTimeout(elect, 100)
      else queueMicrotask(() => { if (!signal.aborted) fallback() })
    }
  }
  void elect()
  return () => { controller.abort(); clearTimeout(retry); relinquish() }
}

/** All stream schemas, including older tabs, compete for this same writer. */
export function electLocalWriter(env: SharedRealtimeEnv, name: string, id: string, issueView: boolean, onRole: (role: 'leader' | 'follower') => void) {
  const channel = env.createChannel(name) ?? storageChannel(name)
  let stop: (() => void) | undefined
  let retry: ReturnType<typeof setTimeout> | undefined
  let waitingForPrevious = false
  let owned = false
  let useLease = !env.locks
  const change = (next: boolean) => {
    owned = next
    onRole(owned ? 'leader' : 'follower')
  }
  const fallback = () => {
    useLease = true
    change(false)
    stop = holdRealtimeLease(name, id, change)
  }
  const join = () => {
    clearTimeout(retry)
    waitingForPrevious = false
    if (env.locks && !useLease) stop = holdRealtimeLock(env.locks, name, change, fallback)
    else fallback()
  }
  const leave = () => {
    stop?.()
    stop = undefined
    clearTimeout(retry)
  }
  if (channel) channel.onmessage = ({ data }) => {
    const wire = data as { k?: string } | null
    if (wire?.k === 'hello') {
      // Earlier clients announce themselves before their queued request
      // necessarily reaches the lock manager. Let them open their own stream.
      leave()
      waitingForPrevious = true
      retry = setTimeout(join, 3000)
    } else if (wire?.k === 'status' || wire?.k === 'msg') {
      // A tab starting after the previous leader is already queued behind it.
      if (owned || waitingForPrevious) {
        leave()
        join()
      }
    } else if (wire?.k === 'issue-view' && !issueView && !waitingForPrevious) {
      // Move all projected waiters behind the list, including on storage
      // where there is no queue. Allow one renewal and claim to finish.
      leave()
      if (!useLease) join()
      else retry = setTimeout(join, 1700)
    }
  }
  join()
  // Announce once, after requesting ownership. A failed lease claim must
  // never cause a second round of handoffs.
  if (issueView) {
    try { channel?.postMessage({ k: 'issue-view', from: id }) }
    catch { /* A missed preference must not affect exclusive ownership. */ }
  }
  return () => {
    if (channel) channel.onmessage = null
    leave()
    channel?.close()
  }
}
