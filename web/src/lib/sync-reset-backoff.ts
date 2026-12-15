import { startupRetryDelay } from '@/lib/startup'

/**
 * A genuine sync reset (revoked access, a changed authorization epoch, an
 * expired baseline) reloads its surface's snapshot. Resets of one surface that
 * keep coming back must not loop: the first two reload at once, later ones
 * back off, and past the limit the surface switches to its compatibility reads,
 * which no sync reset can restart.
 */
export const SYNC_RESET_WINDOW_MS = 5 * 60_000
export const SYNC_RESET_LIMIT = 6

export type SyncResetHistory = { key: string; times: number[]; until: number }

export const noSyncResets: SyncResetHistory = { key: '', times: [], until: 0 }

export function syncResetKey(viewerId: string, workspaceKey: string, surface?: string) {
  return `${viewerId}:${workspaceKey}:${surface ?? ''}`
}

/** Records one reset of a surface: `until` is when its reload may start; `exhausted` switches it to compatibility reads. */
export function noteSyncReset(history: SyncResetHistory, key: string, now: number): { history: SyncResetHistory; exhausted: boolean } {
  const times = [...(history.key === key ? history.times : []).filter(at => now - at < SYNC_RESET_WINDOW_MS), now]
  if (times.length > SYNC_RESET_LIMIT) return { history: { key, times: [], until: 0 }, exhausted: true }
  return { history: { key, times, until: times.length > 2 ? now + startupRetryDelay(times.length - 3) : 0 }, exhausted: false }
}

/** How long the surface's reload still waits, or 0 when it may load now. */
export function syncResetWait(history: SyncResetHistory, key: string, now: number) {
  return history.key === key && history.until > now ? history.until - now : 0
}
