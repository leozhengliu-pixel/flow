import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { fetchAuthSession, loginAccount, logoutAccount, tokenAuthLogin } from './api'
import { confirmAuthSession } from './api-startup'
import { invalidateLocalStoreResponse, onLocalStoreSessionEnd } from './local-store-db'
import { clearSessionCaches } from './session-cache-registry'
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

it('checks a late session answer once across both transports without echoing it or ending the current session', async () => {
  let answer!: (response: Response) => void
  vi.mocked(fetch).mockImplementationOnce(() => new Promise(resolve => { answer = resolve }))
  const earlier = fetchAuthSession()
  const end = vi.fn()
  const stop = onLocalStoreSessionEnd(end, () => 'next')
  try {
    answer(Response.json({ user: { id: 'old' } }))
    await earlier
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

it.each([401, 204, 503, 'offline'] as const)('checks a viewer notice quietly when the session read returns %s', async status => {
  if (status === 'offline') vi.mocked(fetch).mockRejectedValueOnce(new TypeError('offline'))
  else vi.mocked(fetch).mockResolvedValueOnce(new Response(null, { status, headers: { 'Retry-After': '1' } }))
  const end = vi.fn(() => clearSessionCaches())
  const stop = onLocalStoreSessionEnd(end, () => 'old')
  try {
    tellViewer('next')
    const send = vi.fn(async () => {})
    const pending = queueIssueWrite('issue', send).catch(error => error)
    expect(send).not.toHaveBeenCalled()
    expect(end).not.toHaveBeenCalled()
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(fetch).toHaveBeenCalledOnce()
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
