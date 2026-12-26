import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { fetchAuthSession, loginAccount, logoutAccount, setLastWorkspace, tokenAuthLogin } from './api'
import { issueDraft, issueDraftPrefix } from './composer-drafts'
import { draftAutosaveFor } from './draft-autosave'
import { confirmAuthSession } from './api-startup'
import { toast } from './toast'
import { announceSessionChange, invalidateLocalStoreResponse, localViewer, onLocalStoreSessionEnd } from './local-store-db'
import { completeActionDialog, confirmAction, currentActionDialog } from '@/components/ui/action-dialog-service'
import { clearSessionCaches, registerSessionEditor, SESSION_FLUSH_BOUND_MS } from './session-cache-registry'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { readNavigationCache, writeNavigationCache } from './navigation-cache'
import { queueIssueUpdate, queueIssueWrite } from './issue-mutation-queue'

const messages: unknown[] = []
class Channel extends EventTarget {
  static open = new Set<Channel>()
  constructor() { super(); Channel.open.add(this) }
  postMessage(data: unknown) {
    messages.push(data)
    for (const peer of Channel.open) if (peer !== this) peer.dispatchEvent(new MessageEvent('message', { data }))
  }
  close() { Channel.open.delete(this) }
}

beforeEach(async () => {
  vi.stubGlobal('BroadcastChannel', Channel)
  await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
  messages.length = 0
  vi.stubGlobal('fetch', vi.fn(async () => Response.json({ user: { id: 'next' } })))
})
afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  localStorage.clear()
  messages.length = 0
  Channel.open.clear()
  clearSessionCaches()
})

it('shares one pending logout across callers and releases it after completion', async () => {
  const first = logoutAccount()
  const second = logoutAccount()
  await Promise.all([first, second])
  expect(second).toBe(first)
  expect(fetch).toHaveBeenCalledOnce()
  await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
  await logoutAccount()
  expect(fetch).toHaveBeenCalledTimes(2)
})

it.each(['storage', 'channel', 'local', 'end', 'confirmed'])('cancels a stale logout on a session notice (%s)', async source => {
  vi.useFakeTimers()
  const unregister = registerSessionEditor(async () => false, vi.fn())
  const confirmed = vi.fn()
  try {
    const logout = logoutAccount(confirmed)
    await vi.advanceTimersByTimeAsync(0)
    tellViewer(viewer.id)
    expect(currentActionDialog()?.confirmLabel).toBe('Log out')
    if (source === 'confirmed') completeActionDialog(true)
    if (source === 'end') new Channel().postMessage({ type: 'session-ended' })
    else if (source === 'channel') new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    else if (source === 'local') await confirmAuthSession(Promise.resolve({ user: { ...viewer, id: 'next' }, memberships: [], expiresAt: '' }))
    else window.dispatchEvent(new StorageEvent('storage', { key: viewerKey, newValue: 'next' }))
    const stale = currentActionDialog()
    if (stale) completeActionDialog(true)
    expect(await logout).toBe(false)
    expect(stale).toBeUndefined()
    expect(confirmed).not.toHaveBeenCalled()
    expect(fetch).not.toHaveBeenCalledWith('/api/auth/logout', expect.anything())
  } finally { unregister(); vi.useRealTimers() }
})

it('withdraws only the queued logout on a session change', async () => {
  vi.useFakeTimers()
  const unregister = registerSessionEditor(async () => false, vi.fn())
  try {
    const other = confirmAction('Keep working?')
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    new Channel().postMessage({ type: 'session-ended' })
    expect(currentActionDialog()?.title).toBe('Keep working?')
    completeActionDialog(true)
    expect(await other).toBe(true)
    const stale = currentActionDialog()
    if (stale) completeActionDialog(false)
    await logout
    expect(stale).toBeUndefined()
    expect(fetch).not.toHaveBeenCalled()
  } finally { unregister(); vi.useRealTimers() }
})

it('lets the page drop the session when the storage module cannot load after logout', async () => {
  const dropSession = vi.fn()
  const load = vi.fn(() => { throw new Error('Storage module unavailable') })
  vi.doMock('./client-storage', load)
  try {
    await logoutAccount().then(dropSession)
    expect(load).toHaveBeenCalledOnce()
    expect(dropSession).toHaveBeenCalledOnce()
    expect(messages).toEqual([expect.objectContaining({ type: 'session-ended' })])
  } finally { vi.doUnmock('./client-storage') }
})

it('announces successful logout to peers over either transport and leaves this tab to its redirect', async () => {
  const local = vi.fn()
  const stop = onLocalStoreSessionEnd(local)
  const storage = vi.spyOn(Storage.prototype, 'setItem')
  try {
    writeNavigationCache(viewer.id, 'workspace', makeBootstrap())
    await logoutAccount()
    expect(readNavigationCache(viewer.id, 'workspace')).toBeUndefined()
    expect(messages).toEqual([expect.objectContaining({ type: 'session-ended' })])
    expect(local).not.toHaveBeenCalled()
    const notice = storage.mock.calls.find(([key]) => key === 'flow:local-store:session-ended')
    expect(notice).toBeDefined()
    window.dispatchEvent(new StorageEvent('storage', { key: notice![0], newValue: notice![1] }))
    expect(local).toHaveBeenCalledOnce()
    new Channel().postMessage({ type: 'session-ended' })
    expect(local).toHaveBeenCalledTimes(2)
  } finally { stop() }
})

