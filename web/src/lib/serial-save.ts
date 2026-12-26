import { currentWriteSession, sessionWrite } from './api-client'
import { allSaved, registerSessionEditor } from './session-cache-registry'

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

const documentWrites = new Map<string, Promise<unknown>>()
registerSessionEditor(() => allSaved(documentWrites.values()), () => documentWrites.clear(), undefined, () => documentWrites.size > 0)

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
