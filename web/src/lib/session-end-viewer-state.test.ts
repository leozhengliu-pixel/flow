import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

const api = vi.hoisted(() => {
  const calls: Array<{ kind: string; resolve: (value: unknown) => void; reject: (error: unknown) => void }> = []
  const record = (kind: string) => new Promise((resolve, reject) => { calls.push({ kind, resolve, reject }) })
  return { calls, record }
})
vi.mock('@/lib/api', async importOriginal => ({
  ...(await importOriginal<typeof import('@/lib/api')>()),
  createDraft: () => api.record('create'),
  updateDraft: () => api.record('update'),
  deleteDraft: () => api.record('delete'),
  addFavorite: () => api.record('addFavorite'),
  removeFavorite: () => api.record('removeFavorite'),
  setPulseSubscription: async (_type: string, _id: string, subscribed: boolean) => ({ subscribed }),
  setInitiativeProjectUpdatesSubscription: async (_id: string, subscribed: boolean) => ({ subscribed }),
}))

import { completeActionDialog, currentActionDialog } from '@/components/ui/action-dialog-service'
import { clearSessionCaches, flushBeforeSessionEnd, registerSessionEditor, SESSION_FLUSH_BOUND_MS } from '@/lib/session-cache-registry'
import { ApiError } from '@/lib/api-client'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { getDocumentContent, resetDocumentContentEditorState, setDocumentContent } from '@/components/documents/document-content-editor-state'
import { confirmAuthSession } from './api-startup'
import { logoutAccount } from '@/lib/api'
import { liveActorUser, setLiveApplicationIdentities } from './actor-attribution'
import { DraftAutosave, draftAutosaveFor, resetDraftAutosaves } from './draft-autosave'
import { overlayPendingFavoriteIntents, resetFavoriteIntents, toggleFavorite } from './favorites'
import { getInlineFilter, setInlineFilterTerm } from './inline-filter'
import { queueIssueUpdate, queueIssueWrite, resetIssueMutationQueue } from './issue-mutation-queue'
import { changeInitiativeProjectUpdatesSubscription, changePulseSubscription, resetInitiativeProjectUpdatesChoices, resetPulseSessionChoices, sessionPulseChoice } from './pulse-subscriptions'
import { overlayUserSettings, resetUserSettingsOverrides, trackUserSettingsWrite } from './user-settings-overrides'

beforeEach(async () => {
  await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
  api.calls.length = 0
  vi.useFakeTimers()
})
afterEach(() => {
  vi.useRealTimers()
  resetUserSettingsOverrides(); resetPulseSessionChoices(); resetInitiativeProjectUpdatesChoices(); resetFavoriteIntents()
  resetIssueMutationQueue(); resetDraftAutosaves(); resetDocumentContentEditorState(); setLiveApplicationIdentities(null)
})