it.each(['cancel', 'retry', 'switch'])('bounds an unanswered logout (%s)', async choice => {
  vi.useFakeTimers()
  let reply!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { reply = resolve }))
  const confirmed = vi.fn()
  const send = vi.fn(async () => 'saved')
  const logout = logoutAccount(confirmed)
  try {
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledWith('/api/auth/logout', expect.anything())
    const edit = queueIssueWrite('issue', send).catch(error => error)
    await vi.advanceTimersByTimeAsync(4999)
    expect(send).not.toHaveBeenCalled()
    if (choice === 'switch') clearSessionCaches(viewer.id)
    await vi.advanceTimersByTimeAsync(1)
    if (choice !== 'switch') expect(send).toHaveBeenCalledOnce()
    expect(vi.mocked(fetch).mock.calls[0][1]?.signal?.aborted).toBe(true)
    if (choice !== 'switch') {
      expect(currentActionDialog()).toMatchObject({ kind: 'confirm', title: 'Logging out took too long', confirmLabel: 'Try again', cancelLabel: 'Cancel' })
      completeActionDialog(choice === 'retry')
    }
    await vi.advanceTimersByTimeAsync(0)
    expect(currentActionDialog()).toBeUndefined()
    expect(await logout).toBe(choice === 'retry' ? undefined : false)
    reply(new Response(null, { status: 204 }))
    await vi.advanceTimersByTimeAsync(0)
    expect(confirmed).toHaveBeenCalledTimes(choice === 'retry' ? 1 : 0)
    expect(fetch).toHaveBeenCalledTimes(choice === 'retry' ? 2 : 1)
    if (choice === 'switch') expect(await edit).toMatchObject({ status: 401 })
    else expect(await edit).toBe('saved')
    expect(send).toHaveBeenCalledTimes(choice === 'switch' ? 0 : 1)
  } finally {
    reply(new Response(null, { status: 204 }))
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    vi.useRealTimers()
  }
})

it('keeps the current tab and its peers on a failed logout', async () => {
  vi.mocked(fetch).mockResolvedValueOnce(Response.json({}, { status: 503 }))
  await expect(logoutAccount()).rejects.toMatchObject({ status: 503 })
  expect(messages).toEqual([])
  expect(localStorage.getItem('flow:local-store:session-ended')).toBeNull()
})

it('still ends this tab as well as its peers on a 401', async () => {
  const local = vi.fn()
  const stop = onLocalStoreSessionEnd(local)
  try {
    await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
    expect(messages).toEqual([expect.objectContaining({ type: 'session-ended' })])
    expect(local).toHaveBeenCalledOnce()
  } finally { stop() }
})

it.each([
  ['password', () => loginAccount('viewer@example.test', 'fixture')],
  ['token', () => tokenAuthLogin({ email: 'viewer@example.test', authToken: 'fixture' })],
  ['session after redirect', () => fetchAuthSession()],
] as const)('ends only a different viewer on %s sign-in', async (_, signIn) => {
  const old = vi.fn(() => clearSessionCaches())
  const same = vi.fn()
  const stopOld = onLocalStoreSessionEnd(old, () => 'old')
  const stopSame = onLocalStoreSessionEnd(same, () => 'next')
  try {
    let release!: () => void
    const first = queueIssueWrite('issue', () => new Promise<void>(resolve => { release = resolve }))
    const send = vi.fn(async () => {})
    const waiting = queueIssueWrite('issue', send).catch(error => error)
    await signIn()
    const viewer = localStorage.getItem('flow:local-store:viewer')
    window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: viewer }))
    release()
    await first
    expect(await waiting).toMatchObject({ status: 401 })
    expect(send).not.toHaveBeenCalled()
    expect(old).toHaveBeenCalledOnce()
    expect(same).not.toHaveBeenCalled()
    expect(messages).toContainEqual(expect.objectContaining({ viewerId: 'next' }))
  } finally { stopOld(); stopSame() }
})

const viewerKey = 'flow:local-store:viewer'
function tellViewer(id: string) {
  new Channel().postMessage({ type: 'session-viewer', viewerId: id })
  window.dispatchEvent(new StorageEvent('storage', { key: viewerKey, newValue: id }))
}

it.each([
  ['different', '503', 'end'],
  ['different', 'offline', 'end'],
  ['different', 'unreadable', 'end'],
  ['same', '503', 'recheck'],
  ['different', 'same', 'keep'],
  ['503', 'different', 'end'],
] as const)('uses the last answered viewer check (%s then %s) to %s the session', async (first, second, verdict) => {
  for (const answer of [first, second]) {
    vi.mocked(fetch).mockImplementationOnce(async () => {
      if (answer === '503') return new Response(null, { status: 503 })
      if (answer === 'offline') throw new TypeError('offline')
      if (answer === 'unreadable') return new Response('{')
      return Response.json({ user: { id: answer } })
    })
  }
  const end = vi.fn(() => clearSessionCaches())
  const stop = onLocalStoreSessionEnd(end, () => 'same')
  const send = vi.fn(async () => {})
  try {
    tellViewer('different')
    const result = await queueIssueWrite('issue', send).catch(error => error)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(end).toHaveBeenCalledTimes(verdict === 'end' ? 1 : 0)
    expect(send).toHaveBeenCalledTimes(verdict === 'keep' ? 1 : 0)
    if (verdict === 'end') expect(result).toMatchObject({ status: 401 })
    if (verdict === 'recheck') expect(result).toMatchObject({ status: 503 })
  } finally { stop() }
})

