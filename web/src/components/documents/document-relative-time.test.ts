import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { longRelativeParts, nextRelativeTick, relativeParts, shortRelativeTime, useRelativeNow } from './document-relative-time'

const minute = 60_000
const hour = 60 * minute
const day = 24 * hour

describe('relativeParts', () => {
  it('is empty below a minute', () => {
    expect(relativeParts(0)).toBeNull()
    expect(relativeParts(59_000)).toBeNull()
    expect(relativeParts(-5_000)).toBeNull()
  })

  it('counts minutes, then hours, days, weeks, months and years like the reference line', () => {
    expect(relativeParts(2 * minute)).toEqual({ unit: 'minute', count: 2 })
    expect(relativeParts(59.6 * minute)).toEqual({ unit: 'hour', count: 1 })
    expect(relativeParts(3 * hour + 10 * minute)).toEqual({ unit: 'hour', count: 3 })
    expect(relativeParts(3 * hour + 50 * minute)).toEqual({ unit: 'hour', count: 4 })
    expect(relativeParts(12 * hour)).toEqual({ unit: 'hour', count: 12 })
    expect(relativeParts(2 * day + 2 * hour)).toEqual({ unit: 'day', count: 2 })
    expect(relativeParts(2 * day + 20 * hour)).toEqual({ unit: 'day', count: 3 })
    expect(relativeParts(17 * day)).toEqual({ unit: 'day', count: 17 })
    expect(relativeParts(22 * day)).toEqual({ unit: 'day', count: 22 })
    expect(relativeParts(14 * day)).toEqual({ unit: 'week', count: 2 })
    expect(relativeParts(45 * day)).toEqual({ unit: 'week', count: 6 })
    expect(relativeParts(120 * day)).toEqual({ unit: 'month', count: 4 })
    expect(relativeParts(800 * day)).toEqual({ unit: 'year', count: 2 })
  })
})

describe('shortRelativeTime and longRelativeParts', () => {
  const now = Date.parse('2026-12-02T12:00:00Z')
  it('formats the compact label', () => {
    expect(shortRelativeTime(now - 30_000, now)).toEqual({ text: '', justNow: true })
    expect(shortRelativeTime(now - 2 * minute, now).text).toBe('2min')
    expect(shortRelativeTime(now - 17 * day, now).text).toBe('17d')
  })
  it('exposes the unit for the spoken label', () => {
    expect(longRelativeParts(now - 17 * day, now)).toEqual({ unit: 'day', count: 17 })
  })
})

describe('nextRelativeTick', () => {
  it('ticks fast right after an edit and slows down as the label changes less often', () => {
    expect(nextRelativeTick(30_000)).toBe(10_000)
    expect(nextRelativeTick(10 * minute)).toBe(minute)
    expect(nextRelativeTick(5 * hour)).toBe(5 * minute)
  })
})

describe('useRelativeNow', () => {
  beforeEach(() => { vi.useFakeTimers({ now: new Date('2026-12-02T12:00:00Z') }) })
  afterEach(() => { vi.useRealTimers() })

  it('advances the clock without a reload', () => {
    const stamp = new Date(Date.now() - 30_000).toISOString()
    const { result } = renderHook(() => useRelativeNow(stamp))
    const first = result.current
    act(() => { vi.advanceTimersByTime(10_000) })
    expect(result.current - first).toBeGreaterThanOrEqual(10_000)
    act(() => { vi.advanceTimersByTime(60_000) })
    expect(result.current - first).toBeGreaterThanOrEqual(70_000)
  })

  it('stops ticking when the page unmounts', () => {
    const { unmount } = renderHook(() => useRelativeNow(new Date().toISOString()))
    unmount()
    expect(vi.getTimerCount()).toBe(0)
  })
})
