import { completeActionDialog, currentActionDialog } from '@/components/ui/action-dialog-service'
import { act, renderHook } from '@testing-library/react'
import { useIssueAutosave } from '@/components/issue/editor/use-issue-autosave'
import { queueIssueWrite } from './issue-mutation-queue'
import { sendIssueChoices, uncertainIssueWrite } from './issue-label-choices'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { viewer } from '@/test/fixtures'
import { confirmAuthSession } from './api-startup'
import { fetchAuthSession, logoutAccount, updateIssue } from './api'
import { invalidateLocalStoreResponse, LocalStoreDB } from './local-store-db'
import { connectLocalOutbox, drainIssueEdits, queueDurableIssueEdit } from './local-store-outbox'
import type { OutboxEdit } from './local-store-outbox-model'
import { clearSessionCaches, registerSessionEditor, SESSION_FLUSH_BOUND_MS } from './session-cache-registry'

const scope = { viewerId: 'viewer', workspaceId: 'workspace', workspaceKey: 'team' }
const other = { ...scope, workspaceId: 'other', workspaceKey: 'second' }
const previous = { ...scope, viewerId: 'previous' }
const name = ({ viewerId, workspaceId }: typeof scope) => `flow-ls:${viewerId}:${workspaceId}`

beforeEach(async () => {
  await confirmAuthSession(Promise.resolve({ user: { ...viewer, id: scope.viewerId }, memberships: [], expiresAt: '' }))
})

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
  localStorage.clear()
})

async function confirmLogout() {
  expect(currentActionDialog()).toMatchObject({ kind: 'confirm', confirmLabel: 'Log out' })
  completeActionDialog(true)
  await vi.advanceTimersByTimeAsync(0)
}

function fixture() {
  vi.useFakeTimers()
  const events: string[] = []
  const stores = new Map<string, OutboxEdit[]>()
  const retain = (workspace: typeof scope, edits: OutboxEdit[] = []) => {
    stores.set(name(workspace), edits)
    localStorage.setItem('flow:local-store:' + name(workspace), JSON.stringify({
      workspaceKey: workspace.workspaceKey, authzEpoch: '2', token: crypto.randomUUID(),
    }))
    return edits
  }
  const pending = retain(scope)
  const append = vi.fn(async (edits: OutboxEdit[], edit: OutboxEdit) => {
    edits.push(edit)
    return true
  })
  const prune = vi.fn(async () => {})
  vi.spyOn(LocalStoreDB, 'openRetained').mockImplementation(async (viewerId, workspaceId, workspaceKey) => {
    const edits = stores.get(name({ viewerId, workspaceId, workspaceKey }))
    if (!edits) return undefined
    return {
      valid: true, close() {}, pendingEdits: async () => [...edits],
      writeWithinBudget: async (_: number, write: (budget: number) => Promise<boolean>) => write(10240),
      appendEdit: (edit: OutboxEdit) => append(edits, edit),
      markEditSent: async (id: string) => edits.find(edit => edit.id === id),
      settleEdit: async (edit: OutboxEdit) => {
        const index = edits.indexOf(edit)
        if (index < 0) return false
        edits.splice(index, 1)
        return true
      },
      clearSettledEdits: prune,
    } as unknown as LocalStoreDB
  })
  vi.stubGlobal('indexedDB', { deleteDatabase(key: string) {
    const request = {} as IDBOpenDBRequest
    queueMicrotask(() => {
      const edits = stores.get(key)!
      events.push(`delete ${key} with ${edits.length} pending`)
      edits.length = 0
      request.onsuccess?.(new Event('success'))
    })
    return request
  } })
  const patch = vi.fn(async (_headers: Headers, _signal: AbortSignal) => Response.json({}))
  const manifest = vi.fn(async (workspaceId: string) => Response.json({
    viewerId: scope.viewerId, workspaceId, schema: 2, authzEpoch: '2', head: '17', eventCursor: '10', revision: '1:1',
    capabilities: ['local-store-issues-v1', 'local-store-outbox-v1'],
  }))
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: { id: scope.viewerId } })
    if (url === '/api/issue-records/batch') {
      events.push('batch')
      return Response.json(JSON.parse(String(init.body)).issueIds.map((id: string) => ({ id })))
    }
    if (url.startsWith('/api/sync/manifest')) return manifest(new URL(url, location.origin).searchParams.get('workspaceId')!)
    if (init.method === 'PATCH') {
      const headers = new Headers(init.headers)
      events.push(`patch ${headers.get('X-Workspace-Key')}`)
      return patch(headers, init.signal!)
    }
    if (url === '/api/auth/logout') events.push('logout')
    return Response.json({})
  })
  const tab = connectLocalOutbox(scope, () => {}, () => {}, () => {})
  const enqueue = async () => {
    const queued = await queueDurableIssueEdit(scope, 'issue', { title: 'pending', expectedVersion: 1 })
    void queued!.acknowledged.catch(() => undefined)
    return queued!
  }
  return { events, pending, retain, tab, enqueue, patch, manifest, append, prune }
}

