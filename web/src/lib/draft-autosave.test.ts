import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError, request } from '@/lib/api-client'
import { beginSessionFlush, clearSessionCaches } from './session-cache-registry'
import { composerDraftAutosave, draftAutosaveFor, DraftAutosave, linkedDraft, resetDraftAutosaves, wasDiscardedDraft, type DraftSaveInput } from './draft-autosave'
import { clearComposerDraft, readComposerDraft, writeComposerDraft } from './composer-drafts'
import { announceSessionChange } from './local-store-db'

type Call = { kind: 'create' | 'update' | 'delete'; id?: string; input?: Record<string, unknown>; resolve: (value: unknown) => void; reject: (reason: unknown) => void }
const api = vi.hoisted(() => {
  const calls: Call[] = []
  const record = (kind: Call['kind'], id?: string, input?: Record<string, unknown>) => new Promise((resolve, reject) => { calls.push({ kind, id, input, resolve, reject }) })
  return { calls, record }
})
vi.mock('@/lib/api', () => ({
  createDraft: (input: Record<string, unknown>) => api.record('create', undefined, input),
  updateDraft: (id: string, input: Record<string, unknown>) => api.record('update', id, input),
  deleteDraft: (id: string) => api.record('delete', id),
}))

const input = (body: string): DraftSaveInput => ({ type: 'project_update', resourceId: 'project-1', title: 'Project', body, metadata: { resourceType: 'project', health: 'onTrack' } })
const saved = (id: string) => ({ id, userId: 'viewer', type: 'project_update', title: 'Project', body: '', createdAt: '', updatedAt: '' })
const flush = () => vi.advanceTimersByTimeAsync(0)
const kinds = () => api.calls.map(call => call.kind)

beforeEach(() => { api.calls.length = 0; resetDraftAutosaves(); vi.useFakeTimers() })
afterEach(() => { vi.useRealTimers() })

describe.each([
  ['issue', 'comment'],
  ['project', 'comment'],
  ['project', 'project_update'],
  ['initiative', 'comment'],
  ['initiative', 'initiative_update'],
] as const)('%s %s local mirror', (resourceType, type) => {
  const resourceId = resourceType + '-1'
  const mode = resourceType === 'initiative' ? 'select' : 'open'
  const server = { ...saved('mirror'), type, resourceId, metadata: { resourceType }, body: 'Server', updatedAt: '2026-10-02' }
  const original = location.href
  beforeEach(() => {
    announceSessionChange('viewer')
    writeComposerDraft({ ...server, body: 'Mirror', updatedAt: '2099-01-01' }, 'workspace')
    history.replaceState(null, '', '?draftId=mirror')
  })
  afterEach(() => {
    history.replaceState(null, '', original)
    clearComposerDraft(type, resourceId, 'viewer', 'workspace')
    announceSessionChange()
  })
  const openMirror = () => composerDraftAutosave(type, resourceType, resourceId, 'workspace', readComposerDraft(type, resourceId, 'workspace'), mode)
  const reopen = () => composerDraftAutosave(type, resourceType, resourceId, 'workspace', linkedDraft([server], resourceId, 'workspace', type), mode)

  it.each(['unchanged', 'replaced', 'different draft'])('checks the local copy when discard finishes (%s)', async state => {
    const draft = reopen()
    const other = { ...server, id: 'other', body: 'Keep this' }
    if (state === 'different draft') writeComposerDraft(other, 'workspace')
    const done = draft.discard()
    expect(api.calls).toMatchObject([{ kind: 'delete', id: server.id }])
    if (state === 'replaced') writeComposerDraft({ ...server, body: 'Keep this', updatedAt: '2026-10-03' }, 'workspace')
    api.calls[0].resolve(undefined)
    expect(await done).toBe(true)
    expect(readComposerDraft(type, resourceId, 'workspace')?.body).toBe(state === 'unchanged' ? undefined : 'Keep this')
  })

  it('adopts the server card after leaving an unchanged mirror', () => {
    const draft = openMirror()
    expect(draft.latest?.body).toBe('Mirror')
    draft.schedule(draft.latest!)
    draft.flush()
    expect(reopen().latest?.body).toBe('Server')
    expect(draft.dirty).toBe(false)
    expect(kinds()).toEqual([])
  })

  it('adopts the newer card after typing and undoing before leaving', async () => {
    const draft = openMirror()
    const original = draft.latest!
    draft.schedule({ ...original, body: 'Typed' })
    draft.schedule(original)
    draft.flush()
    expect(draft.idle).toBe(true)
    expect(kinds()).toEqual([])

    const card = reopen()
    expect(card.latest?.body).toBe('Server')
    const older = { ...server, body: 'Older', updatedAt: '2026-10-01' }
    composerDraftAutosave(type, resourceType, resourceId, 'workspace', older, mode)
    card.schedule({ ...card.latest!, body: card.latest!.body + ' edited' })
    card.flush()
    expect(api.calls).toMatchObject([{ kind: 'update', id: server.id, input: { body: 'Server edited' } }])
    api.calls[0].resolve({ ...server, body: 'Server edited', updatedAt: '2026-10-03' })
    await flush()
    expect(reopen().latest?.body).toBe('Server edited')
  })

  it.each(['pending', 'running', 'retrying', 'refused'])('keeps typed text while a save is %s', async state => {
    const draft = openMirror()
    draft.schedule({ ...draft.latest!, body: 'Typed' })
    if (state !== 'pending') draft.flush()
    if (state === 'retrying' || state === 'refused') {
      api.calls[0].reject(new ApiError('Save failed', state === 'retrying' ? 503 : 400))
      await flush()
    }
    expect(kinds()).toEqual(state === 'pending' ? [] : ['update'])
    expect(reopen().latest?.body).toBe('Typed')
    expect(draft.dirty).toBe(true)
  })

  it('keeps typed text when a save returned no revision', async () => {
    const draft = openMirror()
    draft.schedule({ ...draft.latest!, body: 'Typed' })
    draft.flush()
    api.calls[0].resolve({ ...server, body: 'Typed', updatedAt: undefined })
    await flush()
    expect(draft.idle).toBe(true)
    expect(reopen().latest?.body).toBe('Typed')
  })
})

