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