it.each(['C', '503', 'explicit end'])('holds writes through a later sign-in while checking B (second check: %s)', async outcome => {
  let first!: (response: Response) => void
  let second!: (response: Response) => void
  vi.mocked(fetch)
    .mockImplementationOnce(() => new Promise(resolve => { first = resolve }))
    .mockImplementationOnce(() => new Promise(resolve => { second = resolve }))
  const end = vi.fn(() => clearSessionCaches())
  const stop = onLocalStoreSessionEnd(end, () => 'B')
  const send = vi.fn(async () => {})
  try {
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'A' })
    const pending = queueIssueWrite('issue', send).catch(error => error)
    const earlierAnswer = Response.json({ user: { id: 'B' } })
    tellViewer('C')
    tellViewer('C')
    expect(fetch).toHaveBeenCalledOnce()
    first(earlierAnswer)
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(send).not.toHaveBeenCalled()
    expect(end).not.toHaveBeenCalled()
    expect(fetch).toHaveBeenCalledTimes(2)
    if (outcome === 'explicit end') {
      new Channel().postMessage({ type: 'session-ended' })
      expect(end).toHaveBeenCalledOnce()
      expect(vi.mocked(fetch).mock.calls[1][1]?.signal?.aborted).toBe(true)
    }
    second(outcome === '503' ? new Response(null, { status: 503 }) : Response.json({ user: { id: 'C' } }))
    const result = await pending
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(end).toHaveBeenCalledTimes(outcome === '503' ? 0 : 1)
    expect(send).not.toHaveBeenCalled()
    if (outcome === '503') expect(result).toMatchObject({ status: 503 })
    if (outcome === 'C') expect(end).toHaveBeenCalledWith('B')
    if (outcome !== '503') expect(result).toMatchObject({ status: 401 })
  } finally { stop() }
})

it('checks a burst on both transports twice without echoing it or ending the current session', async () => {
  let answer!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
  const earlier = fetchAuthSession()
  const end = vi.fn()
  const stop = onLocalStoreSessionEnd(end, () => 'next')
  try {
    answer(Response.json({ user: { id: 'old' } }))
    await earlier
    expect(fetch).toHaveBeenCalledOnce()
    vi.mocked(fetch).mockClear()
    const notice = localStorage.getItem(viewerKey)!
    expect(notice).toBe('old')
    messages.length = 0
    tellViewer(notice)
    tellViewer(notice)
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(end).not.toHaveBeenCalled()
    expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).toEqual(['/api/auth/session', '/api/auth/session'])
    const sent = { type: 'session-viewer', viewerId: notice }
    expect(messages).toEqual([sent, sent])
    expect(localStorage.getItem(viewerKey)).toBe('old')
  } finally { stop() }
})

it.each([
  [401, 1], [204, 1], [503, 1], ['offline', 1],
  [401, 2], [204, 2], [503, 2], ['offline', 2],
] as const)('checks quietly on %s with %i viewer notices', async (status, notices) => {
  if (status === 'offline') vi.mocked(fetch).mockRejectedValue(new TypeError('offline'))
  else vi.mocked(fetch).mockImplementation(async () => new Response(null, { status, headers: { 'Retry-After': '1' } }))
  const end = vi.fn(() => clearSessionCaches())
  const stop = onLocalStoreSessionEnd(end, () => 'old')
  try {
    if (notices === 2) tellViewer('next')
    else new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const send = vi.fn(async () => {})
    const pending = queueIssueWrite('issue', send).catch(error => error)
    expect(send).not.toHaveBeenCalled()
    expect(end).not.toHaveBeenCalled()
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(fetch).toHaveBeenCalledTimes(notices)
    const expired = status === 401 || status === 204
    expect(end).toHaveBeenCalledTimes(expired ? 1 : 0)
    expect(await pending).toMatchObject({ status: expired ? 401 : 503 })
    expect(send).not.toHaveBeenCalled()
    expect(messages).toEqual([{ type: 'session-viewer', viewerId: 'next' }])
  } finally { stop() }
})

it('ignores a pending check after the viewer changes and handles an explicit end immediately', async () => {
  let current = 'old'
  const end = vi.fn()
  const stop = onLocalStoreSessionEnd(end, () => current)
  try {
    tellViewer('next')
    current = 'third'
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(end).not.toHaveBeenCalled()
    tellViewer('next')
    new Channel().postMessage({ type: 'session-ended' })
    expect(end).toHaveBeenCalledOnce()
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(end).toHaveBeenCalledOnce()
  } finally { stop() }
})

it('changes storage even if it still names the same viewer and channels are unavailable', async () => {
  vi.stubGlobal('BroadcastChannel', undefined)
  localStorage.setItem(viewerKey, 'next')
  const set = Storage.prototype.setItem
  const changes: string[] = []
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
    if (key === viewerKey && this.getItem(key) !== value) changes.push(value)
    set.call(this, key, value)
  })
  await fetchAuthSession()
  expect(changes).toEqual(['next'])
})

