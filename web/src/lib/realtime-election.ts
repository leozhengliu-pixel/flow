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
  const post = (message: object) => {
    try { channel?.postMessage({ ...message, from: id }) }
    catch { /* A missed notice must not affect ownership. */ }
  }
  let owned = false
  let lease: ReturnType<typeof holdRealtimeLease> | undefined
  let recovery: ReturnType<typeof setInterval> | undefined
  // Previous versions follow this channel while waiting for the writer lock.
  // A resync has no cursor and works for either kind of follower, including
  // when this tab's filtered stream is quiet.
  const recover = (to?: string) => {
    const data = JSON.stringify({ id: `resync_${Date.now()}`, type: 'resync', createdAt: new Date().toISOString() })
    post({ k: 'msg', to, data, lastEventId: '' })
  }
  const change = (next: boolean) => {
    const previous = owned
    owned = next
    onRole(owned ? 'leader' : 'follower')
    clearInterval(recovery)
    if (owned) {
      if (!issueView) post({ k: 'projected-owner' })
      recover()
      recovery = setInterval(recover, 30_000)
    } else if (issueView && !previous) post({ k: 'issue-view' })
  }
  const fallback = () => {
    change(false)
    lease = holdRealtimeLease(name, id, change)
  }
  const lock = env.locks && holdRealtimeLock(env.locks, name, change, fallback)
  if (!lock) fallback()
  if (channel) channel.onmessage = ({ data }) => {
    const wire = data as { k?: string; from?: string } | null
    // A retained Issues list reads commits from the writer. Give its tab
    // priority over projected views, which only check the retained authority.
    if (wire?.k === 'projected-owner' && issueView && !owned) post({ k: 'issue-view' })
    if (wire?.k === 'issue-view' && !issueView && owned) (lease ?? lock)?.yield()
    if (wire?.k === 'hello' && owned) {
      recover(wire.from)
      post({ k: 'status', to: wire.from, connected: true })
    }
  }
  return () => {
    if (channel) channel.onmessage = null
    lease?.close()
    lock?.close()
    channel?.close()
    clearInterval(recovery)
  }
}
