import { afterEach, expect, it, vi } from 'vitest'
import { fetchDocumentRevisions, listAuditLog, listInitiativeHistory, listProjectHistory } from './api'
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
