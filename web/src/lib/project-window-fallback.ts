import { useSyncExternalStore } from 'react'
import type { SyncClient } from '@/lib/sync-client'

// A project query window the server cannot serve (an unsupported read, a
// rejected query, a busy server, a page over the client's budget) falls back
// to the paged project directory on the same page. The workspace snapshot and
// its sync client stay as they are: only genuine sync resets (revoked access,
// a changed authorization epoch, an expired baseline) reload the workspace.

const fallen = new WeakSet<SyncClient>()
const listeners = new Set<() => void>()

export function fallBackFromProjectWindows(client: SyncClient | undefined) {
  if (!client || fallen.has(client)) return
  fallen.add(client)
  for (const listener of [...listeners]) listener()
}

export function projectWindowsFellBack(client: SyncClient | undefined) {
  return Boolean(client && fallen.has(client))
}

function subscribe(listener: () => void) {
  listeners.add(listener)
  return () => { listeners.delete(listener) }
}

export function useProjectWindowsFellBack(client: SyncClient | undefined) {
  return useSyncExternalStore(subscribe, () => projectWindowsFellBack(client), () => false)
}

/** Updates that change while loading retry in place a few times, then show their error with a retry. */
export const PROJECT_WINDOW_RETRIES = 3

export function projectWindowRetryDelay(attempt: number) {
  return Math.min(8000, 500 * 2 ** attempt)
}
