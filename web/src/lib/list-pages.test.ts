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

it('counts full Insights and list reads for ten cold tabs at 20,000 issues', async () => {
  const { readInsightPages } = await import('../components/issue-explorer/use-insight-source')
  const { listInsightCounts, listIssueRecordGroups } = await import('./api')
  const totals = new Map<number, number>()
  const send = vi.spyOn(globalThis, 'fetch').mockImplementation(async url => {
    const { pathname, searchParams } = new URL(String(url), location.href)
    if (searchParams.get('aggregate') === 'insightCountsV1') return Response.json({ kind: 'insightCountsV1', complete: false, fallback: 'pages' })
    if (pathname.endsWith('/groups')) return Response.json({ groups: [{ value: 'all', count: 20000 }] })
    const start = Number(searchParams.get('cursor'))
    const size = Number(searchParams.get('limit'))
    if (size !== 100 && size !== 500) throw new Error('unexpected page size')
    totals.set(size, (totals.get(size) ?? 0) + 1)
    return Response.json({ items: rows(start, size), hasMore: start + size < 20000, nextCursor: String(start + size) })
  })
  for (let tab = 0; tab < 10; tab++) {
    const signal = new AbortController().signal
    expect(await listInsightCounts({}, { slice: 'status', segment: 'none' }, signal, 'ws')).toMatchObject({ fallback: 'pages' })
    expect((await readInsightPages({}, signal, 'ws')).items).toHaveLength(20000)
    await listIssueRecordGroups({ groupBy: 'none' }, signal, 'ws')
    let cursor: string | undefined
    let count = 0
    do {
      const result = await listIssueRecords({ limit: 100, cursor, includeTotal: false }, signal, 'ws')
      count += result.items.length
      cursor = result.hasMore ? result.nextCursor : undefined
    } while (cursor)
    expect(count).toBe(20000)
  }
  expect(totals).toEqual(new Map([[500, 400], [100, 2000]]))
  expect(send).toHaveBeenCalledTimes(2420)
})
