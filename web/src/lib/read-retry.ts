import { abortableDelay, ApiError, currentReadSession, isConnectivityError, singleReadAttempt } from './api-client'

export function transientReadFailure(error: unknown) {
  return isConnectivityError(error) || error instanceof ApiError && error.status === 429
}

export function readRefused(error: unknown) {
  return error instanceof ApiError && [401, 403, 404].includes(error.status)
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

// The effect owns the signal. Replacing the read cancels both the request and its wait.
export async function retryRead<T>(signal: AbortSignal, read: () => Promise<T>, onWaiting?: (message: string) => void): Promise<T> {
  const session = currentReadSession()
  const lifetime = AbortSignal.any([signal, session])
  for (let attempt = 0; ; attempt++) {
    try {
      return await singleReadAttempt(signal, read)
    } catch (error) {
      if (signal.aborted || !transientReadFailure(error)) throw error
      session.throwIfAborted()
      if (attempt === 2) onWaiting?.(error instanceof Error ? error.message : String(error))
      await abortableDelay(readRetryDelay(attempt, error), lifetime)
    }
  }
}
