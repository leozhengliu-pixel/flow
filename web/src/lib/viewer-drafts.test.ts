import { afterEach, expect, it, vi } from 'vitest'
import { makeBootstrap } from '@/test/fixtures'
import { loadViewerDrafts, pendingViewerDrafts } from './viewer-drafts'

afterEach(() => vi.restoreAllMocks())

it('loads all viewer draft pages in order under the same workspace and signal', async () => {
  const data = makeBootstrap()
  const userId = data.viewer.id
  const signal = new AbortController().signal
  const send = vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json([{ id: 'first', userId }], { headers: { 'X-Next-Cursor': 'a+b/' } }))
    .mockResolvedValueOnce(Response.json([{ id: 'other', userId: 'another' }, { id: 'last', userId }]))
  const apply = loadViewerDrafts('workspace', signal)
  expect(await apply(data)).toBe(data)
  expect(data.drafts.map(draft => draft.id)).toEqual(['first', 'last'])
  expect(send.mock.calls.map(([url]) => url)).toEqual(['/api/drafts', '/api/drafts?cursor=a%2Bb%2F'])
  for (const [, options] of send.mock.calls) {
    expect(new Headers(options?.headers).get('X-Workspace-Key')).toBe('workspace')
    expect(options?.signal).toBe(signal)
  }
})

it('accepts an older draft array without a cursor header', async () => {
  const data = makeBootstrap()
  const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json([{ id: 'only', userId: data.viewer.id }]))
  await loadViewerDrafts('workspace')(data)
  expect(data.drafts.map(draft => draft.id)).toEqual(['only'])
  expect(send).toHaveBeenCalledTimes(1)
})

it('marks a temporary first-page failure on a surface without drafts', async () => {
  const data = makeBootstrap()
  vi.spyOn(globalThis, 'fetch').mockRejectedValueOnce(new TypeError('offline'))
  await loadViewerDrafts('workspace')(data)
  expect(pendingViewerDrafts.has(data.drafts)).toBe(true)
})

it('keeps loaded drafts when a later page fails', async () => {
  const data = makeBootstrap({ drafts: [] })
  vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json([{ id: 'first', userId: data.viewer.id }], { headers: { 'X-Next-Cursor': 'more' } }))
    .mockRejectedValueOnce(new TypeError('offline'))
  await loadViewerDrafts('workspace')(data)
  expect(data.drafts.map(draft => draft.id)).toEqual(['first'])
  expect(pendingViewerDrafts.has(data.drafts)).toBe(true)
})

it('keeps partial drafts without scheduling another read for a permanent page error', async () => {
  const data = makeBootstrap({ drafts: [] })
  vi.spyOn(globalThis, 'fetch')
    .mockResolvedValueOnce(Response.json([{ id: 'first', userId: data.viewer.id }], { headers: { 'X-Next-Cursor': 'more' } }))
    .mockResolvedValueOnce(Response.json({}, { status: 400 }))
  await loadViewerDrafts('workspace')(data)
  expect(data.drafts.map(draft => draft.id)).toEqual(['first'])
  expect(pendingViewerDrafts.has(data.drafts)).toBe(false)
})

it('stops a repeated continuation without publishing partial drafts', async () => {
  const data = makeBootstrap({ drafts: [] })
  const original = data.drafts
  const page = () => Response.json([{ id: 'first', userId: data.viewer.id }], { headers: { 'X-Next-Cursor': 'again' } })
  const send = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(page()).mockResolvedValueOnce(page()).mockRejectedValue(new Error('unexpected page'))
  await loadViewerDrafts('workspace')(data)
  expect(send).toHaveBeenCalledTimes(2)
  expect(data.drafts).toBe(original)
})
