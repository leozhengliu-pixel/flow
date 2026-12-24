import { ApiError, currentReadSession, isConnectivityError, singleReadAttempt } from './api-client'
import { waitForRead } from './wait-for-visibility'

export function transientReadFailure(error: unknown) {
  return isConnectivityError(error) || error instanceof ApiError && error.status === 429
}

export function readRefused(error: unknown) {
  return error instanceof ApiError && [401, 403, 404].includes(error.status)
}

function retryAfter(error: unknown) {
  return error instanceof ApiError ? Math.min(300_000, error.retryAfterMs ?? 0) : 0
}

export function waitToRetry(signal: AbortSignal, attempt: number, error: unknown, quick?: number) {
  const delay = attempt < 2 ? quick ?? 1000 * 2 ** attempt * (1 + Math.random()) / 2 : attempt === 2 ? 30_000 : 60_000
  return waitForRead(signal, delay, retryAfter(error))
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
  if (spread > 0 && spread <= 2000) await waitForRead(lifetime, Math.random() * spread)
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
// Spread tabs over the second half of each wait, even at the ceiling.
export function readRetryDelay(attempt: number, error?: unknown) {
  const after = error instanceof ApiError ? error.retryAfterMs ?? 0 : 0
  const spread = Math.random()
  const backoff = Math.min(30_000, 1000 * 2 ** attempt) * (1 + spread) / 2
  // Leave room for the full 25% spread below the 30 second ceiling.
  const suggested = Math.min(30_000 / 1.25, after) * (0.75 + spread * 0.5)
  return Math.max(backoff, suggested)
}