describe('draft autosave', () => {
  it('keeps unsaved text and waits for an outstanding save even after undo', async () => {
    const open = (body: string, updatedAt: string) => composerDraftAutosave('project_update', 'project', 'project-1', 'workspace', { ...saved('draft'), ...input(body), updatedAt })
    const draft = open('First', '2026-09-01')
    draft.schedule(input('Typing'))
    expect(open('Second', '2026-09-02').latest?.body).toBe('Typing')
    draft.flush()
    draft.schedule(input('First'))
    draft.flush()
    expect(draft.dirty).toBe(false)
    expect(open('Second', '2026-09-02').latest?.body).toBe('First')
    api.calls[0].resolve({ ...saved('draft'), updatedAt: '2026-09-03' })
    await flush()
    expect(api.calls[1].input?.body).toBe('First')
    api.calls[1].resolve({ ...saved('draft'), updatedAt: '2026-09-04' })
    await flush()
    expect(open('Older', '2026-09-03').latest?.body).toBe('First')
    expect(open('Same', '2026-09-04').latest?.body).toBe('First')
    expect(open('Newer', '2026-09-05').latest?.body).toBe('Newer')
  })

  it('sends one create while it is pending and then only the latest content', async () => {
    const autosave = new DraftAutosave()
    autosave.schedule(input('a'))
    await vi.advanceTimersByTimeAsync(350)
    for (const body of ['ab', 'abc', 'abcd']) { autosave.schedule(input(body)); await vi.advanceTimersByTimeAsync(350) }
    expect(kinds()).toEqual(['create'])
    api.calls[0].resolve(saved('draft_1'))
    await flush()
    expect(kinds()).toEqual(['create', 'update'])
    expect(api.calls[1]).toMatchObject({ id: 'draft_1', input: { body: 'abcd', clientKey: api.calls[0].input?.clientKey } })
  })

  it('re-creates the latest edit when the draft API returns a normalized missing resource', async () => {
    const autosave = new DraftAutosave()
    autosave.seed({ id: 'old', input: input('first') })
    autosave.schedule(input('edited'))
    autosave.flush()
    api.calls[0].reject(new ApiError('resource not found', 404, 'NOT_FOUND'))
    await flush()
    expect(api.calls).toMatchObject([{ kind: 'update', id: 'old' }, { kind: 'create', input: { body: 'edited' } }])
    api.calls[1].resolve(saved('replacement'))
    await flush()
    expect(autosave.dirty).toBe(false)
  })

  it('re-creates only on the API’s own not found, never on a proxy 404 or a refused update', async () => {
    const autosave = new DraftAutosave()
    autosave.seed({ id: 'draft_old', input: input('kept') })
    autosave.schedule(input('kept, edited'))
    await vi.advanceTimersByTimeAsync(350)
    api.calls[0].reject(new ApiError('Request failed: 404', 404))
    await vi.advanceTimersByTimeAsync(1_000)
    expect(kinds()).toEqual(['update', 'update'])
    api.calls[1].reject(new ApiError('comment draft requires a valid parent resource', 400, 'comment draft requires a valid parent resource'))
    await vi.advanceTimersByTimeAsync(60_000)
    expect(kinds()).toEqual(['update', 'update'])
    autosave.schedule(input('kept, edited again'))
    await vi.advanceTimersByTimeAsync(350)
    const fetch = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json({ error: 'resource not found' }, { status: 404 }))
    try {
      const missing = await request('/api/drafts/draft_old', { method: 'PATCH' }).catch(error => error)
      expect(missing).toMatchObject({ status: 404, code: 'resource not found' })
      api.calls[2].reject(missing)
    } finally { fetch.mockRestore() }
    await flush()
    expect(kinds()).toEqual(['update', 'update', 'update', 'create'])
    expect(api.calls[3].input).toMatchObject({ body: 'kept, edited again' })
  })

  it('waits at sign-out for deletion when the composer was just emptied during creation', async () => {
    const draft = draftAutosaveFor('team|comment|issue|i1')
    draft.schedule(input('first'))
    draft.flush()
    draft.schedule(null)
    const logout = beginSessionFlush()
    const finished = vi.fn()
    void logout.saved.then(finished)
    try {
      await flush()
      expect(finished).not.toHaveBeenCalled()
      api.calls[0].resolve(saved('draft_1'))
      await flush()
      expect(api.calls[1]).toMatchObject({ kind: 'delete', id: 'draft_1' })
      expect(finished).not.toHaveBeenCalled()
      api.calls[1].resolve(undefined)
      expect(await logout.saved).toBe(true)
    } finally { logout.release() }
  })

  it('retries a temporary recovery failure before reporting a lost create cleared', async () => {
    const draft = new DraftAutosave()
    const cleared = vi.fn()
    draft.hooks = { cleared }
    draft.schedule(input('posted'))
    draft.flush()
    const done = draft.detach().discard()
    api.calls[0].reject(new TypeError('offline'))
    await flush()
    api.calls[1].reject(new ApiError('busy', 503))
    await vi.advanceTimersByTimeAsync(1_000)
    expect(cleared).not.toHaveBeenCalled()
    expect(api.calls[2]).toMatchObject({ kind: 'create', input: api.calls[0].input })
    api.calls[2].resolve(saved('draft_9'))
    await flush()
    expect(api.calls[3]).toMatchObject({ kind: 'delete', id: 'draft_9' })
    api.calls[3].resolve(undefined)
    await done
    expect(cleared).toHaveBeenCalledOnce()
  })

  it('reports a refused recovery to sign-out without claiming the draft was cleared', async () => {
    const draft = draftAutosaveFor('team|comment|issue|i1')
    const cleared = vi.fn()
    draft.hooks = { cleared }
    draft.schedule(input('posted'))
    draft.flush()
    draft.schedule(null)
    const logout = beginSessionFlush()
    try {
      api.calls[0].reject(new TypeError('offline'))
      await flush()
      api.calls[1].reject(new ApiError('forbidden', 403))
      expect(await logout.saved).toBe(false)
      expect(cleared).not.toHaveBeenCalled()
      expect(kinds()).toEqual(['create', 'create'])
    } finally { logout.release() }
  })

  it.each([403, 404])('checks whether deletion confirmed the draft is gone (%s)', async status => {
    const draft = new DraftAutosave()
    draft.seed({ id: 'draft_1' })
    const cleared = vi.fn()
    draft.hooks = { cleared }
    const done = draft.discard()
    const message = status === 404 ? 'resource not found' : 'forbidden'
    api.calls[0].reject(new ApiError(message, status, message))
    await flush()
    expect(kinds()).toEqual(['delete'])
    expect(await done).toBe(status === 404)
    expect(cleared).toHaveBeenCalledTimes(status === 404 ? 1 : 0)
  })

  it('resolves a create with an unknown outcome before deleting the sent draft', async () => {
    const autosave = new DraftAutosave()
    autosave.schedule(input('posted'))
    await vi.advanceTimersByTimeAsync(350)
    const sent = autosave.detach()
    const done = sent.discard()
    api.calls[0].reject(new TypeError('Failed to fetch'))
    await flush()
    // The lost create is asked again with the same key, and whatever it names is deleted.
    expect(api.calls[1]).toMatchObject({ kind: 'create', input: { clientKey: api.calls[0].input?.clientKey } })
    api.calls[1].resolve(saved('draft_9'))
    await flush()
    expect(api.calls[2]).toMatchObject({ kind: 'delete', id: 'draft_9' })
    api.calls[2].resolve(undefined)
    await done
    expect(wasDiscardedDraft('draft_9')).toBe(true)
    await vi.advanceTimersByTimeAsync(60_000)
    expect(api.calls).toHaveLength(3)
  })

  it('saves text that was still waiting for the autosave delay when its post fails', async () => {
    const autosave = new DraftAutosave()
    autosave.schedule(input('Typed just before posting'))
    const sent = autosave.detach()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(api.calls).toHaveLength(0)
    sent.restore()
    expect(autosave.latest?.body).toBe('Typed just before posting')
    expect(api.calls).toHaveLength(1)
    expect(api.calls[0]).toMatchObject({ kind: 'create', input: { body: 'Typed just before posting' } })
  })

  it('saves again after an update whose answer was lost, even when the text returns to the last known version', async () => {
    const autosave = new DraftAutosave()
    autosave.seed({ id: 'draft_1', input: input('Keep this') })
    autosave.schedule(input('Keep'))
    await vi.advanceTimersByTimeAsync(350)
    api.calls[0].reject(new TypeError('offline'))
    await flush()
    autosave.schedule(input('Keep this'))
    const sent = autosave.detach()
    sent.restore()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(api.calls[1]).toMatchObject({ kind: 'update', id: 'draft_1', input: { body: 'Keep this' } })
    api.calls[1].resolve(saved('draft_1'))
    await vi.advanceTimersByTimeAsync(60_000)
    expect(api.calls).toHaveLength(2)
  })

  it('does not save content the server already has', async () => {
    const autosave = new DraftAutosave()
    autosave.seed({ id: 'draft_old', input: input('same') })
    autosave.schedule({ ...input('same'), metadata: { health: 'onTrack', resourceType: 'project', bodyData: undefined } })
    await vi.advanceTimersByTimeAsync(5_000)
    expect(api.calls).toHaveLength(0)
  })
})

