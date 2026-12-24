import { holdRealtimeLease, storageChannel } from './realtime-storage'
import type { LocksLike, SharedRealtimeEnv } from './shared-realtime'

/** Try once at startup, then queue for promotion. Always stop work before unlocking. */
export function holdRealtimeLock(locks: LocksLike, name: string, onChange: (owned: boolean, startup: boolean) => void, fallback: () => void) {
  const abort = new AbortController()
  let release: (() => void) | undefined
  const hold = (startup: boolean) => {
    if (abort.signal.aborted) return
    return new Promise<void>(resolve => {
      release = resolve
      onChange(true, startup)
    })
  }
  const queue = () => locks.request(name, { signal: abort.signal }, () => hold(false))
  const failed = () => { if (!abort.signal.aborted) fallback() }
  const elect = async () => {
    try {
      await locks.request(name, { ifAvailable: true }, async lock => {
        if (abort.signal.aborted) return
        if (lock) return hold(true)
        const waiting = queue()
        onChange(false, true)
        await waiting
      })
    } catch { failed() }
  }
  const relinquish = () => {
    if (!release) return
    onChange(false, false)
    release()
    release = undefined
    if (!abort.signal.aborted) void queue().catch(failed)
  }
  void elect()
  return {
    yield: relinquish,
    close() { abort.abort(); relinquish() },
  }
}

/** All stream schemas, including older tabs, compete for this same writer. */
export function electLocalWriter(env: SharedRealtimeEnv, name: string, id: string, issueView: boolean, onRole: (role: 'leader' | 'follower') => void) {
  const channel = env.createChannel(name) ?? storageChannel(name)
  let stop: (() => void) | undefined
  let retry: ReturnType<typeof setTimeout> | undefined
  let waitingForPrevious = false
  let owned = false
  const change = (next: boolean) => {
    owned = next
    onRole(owned ? 'leader' : 'follower')
  }
  const fallback = () => {
    change(false)
    stop = holdRealtimeLease(name, id, change)
  }
  const join = () => {
    clearTimeout(retry)
    waitingForPrevious = false
    if (env.locks) stop = holdRealtimeLock(env.locks, name, change, fallback).close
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
      if (env.locks) join()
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