it('saves only this page before sign-out', async () => {
  const set = vi.spyOn(Storage.prototype, 'setItem')
  const save = vi.fn(async () => true)
  const remove = registerSessionEditor(save, vi.fn())
  try {
    await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
    await logoutAccount()
    expect(save).toHaveBeenCalledOnce()
    expect(set.mock.calls.map(([key]) => key).filter(key => key.startsWith('flow:local-store:'))).toEqual([viewerKey, 'flow:local-store:session-ended'])
  } finally { remove() }
})

it.each(['same', 'next'])('checks the viewer before releasing queued settings and documents (%s)', async id => {
  const { persistUserSettings } = await import('./settings-persistence')
  const { enqueueDocumentWrite } = await import('./serial-save')
  const { clearSessionCaches: clear } = await import('./session-cache-registry')
  const { onLocalStoreSessionEnd: listen } = await import('./local-store-db')
  const stop = listen(clear, () => 'same')
  vi.useFakeTimers()
  try {
    let answer!: (value: Response) => void
    vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const write = vi.fn(async () => 'saved')
    const settings = persistUserSettings('workspace', 'same', { autoAssign: true }).catch(error => error)
    const document = enqueueDocumentWrite('d', write).catch(error => error)
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledOnce()
    expect(write).not.toHaveBeenCalled()
    answer(Response.json({ user: { id } }))
    const results = await Promise.all([settings, document])
    expect(write).toHaveBeenCalledTimes(id === 'same' ? 1 : 0)
    expect(fetch).toHaveBeenCalledTimes(id === 'same' ? 2 : 1)
    if (id !== 'same') for (const result of results) expect(result).toMatchObject({ status: 401 })
  } finally { stop(); vi.useRealTimers() }
})

it('keeps queued edits when an older request reports expiry after renewal', async () => {
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  try {
    let respond!: (value: Response) => void
    vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { respond = resolve }))
    const old = fetchAuthSession().catch(error => error)
    let release!: () => void
    const first = queueIssueWrite('issue', () => new Promise<void>(resolve => { release = resolve }))
    const send = vi.fn(async () => 'saved')
    const edit = queueIssueWrite('issue', send).catch(error => error)
    await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
    respond(new Response(null, { status: 401 }))
    await old
    release()
    await first
    expect(await edit).toBe('saved')
    expect(send).toHaveBeenCalledOnce()
  } finally { stop() }
})

it('stops a pending logout when a peer has already signed out', async () => {
  let finish!: () => void
  const remove = registerSessionEditor(() => new Promise<void>(resolve => { finish = resolve }), vi.fn())
  try {
    const logout = logoutAccount()
    new Channel().postMessage({ type: 'session-ended' })
    finish()
    await logout
    expect(fetch).not.toHaveBeenCalled()
  } finally { remove() }
})

it.each(['same', 'other', 'unavailable', 'timeout'])('waits for the viewer check already running at sign-out (%s)', async outcome => {
  let answer!: (value: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  const notice = vi.spyOn(toast, 'error')
  vi.useFakeTimers()
  try {
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const settled = vi.fn()
    const logout = logoutAccount().then(settled)
    await vi.advanceTimersByTimeAsync(4999)
    expect.soft(settled).not.toHaveBeenCalled()
    expect(fetch).toHaveBeenCalledOnce()
    if (outcome === 'unavailable') answer(new Response(null, { status: 503 }))
    else if (outcome !== 'timeout') answer(Response.json({ user: { id: outcome === 'same' ? viewer.id : 'next' } }))
    await vi.advanceTimersByTimeAsync(1)
    if (outcome === 'timeout') expect(vi.mocked(fetch).mock.calls[0][1]?.signal?.aborted).toBe(true)
    await logout
    const paths = vi.mocked(fetch).mock.calls.map(([path]) => path)
    expect(paths).toEqual(outcome === 'same' ? ['/api/auth/session', '/api/auth/logout'] : ['/api/auth/session'])
    expect(settled).toHaveBeenCalledExactlyOnceWith(outcome === 'same' ? undefined : false)
    if (outcome === 'timeout' || outcome === 'unavailable') expect(notice).toHaveBeenCalledExactlyOnceWith('Could not log out')
    else expect(notice).not.toHaveBeenCalled()
  } finally { stop(); vi.useRealTimers() }
})

it.each(['401', '204', 'switch'])('ends the checked session at sign-out (%s)', async outcome => {
  const end = vi.fn((id?: string) => clearSessionCaches(id))
  const stop = onLocalStoreSessionEnd(end, () => viewer.id)
  const flush = vi.fn(async () => true)
  const unregister = registerSessionEditor(flush, vi.fn(), undefined, undefined, () => true)
  const send = vi.fn(async () => 'saved')
  try {
    vi.mocked(fetch).mockResolvedValueOnce(outcome === 'switch'
      ? Response.json({ user: { id: 'next' } })
      : new Response(null, { status: Number(outcome) }))
    const logout = logoutAccount()
    const edit = queueIssueWrite('i', send).catch(error => error)
    expect(await logout).toBe(false)
    expect(await edit).toMatchObject({ status: 401 })
    expect(end).toHaveBeenCalledExactlyOnceWith(viewer.id)
    expect(send).not.toHaveBeenCalled()
    expect(flush).not.toHaveBeenCalled()
    expect(messages).toEqual([])
    await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
    expect(await queueIssueWrite('i', send)).toBe('saved')
    expect(fetch).toHaveBeenCalledExactlyOnceWith('/api/auth/session', expect.anything())
  } finally { unregister(); stop() }
})

it('rechecks an unavailable account before the next write', async () => {
  const end = vi.fn()
  const stop = onLocalStoreSessionEnd(end, () => viewer.id)
  const unregister = registerSessionEditor(async () => true, vi.fn(), undefined, undefined, () => true)
  try {
    vi.mocked(fetch).mockRejectedValueOnce(new TypeError('offline')).mockResolvedValueOnce(Response.json({ user: viewer }))
    expect(await logoutAccount()).toBe(false)
    expect(await queueIssueWrite('i', async () => 'saved')).toBe('saved')
    expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).toEqual(['/api/auth/session', '/api/auth/session'])
    expect(end).not.toHaveBeenCalled()
  } finally { unregister(); stop() }
})