describe('viewer state is dropped when the session ends', () => {
  it('user-settings overrides', () => {
    trackUserSettingsWrite('acme', { theme: 'dark' } as never)
    expect(overlayUserSettings('acme', { theme: 'light' } as never)).toMatchObject({ theme: 'dark' })
    clearSessionCaches()
    expect(overlayUserSettings('acme', { theme: 'light' } as never)).toMatchObject({ theme: 'light' })
  })

  it('live application identities', () => {
    setLiveApplicationIdentities([{ id: 'app-user', app: true, displayName: 'Renamed' }])
    const user = { id: 'app-user', app: true, displayName: 'Old' }
    expect(liveActorUser(user).displayName).toBe('Renamed')
    clearSessionCaches()
    expect(liveActorUser(user).displayName).toBe('Old')
  })

  it('pulse subscription choices', async () => {
    await changePulseSubscription('project', 'p1', true)
    await changeInitiativeProjectUpdatesSubscription('i1', true)
    expect(sessionPulseChoice('project', 'p1')).toBe(true)
    clearSessionCaches()
    expect(sessionPulseChoice('project', 'p1')).toBeUndefined()
    const { renderHook } = await import('@testing-library/react')
    const { useInitiativeProjectUpdatesSubscription } = await import('./pulse-subscriptions')
    expect(renderHook(() => useInitiativeProjectUpdatesSubscription('i1')).result.current.subscribed).toBe(false)
  })

  it('inline filter terms', () => {
    setInlineFilterTerm('issues', 'secret term')
    clearSessionCaches()
    expect(getInlineFilter('issues').lastSearchTerm).toBe('')
  })

  it('the document content mirror', () => {
    setDocumentContent('doc-1', 'private body', 'state')
    clearSessionCaches()
    expect(getDocumentContent('doc-1')).toBeUndefined()
  })

  it('pending favorite intents, and a request waiting behind another is never sent', async () => {
    const data = makeBootstrap()
    const base = { workspaceKey: data.workspace.urlKey, userId: viewer.id, resourceType: 'issue', resourceId: 'i1', currentlyFavorited: false }
    const first = toggleFavorite(base)
    void first.catch(() => undefined)
    const second = toggleFavorite({ ...base, resourceId: 'i1', currentlyFavorited: false, nextFavorite: false })
    void second.catch(() => undefined)
    expect(overlayPendingFavoriteIntents(data).favorites).not.toBe(data.favorites)
    clearSessionCaches()
    expect(overlayPendingFavoriteIntents(data)).toBe(data)
    api.calls[0]?.resolve(undefined)
    await vi.advanceTimersByTimeAsync(0)
    expect(api.calls.map(call => call.kind)).toEqual(['addFavorite'])
  })

  it('issue writes still waiting are rejected, not sent for the next viewer', async () => {
    let release!: () => void
    const sent = vi.fn(async () => ({ id: 'i1', version: 3 }))
    const first = queueIssueWrite('i1', () => new Promise(resolve => { release = () => resolve({ id: 'i1', version: 2 }) }))
    const waiting = queueIssueUpdate('i1', '/api/issues/i1', { title: 'typed by the first viewer' } as never, sent as never)
    const rejected = waiting.then(() => 'sent', error => error)
    clearSessionCaches()
    release()
    await first
    const outcome = await rejected
    expect(sent).not.toHaveBeenCalled()
    expect(outcome).toBeInstanceOf(ApiError)
  })

  it('the first viewer\'s in-flight write does not seed the next viewer\'s versions', async () => {
    let release!: () => void
    const first = queueIssueWrite('i1', () => new Promise(resolve => { release = () => resolve({ id: 'i1', version: 5 }) }))
    clearSessionCaches()
    release()
    await first
    const send = vi.fn(async (input: { expectedVersion?: number }) => ({ id: 'i1', version: (input.expectedVersion ?? 0) + 1 }))
    await queueIssueUpdate('i1', '/api/issues/i1', { title: 'x', expectedVersion: 4 } as never, send as never)
    expect(send).toHaveBeenCalledWith(expect.objectContaining({ expectedVersion: 4 }))
  })

  it('draft saves waiting for the autosave delay are not sent after logout', async () => {
    const autosave = draftAutosaveFor('acme|comment|issue|i1|top-level')
    autosave.schedule({ type: 'comment', resourceId: 'i1', title: '', body: 'half typed', metadata: {} } as never)
    clearSessionCaches()
    await vi.advanceTimersByTimeAsync(5_000)
    expect(api.calls).toEqual([])
    autosave.flush()
    expect(api.calls).toEqual([])
    expect(draftAutosaveFor('acme|comment|issue|i1|top-level')).not.toBe(autosave)
  })

  it('a workspace-scoped clear keeps unsaved work of the same viewer', async () => {
    const autosave = new DraftAutosave()
    autosave.schedule({ type: 'comment', resourceId: 'i1', title: '', body: 'kept', metadata: {} } as never)
    setInlineFilterTerm('issues', 'kept')
    clearSessionCaches(viewer.id, 'acme')
    expect(getInlineFilter('issues').lastSearchTerm).toBe('kept')
    await vi.advanceTimersByTimeAsync(400)
    expect(api.calls.map(call => call.kind)).toEqual(['create'])
  })

  describe('flush before logout', () => {
    const draft = (body: string) => ({ type: 'comment', resourceId: 'i1', title: '', body, metadata: {} }) as never

    it('keeps queued edits when logout is cancelled at the deadline', async () => {
      let finish!: () => void
      const first = queueIssueWrite('i1', () => new Promise<void>(resolve => { finish = resolve }))
      const send = vi.fn(async () => undefined)
      const queued = queueIssueWrite('i1', send).catch(error => error)
      const confirmed = vi.fn()
      vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
      try {
        const logout = logoutAccount(confirmed)
        await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
        expect(currentActionDialog()).toMatchObject({ kind: 'confirm', confirmLabel: 'Log out' })
        expect(fetch).not.toHaveBeenCalled()
        finish()
        await first
        completeActionDialog(false)
        expect(await logout).toBe(false)
        await queued
        expect(send).toHaveBeenCalledOnce()
        expect(confirmed).not.toHaveBeenCalled()
        expect(fetch).not.toHaveBeenCalled()
      } finally { vi.unstubAllGlobals() }
    })

    it('asks before logging out after an editor save fails', async () => {
      const discard = vi.fn()
      const unregister = registerSessionEditor(async () => false, discard)
      vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
      try {
        const logout = logoutAccount()
        await vi.advanceTimersByTimeAsync(0)
        expect(currentActionDialog()).toMatchObject({ kind: 'confirm', title: 'Discard changes?' })
        expect(discard).not.toHaveBeenCalled()
        expect(fetch).not.toHaveBeenCalled()
        completeActionDialog(true)
        await logout
        expect(fetch).toHaveBeenCalledOnce()
        expect(discard).toHaveBeenCalledOnce()
      } finally { unregister(); vi.unstubAllGlobals() }
    })

    it('does not describe a retained document edit as discarded', async () => {
      const unregister = registerSessionEditor(async () => false, vi.fn(), () => true)
      vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
      try {
        const logout = logoutAccount()
        await vi.advanceTimersByTimeAsync(0)
        const dialog = currentActionDialog()
        completeActionDialog(false)
        expect(await logout).toBe(false)
        expect(dialog).toMatchObject({ title: 'Log out?', description: 'Could not save your changes' })
        expect(fetch).not.toHaveBeenCalled()
      } finally { unregister(); vi.unstubAllGlobals() }
    })

    it('reports a draft still waiting for a retry at logout', async () => {
      const autosave = draftAutosaveFor('acme|comment|issue|i1|top-level')
      autosave.schedule(draft('keep me'))
      const saving = flushBeforeSessionEnd()
      api.calls[0].reject(new Error('offline'))
      expect(await saving).toBe(false)
      expect(autosave.latest?.body).toBe('keep me')
    })

    it('reports a queued issue write rejected during logout', async () => {
      const failed = queueIssueWrite('i1', async () => { throw new Error('offline') }).catch(error => error)
      expect(await flushBeforeSessionEnd()).toBe(false)
      await failed
    })

    it('saves a draft typed right before logout as the current viewer', async () => {
      const autosave = draftAutosaveFor('acme|comment|issue|i1|top-level')
      autosave.schedule(draft('typed just now'))
      let done = false
      const flushed = flushBeforeSessionEnd().then(() => { done = true })
      await vi.advanceTimersByTimeAsync(0)
      expect(api.calls.map(call => call.kind)).toEqual(['create'])
      expect(done).toBe(false)
      api.calls[0].resolve({ id: 'd1', userId: 'u', type: 'comment', title: '', body: '', createdAt: '', updatedAt: '' })
      await flushed
      expect(done).toBe(true)
      clearSessionCaches()
      await vi.advanceTimersByTimeAsync(5_000)
      expect(api.calls.map(call => call.kind)).toEqual(['create'])
    })

    it('stops logout when the session changes during the flush', async () => {
      vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
      try {
        draftAutosaveFor('team|comment|issue|i1').schedule(draft('pending'))
        const result = logoutAccount().catch(error => error)
        await vi.advanceTimersByTimeAsync(0)
        clearSessionCaches()
        api.calls[0].resolve({ id: 'd' })
        await vi.advanceTimersByTimeAsync(0)
        await result
        expect(fetch).not.toHaveBeenCalled()
      } finally { vi.unstubAllGlobals() }
    })

    it('waits for queued issue writes before the logout request is made', async () => {
      const order: string[] = []
      let release!: () => void
      const first = queueIssueWrite('i1', () => new Promise(resolve => { release = () => { order.push('write'); resolve({ id: 'i1', version: 2 }) } }))
      vi.stubGlobal('fetch', vi.fn(async () => { order.push('logout'); return new Response('{}', { status: 200, headers: { 'content-type': 'application/json' } }) }))
      const loggedOut = logoutAccount().catch(() => undefined)
      await vi.advanceTimersByTimeAsync(100)
      expect(order).toEqual([])
      release()
      await first
      await vi.advanceTimersByTimeAsync(0)
      await loggedOut
      expect(order[0]).toBe('write')
      vi.unstubAllGlobals()
    })

    it.each([204, 503])('holds waiting writes at the deadline until logout answers %i', async status => {
      let finishFirst!: () => void
      let answer!: (response: Response) => void
      const first = queueIssueWrite('i1', () => new Promise<void>(resolve => { finishFirst = resolve }))
      const send = vi.fn(async () => ({ id: 'i1', version: 3 }))
      const queued = queueIssueUpdate('i1', '/api/issues/i1', { title: 'last' }, send as never).catch(error => error)
      vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>(resolve => { answer = resolve })))
      try {
        const logout = logoutAccount().catch(error => error)
        await vi.advanceTimersByTimeAsync(1499)
        expect(fetch).not.toHaveBeenCalled()
        await vi.advanceTimersByTimeAsync(1)
        expect(currentActionDialog()?.kind).toBe('confirm')
        expect(fetch).not.toHaveBeenCalled()
        completeActionDialog(true)
        await vi.advanceTimersByTimeAsync(0)
        expect(fetch).toHaveBeenCalledOnce()
        finishFirst()
        await first
        const another = queueIssueWrite('i2', send).catch(error => error)
        await vi.advanceTimersByTimeAsync(0)
        const duringLogout = send.mock.calls.length
        answer(new Response(null, { status }))
        const result = await logout
        const outcomes = await Promise.all([queued, another])
        expect(duringLogout).toBe(0)
        if (status === 204) {
          expect(result).toBeUndefined()
          expect(send).not.toHaveBeenCalled()
          for (const outcome of outcomes) expect(outcome).toMatchObject({ status: 401 })
        } else {
          expect(result).toMatchObject({ status: 503 })
          expect(send).toHaveBeenCalledTimes(2)
          for (const outcome of outcomes) expect(outcome).toMatchObject({ version: 3 })
        }
      } finally { vi.unstubAllGlobals() }
    })

    it('gives up after the bound and rejects what is still pending instead of sending it', async () => {
      const sent = vi.fn(async () => ({ id: 'i1', version: 3 }))
      void queueIssueWrite('i1', () => new Promise(() => undefined)).catch(() => undefined)
      const waiting = queueIssueUpdate('i1', '/api/issues/i1', { title: 'late' } as never, sent as never).then(() => 'sent', error => error)
      const flushed = flushBeforeSessionEnd(1500)
      await vi.advanceTimersByTimeAsync(1500)
      await flushed
      clearSessionCaches()
      expect(await waiting).toBeInstanceOf(ApiError)
      expect(sent).not.toHaveBeenCalled()
    })
  })
})

