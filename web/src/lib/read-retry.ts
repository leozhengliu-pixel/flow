import { abortableDelay, ApiError, currentReadSession, isConnectivityError, singleReadAttempt } from './api-client'
import { waitForRead } from './wait-for-visibility'

// Stop a refresh subscription on sign-out even if its page is still mounted.
export function stopWithReadSession(stop: (sessionEnded: boolean, reason?: unknown) => void) {
  const session = currentReadSession()
  const end = () => stop(true, session.reason)
  session.addEventListener('abort', end, { once: true })
  return () => {
    session.removeEventListener('abort', end)
    if (!session.aborted) stop(false)
  }
}

export function transientReadFailure(error: unknown) {
  return isConnectivityError(error) || error instanceof ApiError && error.status === 429
}

export function readRefused(error: unknown) {
  return error instanceof ApiError && [401, 403, 404].includes(error.status)
}

export function retryAfter(error: unknown, minimum = 0) {
  if (!(error instanceof ApiError)) return 0
  const delay = error.retryAfterMs ?? 0
  if (error.listSpreadMs === undefined) return Math.min(300_000, delay)
  return Math.max(minimum, Math.min(delay, 86_400_000)) + error.listSpreadMs
}

export async function pausePaging(signal = currentReadSession(), scroller?: string, error?: unknown) {
  const scroll = new AbortController()
  const wake = (event: Event) => { if (event.target instanceof Element && scroller && event.target.matches(scroller)) scroll.abort() }
  if (scroller && (!retryAfter(error) || (error instanceof ApiError && error.status === 503))) window.addEventListener('scroll', wake, true)
  try { await abortableDelay(Math.max(5000, retryAfter(error, 5000)), AbortSignal.any([signal, scroll.signal])) }
  catch { signal.throwIfAborted() }
  finally { if (scroller) window.removeEventListener('scroll', wake, true) }
}

export function waitToRetry(signal: AbortSignal, attempt: number, error: unknown, quick?: number) {
  const delay = attempt < 2 ? quick ?? 1000 * 2 ** attempt * (1 + Math.random()) / 2 : attempt === 2 ? 30_000 : 60_000
  return waitForRead(signal, delay, retryAfter(error, delay))
}

const reconnectWaits = new WeakMap<AbortSignal, number>()
export function spreadReconnectRead(signal: AbortSignal, until: number) {
  reconnectWaits.set(signal, until)
}

// Keep only successful parts of this read. An invalidation starts with an empty map.
export type ReadPart = <T>(key: string, read: () => Promise<T>) => Promise<T>
export function readParts(): ReadPart {
  const parts = new Map<string, Promise<unknown>>()
  return <T>(key: string, read: () => Promise<T>) => {
    const existing = parts.get(key)
    if (existing) return existing as Promise<T>
    const pending = read().catch(error => { parts.delete(key); throw error })
    parts.set(key, pending)
    return pending
  }
}

export async function retryRead<T>(signal: AbortSignal, read: (part: ReadPart) => Promise<T>, onWaiting?: (message: string) => void): Promise<T> {
  const lifetime = AbortSignal.any([signal, currentReadSession()])
  const part = readParts()
  const spread = (reconnectWaits.get(signal) ?? 0) - Date.now()
  if (spread > 0 && spread <= 2000) await abortableDelay(Math.random() * spread, lifetime)
  return singleReadAttempt(signal, async () => {
    for (let attempt = 0; ; attempt++) {
      lifetime.throwIfAborted()
      try {
        return await read(part)
      } catch (error) {
        if (signal.aborted || !transientReadFailure(error)) throw error
        lifetime.throwIfAborted()
        if (attempt === 2) onWaiting?.(error instanceof Error ? error.message : String(error))
        await waitToRetry(lifetime, attempt, error)
      }
    }
  })
}