it.each(['offline', 503, 429])('retries a queued edit after %s with the same mutation ID before logout', async (failure) => {
  const { tab, patch, enqueue, events, pending } = fixture()
  try {
    if (typeof failure === 'number') patch.mockResolvedValueOnce(Response.json({}, { status: failure }))
    else patch.mockRejectedValueOnce(new TypeError('Failed to fetch'))
    tab.owner(true)
    const edit = await enqueue()
    await vi.advanceTimersByTimeAsync(50)
    expect(events).toEqual(['patch team'])
    expect(pending).toHaveLength(1)
    const id = pending[0].id
    await logoutAccount()
    expect(events).toEqual(['patch team', 'patch team', 'logout', `delete ${name(scope)} with 0 pending`])
    expect(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Mutation'))).toEqual([id, id])
    await expect(edit.acknowledged).resolves.toHaveProperty('issue')
  } finally { tab.close() }
})

it('waits for an edit being staged in a follower and sends the other retained workspace independently', async () => {
  const { tab, append, enqueue, retain, patch, events } = fixture()
  try {
    const saved = { id: crypto.randomUUID(), issueId: 'saved', createdAt: Date.now(), input: { expectedVersion: 1 } } as OutboxEdit
    retain(other, [saved])
    retain(previous, [{ ...saved, id: crypto.randomUUID() }])
    let release!: () => void
    append.mockImplementationOnce((edits, edit) => new Promise(resolve => {
      release = () => { edits.push(edit); resolve(true) }
    }))
    const staged = enqueue()
    await vi.advanceTimersByTimeAsync(0)
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const beforeAppend = [...events]
    release()
    await Promise.all([staged, logout])
    expect(beforeAppend).toEqual(['patch second'])
    expect(events.slice(0, 3)).toEqual(['patch second', 'patch team', 'logout'])
    expect(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Store'))).toEqual(['viewer', 'viewer'])
  } finally { tab.close() }
})

it.each(['offline', 'expired', 'unreadable', 'blocked'])('skips the viewer check for an idle retained store (%s)', async failure => {
  const { tab, events } = fixture()
  tab.close()
  const send = globalThis.fetch
  const session = vi.fn(async () => {
    if (failure === 'offline') throw new TypeError('offline')
    if (failure === 'expired') return new Response(null, { status: 401 })
    return Response.json({ user: { id: scope.viewerId } })
  })
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => url === '/api/auth/session' ? session() : send(url, init))
  if (failure === 'unreadable') vi.mocked(LocalStoreDB.openRetained).mockRejectedValue(new Error('unavailable'))
  if (failure === 'blocked') vi.mocked(LocalStoreDB.openRetained).mockReturnValue(new Promise(() => {}))
  const logout = logoutAccount()
  await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
  const dialog = currentActionDialog()
  if (dialog) completeActionDialog(false)
  await logout
  expect(session).not.toHaveBeenCalled()
  if (failure === 'unreadable' || failure === 'blocked') {
    expect(dialog).toMatchObject({ kind: 'confirm', confirmLabel: 'Log out' })
    expect(events).toEqual([])
  } else {
    expect(dialog).toBeUndefined()
    expect(events).toContain('logout')
  }
})

it.each(['blocked', 'unavailable'])('keeps offline edits when the outbox read is %s', async failure => {
  const { tab, enqueue, events, pending } = fixture()
  try { await enqueue() } finally { tab.close() }
  const db = await LocalStoreDB.openRetained(scope.viewerId, scope.workspaceId, scope.workspaceKey, 0, true)
  vi.spyOn(db!, 'pendingEdits').mockReturnValue(failure === 'blocked' ? new Promise(() => {}) : Promise.resolve(undefined))
  vi.mocked(LocalStoreDB.openRetained).mockResolvedValue(db)
  const logout = logoutAccount()
  await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
  const dialog = currentActionDialog()
  if (dialog) completeActionDialog(false)
  const result = await logout
  expect(events).toEqual([])
  expect(dialog).toMatchObject({ title: 'Discard changes?', confirmLabel: 'Log out', cancelLabel: 'Cancel' })
  expect(result).toBe(false)
  expect(pending).toHaveLength(1)
})

it('asks when a store with a known pending edit cannot be reopened', async () => {
  const { tab, enqueue, events } = fixture()
  try {
    await enqueue()
    vi.mocked(LocalStoreDB.openRetained).mockResolvedValue(undefined)
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const dialog = currentActionDialog()
    if (dialog) completeActionDialog(false)
    await logout
    expect(dialog?.kind).toBe('confirm')
    expect(events).toEqual([])
  } finally { tab.close() }
})

it.each([401, 503])('handles an offline retained edit when the viewer check returns %i', async status => {
  const { tab, enqueue, events, pending } = fixture()
  try { await enqueue() } finally { tab.close() }
  const send = globalThis.fetch
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) =>
    url === '/api/auth/session' ? Response.json({}, { status }) : send(url, init))
  const logout = logoutAccount()
  await vi.advanceTimersByTimeAsync(0)
  const dialog = currentActionDialog()
  if (dialog) completeActionDialog(false)
  await logout
  if (status === 401) {
    expect(dialog).toBeUndefined()
    expect(events).toContain('logout')
  } else {
    expect(dialog?.kind).toBe('confirm')
    expect(pending).toHaveLength(1)
    expect(events).toEqual([])
  }
})