it('notices a new draft while another editor finishes', async () => {
  let finish!: () => void
  const stop = registerSessionEditor(() => new Promise<void>(resolve => { finish = resolve }), vi.fn())
  try {
    const result = flushBeforeSessionEnd()
    draftAutosaveFor('late').schedule({ type: 'comment', resourceId: 'i', body: 'late' })
    finish()
    expect(await result).toBe(false)
  } finally { stop() }
})

it('closes the question on session clear and keeps it on workspace clear', async () => {
  const stop = registerSessionEditor(async () => false, vi.fn())
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
  try {
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    clearSessionCaches(viewer.id, 'team')
    expect(currentActionDialog()?.kind).toBe('confirm')
    clearSessionCaches(viewer.id)
    const stale = currentActionDialog()
    if (stale) completeActionDialog(false)
    expect(await logout).toBe(false)
    expect(stale).toBeUndefined()
    expect(fetch).not.toHaveBeenCalled()
  } finally { stop(); vi.unstubAllGlobals() }
})

it('holds new writes while editors finish and resumes once on Cancel', async () => {
  let finish!: () => void
  const remove = registerSessionEditor(() => new Promise<void>(resolve => { finish = resolve }), vi.fn())
  const send = vi.fn(async () => undefined)
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
  try {
    const logout = logoutAccount()
    const write = queueIssueWrite('late', send).catch(error => error)
    await vi.advanceTimersByTimeAsync(0)
    const sent = send.mock.calls.length
    finish()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    if (currentActionDialog()) completeActionDialog(false)
    const result = await logout
    await write
    expect(sent).toBe(0)
    expect(result).toBe(false)
    expect(send).toHaveBeenCalledOnce()
    expect(fetch).not.toHaveBeenCalled()
  } finally { remove(); vi.unstubAllGlobals() }
})

