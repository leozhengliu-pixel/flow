import { act, renderHook } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { clearSessionCaches, flushBeforeSessionEnd } from '@/lib/session-cache-registry'
import { keepTitleRecovery, readTitleRecovery } from '@/lib/issue-title-recovery'
import { useIssueAutosave } from './use-issue-autosave'

afterEach(() => vi.useRealTimers())

describe('issue autosave state machine', () => {
  it('merges queued edits, flushes once, and returns to idle', async () => {
    vi.useFakeTimers()
    const save = vi.fn().mockResolvedValue(undefined)
    const { result } = renderHook(() => useIssueAutosave(save, 500))
    act(() => {
      result.current.schedule({ title: 'Title' })
      result.current.schedule({ description: 'Body' })
    })
    expect(result.current.state).toBe('saving')
    await act(() => result.current.flush())
    expect(save).toHaveBeenCalledOnce()
    expect(save).toHaveBeenCalledWith({ title: 'Title', description: 'Body' })
    expect(result.current.state).toBe('saved')
    act(() => vi.advanceTimersByTime(900))
    expect(result.current.state).toBe('idle')
  })

  it('retains failed edits and retries them with newer changes', async () => {
    const save = vi.fn().mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(undefined)
    const { result } = renderHook(() => useIssueAutosave(save, 500))
    act(() => result.current.schedule({ title: 'First' }))
    await act(async () => { expect(await result.current.flush()).toBe(false) })
    expect(result.current.state).toBe('error')
    act(() => result.current.schedule({ description: 'Newer body' }))
    await act(async () => { expect(await result.current.retry()).toBe(true) })
    expect(save).toHaveBeenLastCalledWith({ title: 'First', description: 'Newer body' })
    expect(result.current.state).toBe('saved')
  })
})

it.each(['typed', 'recovered', 'saved', 'signed out'])('settles an unmounted failure after a newer title was %s', async order => {
  const key = 'flow:title-recovery:viewer:workspace:issue'
  let reject!: () => void
  const first = renderHook(() => useIssueAutosave(() => new Promise<void>((_, fail) => {
    reject = () => fail(new Error('Refused'))
  }), 600, key))
  act(() => first.result.current.schedule({ title: 'First' }))
  let sent!: Promise<boolean>
  act(() => { sent = first.result.current.flush() })
  if (order === 'typed') act(() => first.result.current.schedule({ title: 'Latest' }))
  first.unmount()
  if (order === 'recovered') keepTitleRecovery(key, 'Latest')
  if (order === 'signed out') clearSessionCaches()
  if (order === 'saved') {
    const next = renderHook(() => useIssueAutosave(async () => {}, 600, key))
    act(() => next.result.current.schedule({ title: 'Saved' }))
    await act(() => next.result.current.flush())
    next.unmount()
  }
  reject()
  expect(await sent).toBe(false)
  expect(readTitleRecovery(key) ?? '').toBe(['typed', 'recovered'].includes(order) ? 'Latest' : '')
  keepTitleRecovery(key)
})

it('saves a title before the debounce expires and forgets the editor on unmount', async () => {
  vi.useFakeTimers()
  const save = vi.fn().mockResolvedValue(undefined)
  const { result, unmount } = renderHook(() => useIssueAutosave(save))
  act(() => result.current.schedule({ title: 'just typed' }))
  await act(() => flushBeforeSessionEnd())
  expect(save).toHaveBeenCalledExactlyOnceWith({ title: 'just typed' })
  unmount()
  await flushBeforeSessionEnd()
  expect(save).toHaveBeenCalledOnce()
})

it('drops the pending title when a peer ends the session, including on unmount', async () => {
  vi.useFakeTimers()
  const save = vi.fn().mockResolvedValue(undefined)
  const { result, unmount } = renderHook(() => useIssueAutosave(save))
  act(() => result.current.schedule({ title: 'last' }))
  clearSessionCaches()
  unmount()
  await vi.advanceTimersByTimeAsync(600)
  expect(save).not.toHaveBeenCalled()
})