it('does not count receipt cleanup as an unsaved edit', async () => {
  const { tab, events, enqueue, prune } = fixture()
  try {
    await enqueue()
    prune.mockReturnValue(new Promise(() => {}))
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    const dialog = currentActionDialog()
    if (dialog) completeActionDialog(false)
    await logout
    expect(dialog).toBeUndefined()
    expect(events).toEqual(['patch team', 'logout', `delete ${name(scope)} with 0 pending`])
  } finally { tab.close() }
})

it('sends retained edits from a sign-out page with no connected outbox', async () => {
  const { tab, enqueue, events, manifest, retain } = fixture()
  try { await enqueue() } finally { tab.close() }
  retain(other)
  manifest.mockClear()
  await logoutAccount()
  expect(events.slice(0, 2)).toEqual(['patch team', 'logout'])
  expect(manifest).toHaveBeenCalledExactlyOnceWith(scope.workspaceId)
})

it('asks before dropping a title typed while another store is saving', async () => {
  const { tab, enqueue, patch, events } = fixture()
  try {
    await enqueue()
    let finish!: () => void
    patch.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({})) }))
    const save = vi.fn(async () => {})
    const { result } = renderHook(() => useIssueAutosave(save))
    await act(async () => {
      const logout = logoutAccount()
      await vi.advanceTimersByTimeAsync(0)
      expect(events).toEqual(['patch team'])
      result.current.schedule({ title: 'last edit' })
      finish()
      await vi.advanceTimersByTimeAsync(0)
      const dialog = currentActionDialog()
      if (dialog) completeActionDialog(false)
      expect(await logout).toBe(false)
      expect(dialog?.confirmLabel).toBe('Log out')
      expect(events).toEqual(['patch team'])
      await result.current.flush()
      expect(save).toHaveBeenCalledExactlyOnceWith({ title: 'last edit' })
    })
  } finally { tab.close() }
})

it('keeps a failed outbox edit for another logout attempt', async () => {
  const { tab, enqueue, events, patch, pending } = fixture()
  try {
    await enqueue()
    patch.mockResolvedValueOnce(Response.json({}, { status: 503 }))
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    expect(events).toEqual(['patch team'])
    expect(currentActionDialog()?.kind).toBe('confirm')
    completeActionDialog(false)
    expect(await logout).toBe(false)
    expect(pending).toHaveLength(1)
    await logoutAccount()
    expect(events).toEqual(['patch team', 'patch team', 'logout', `delete ${name(scope)} with 0 pending`])
  } finally { tab.close() }
})