it('keeps new issue and favorite edits separate from saves already being sent', async () => {
  let finish!: () => void
  const first = queueIssueWrite('i', () => new Promise<void>(resolve => { finish = resolve }))
  const send = vi.fn(async (input: { title?: string }) => ({ ...input, id: 'i', version: 2 }))
  const update = (title: string) => queueIssueUpdate('i', '/api/issues/i', { title }, send as never).catch(error => error)
  const old = update('old')
  vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 204 })))
  try {
    const logout = logoutAccount()
    const next = update('new')
    const favorite = toggleFavorite({ workspaceKey: 'team', userId: viewer.id, resourceType: 'issue', resourceId: 'i', currentlyFavorited: false }).catch(error => error)
    finish()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    const during = { titles: send.mock.calls.map(([input]) => input.title), favorites: api.calls.length }
    if (currentActionDialog()) completeActionDialog(false)
    await vi.advanceTimersByTimeAsync(0)
    api.calls[0]?.resolve({})
    await Promise.all([first, old, next, favorite, logout])
    expect(during).toEqual({ titles: ['old'], favorites: 0 })
    expect(send.mock.calls.map(([input]) => input.title)).toEqual(['old', 'new'])
    expect(api.calls.map(call => call.kind)).toEqual(['addFavorite'])
  } finally { vi.unstubAllGlobals() }
})

