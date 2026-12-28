import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { announceSessionChange } from './local-store-db'
import { readComposerDraft, writeComposerDraft, clearComposerDraft } from './composer-drafts'
import { composerDraftAutosave, draftAutosaveFor, DRAFT_AUTOSAVE_DELAY, resetDraftAutosaves, wasDiscardedDraft } from './draft-autosave'

const input = (body: string) => ({ type: 'comment', resourceId: 'issue', body })
const hide = () => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
const request = vi.fn<typeof fetch>()
const saved = () => Response.json({ id: 'saved', updatedAt: '2026-12-01' })

beforeEach(() => {
  vi.useFakeTimers()
  vi.stubGlobal('fetch', request.mockReset().mockImplementation(async () => saved()))
})

afterEach(() => {
  resetDraftAutosaves()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

it('sends only the latest waiting edit once across hide, pagehide and restore', async () => {
  const draft = draftAutosaveFor('comment')
  draft.schedule(input('first'))
  draft.schedule(input('last'))
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  expect(request).not.toHaveBeenCalled()
  visibility.mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  expect(request).toHaveBeenCalledOnce()
  const [url, init] = request.mock.calls[0]
  expect(url).toBe('/api/drafts')
  expect(init).toMatchObject({ method: 'POST', keepalive: true, credentials: 'same-origin' })
  expect(new Headers(init?.headers).has('Idempotency-Key')).toBe(true)
  expect(JSON.parse(String(init?.body))).toMatchObject({ ...input('last'), clientKey: expect.any(String) })
  hide()
  window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
  await vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY)
  hide()
  expect(request).toHaveBeenCalledOnce()
})

it('uses the original workspace and draft key and leaves posted or discarded text alone', () => {
  const previous = location.href
  try {
    history.replaceState(null, '', '/first')
    const draft = draftAutosaveFor('comment', { id: 'saved', clientKey: 'same' })
    draft.schedule(input('edit'))
    const posted = draftAutosaveFor('post')
    posted.schedule(input('sent'))
    posted.detach()
    const discarded = draftAutosaveFor('discard')
    discarded.schedule(input('discarded'))
    void discarded.discard()
    history.replaceState(null, '', '/second')
    hide()
    expect(request).toHaveBeenCalledOnce()
    const [url, init] = request.mock.calls[0]
    expect(url).toBe('/api/drafts/saved')
    expect(init).toMatchObject({ method: 'PATCH', keepalive: true })
    expect(new Headers(init?.headers).get('X-Workspace-Key')).toBe('first')
    expect(JSON.parse(String(init?.body))).toEqual({ ...input('edit'), clientKey: 'same' })
  } finally { history.replaceState(null, '', previous) }
})

it('sends a pending clear once on pagehide', () => {
  draftAutosaveFor('comment', { id: 'saved' }).schedule(null)
  hide()
  hide()
  expect(request).toHaveBeenCalledExactlyOnceWith('/api/drafts/saved', expect.objectContaining({ method: 'DELETE', keepalive: true }))
})

it.each([false, true])('retires only the cleared mirror before unload (other tab edited: %s)', changed => {
  announceSessionChange('viewer')
  try {
    const row = { ...input('previous'), type: 'comment' as const, id: 'saved', userId: 'viewer', updatedAt: '2026-12-01' }
    writeComposerDraft(row, 'workspace')
    const draft = composerDraftAutosave('comment', 'issue', 'issue', 'workspace', row)
    draft.schedule(null)
    if (changed) writeComposerDraft({ ...row, body: 'newer', updatedAt: '2026-12-02' }, 'workspace')
    hide()
    expect(readComposerDraft('comment', 'issue', 'workspace')?.body).toBe(changed ? 'newer' : undefined)
  } finally {
    clearComposerDraft('comment', 'issue', 'viewer', 'workspace')
    announceSessionChange()
  }
})

it.each(['server', 'mirror'])('checks the opened %s revision for a delayed clear', async source => {
  announceSessionChange('viewer')
  try {
    const row = { id: 'saved', type: 'project_update' as const, resourceId: 'project', body: 'Shown', userId: 'viewer', updatedAt: '2026-12-01T00:00:00.123456789Z' }
    writeComposerDraft(row, 'workspace')
    const opened = source === 'server' ? row : readComposerDraft(row.type, row.resourceId, 'workspace')
    const draft = composerDraftAutosave(row.type, 'project', row.resourceId, 'workspace', opened)
    draft.schedule(null)
    writeComposerDraft({ ...row, body: 'Other tab', updatedAt: '2026-12-02' }, 'workspace')
    await vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY)
    expect.soft(readComposerDraft(row.type, row.resourceId, 'workspace')?.body).toBe('Other tab')
    expect(request).toHaveBeenCalledExactlyOnceWith('/api/drafts/saved?updatedAt=' + encodeURIComponent(row.updatedAt), expect.objectContaining({ method: 'DELETE' }))
  } finally {
    clearComposerDraft('project_update', 'project', 'viewer', 'workspace')
    announceSessionChange()
  }
})