it('stops the last attempt at the shared deadline and clears the unsent edit', async () => {
  const { tab, enqueue, events, patch } = fixture()
  try {
    await enqueue()
    patch.mockImplementation((_headers, signal) => new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(signal.reason), { once: true })
    }))
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS - 1)
    const beforeDeadline = [...events]
    await vi.advanceTimersByTimeAsync(1)
    await confirmLogout()
    await logout
    expect(beforeDeadline).toEqual(['patch team'])
    expect(patch.mock.calls[0][1].aborted).toBe(true)
    expect(events).toEqual(['patch team', 'logout', `delete ${name(scope)} with 1 pending`])
  } finally { tab.close() }
})

it('checks the viewer again before sending a retained edit', async () => {
  const { tab, enqueue, manifest, events } = fixture()
  try {
    await enqueue()
    manifest.mockResolvedValueOnce(Response.json({
      ...previous, schema: 2, authzEpoch: '2', head: '17', eventCursor: '10', revision: '1:1',
      capabilities: ['local-store-issues-v1', 'local-store-outbox-v1'],
    }))
    manifest.mockClear()
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    await confirmLogout()
    await logout
    expect(manifest).toHaveBeenCalledOnce()
    expect(events).toEqual(['logout', `delete ${name(scope)} with 1 pending`])
  } finally { tab.close() }
})

it.each([undefined, scope.workspaceKey])('clears immediately without sending on forced session or workspace loss (%s)', async workspaceKey => {
  const { tab, enqueue, events } = fixture()
  try {
    await enqueue()
    clearSessionCaches(scope.viewerId, workspaceKey)
    await vi.advanceTimersByTimeAsync(0)
    expect(events).toEqual([`delete ${name(scope)} with 1 pending`])
  } finally { tab.close() }
})

it.each([401, 403])('deletes the store immediately on a %i during the sign-out access check', async status => {
  const { tab, enqueue, events, manifest } = fixture()
  try {
    await enqueue()
    manifest.mockResolvedValueOnce(Response.json({}, { status }))
    await logoutAccount()
    expect(events).toEqual([`delete ${name(scope)} with 1 pending`, 'logout'])
  } finally { tab.close() }
})

it('does not send after a forced sign-out interrupts the last access check', async () => {
  const { tab, enqueue, events, manifest } = fixture()
  try {
    await enqueue()
    let resume!: () => void
    const ready = manifest.getMockImplementation()!
    manifest.mockImplementationOnce(id => new Promise(resolve => { resume = () => resolve(ready(id)) }))
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
    expect(events).toEqual([`delete ${name(scope)} with 1 pending`])
    resume()
    await logout
    expect(events).toEqual([`delete ${name(scope)} with 1 pending`, 'logout'])
  } finally { tab.close() }
})

it('makes a final attempt while the normal writer is waiting to retry a busy response', async () => {
  const { tab, enqueue, patch, events } = fixture()
  try {
    patch.mockResolvedValueOnce(Response.json({ code: 'authorization_busy' }, {
      status: 503, headers: { 'Retry-After': '2' },
    }))
    tab.owner(true)
    await enqueue()
    await vi.advanceTimersByTimeAsync(50)
    expect(events).toEqual(['patch team'])
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    await logout
    await vi.advanceTimersByTimeAsync(2000)
    expect(events).toEqual(['patch team', 'patch team', 'logout', `delete ${name(scope)} with 0 pending`])
    expect(patch.mock.calls[1][0].get('X-Flow-Local-Mutation')).toBe(patch.mock.calls[0][0].get('X-Flow-Local-Mutation'))
  } finally { tab.close() }
})

it.each([false, true])('includes the next title when the editor is still saving (wait for receipt: %s)', async waitForReceipt => {
  const { tab, events, patch } = fixture()
  try {
    const titles: string[] = []
    const { result } = renderHook(() => useIssueAutosave(async input => {
      const edit = await queueDurableIssueEdit(scope, 'issue', { ...input, expectedVersion: 1 })
      titles.push(input.title!)
      if (waitForReceipt) await edit!.acknowledged
      else void edit!.acknowledged.catch(() => undefined)
    }))
    let release!: () => void
    patch.mockImplementationOnce(() => new Promise(resolve => { release = () => resolve(Response.json({})) }))
    await act(async () => {
      result.current.schedule({ title: 'A' })
      void result.current.flush()
      result.current.schedule({ title: 'AB' })
      const logout = logoutAccount()
      await vi.advanceTimersByTimeAsync(0)
      release()
      await vi.advanceTimersByTimeAsync(0)
      expect(events).toEqual(['patch team', 'patch team', 'logout', `delete ${name(scope)} with 0 pending`])
      await logout
    })
    expect(titles).toEqual(['A', 'AB'])
  } finally { tab.close() }
})

