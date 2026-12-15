import { describe, expect, it } from 'vitest'
import { noSyncResets, noteSyncReset, SYNC_RESET_LIMIT, SYNC_RESET_WINDOW_MS, syncResetKey, syncResetWait, type SyncResetHistory } from './sync-reset-backoff'

const key = syncResetKey('viewer-1', 'acme', 'projects-page')

function resets(count: number, start = 0, step = 1000) {
  let history: SyncResetHistory = noSyncResets
  const results = []
  for (let index = 0; index < count; index++) {
    const now = start + index * step
    const result = noteSyncReset(history, key, now)
    history = result.history
    results.push({ ...result, now })
  }
  return results
}

describe('sync reset backoff', () => {
  it('reloads the first two resets at once and backs off the later ones', () => {
    const [first, second, third, fourth] = resets(4)
    expect(syncResetWait(first.history, key, first.now)).toBe(0)
    expect(syncResetWait(second.history, key, second.now)).toBe(0)
    expect(syncResetWait(third.history, key, third.now)).toBe(1000)
    expect(syncResetWait(fourth.history, key, fourth.now)).toBe(2000)
    expect([first, second, third, fourth].some(result => result.exhausted)).toBe(false)
  })

  it('stops a surface that keeps resetting: it switches to compatibility reads instead of looping', () => {
    const results = resets(SYNC_RESET_LIMIT + 1)
    expect(results.slice(0, -1).every(result => !result.exhausted)).toBe(true)
    const last = results.at(-1)!
    expect(last.exhausted).toBe(true)
    expect(syncResetWait(last.history, key, last.now)).toBe(0)
  })

  it('forgets resets outside the window and keeps surfaces apart', () => {
    const [first] = resets(1)
    const late = noteSyncReset(noteSyncReset(first.history, key, 1000).history, key, SYNC_RESET_WINDOW_MS + 500)
    // The reset at 0 left the window; only two remain, so the reload starts at once.
    expect(late.history.times).toEqual([1000, SYNC_RESET_WINDOW_MS + 500])
    expect(syncResetWait(late.history, key, SYNC_RESET_WINDOW_MS + 500)).toBe(0)
    const third = resets(3).at(-1)!
    expect(syncResetWait(third.history, syncResetKey('viewer-1', 'acme', 'initiatives-page'), third.now)).toBe(0)
    expect(noteSyncReset(third.history, syncResetKey('viewer-1', 'other', 'projects-page'), third.now).history.times).toHaveLength(1)
  })
})
