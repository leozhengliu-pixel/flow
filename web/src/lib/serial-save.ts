import { currentWriteSession, sessionWrite } from './api-client'
import { endsSession, registerSessionCacheClearer, registerSessionFlusher } from './session-cache-registry'

export function sessionQueue<T>() {
  const tails = new Map<string, Promise<T>>()
  registerSessionCacheClearer((_, workspace) => { if (endsSession(workspace)) tails.clear() })
  registerSessionFlusher(async signal => {
    while (!signal.aborted && tails.size) await Promise.allSettled(tails.values())
  })
  return tails
}

/** Coalesces saves requested while the current save is in flight. */
export function createSerialSave() {
  const session = currentWriteSession()
  let pending: Promise<void> | undefined
  let queued: (() => Promise<void>) | undefined
  return (save: () => Promise<void>) => {
    queued = sessionWrite(save, session)
    pending ??= Promise.resolve().then(async () => {
      try {
        while (queued) {
          const run = queued
          queued = undefined
          try {
            await run()
          } catch (error) {
            // A newer request carries the current state, including changes
            // that the failed request did not save.
            if (!queued) throw error
          }
        }
      } finally {
        queued = undefined
        pending = undefined
      }
    })
    return pending
  }
}

const documentWrites = sessionQueue<unknown>()

// A title edit, a body save, and a save from a remounted editor can all use
// the same document. Preserve their order even when one request fails.
export function enqueueDocumentWrite<T>(id: string, write: () => Promise<T>): Promise<T> {
  const current = documentWrites.get(id)
  const pending = (current ?? Promise.resolve()).catch(() => undefined).then(sessionWrite(write))
  documentWrites.set(id, pending)
  const clear = () => {
    if (documentWrites.get(id) === pending) documentWrites.delete(id)
  }
  void pending.then(clear, clear)
  return pending
}