it.each([false, true])('waits for a delayed fallback within the original deadline (timeout: %s)', async timeout => {
  const { tab, events, manifest } = fixture()
  try {
    let decide!: () => void
    manifest.mockImplementationOnce(() => new Promise(resolve => {
      decide = () => resolve(Response.json({
        ...scope, schema: 2, authzEpoch: '2', head: '17', eventCursor: '10', revision: '1:1',
        capabilities: ['local-store-issues-v1'],
      }))
    }))
    let complete!: () => void
    const save = async () => {
      const queued = queueDurableIssueEdit(scope, 'issue', { title: 'first', expectedVersion: 1 })
      if (await queued!.catch(error => { throw error })) throw new Error('Expected ordinary write')
      await queueIssueWrite('issue', () => new Promise<void>(resolve => {
        events.push('ordinary')
        complete = () => { events.push('saved'); resolve() }
      }), scope.workspaceKey)
    }
    const saving = save()
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS - 1)
    decide()
    await vi.advanceTimersByTimeAsync(0)
    expect(events).toEqual(['ordinary'])
    if (timeout) {
      await vi.advanceTimersByTimeAsync(1)
      await confirmLogout()
      expect(events.slice(0, 2)).toEqual(['ordinary', 'logout'])
    }
    complete()
    await Promise.all([saving, logout])
    if (!timeout) expect(events.slice(0, 3)).toEqual(['ordinary', 'saved', 'logout'])
  } finally { tab.close() }
})

