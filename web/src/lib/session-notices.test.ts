import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { fetchAuthSession, loginAccount, logoutAccount, tokenAuthLogin } from './api'
import { confirmAuthSession } from './api-startup'
import { invalidateLocalStoreResponse, onLocalStoreSessionEnd } from './local-store-db'
import { completeActionDialog, confirmAction, currentActionDialog } from '@/components/ui/action-dialog-service'
import { clearSessionCaches, registerSessionEditor } from './session-cache-registry'
import { makeBootstrap, viewer } from '@/test/fixtures'
import { readNavigationCache, writeNavigationCache } from './navigation-cache'
import { queueIssueWrite } from './issue-mutation-queue'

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
  ['same', '503', 'keep'],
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
    expect(send).toHaveBeenCalledTimes(outcome === '503' ? 1 : 0)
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
    await pending
    expect(send).toHaveBeenCalledTimes(expired ? 0 : 1)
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

it('flushes a peer tab draft exactly once before logout', async () => {
  // Two module instances have separate queues and share the browser's storage and channels.
  vi.resetModules()
  const peer = await import('./local-store-db')
  const { draftAutosaveFor } = await import('./draft-autosave')
  const registry = await import('./session-cache-registry')
  const { confirmAuthSession: confirmPeer } = await import('./api-startup')
  await confirmPeer(Promise.resolve({ user: viewer, memberships: [], expiresAt: '' }))
  const stop = peer.onLocalStoreSessionEnd(() => registry.clearSessionCaches(), () => viewer.id)
  vi.useFakeTimers()
  try {
    const set = Storage.prototype.setItem
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
      set.call(this, key, value)
      window.dispatchEvent(new StorageEvent('storage', { key, newValue: value }))
    })
    let release!: () => void
    vi.mocked(fetch).mockImplementation(async url => url === '/api/drafts'
      ? new Promise(resolve => { release = () => resolve(Response.json({ id: 'd' })) })
      : new Response(null, { status: 204 }))
    const draft = draftAutosaveFor('team|comment|issue|i1')
    draft.schedule({ type: 'comment', resourceId: 'i1', body: 'latest' })
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const paths = () => vi.mocked(fetch).mock.calls.map(([path]) => path)
    expect(paths()).toEqual(['/api/drafts'])
    release()
    await logout
    await vi.runAllTimersAsync()
    expect(paths()).toEqual(['/api/drafts', '/api/auth/logout'])
    expect(draft.latest).toBeUndefined()
  } finally { stop(); vi.useRealTimers() }
})

it('keeps logout bounded when a peer has stopped responding', async () => {
  vi.useFakeTimers()
  try {
    localStorage.setItem('flow:local-store:tab:paused', viewer.id)
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(1499)
    expect(fetch).not.toHaveBeenCalled()
    await vi.advanceTimersByTimeAsync(1)
    await logout
    expect(fetch).toHaveBeenCalledOnce()
  } finally { vi.useRealTimers() }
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

it('asks about an unsaved peer and releases its writes on Cancel', async () => {
  vi.resetModules()
  const peer = await import('./local-store-db')
  const registry = await import('./session-cache-registry')
  const { enqueueDocumentWrite } = await import('./serial-save')
  peer.announceSessionChange(viewer.id)
  const stop = peer.onLocalStoreSessionEnd(() => registry.clearSessionCaches(), () => viewer.id)
  const remove = registry.registerSessionEditor(async () => false, vi.fn())
  vi.useFakeTimers()
  try {
    const { setItem, removeItem } = Storage.prototype
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(function (this: Storage, key, value) {
      setItem.call(this, key, value)
      window.dispatchEvent(new StorageEvent('storage', { key, newValue: value }))
    })
    vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(function (this: Storage, key) {
      const oldValue = this.getItem(key)
      removeItem.call(this, key)
      window.dispatchEvent(new StorageEvent('storage', { key, oldValue }))
    })
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    const send = vi.fn(async () => undefined)
    const edit = enqueueDocumentWrite('d', send)
    await vi.advanceTimersByTimeAsync(0)
    const sent = send.mock.calls.length
    const question = currentActionDialog()
    if (question) completeActionDialog(false)
    expect(await logout).toBe(false)
    expect(question?.kind).toBe('confirm')
    expect(sent).toBe(0)
    await edit
    expect(send).toHaveBeenCalledOnce()
    expect(fetch).not.toHaveBeenCalled()
  } finally { remove(); stop(); vi.useRealTimers() }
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

it('checks for a viewer change that was already being verified at sign-out', async () => {
  let answer!: (value: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
  const stop = onLocalStoreSessionEnd(() => clearSessionCaches(), () => viewer.id)
  vi.useFakeTimers()
  try {
    new Channel().postMessage({ type: 'session-viewer', viewerId: 'next' })
    const logout = logoutAccount()
    await vi.advanceTimersByTimeAsync(0)
    answer(Response.json({ user: { id: 'next' } }))
    await vi.advanceTimersByTimeAsync(0)
    await logout
    expect(vi.mocked(fetch).mock.calls.map(([path]) => path)).toEqual(['/api/auth/session'])
  } finally { stop(); vi.useRealTimers() }
})
