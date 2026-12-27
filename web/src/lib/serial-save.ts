import { translateToChinese } from '@/i18n/translate'
import { toast } from './toast'
import { ApiError, currentWriteSession, deferNewWrite, sessionWrite } from './api-client'
import { allSaved, registerSessionEditor } from './session-cache-registry'

/** Coalesces saves requested while the current save is in flight. */
export function createSerialSave() {
  const session = currentWriteSession()
  let pending: Promise<void> | undefined
  let queued: (() => Promise<void>) | undefined
  return function enqueue(save: () => Promise<void>): Promise<void> {
    const deferred = deferNewWrite(() => enqueue(save))
    if (deferred) return deferred
    queued = sessionWrite(save, session, true)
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

const fieldSaves = new Map<string, { cancel: () => void; pending: () => Promise<unknown> | undefined }>()
export const hasScheduledSessionSave = (field: string) => fieldSaves.has(field)
// The timer and sign-out share one save, including a save already in flight.
export function scheduleSessionSave(save: () => Promise<unknown>, delay = 0, field?: string) {
  let cancelled = false
  const send = sessionWrite(async () => { if (!cancelled) return save() })
  let pending: Promise<unknown> | undefined
  const previous = !delay && field ? fieldSaves.get(field)?.pending() : undefined
  let warning: string | number | undefined
  const clear = () => {
    window.clearTimeout(timer)
    if (warning !== undefined) toast.dismiss(warning)
  }
  const flush = (): Promise<unknown> => {
    clear()
    return pending ??= (previous ? previous.catch(() => undefined).then(send) : send()).catch(error => {
      if (cancelled || !(error instanceof ApiError && error.status === 503)) throw error
      pending = undefined
      const t = document.documentElement.dataset.locale === 'zh-CN' ? translateToChinese : (text: string) => text
      warning = toast.error(t('Could not save your changes'), {
        id: crypto.randomUUID(), duration: Infinity, button: { label: t('Retry'), onClick: run },
      })
      return false
    }).finally(() => { if (pending || cancelled) unregister() })
  }
  const cancel = () => { cancelled = true; clear(); if (!pending) unregister() }
  const remove = registerSessionEditor(flush, cancel, undefined, () => true)
  const unregister = () => {
    if (field && fieldSaves.get(field)?.cancel === cancel) fieldSaves.delete(field)
    remove()
  }
  if (field) { fieldSaves.get(field)?.cancel(); fieldSaves.set(field, { cancel, pending: () => pending }) }
  const run = () => void flush().catch(() => undefined)
  const timer = delay ? window.setTimeout(run, delay) : undefined
  if (!delay) run()
  return Object.assign(cancel, { leave: () => !cancelled && warning === undefined ? flush().catch(() => false) : undefined })
}