it('releases a pending post when its session ends before the answer', async () => {
  const draft = draftAutosaveFor('hanging-post')
  draft.schedule(input('Submitted'))
  let finish!: () => void
  const post = draft.detach().trackPost('Submitted', new Promise<void>(resolve => { finish = resolve }))
  expect(draft.hasPendingPost).toBe(true)
  clearSessionCaches()
  const next = beginSessionFlush()
  try {
    await vi.advanceTimersByTimeAsync(2000)
    expect.soft(await next.saved).toBe(true)
    expect.soft(draft.hasPendingPost).toBe(false)
  } finally {
    next.release()
    finish()
    await post
    await flush()
  }
  expect(kinds()).toEqual([])
})

it.each(['lost create', 'deletion retry'])('stops detached cleanup on session end during %s', async kind => {
  const autosave = draftAutosaveFor('team|comment|issue|i1')
  if (kind === 'lost create') {
    autosave.schedule(input('posted'))
    autosave.flush()
  } else autosave.seed({ id: 'd' })
  const done = autosave.detach().discard()
  if (kind === 'deletion retry') {
    api.calls[0].reject(new TypeError('offline'))
    await flush()
  }
  clearSessionCaches()
  if (kind === 'lost create') api.calls[0].reject(new TypeError('offline'))
  await vi.advanceTimersByTimeAsync(1000)
  expect(kinds()).toEqual([kind === 'lost create' ? 'create' : 'delete'])
  await done
})