it.each(['issue', 'favorite'])('asks about a held %s without waiting for its own release', async kind => {
  let finish!: () => void
  const first = kind === 'issue'
    ? queueIssueWrite('i', () => new Promise<void>(resolve => { finish = resolve }))
    : toggleFavorite({ workspaceKey: 'team', userId: viewer.id, resourceType: 'issue', resourceId: 'i', currentlyFavorited: false })
  if (kind === 'favorite') finish = () => api.calls[0].resolve({})
  const send = vi.fn(async () => undefined)
  const logout = logoutAccount()
  const held = kind === 'issue'
    ? queueIssueWrite('i', send)
    : toggleFavorite({ workspaceKey: 'team', userId: viewer.id, resourceType: 'issue', resourceId: 'i', currentlyFavorited: true })
  finish()
  await first
  await vi.advanceTimersByTimeAsync(0)
  const asked = currentActionDialog()?.kind
  expect(send).not.toHaveBeenCalled()
  expect(api.calls).toHaveLength(kind === 'favorite' ? 1 : 0)
  await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
  completeActionDialog(false)
  await vi.advanceTimersByTimeAsync(0)
  api.calls[1]?.resolve({})
  await Promise.all([logout, held])
  expect(asked).toBe('confirm')
  if (kind === 'issue') expect(send).toHaveBeenCalledOnce()
  else expect(api.calls.map(call => call.kind)).toEqual(['addFavorite', 'removeFavorite'])
})
