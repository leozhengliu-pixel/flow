import { toast } from '@/lib/toast'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { makeBootstrap } from '@/test/fixtures'
import type { FlowDocument, Initiative } from '@/types/flow'
import { createDocumentIn, createTemplateFromDocument, deleteDocumentsWithConfirm, duplicateDocument, moveDocument } from './document-actions'

vi.mock('@/components/ui/action-dialog-service', () => ({ confirmAction: async () => true }))

const original = location.href
const doc = { id: 'doc', title: 'Notes', content: 'Body' } as FlowDocument
const linked = { id: 'old', resources: [{ id: 'one', documentId: 'doc' }, { id: 'two', documentId: 'doc' }] } as Initiative
const data = makeBootstrap({ documents: [doc], initiatives: [linked] })
const ctx = { data, reload: vi.fn(async () => {}), navigate: vi.fn(), t: (text: string) => text }
const target = { type: 'initiative', id: 'next' } as const

beforeEach(() => {
  history.replaceState(null, '', '/workspace/docs')
  vi.spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json(doc))
})
afterEach(() => {
  vi.restoreAllMocks()
  history.replaceState(null, '', original)
})

it.each([
  ['copy', () => duplicateDocument(ctx, doc), ['POST']],
  ['template', () => createTemplateFromDocument(ctx, doc, ''), ['POST']],
  ['move', () => moveDocument(ctx, doc, target), ['DELETE', 'DELETE', 'PATCH', 'POST']],
  ['create', () => createDocumentIn(ctx, target), ['POST', 'POST']],
] as const)('keeps document %s writes in the original workspace', async (_, run, methods) => {
  const pending = run()
  history.replaceState(null, '', '/other/docs')
  await pending
  const calls = vi.mocked(fetch).mock.calls.filter(([, init]) => init?.method)
  expect(calls.map(([, init]) => init?.method)).toEqual(methods)
  expect(calls.map(([, init]) => new Headers(init?.headers).get('X-Workspace-Key'))).toEqual(methods.map(() => 'workspace'))
})

it('keeps successive document deletions in the original workspace', async () => {
  vi.mocked(fetch).mockImplementationOnce(async () => {
    history.replaceState(null, '', '/other/docs')
    return Response.json({})
  })
  await deleteDocumentsWithConfirm(ctx, [doc, { ...doc, id: 'second' }])
  expect(vi.mocked(fetch).mock.calls.map(([, init]) => new Headers(init?.headers).get('X-Workspace-Key'))).toEqual(['workspace', 'workspace'])
})

it.each(['confirmation', 'first reply'])('stops a document selection when the session ends during %s', async phase => {
  const afterDelete = vi.fn()
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  let started!: () => void
  const first = new Promise<void>(resolve => { started = resolve })
  vi.mocked(fetch).mockImplementationOnce(async () => {
    started()
    await pending
    return Response.json({})
  })
  const deleting = deleteDocumentsWithConfirm(ctx, [doc, { ...doc, id: 'second' }], afterDelete)
  if (phase === 'first reply') await first
  clearSessionCaches(data.viewer.id)
  finish()
  const result = await deleting
  expect(vi.mocked(fetch).mock.calls.map(([url]) => url)).toEqual(phase === 'first reply' ? ['/api/documents/doc'] : [])
  expect(result).toBe(false)
  expect(afterDelete).not.toHaveBeenCalled()
})

it.each([
  ['move', 1], ['move', 2], ['move', 3], ['create', 1],
] as const)('stops document %s after sign-out during write %i', async (action, count) => {
  vi.mocked(fetch).mockImplementation(async () => {
    if (vi.mocked(fetch).mock.calls.length === count) clearSessionCaches(data.viewer.id)
    return Response.json(doc)
  })
  const result = await (action === 'move' ? moveDocument(ctx, doc, target) : createDocumentIn(ctx, target))
  expect(fetch).toHaveBeenCalledTimes(count)
  expect(result).toBeFalsy()
})

it.each(['refresh', 'workspace', 'reconnect', 'logout canceled', 'expired then renewed', 'end and sign in'] as const)(
  'keeps document linking tied to its starting session across %s', async change => {
    const { announceSessionChange, onLocalStoreSessionEnd } = await import('@/lib/local-store-db')
    const { beginSessionFlush } = await import('@/lib/session-cache-registry')
    const { request } = await import('@/lib/api-client')
    const id = data.viewer.id
    announceSessionChange(id)
    const stop = onLocalStoreSessionEnd(() => clearSessionCaches(id), () => id)
    try {
      let release!: () => void
      vi.mocked(fetch).mockImplementationOnce(() => new Promise<Response>(resolve => { release = () => resolve(Response.json(doc)) }))
      const pending = createDocumentIn(ctx, target)
      if (change === 'workspace') {
        clearSessionCaches(id, 'workspace')
        history.replaceState(null, '', '/renamed/docs')
      } else if (change === 'reconnect') {
        for (const event of ['offline', 'pagehide', 'pageshow', 'online']) window.dispatchEvent(new Event(event))
      } else if (change === 'logout canceled') {
        const flush = beginSessionFlush()
        await flush.saved
        flush.release()
      } else if (change === 'expired then renewed') {
        vi.mocked(fetch).mockResolvedValueOnce(new Response(null, { status: 401 }))
        const stale = request('/api/auth/session')
        announceSessionChange(id)
        await expect(stale).rejects.toMatchObject({ status: 401 })
      } else {
        if (change === 'end and sign in') window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
        window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: id }))
      }
      release()
      await pending
      const writes = vi.mocked(fetch).mock.calls.filter(([, init]) => init?.method === 'POST')
      expect(writes.map(([, init]) => new Headers(init?.headers).get('X-Workspace-Key')))
        .toEqual(change === 'end and sign in' ? ['workspace'] : ['workspace', 'workspace'])
    } finally { stop(); announceSessionChange() }
  },
)

it('keeps an interrupted document move off the next page', async () => {
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const pending = moveDocument(ctx, doc, target)
  clearSessionCaches(data.viewer.id)
  expect(await pending).toBe(false)
  expect(fetch).toHaveBeenCalledOnce()
  expect(error).not.toHaveBeenCalled()
})

it.each(['move', 'create'])('ends document %s while the last link is pending', async action => {
  const success = vi.spyOn(toast, 'success').mockReturnValue(0)
  ctx.reload.mockClear()
  vi.mocked(fetch).mockImplementation(async url => {
    if (String(url).includes('/initiatives/next/')) clearSessionCaches(data.viewer.id)
    return Response.json(doc)
  })
  const result = await (action === 'move' ? moveDocument(ctx, doc, target) : createDocumentIn(ctx, target))
  expect(fetch).toHaveBeenCalledTimes(action === 'move' ? 4 : 2)
  expect.soft(ctx.reload).not.toHaveBeenCalled()
  expect.soft(success).not.toHaveBeenCalled()
  expect(result).toBeFalsy()
})

it('keeps a late document link error off the next page', async () => {
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  vi.mocked(fetch).mockResolvedValueOnce(Response.json(doc)).mockImplementationOnce(async () => {
    clearSessionCaches(data.viewer.id)
    return Response.json({ error: 'Link refused' }, { status: 403 })
  })
  expect(await createDocumentIn(ctx, target)).toBeUndefined()
  expect(fetch).toHaveBeenCalledTimes(2)
  expect(error).not.toHaveBeenCalled()
})
