import { useEffect, useState } from 'react'

const SECOND = 1000
const MINUTE = 60 * SECOND
const HOUR = 60 * MINUTE
const DAY = 24 * HOUR
const WEEK = 7 * DAY
const MONTH = WEEK * 4.35
const YEAR = MONTH * 12

/** Rounds like the reference: the fraction counts as a whole unit from two thirds up, never below 1. */
function roundUnit(value: number) {
  return Math.max(1, Math.floor(value) + (value - Math.floor(value) >= 0.66 ? 1 : 0))
}

export type RelativeUnit = 'minute' | 'hour' | 'day' | 'week' | 'month' | 'year'

/** One unit and count for the age of a time, or `null` below a minute ("just now"). */
export function relativeParts(elapsedMs: number): { unit: RelativeUnit; count: number } | null {
  const elapsed = Math.max(0, elapsedMs)
  if (!Number.isFinite(elapsed) || elapsed < MINUTE) return null
  if (elapsed < HOUR) {
    const minutes = Math.round(elapsed / MINUTE)
    return minutes === 60 ? { unit: 'hour', count: 1 } : { unit: 'minute', count: minutes }
  }
  if (elapsed < HOUR * 8) {
    const hours = Math.floor(elapsed / HOUR)
    const minutes = Math.round((elapsed - hours * HOUR) / MINUTE)
    return { unit: 'hour', count: minutes >= 0.66 * 60 ? hours + 1 : hours }
  }
  if (elapsed < DAY) return { unit: 'hour', count: Math.round(elapsed / HOUR) }
  if (elapsed < DAY * 5) {
    const days = Math.floor(elapsed / DAY)
    const hours = Math.round((elapsed - days * DAY) / HOUR)
    return { unit: 'day', count: hours >= 0.66 * 24 ? days + 1 : days }
  }
  if (elapsed < MONTH) {
    const days = Math.round(elapsed / DAY)
    return [7, 14, 21, 28].includes(days) ? { unit: 'week', count: days / 7 } : { unit: 'day', count: days }
  }
  if (elapsed < WEEK * 10) return { unit: 'week', count: roundUnit(elapsed / WEEK) }
  if (elapsed < YEAR) {
    const months = roundUnit(elapsed / MONTH)
    return months === 12 ? { unit: 'year', count: 1 } : { unit: 'month', count: months }
  }
  return { unit: 'year', count: roundUnit(elapsed / YEAR) }
}

const SHORT_UNIT: Record<RelativeUnit, string> = { minute: 'min', hour: 'h', day: 'd', week: 'w', month: 'mo', year: 'y' }

/** The compact form shown in the line under the title: "just now", "2min ago", "5h ago", "17d ago", "3w ago". */
export function shortRelativeTime(value: string | number | Date, now = Date.now()) {
  const parts = relativeParts(now - new Date(value).getTime())
  return parts ? { text: `${parts.count}${SHORT_UNIT[parts.unit]}`, justNow: false } : { text: '', justNow: true }
}

/** The spoken form in the accessible name: "17 days ago". */
export function longRelativeParts(value: string | number | Date, now = Date.now()) {
  return relativeParts(now - new Date(value).getTime())
}

/**
 * The next time the displayed relative text can change, so the line ticks without a poll per second:
 * every 10 seconds in the first minutes after an edit, then once a minute, then every few minutes.
 */
export function nextRelativeTick(elapsedMs: number) {
  if (elapsedMs < 5 * MINUTE) return 10 * SECOND
  if (elapsedMs < HOUR) return MINUTE
  return 5 * MINUTE
}

/** The current time, refreshed while the page is visible so a relative label keeps counting up. */
export function useRelativeNow(value: string | number | Date) {
  const [now, setNow] = useState(() => Date.now())
  const stamp = new Date(value).getTime()
  useEffect(() => {
    let timer = 0
    const schedule = () => {
      const current = Date.now()
      setNow(current)
      timer = window.setTimeout(schedule, nextRelativeTick(current - stamp))
    }
    const onVisible = () => { if (document.visibilityState === 'visible') { window.clearTimeout(timer); schedule() } }
    timer = window.setTimeout(schedule, nextRelativeTick(Date.now() - stamp))
    document.addEventListener('visibilitychange', onVisible)
    return () => { window.clearTimeout(timer); document.removeEventListener('visibilitychange', onVisible) }
  }, [stamp])
  return now
}