it('clears only the signing-out viewer’s issue drafts', async () => {
  const other = { ...viewer, id: viewer.id + ':next' }
  const key = (id: string) => issueDraftPrefix(id, 'workspace') + 'team'
  localStorage.setItem(key(viewer.id), JSON.stringify({ title: 'First' }))
  await invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
  await confirmAuthSession(Promise.resolve({ user: other, memberships: [], expiresAt: '' }))
  const reads = vi.spyOn(Storage.prototype, 'getItem')
  expect(issueDraft(key(other.id)).value).toBeUndefined()
  expect(reads).not.toHaveBeenCalledWith('flow:legacy-draft-owner')
  localStorage.setItem(key(other.id), JSON.stringify({ title: 'Second' }))
  await logoutAccount()
  expect(issueDraft(key(other.id)).value).toBeUndefined()
  await confirmAuthSession(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
  expect(issueDraft(key(viewer.id)).value).toMatchObject({ title: 'First' })
})

it.each(['before notice', 'checking', 'same viewer'])('checks the viewer before retrying an exhausted draft create at sign-out (%s)', async state => {
  const { draftAutosaveFor } = await import('./draft-autosave')
  vi.useFakeTimers()
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  try {
    const draft = draftAutosaveFor('team|comment|issue|i')
    vi.mocked(fetch).mockRejectedValue(new TypeError('offline'))
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'offline' })
    draft.flush()
    await vi.advanceTimersByTimeAsync(130_000)
    expect(fetch).toHaveBeenCalledTimes(27)
    const settle = vi.spyOn(draft, 'settle')
    let answer!: (response: Response) => void
    vi.mocked(fetch).mockClear().mockImplementation(async path => path === '/api/auth/session'
      ? new Promise<Response>(resolve => { answer = resolve })
      : Response.json({ id: 'd' }))
    if (state === 'checking') new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const paths = () => vi.mocked(fetch).mock.calls.map(([path]) => path)
    expect.soft(paths()).toEqual(['/api/auth/session'])
    expect.soft(settle).not.toHaveBeenCalled()
    const same = state === 'same viewer'
    answer?.(Response.json({ user: { id: same ? viewer.id : 'next' } }))
    await vi.advanceTimersByTimeAsync(0)
    expect(await logout).toBe(same ? undefined : false)
    expect(paths()).toEqual(same ? ['/api/auth/session', '/api/drafts', '/api/auth/logout'] : ['/api/auth/session'])
  } finally { stop(); vi.useRealTimers() }
})

it.each(['saved', 'timeout'])('includes edits typed during viewer verification in the sign-out flush (%s)', async state => {
  const { draftAutosaveFor } = await import('./draft-autosave')
  vi.useFakeTimers()
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  let answer!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
    .mockImplementation(async path => path === '/api/drafts' && state === 'timeout' ? new Promise<Response>(() => {}) : Response.json({ id: 'd' }))
  new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
  const logout = logoutAccount()
  try {
    await vi.advanceTimersByTimeAsync(2000)
    const draft = draftAutosaveFor('team|comment|issue|i')
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'just typed' })
    answer(Response.json({ user: viewer }))
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS - 1)
    const paths = vi.mocked(fetch).mock.calls.map(([path]) => path)
    expect(paths).toEqual(state === 'saved' ? ['/api/auth/session', '/api/drafts', '/api/auth/logout'] : ['/api/auth/session', '/api/drafts'])
    expect(JSON.parse(String(vi.mocked(fetch).mock.calls[1][1]?.body)).body).toBe('just typed')
    expect(currentActionDialog()).toBeUndefined()
    if (state === 'timeout') {
      await vi.advanceTimersByTimeAsync(1)
      expect(currentActionDialog()?.title).toBe('Discard changes?')
      completeActionDialog(false)
      expect(await logout).toBe(false)
      expect(draft.latest?.body).toBe('just typed')
    } else expect(await logout).toBeUndefined()
  } finally {
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    stop()
    vi.useRealTimers()
  }
})

