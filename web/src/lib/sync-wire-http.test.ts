import { afterEach, describe, expect, it, vi } from 'vitest'
import { fetchSyncBatch, fetchSyncChanges, fetchSyncManifest, fetchSyncRecords } from '@/lib/api'
import { singleReadAttempt } from '@/lib/api-client'
import { fetchResourceSurfaceBootstrap } from '@/lib/resource-window-adapters'
import { makeBootstrap } from '@/test/fixtures'
import { modelRecordBatch, SyncWireVersionError } from '@/lib/sync-wire'

afterEach(() => vi.unstubAllGlobals())
describe('HTTP contracts', () => {
  it('adapts safe domain-version strings without rounding ordered record versions', () => {
    const batch = { authzEpoch: 'epoch', items: [{ key: { kind: 'issues', id: 'i' }, version: '9007199254740993', data: { id: 'i', version: '12', contentVersion: '4' }, projection: 'summary' as const }] }
    expect(modelRecordBatch(batch, 'detail').items[0]).toMatchObject({ version: '9007199254740993', completeness: 'summary', value: { version: 12, contentVersion: 4 } })
    expect(() => modelRecordBatch({ ...batch, items: [{ ...batch.items[0], data: { id: 'i', version: '9007199254740993' } }] }, 'detail')).toThrow(SyncWireVersionError)
  })
  it('pins every request to its original workspace and forwards cancellation with string cursors', async () => {
    window.history.replaceState({}, '', '/other-workspace/inbox')
    const fetch = vi.fn(async () => new Response(JSON.stringify({ items: [], transactions: [] }), { status: 200 }))
    vi.stubGlobal('fetch', fetch)
    const signal = new AbortController().signal
    await fetchSyncManifest('original', signal)
    await fetchSyncRecords('original', { kind: 'document', cursor: 'opaque/cursor', filter: '{"team":"a"}', order: 'title', limit: 500, maxBytes: 999999 }, signal)
    await fetchSyncBatch('original', [{ kind: 'document', id: 'doc' }], 'detail', signal)
    await fetchSyncChanges('original', '9007199254740993', signal)
    for (const [, init] of fetch.mock.calls as unknown as [string, RequestInit][]) {
      expect(new Headers(init.headers).get('X-Workspace-Key')).toBe('original')
      expect(init.signal).toBe(signal)
    }
    const calls = fetch.mock.calls as unknown as [string, RequestInit][]
    expect(calls[0][0]).toBe('/api/sync/manifest')
    const query = new URL(calls[1][0], 'http://localhost').searchParams
    expect(query.get('cursor')).toBe('opaque/cursor')
    expect(query.get('limit')).toBe('100')
    expect(query.get('maxBytes')).toBe('262144')
    expect(query.get('kind')).toBe('documents')
    expect(JSON.parse(String(calls[2][1].body))).toEqual({ keys: [{ kind: 'documents', id: 'doc' }], projection: 'detail' })
    expect(new URL(calls[3][0], 'http://localhost').searchParams.get('after')).toBe('9007199254740993')
    await expect(fetchSyncBatch('original', Array.from({ length: 51 }, () => ({ kind: 'document', id: 'doc' })), 'detail')).rejects.toThrow()
    expect(fetch).toHaveBeenCalledTimes(4)
  })

  it('requests the same project projection during catch-up', async () => {
    const fetch = vi.fn(async (_url: string) => new Response(JSON.stringify({ transactions: [] })))
    vi.stubGlobal('fetch', fetch)
    await fetchSyncChanges('workspace', '10', undefined, 'projects-page')
    expect(new URL(fetch.mock.calls[0][0], 'http://localhost').searchParams.get('surface')).toBe('projects-page')
  })

  it('adapts canonical data projections, omissions, missing keys and Go key casing without treating missing as deleted', async () => {
    vi.stubGlobal('fetch', vi.fn(async () => new Response(JSON.stringify({ authzEpoch: 'epoch', items: [
      { key: { Kind: 'documents', ID: 'doc' }, version: '9007199254740993', data: { id: 'doc', content: 'Body' } },
      { key: { Kind: 'documents', ID: 'large' }, version: '2', omitted: true, detail: { Kind: 'documents', ID: 'large' } },
      { key: { Kind: 'documents', ID: 'missing' }, missing: true },
    ] }), { status: 200 })))
    const batch = await fetchSyncBatch('workspace', [{ kind: 'document', id: 'doc' }], 'detail')
    expect(batch.items).toEqual([
      { key: { kind: 'document', id: 'doc' }, version: '9007199254740993', value: { id: 'doc', content: 'Body' }, completeness: 'detail' },
      { key: { kind: 'document', id: 'large' }, version: '2', completeness: 'omitted' },
    ])
  })
})

it.each(['records', 'changes'])('uses one request per bootstrap attempt for sync %s', async stage => {
  vi.useFakeTimers()
  try {
    const core = makeBootstrap()
    const busy = vi.fn(() => Response.json({ error: 'busy' }, { status: 503, headers: { 'Retry-After': '1' } }))
    vi.stubGlobal('fetch', async (url: string) => {
      if (url.startsWith('/api/sync/manifest')) return Response.json({ schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, core, authzEpoch: 'epoch', head: '1', capabilities: ['sync-v2', 'resource-windows'], collections: {} })
      if (url.startsWith('/api/sync/' + stage)) return busy()
      return Response.json({ items: [], next: '', hasMore: false, revision: '1', authzEpoch: 'epoch' })
    })
    const signal = new AbortController().signal
    const attempt = singleReadAttempt(signal, () => fetchResourceSurfaceBootstrap('workspace', 'people-directory', vi.fn(), signal)).catch(error => error)
    await vi.advanceTimersByTimeAsync(5000)
    expect(await attempt).toMatchObject({ status: 503, retryAfterMs: 1000 })
    expect(busy).toHaveBeenCalledTimes(1)
  } finally { vi.useRealTimers() }
})
