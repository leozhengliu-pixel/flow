import { afterEach, expect, it, vi } from 'vitest'
import { fetchDocumentRevisions, fetchIssueRelated, listAuditLog, listInitiativeHistory, listIssueRecords, listProjectHistory } from './api'
import { loadResourceRevisions } from './resource-window-adapters'

afterEach(() => { vi.restoreAllMocks() })

const rows = (start: number, length: number) => Array.from({ length }, (_, i) => ({ id: String(start + i) }))

it.each([
  ['project', async () => (await listProjectHistory('p')).nodes],
  ['initiative', async () => (await listInitiativeHistory('i')).nodes],
  ['document', () => fetchDocumentRevisions('d')],
  ['revision summary', () => loadResourceRevisions('ws', 'd', new AbortController().signal)],
] as const)('continues %s history to the original 200 rows', async (_, load) => {
  const send = vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json({ nodes: rows(0, 100), nextCursor: 'a+b', total: 300 }))
    .mockResolvedValueOnce(Response.json({ nodes: rows(100, 100), nextCursor: 'more', total: 300 }))
  expect(await load()).toHaveLength(200)
  expect(send).toHaveBeenCalledTimes(2)
  expect(String(send.mock.calls[1][0])).toContain('cursor=a%2Bb')
  expect(String(send.mock.calls[1][0])).toContain(String(send.mock.calls[0][0]))
})

it('continues the audit log through the last connection page', async () => {
  const send = vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json({ nodes: rows(0, 100), pageInfo: { endCursor: 'next', hasNextPage: true } }))
    .mockResolvedValueOnce(Response.json({ nodes: rows(100, 1), pageInfo: { endCursor: 'end', hasNextPage: false } }))
  expect(await listAuditLog()).toEqual(rows(0, 101))
  expect(String(send.mock.calls[1][0])).toContain('after=next')
})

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

it('reads related issues through the response cursor', async () => {
  const send = vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json(rows(0, 100), { headers: { 'X-Next-Cursor': 'a+b' } }))
    .mockResolvedValueOnce(Response.json(rows(100, 2)))
  expect(await fetchIssueRelated('i')).toEqual(rows(0, 102))
  expect(String(send.mock.calls[1][0])).toContain('/api/issue-records/i/related?cursor=a%2Bb')
})