it.each(['saved', 'lost', 'late'])('admits only draft cleanup started before sign-out (%s)', async state => {
  const { draftAutosaveFor } = await import('./draft-autosave')
  vi.useFakeTimers()
  let created!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { created = resolve }))
    .mockImplementation(async () => Response.json({ id: 'd' }))
  const draft = draftAutosaveFor('team|comment|issue|i')
  draft.schedule({ type: 'comment', resourceId: 'i', body: 'posted' })
  draft.flush()
  const sent = draft.detach()
  const early = state !== 'late' && sent.discard()
  const logout = logoutAccount()
  const cleanup = early || sent.discard()
  try {
    created(state === 'lost' ? new Response(null, { status: 425 }) : Response.json({ id: 'd' }))
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    const methods = () => vi.mocked(fetch).mock.calls.map(([path, init]) => [init?.method, path])
    if (state === 'late') {
      expect(methods()).toEqual([['POST', '/api/drafts']])
      completeActionDialog(false)
      expect(await logout).toBe(false)
      await cleanup
      expect(methods().at(-1)).toEqual(['DELETE', '/api/drafts/d'])
    } else {
      expect(currentActionDialog()).toBeUndefined()
      await Promise.all([cleanup, logout])
      const creates = state === 'lost' ? 2 : 1
      expect(methods()).toEqual([...Array(creates).fill(['POST', '/api/drafts']), ['DELETE', '/api/drafts/d'], ['POST', '/api/auth/logout']])
    }
  } finally {
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    vi.useRealTimers()
  }
})

it.each(['delayed', 'exhausted', 'refused', 'restored refusal'])('tries a retryable draft once at sign-out (%s)', async state => {
  const { draftAutosaveFor } = await import('./draft-autosave')
  vi.useFakeTimers()
  const draft = draftAutosaveFor('team|comment|issue|i', { id: 'd' })
  vi.mocked(fetch).mockRejectedValue(new TypeError('offline'))
  draft.schedule({ type: 'comment', resourceId: 'i', body: 'keep me' })
  draft.flush()
  const refused = state === 'refused' || state === 'restored refusal'
  if (refused) vi.mocked(fetch).mockResolvedValueOnce(new Response(null, { status: 400 }))
  await vi.advanceTimersByTimeAsync(state === 'delayed' ? 0 : 130_000)
  expect(fetch).toHaveBeenCalledTimes(state === 'delayed' ? 1 : refused ? 2 : 9)
  if (state === 'restored refusal') {
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'another edit' })
    draft.flush()
    await vi.advanceTimersByTimeAsync(0)
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'keep me' })
  }
  vi.mocked(fetch).mockClear().mockImplementation(async () => Response.json({ id: 'd' }))
  const logout = logoutAccount()
  try {
    await vi.advanceTimersByTimeAsync(0)
    if (refused) {
      expect(currentActionDialog()?.title).toBe('Discard changes?')
      completeActionDialog(false)
      expect(await logout).toBe(false)
      expect(fetch).not.toHaveBeenCalled()
    } else {
      expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).toEqual(['/api/drafts/d', '/api/auth/logout'])
      expect(currentActionDialog()).toBeUndefined()
      await logout
    }
  } finally {
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    vi.useRealTimers()
  }
})

it('sends the queued draft after creation and before sign-out', async () => {
  const { draftAutosaveFor } = await import('./draft-autosave')
  vi.useFakeTimers()
  try {
    let created!: (response: Response) => void
    vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { created = resolve }))
      .mockResolvedValueOnce(Response.json({ id: 'd' }))
    const draft = draftAutosaveFor('team|comment|issue|i')
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'first' })
    draft.flush()
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'second' })
    const logout = logoutAccount()
    expect(fetch).toHaveBeenCalledOnce()
    created(Response.json({ id: 'd' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).toEqual(['/api/drafts', '/api/drafts/d', '/api/auth/logout'])
    expect(JSON.parse(String(vi.mocked(fetch).mock.calls[1][1]?.body))).toMatchObject({ body: 'second' })
    expect(currentActionDialog()).toBeUndefined()
    await logout
  } finally { vi.useRealTimers() }
})

it.each(['renewed', 'changed', 'expired'])('retries an earlier draft once only for the same renewed viewer (%s)', async state => {
  const { DraftAutosave } = await import('./draft-autosave')
  const { confirmAuthSession: confirm } = await import('./api-startup')
  const session = { user: viewer, memberships: [], expiresAt: '' }
  await confirm(Promise.resolve(session))
  let reply!: (value: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { reply = resolve }))
    .mockImplementation(async () => Response.json({ id: 'saved' }))
  const draft = new DraftAutosave()
  draft.schedule({ type: 'comment', resourceId: 'i', body: 'edit' })
  const saving = draft.settle()
  if (state !== 'expired') await confirm(Promise.resolve(state === 'renewed' ? session : { ...session, user: { ...viewer, id: 'other' } }))
  reply(new Response(null, { status: 401 }))
  expect(await saving).toBe(state === 'renewed')
  expect(fetch).toHaveBeenCalledTimes(state === 'renewed' ? 2 : 1)
  if (state === 'renewed') expect(vi.mocked(fetch).mock.calls[1][1]?.body).toBe(vi.mocked(fetch).mock.calls[0][1]?.body)
})

