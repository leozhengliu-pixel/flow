import { afterEach, expect, it, vi } from 'vitest'
import { listIssueRecords } from './api'

afterEach(() => { vi.restoreAllMocks() })

const rows = (start: number, length: number) => Array.from({ length }, (_, i) => ({ id: String(start + i) }))

it('fills a 250 issue picker across shorter pages', async () => {
  const send = vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json({ items: rows(0, 100), nextCursor: 'first', hasMore: true }))
    .mockResolvedValueOnce(Response.json({ items: rows(100, 100), nextCursor: 'second', hasMore: true }))
    .mockResolvedValueOnce(Response.json({ items: rows(200, 50), nextCursor: 'third', hasMore: true }))
  const result = await listIssueRecords({ limit: 250 })
  expect(result.items).toEqual(rows(0, 250))
  expect(result.nextCursor).toBe('third')
  expect(String(send.mock.calls[2][0])).toContain('limit=50')
  expect(String(send.mock.calls[2][0])).toContain('cursor=second')
})
