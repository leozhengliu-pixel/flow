import { accessReadWindow } from './inbox-unread'

// Share a trailing read, but don't let a stalled request hold the next edit past its deadline.
export function liveReads(read: (signal: AbortSignal) => Promise<void>, onError?: (error: unknown) => void) {
  const edits = accessReadWindow(2500)
  let active: AbortController | undefined, pending: number | undefined
  const clear = () => { window.clearTimeout(pending); pending = undefined }
  const resume = () => { if (document.visibilityState === 'visible') { cancel(); edits.changed(run) } }
  const cancel = () => { document.removeEventListener('visibilitychange', resume); clear(); edits.cancel(); active?.abort(); active = undefined }
  async function run(remote = true) {
    if (remote && document.visibilityState === 'hidden') return document.addEventListener('visibilitychange', resume)
    document.removeEventListener('visibilitychange', resume)
    const { signal } = active = new AbortController()
    try { await read(signal) } catch (error) {
      if (!signal.aborted && pending === undefined) onError?.(error)
    }
    if (signal.aborted) return
    active = undefined
    if (pending !== undefined) { clear(); edits.changed(run) }
  }
  const immediate = (remote: boolean) => { cancel(); void run(remote) }
  const changed = () => {
    document.addEventListener('visibilitychange', resume)
    if (active) pending ??= window.setTimeout(() => immediate(true), 2500)
    else edits.changed(run)
  }
  return { refresh(remote: boolean) { if (remote) changed(); else immediate(false) }, cancel }
}