it.each(['same', 'next'])('bounds an unanswered viewer check and checks again before a write (%s)', async id => {
  vi.useFakeTimers()
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => 'same')
  try {
    vi.mocked(fetch).mockImplementationOnce(() => new Promise(() => {}))
      .mockResolvedValueOnce(Response.json({ user: { id } }))
    const send = vi.fn(async () => 'saved')
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const first = queueIssueWrite('i', send).catch(error => error)
    await vi.advanceTimersByTimeAsync(5000)
    expect(vi.mocked(fetch).mock.calls[0][1]?.signal?.aborted).toBe(true)
    expect(await first).toMatchObject({ status: 503 })
    expect(send).not.toHaveBeenCalled()
    const result = await queueIssueWrite('i', send).catch(error => error)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(send).toHaveBeenCalledTimes(id === 'same' ? 1 : 0)
    if (id === 'next') expect(result).toMatchObject({ status: 401 })
  } finally { stop(); vi.useRealTimers() }
})

it('keeps a presence heartbeat out of the discard question', async () => {
  const { updatePresence } = await import('./api')
  vi.useFakeTimers()
  try {
    const logout = logoutAccount()
    const heartbeat = updatePresence('client', 'issue', '/team').catch(() => undefined)
    await vi.advanceTimersByTimeAsync(0)
    const question = currentActionDialog()
    if (question) completeActionDialog(false)
    await Promise.all([logout, heartbeat])
    expect(question).toBeUndefined()
    expect(vi.mocked(fetch).mock.calls.filter(([path]) => path === '/api/auth/logout')).toHaveLength(1)
  } finally { vi.useRealTimers() }
})

it('requeues issue edits after a refused viewer check', async () => {
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  try {
    vi.mocked(fetch).mockImplementation(async () => new Response(null, { status: 503 }))
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const send = vi.fn(async () => makeBootstrap().issues[0])
    const edit = (title: string) => queueIssueUpdate('i', '/api/issues/i', { title, expectedVersion: 1 }, send)
    const refused = await Promise.allSettled([edit('one'), edit('two')])
    for (const result of refused) expect(result).toMatchObject({ status: 'rejected', reason: { status: 503 } })
    expect(send).not.toHaveBeenCalled()
    vi.mocked(fetch).mockResolvedValueOnce(Response.json({ user: viewer }))
    await edit('three')
    expect(send).toHaveBeenCalledExactlyOnceWith({ title: 'three', expectedVersion: 1 })
  } finally { stop() }
})

it('releases waiting writes after each logout timeout, including a retry', async () => {
  vi.useFakeTimers()
  const confirmed = vi.fn()
  vi.mocked(fetch).mockImplementation(() => new Promise(() => {}))
  const logout = logoutAccount(confirmed)
  try {
    for (const attempt of [0, 1]) {
      await vi.advanceTimersByTimeAsync(0)
      expect(fetch).toHaveBeenNthCalledWith(attempt + 1, '/api/auth/logout', expect.anything())
      const send = vi.fn(async () => 'saved')
      const edit = queueIssueWrite('i', send)
      await vi.advanceTimersByTimeAsync(4999)
      expect(send).not.toHaveBeenCalled()
      await vi.advanceTimersByTimeAsync(1)
      expect(send).toHaveBeenCalledOnce()
      expect(vi.mocked(fetch).mock.calls[attempt][1]?.signal?.aborted).toBe(true)
      expect(currentActionDialog()).toMatchObject({ title: 'Logging out took too long' })
      expect(confirmed).not.toHaveBeenCalled()
      expect(await edit).toBe('saved')
      completeActionDialog(attempt === 0)
    }
    expect(await logout).toBe(false)
    expect(fetch).toHaveBeenCalledTimes(2)
  } finally {
    if (currentActionDialog()) completeActionDialog(false)
    vi.useRealTimers()
  }
})

it('saves a draft edit queued behind creation before logout', async () => {
  vi.useFakeTimers()
  let finish!: () => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ id: 'd' })) }))
  const draft = draftAutosaveFor('team|comment|issue|i')
  const input = { type: 'comment', resourceId: 'i', body: 'first' }
  draft.schedule(input)
  draft.flush()
  draft.schedule({ ...input, body: 'second' })
  const logout = logoutAccount()
  try {
    finish()
    await vi.advanceTimersByTimeAsync(0)
    expect(vi.mocked(fetch).mock.calls.map(([url]) => url)).toEqual(['/api/drafts', '/api/drafts/d', '/api/auth/logout'])
    expect(JSON.parse(String(vi.mocked(fetch).mock.calls[1][1]?.body))).toMatchObject({ body: 'second' })
  } finally {
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    if (currentActionDialog()) completeActionDialog(false)
    await logout
    vi.useRealTimers()
  }
})

it('keeps a new draft edit outside the save sign-out is waiting for', async () => {
  vi.useFakeTimers()
  let finish!: () => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ id: 'd' })) }))
  const draft = draftAutosaveFor('team|comment|issue|i')
  const input = { type: 'comment', resourceId: 'i', body: 'first' }
  draft.schedule(input)
  const logout = logoutAccount()
  try {
    draft.schedule({ ...input, body: 'second' })
    draft.flush()
    finish()
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledOnce()
    const asked = currentActionDialog()?.kind
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    completeActionDialog(false)
    expect(await logout).toBe(false)
    await vi.advanceTimersByTimeAsync(0)
    expect(vi.mocked(fetch).mock.calls.map(([url]) => url)).toEqual(['/api/drafts', '/api/drafts/d'])
    expect(asked).toBe('confirm')
  } finally { vi.useRealTimers() }
})

