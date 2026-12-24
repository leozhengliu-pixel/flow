import { ApiError, isConnectivityError } from './api-client'

export function transientReadFailure(error: unknown) {
  return isConnectivityError(error) || error instanceof ApiError && error.status === 429
}

// Spread tabs over the second half of each wait, even at the ceiling.
export function readRetryDelay(attempt: number) {
  return Math.min(30_000, 1000 * 2 ** attempt) * (1 + Math.random()) / 2
}
