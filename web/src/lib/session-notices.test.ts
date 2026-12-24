import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { fetchAuthSession, loginAccount, logoutAccount, tokenAuthLogin } from './api'
import { invalidateLocalStoreResponse, onLocalStoreSessionEnd } from './local-store-db'
import { clearSessionCaches } from './session-cache-registry'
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

beforeEach(() => {
  vi.stubGlobal('BroadcastChannel', Channel)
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

it('announces successful logout to peers over either transport and leaves this tab to its redirect', async () => {
  const local = vi.fn()
  const stop = onLocalStoreSessionEnd(local)
  const storage = vi.spyOn(Storage.prototype, 'setItem')
  try {
    await logoutAccount()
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