it('finishes the admitted draft before resuming a later edit on Cancel', async () => {
  vi.useFakeTimers()
  let finish!: () => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(Response.json({ id: 'd' })) }))
    .mockImplementation(async () => Response.json({ id: 'd' }))
  const draft = draftAutosaveFor('team|comment|issue|i')
  const edit = (body: string) => draft.schedule({ type: 'comment', resourceId: 'i', body })
  const bodies = () => vi.mocked(fetch).mock.calls.map(([, init]) => JSON.parse(String(init?.body)).body)
  edit('first')
  draft.flush()
  edit('queued')
  const logout = logoutAccount()
  try {
    edit('later')
    draft.flush()
    finish()
    await vi.advanceTimersByTimeAsync(0)
    const before = bodies()
    await vi.advanceTimersByTimeAsync(SESSION_FLUSH_BOUND_MS)
    completeActionDialog(false)
    expect(await logout).toBe(false)
    await vi.advanceTimersByTimeAsync(0)
    expect(before).toEqual(['first', 'queued'])
    expect(bodies()).toEqual(['first', 'queued', 'later'])
  } finally { vi.useRealTimers() }
})

it('saves the latest title typed during the logout request before leaving', async () => {
  const { act, renderHook } = await import('@testing-library/react')
  const { useIssueAutosave } = await import('@/components/issue/editor/use-issue-autosave')
  const key = 'flow:title-recovery:user-1:workspace:issue'
  const saved = vi.fn()
  const confirmed = vi.fn(() => localStorage.getItem(key))
  const { result, unmount } = renderHook(() => useIssueAutosave(saved, 600, key))
  let answer!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
  vi.useFakeTimers()
  try {
    const logout = logoutAccount(confirmed)
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledWith('/api/auth/logout', expect.anything())
    await act(async () => {
      result.current.schedule({ title: 'after' })
      await vi.advanceTimersByTimeAsync(700)
      result.current.schedule({ title: 'after signing out' })
      answer(new Response(null, { status: 204 }))
      await logout
    })
    expect(saved).not.toHaveBeenCalled()
    expect(confirmed).toHaveReturnedWith('after signing out')
    expect(localStorage.getItem(key)).toBe('after signing out')
  } finally { unmount(); vi.useRealTimers() }
})

it.each(['same', 'other', 'unavailable'])('holds a draft retry for the logout account check (%s)', async outcome => {
  vi.useFakeTimers()
  try {
    const draft = draftAutosaveFor('team|comment|issue|i')
    vi.mocked(fetch).mockResolvedValueOnce(new Response(null, { status: 425 }))
    draft.schedule({ type: 'comment', resourceId: 'i', body: 'waiting' })
    draft.flush()
    await vi.advanceTimersByTimeAsync(0)
    expect(fetch).toHaveBeenCalledOnce()
    const original = vi.mocked(fetch).mock.calls[0][1]?.body
    let answer!: (response: Response) => void
    const verdict = outcome === 'unavailable' ? () => new Response(null, { status: 503 })
      : () => Response.json({ user: outcome === 'same' ? viewer : { id: 'next' } })
    vi.mocked(fetch).mockClear().mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
      .mockImplementation(async path => path === '/api/auth/session' ? verdict() : Response.json({ id: 'd' }))
    const paths = () => vi.mocked(fetch).mock.calls.map(([path]) => path)
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(1000)
    expect.soft(paths()).toEqual(['/api/auth/session'])
    answer(verdict())
    await vi.advanceTimersByTimeAsync(0)
    expect(await logout).toBe(outcome === 'same' ? undefined : false)
    if (outcome === 'same') expect(paths()).toEqual(['/api/auth/session', '/api/drafts', '/api/auth/logout'])
    else {
      await vi.advanceTimersByTimeAsync(5000)
      expect(paths().every(path => path === '/api/auth/session')).toBe(true)
      expect(draft.latest?.body).toBe('waiting')
    }
    if (outcome === 'unavailable') {
      vi.mocked(fetch).mockClear().mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
      const later = setLastWorkspace('team')
      await vi.advanceTimersByTimeAsync(1000)
      expect(paths()).toEqual(['/api/auth/session'])
      answer(Response.json({ user: viewer }))
      await later
      await vi.advanceTimersByTimeAsync(30_000)
      expect(paths()).toEqual(['/api/auth/session', '/api/account/last-workspace', '/api/drafts'])
      expect(vi.mocked(fetch).mock.calls[2][1]?.body).toBe(original)
      expect(draft.dirty).toBe(false)
    }
  } finally { vi.useRealTimers() }
})

it('signs out without a known viewer when no check is due', async () => {
  announceSessionChange()
  expect(localViewer).toBeUndefined()
  const confirmed = vi.fn()
  expect(await logoutAccount(confirmed)).toBeUndefined()
  expect(confirmed).toHaveBeenCalledOnce()
  expect(fetch).toHaveBeenCalledExactlyOnceWith('/api/auth/logout', expect.objectContaining({ method: 'POST' }))
})
