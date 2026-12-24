import { abortableDelay, ApiError, isConnectivityError } from './api-client'

export function transientReadFailure(error: unknown) {
  return isConnectivityError(error) || error instanceof ApiError && error.status === 429
}

// Spread tabs over the second half of each wait, even at the ceiling.
export function readRetryDelay(attempt: number) {
  return Math.min(30_000, 1000 * 2 ** attempt) * (1 + Math.random()) / 2
}

// The effect owns the signal. Replacing the read cancels both the request and its wait.
export async function retryRead<T>(signal: AbortSignal, read: () => Promise<T>): Promise<T> {
  for (let attempt = 0; ; attempt++) {
    signal.throwIfAborted()
    try {
      return await read()
    } catch (error) {
      if (signal.aborted || !transientReadFailure(error)) throw error
      await abortableDelay(readRetryDelay(attempt), signal)
    }
  }
}
