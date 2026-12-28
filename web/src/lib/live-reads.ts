import { accessReadWindow } from './inbox-unread'
import { waitForVisibility } from './wait-for-visibility'

// Share a trailing read, but don't let a stalled request hold the next edit past its deadline.
export function liveReads(read: (signal: AbortSignal) => Promise<void>) {
  const edits = accessReadWindow(2500)
  let active: AbortController | undefined, pending: number | undefined
  const clear = () => { window.clearTimeout(pending); pending = undefined }
  const cancel = () => { clear(); edits.cancel(); active?.abort(); active = undefined }
  async function run() {
    const { signal } = active = new AbortController()
    if (document.visibilityState === 'hidden') {
      await waitForVisibility(signal).catch(() => undefined)
      if (!signal.aborted) { cancel(); edits.changed(run) }
      return
    }
    await read(signal)
    if (signal.aborted) return
    active = undefined
    if (pending !== undefined) { clear(); edits.changed(run) }
  }
  const immediate = () => { cancel(); void run() }
  const changed = () => { if (active) pending ??= window.setTimeout(immediate, 2500); else edits.changed(run) }
  return { refresh(remote: boolean) { if (remote) changed(); else immediate() }, cancel }
}