it('keeps a newer server revision available when a clear conflicts', async () => {
  const row = { ...input('previous'), id: 'saved', updatedAt: '2026-12-01' }
  const draft = composerDraftAutosave('comment', 'initiative', row.resourceId, undefined, row)
  request.mockResolvedValueOnce(Response.json({ error: 'conflict' }, { status: 409 }))
  draft.schedule(null)
  hide()
  await vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY)
  expect.soft(wasDiscardedDraft(row.id)).toBe(false)
  expect(request).toHaveBeenCalledExactlyOnceWith('/api/drafts/saved?updatedAt=2026-12-01', expect.objectContaining({ method: 'DELETE', keepalive: true }))
})

it('flushes a clear on pagehide as soon as the running create answers', async () => {
  let finish!: (response: Response) => void
  request.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  const draft = draftAutosaveFor('comment')
  draft.schedule(input('first'))
  draft.flush()
  draft.schedule(null)
  hide()
  expect(request).toHaveBeenCalledOnce()
  finish(saved())
  await vi.advanceTimersByTimeAsync(0)
  expect(request).toHaveBeenLastCalledWith('/api/drafts/saved?updatedAt=2026-12-01', expect.objectContaining({ method: 'DELETE', keepalive: true }))
})

it('shares 64 KiB across outstanding UTF-8 request bodies and releases it on completion', async () => {
  const text = '文'.repeat(12000)
  draftAutosaveFor('a').schedule(input(text))
  draftAutosaveFor('b').schedule(input(text))
  draftAutosaveFor('large').schedule(input(text + text))
  hide()
  const flags = () => request.mock.calls.map(([, init]) => Boolean(init?.keepalive))
  expect(flags()).toEqual([true, false, false])
  await vi.advanceTimersByTimeAsync(0)
  draftAutosaveFor('c').schedule(input(text))
  hide()
  expect(flags()).toEqual([true, false, false, true])
})

it('counts the complete serialized body at the keepalive boundary', async () => {
  const seed = { id: 'saved', clientKey: 'same' }
  const draft = draftAutosaveFor('comment', seed)
  const length = 64 * 1024 - JSON.stringify({ ...input(''), clientKey: seed.clientKey }).length
  draft.schedule(input('x'.repeat(length)))
  hide()
  expect(request.mock.calls[0][1]?.keepalive).toBe(true)
  await vi.advanceTimersByTimeAsync(0)
  draft.schedule(input('x'.repeat(length + 1)))
  hide()
  expect(request.mock.calls[1][1]?.keepalive).toBeFalsy()
})

it('keeps the ordinary serial save when an earlier request is running', async () => {
  const draft = draftAutosaveFor('comment')
  draft.schedule(input('first'))
  await vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY)
  expect(request.mock.calls[0][1]?.keepalive).toBeFalsy()
  let finish!: (response: Response) => void
  request.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  draft.schedule(input('second'))
  draft.flush()
  draft.schedule(input('third'))
  hide()
  expect(request).toHaveBeenCalledTimes(2)
  finish(saved())
  await vi.advanceTimersByTimeAsync(DRAFT_AUTOSAVE_DELAY)
  expect(request).toHaveBeenCalledTimes(3)
  expect(request.mock.calls[2][1]?.keepalive).toBeFalsy()
  expect(JSON.parse(String(request.mock.calls[2][1]?.body)).body).toBe('third')
})