it.each([false, true])('keeps a running send through a handoff but not through sign-out (logout fails: %s)', async fails => {
  const { tab, enqueue, patch, events, pending } = fixture()
  try {
    const signals: AbortSignal[] = []
    const hang = async (_headers: Headers, signal: AbortSignal) => {
      signals.push(signal)
      return new Promise<Response>((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true }))
    }
    patch.mockImplementationOnce(hang)
    tab.owner(true)
    await enqueue()
    await vi.advanceTimersByTimeAsync(50)
    tab.owner(false)
    await vi.advanceTimersByTimeAsync(50)
    expect(signals[0].aborted).toBe(false)

    // The final attempt cannot finish within the bound either.
    if (fails) patch.mockImplementationOnce(hang)
    const send = globalThis.fetch
    vi.stubGlobal('fetch', async (url: string, init: RequestInit) => fails && url === '/api/auth/logout'
      ? Response.json({}, { status: 503 }) : send(url, init))
    const logout = logoutAccount().then(() => 'done', () => 'failed')
    await vi.advanceTimersByTimeAsync(0)
    expect(signals[0].aborted).toBe(true)
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    if (fails) await confirmLogout()
    expect(await logout).toBe(fails ? 'failed' : 'done')
    if (fails) {
      expect(pending).toHaveLength(1)
      tab.owner(true)
      await vi.advanceTimersByTimeAsync(50)
      expect(pending).toHaveLength(0)
    } else expect(events).toEqual(['patch team', 'patch team', 'logout', `delete ${name(scope)} with 0 pending`])
    expect(patch).toHaveBeenCalledTimes(fails ? 3 : 2)
    expect(new Set(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Mutation'))).size).toBe(1)
  } finally { tab.close() }
})

it('keeps fallback edits and new clicks closed through logout cleanup until a fresh session confirms', async () => {
  const { tab, manifest, patch, events } = fixture()
  const send = globalThis.fetch
  let answer!: (response: Response) => void
  vi.stubGlobal('fetch', vi.fn(send).mockImplementationOnce(() => new Promise<Response>(resolve => { answer = resolve })))
  const stale = fetchAuthSession()
  const deletion = {} as IDBOpenDBRequest
  vi.spyOn(indexedDB, 'deleteDatabase').mockReturnValue(deletion)
  let resume!: () => void
  manifest.mockImplementationOnce(() => new Promise(resolve => {
    resume = () => resolve(Response.json({
      ...scope, schema: 2, authzEpoch: '2', head: '17', eventCursor: '10', revision: '1:1',
      capabilities: ['local-store-issues-v1'],
    }))
  }))
  const edit = () => updateIssue('issue', { title: 'changed' }, scope.workspaceKey).catch(error => error)
  try {
    const fallback = queueDurableIssueEdit(scope, 'issue', { title: 'first', expectedVersion: 1 })!.then(staged => staged ?? edit(), edit)
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    await confirmLogout()
    expect(events).toEqual(['logout'])
    expect(deletion.onsuccess).toBeTypeOf('function')
    resume()
    const click = edit()
    await vi.advanceTimersByTimeAsync(0)
    deletion.onsuccess!(new Event('success'))
    await logout
    answer(Response.json({ user: { id: scope.viewerId } }))
    await stale
    const results = await Promise.all([fallback, click, edit()])
    expect(patch).not.toHaveBeenCalled()
    for (const result of results) expect(result).toMatchObject({ status: 401 })
    await fetchAuthSession()
    await edit()
    expect(patch).toHaveBeenCalledOnce()
  } finally { tab.close() }
})

it('includes an ordinary title already waiting behind the first save', async () => {
  const { tab, events } = fixture()
  try {
    let finish!: () => void
    const { result } = renderHook(() => useIssueAutosave(input => queueIssueWrite('issue', async () => {
      events.push(input.title!)
      if (input.title === 'A') await new Promise<void>(resolve => { finish = resolve })
    })))
    await act(async () => {
      result.current.schedule({ title: 'A' })
      void result.current.flush()
      result.current.schedule({ title: 'AB' })
      const logout = logoutAccount()
      finish()
      await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
      if (currentActionDialog()) completeActionDialog(false)
      await logout
      expect(events.slice(0, 3)).toEqual(['A', 'AB', 'logout'])
    })
  } finally { tab.close() }
})

it('holds a new outbox edit until Cancel and stages it once', async () => {
  const { tab, enqueue, append } = fixture()
  let finish!: () => void
  const previous = queueIssueWrite('one', () => new Promise<void>(resolve => { finish = resolve }))
  try {
    const logout = logoutAccount()
    const edit = enqueue()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    const during = append.mock.calls.length
    completeActionDialog(false)
    finish()
    await Promise.all([logout, edit, previous])
    expect(during).toBe(0)
    expect(append).toHaveBeenCalledOnce()
  } finally { tab.close() }
})

it.each(['disconnected', 'two declined edits'])('flushes ordinary writes before logout with %s', async mode => {
  const { tab, events, manifest } = fixture()
  const target = mode === 'disconnected' ? other : scope
  const titles = mode === 'disconnected' ? ['A'] : ['A', 'B']
  manifest.mockResolvedValue(Response.json({
    ...target, schema: 2, authzEpoch: '2', head: '17', eventCursor: '10', revision: '1:1',
    capabilities: ['local-store-issues-v1'],
  }))
  const unregister = registerSessionEditor(() => Promise.all(titles.map(async title => {
    const input = { title, expectedVersion: 1 }
    const staged = queueDurableIssueEdit(target, 'issue', input)
    if (staged && await staged) throw new Error('Expected ordinary write')
    await updateIssue('issue', input, target.workspaceKey)
  })), () => {})
  try {
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const beforeDeadline = [...events]
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    expect(beforeDeadline.slice(0, titles.length + 1)).toEqual([...titles.map(() => 'patch ' + target.workspaceKey), 'logout'])
  } finally { unregister(); tab.close() }
})

it('asks about a later title as soon as the earlier save finishes', async () => {
  const { tab, events } = fixture()
  try {
    let finish!: () => void
    const { result } = renderHook(() => useIssueAutosave(async input => {
      events.push(input.title!)
      if (input.title === 'A') await new Promise<void>(resolve => { finish = resolve })
    }))
    await act(async () => {
      result.current.schedule({ title: 'A' })
      const logout = logoutAccount()
      result.current.schedule({ title: 'AB' })
      finish()
      await vi.advanceTimersByTimeAsync(0)
      const asked = currentActionDialog()?.kind
      expect(events).toEqual(['A'])
      await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
      completeActionDialog(false)
      await logout
      await result.current.flush()
      expect(events).toEqual(['A', 'AB'])
      expect(asked).toBe('confirm')
    })
  } finally { tab.close() }
})

it('keeps a refused offline title for download even after the editor has closed', async () => {
  const { tab, patch, pending } = fixture()
  try {
    pending.push({ id: 'offline', issueId: 'issue', input: { title: 'my offline words', expectedVersion: 1 }, createdAt: Date.now() } as OutboxEdit)
    patch.mockResolvedValue(Response.json({ error: 'VERSION_CONFLICT' }, { status: 409 }))
    tab.owner(true)
    await vi.advanceTimersByTimeAsync(4000)
    expect(patch).toHaveBeenCalledOnce()
    expect(pending).toHaveLength(0)
    expect(localStorage.getItem('flow:title-recovery:viewer:workspace:issue')).toBe('my offline words')
  } finally { tab.close() }
})

it('clears only the saved workspace’s kept title when the outbox sends it', async () => {
  const { tab, enqueue } = fixture()
  const key = 'flow:title-recovery:viewer:workspace:issue'
  const otherKey = 'flow:title-recovery:viewer:other:issue'
  localStorage.setItem(key, 'earlier title')
  localStorage.setItem(otherKey, 'other title')
  try {
    const edit = await enqueue()
    expect(localStorage.getItem(key)).toBe('earlier title')
    tab.owner(true)
    await vi.advanceTimersByTimeAsync(4000)
    await edit.acknowledged
    expect(localStorage.getItem(key)).toBeNull()
    expect(localStorage.getItem(otherKey)).toBe('other title')
  } finally { tab.close() }
})

it('finishes a queued title at sign-out and waits for Cancel before sending later typing', async () => {
  const { tab, events } = fixture()
  let finish!: () => void
  const { result, unmount } = renderHook(() => useIssueAutosave(async input => {
    events.push(input.title!)
    if (input.title === 'A') await new Promise<void>(resolve => { finish = resolve })
  }))
  try {
    await act(async () => {
      result.current.schedule({ title: 'A' })
      void result.current.flush()
      result.current.schedule({ title: 'AB' })
      const logout = logoutAccount()
      result.current.schedule({ title: 'ABC' })
      finish()
      await vi.advanceTimersByTimeAsync(0)
      const before = [...events]
      expect(currentActionDialog()?.kind).toBe('confirm')
      completeActionDialog(false)
      expect(await logout).toBe(false)
      await result.current.flush()
      expect(before).toEqual(['A', 'AB'])
      expect(events).toEqual(['A', 'AB', 'ABC'])
    })
  } finally { unmount(); tab.close() }
})

it.each([{ addedLabelIds: ['a'] }, { addedSubscriberIds: ['a'] }])('retains the mutation ID for a versionless choice after a lost reply %j', async change => {
  const { tab, patch, pending } = fixture()
  try {
    patch.mockRejectedValueOnce(new TypeError('Failed to fetch'))
    tab.owner(true)
    const queued = await queueDurableIssueEdit(scope, 'issue', change)
    expect(queued).toBeDefined()
    await vi.advanceTimersByTimeAsync(50)
    expect(pending[0].input).toEqual(change)
    const id = pending[0].id
    await vi.advanceTimersByTimeAsync(2000)
    await expect(queued!.acknowledged).resolves.toHaveProperty('issue')
    expect(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Mutation'))).toEqual([id, id])
  } finally { tab.close() }
})

it('drains an overlapping retained issue edit before a batch', async () => {
  const { tab, patch, enqueue, pending } = fixture()
  try {
    const queued = await enqueue()
    const signal = new AbortController().signal
    await drainIssueEdits(scope, new Set(['another']), signal)
    expect(patch).not.toHaveBeenCalled()
    await drainIssueEdits(scope, new Set(['issue']), signal)
    await expect(queued.acknowledged).resolves.toHaveProperty('issue')
    expect(patch).toHaveBeenCalledOnce()
    expect(pending).toEqual([])
  } finally { tab.close() }
})

it('replays a label, subscription and its undo in click order after going offline and reopening', async () => {
  const { tab, patch, pending } = fixture()
  const inputs = [{ addedLabelIds: ['a'] }, { addedSubscriberIds: ['viewer'] }, { removedSubscriberIds: ['viewer'] }]
  const signal = new AbortController().signal
  patch.mockRejectedValue(new TypeError('Failed to fetch'))
  tab.owner(true)
  const writes = Promise.allSettled(inputs.map(input => sendIssueChoices(['issue'], input, scope.workspaceKey, scope, signal, vi.fn(), vi.fn())))
  try {
    await vi.advanceTimersByTimeAsync(500)
    expect(pending.map(edit => edit.input)).toEqual(inputs)
  } finally { tab.close() }
  await writes
  const ids = pending.map(edit => edit.id)
  patch.mockReset().mockImplementation(async () => Response.json({ id: 'issue' }))
  const reopened = connectLocalOutbox(scope, () => {}, () => {}, () => {})
  try {
    reopened.owner(true)
    await vi.advanceTimersByTimeAsync(3000)
    expect(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Mutation'))).toEqual(ids)
    expect(pending).toEqual([])
  } finally { reopened.close() }
})

it.each(['retry', 'offline'])('orders an overlapping label batch after the durable receipt (%s)', async mode => {
  const { tab, patch, events } = fixture()
  try {
    if (mode === 'retry') patch.mockResolvedValueOnce(Response.json({ error: 'Unsupported field "clearLabels"' }, { status: 400 }))
    else patch.mockRejectedValue(new TypeError('Failed to fetch'))
    tab.owner(true)
    const queued = await queueDurableIssueEdit(scope, 'issue', { clearLabels: true })
    void queued!.acknowledged.catch(() => undefined)
    await vi.advanceTimersByTimeAsync(500)
    const saved = vi.fn(), failed = vi.fn()
    const batch = sendIssueChoices(['issue', 'second'], { addedLabelIds: ['a'] }, scope.workspaceKey, scope,
      new AbortController().signal, saved, failed).catch(error => failed(['issue', 'second'], error))
    await vi.advanceTimersByTimeAsync(500)
    expect(events).toEqual(['patch team'])
    expect(saved).not.toHaveBeenCalled()
    expect(failed).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(mode === 'retry' ? 2000 : 30000)
    await batch
    if (mode === 'retry') {
      expect(events).toEqual(['patch team', 'patch team', 'batch'])
      expect(saved).toHaveBeenCalledExactlyOnceWith([{ id: 'issue' }, { id: 'second' }])
      expect(failed).not.toHaveBeenCalled()
    } else {
      expect(events).not.toContain('batch')
      expect(saved).not.toHaveBeenCalled()
      expect(failed).toHaveBeenCalledOnce()
      expect(uncertainIssueWrite(failed.mock.calls[0][1])).toBe(false)
    }
  } finally { tab.close() }
})

it.each(['clearLabels', 'clearSubscribers'] as const)('retries %s on an unsupported peer with the original ID', async field => {
  const input = field === 'clearLabels' ? { clearLabels: true } as const : { clearSubscribers: true } as const
  const { tab, patch, pending } = fixture()
  try {
    patch.mockResolvedValueOnce(Response.json({ error: `Unsupported field "${field}"` }, { status: 400 }))
    tab.owner(true)
    const queued = await queueDurableIssueEdit(scope, 'issue', input)
    await vi.advanceTimersByTimeAsync(1000)
    expect(patch).toHaveBeenCalledOnce()
    expect(pending[0].input).toEqual(input)
    const id = pending[0].id
    await vi.advanceTimersByTimeAsync(2000)
    await expect(queued!.acknowledged).resolves.toHaveProperty('issue')
    expect(patch.mock.calls.map(([headers]) => headers.get('X-Flow-Local-Mutation'))).toEqual([id, id])
  } finally { tab.close() }
})

it.each(['append', 'sweep'])('keeps a receipt for an hour after delayed settlement during %s', async cleanup => {
  vi.useFakeTimers()
  const hour = 3600000
  const edit: OutboxEdit = { id: 'late', editor: 'tab', issueId: 'issue', createdAt: Date.now() - 2 * hour,
    order: 1, bytes: 300, input: { clearLabels: true } }
  let row = edit
  const remove = vi.fn()
  const db = Object.create(LocalStoreDB.prototype, {
    valid: { value: true },
    transaction: { value: (_stores: string[], _mode: string, work: (tx: unknown, done: () => void) => void) => {
      const request = { result: [row] as unknown, onsuccess: () => {} }
      const rows = {
        getAll: () => request, put: (value: OutboxEdit) => { row = value }, add: vi.fn(), delete: remove,
        openCursor: () => { request.result = { value: row, delete: remove, continue: vi.fn() }; return request },
      }
      const meta = { get: () => ({ result: { bytes: 0 } }), put: vi.fn() }
      work({ objectStore: (key: string) => key === '_outbox' ? rows : meta }, () => {})
      request.onsuccess()
    } },
  }) as LocalStoreDB
  await db.settleEdit(edit, { ok: true })
  const prune = () => cleanup === 'append'
    ? db.appendEdit({ ...edit, id: 'new', createdAt: Date.now() }, 10240)
    : db.clearSettledEdits(Date.now() - hour)
  await prune()
  expect(remove).not.toHaveBeenCalled()
  vi.advanceTimersByTime(hour + 1)
  await prune()
  expect(remove).toHaveBeenCalledOnce()
})
