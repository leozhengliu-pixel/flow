import { act } from '@testing-library/react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { request } from '@/lib/api-client'

const limited = () => Response.json({}, {
  status: 429, headers: { 'Retry-After': '590', 'X-RateLimit-List-Remaining': '0' },
})
const advance = async (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
beforeEach(() => { vi.useFakeTimers() })
afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers() })

it('spreads independent reads after the list deadline', async () => {
  let sample = 0
  vi.spyOn(Math, 'random').mockImplementation(() => (sample++ % 10) / 10)
  const start = Date.now()
  const resumed: number[] = []
  const first = new Set<string>()
  vi.spyOn(globalThis, 'fetch').mockImplementation(async url => {
    if (!first.has(String(url))) { first.add(String(url)); return limited() }
    resumed.push(Date.now() - start)
    return Response.json([])
  })
  const reads = Array.from({ length: 10 }, (_, i) => request('/api/notifications?limit=50&cursor=' + i))
  await advance(589999)
  expect(resumed).toEqual([])
  await advance(10001)
  await Promise.all(reads)
  expect(resumed).toHaveLength(10)
  expect(new Set(resumed.map(ms => Math.floor(ms / 1000))).size).toBeGreaterThan(1)
})
