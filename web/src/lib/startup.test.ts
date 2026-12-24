import { beforeEach, describe, expect, it, vi } from 'vitest'
import { ApiError } from '@/lib/api-client'
import { clearNavigationCache, rememberWorkspace, writeNavigationCacheWhenIdle, readNavigationCache } from '@/lib/navigation-cache'
import { beginStartup, createBootstrapRequest, settleBootstrapRequest, startStartup, takeStartup, type StartupDeps } from '@/lib/startup'
import { makeBootstrap, viewer } from '@/test/fixtures'
import type { AccountBootstrap, AuthSession } from '@/types/flow'

const session = { user: { id: viewer.id } } as unknown as AuthSession
const accountFor = (viewerId: string, keys: string[]) =>
  ({ viewer: { id: viewerId }, workspaces: keys.map(urlKey => ({ workspace: { urlKey } })), lastWorkspaceKey: keys[0] }) as unknown as AccountBootstrap

function deps(overrides: Partial<StartupDeps> = {}) {
  const calls: string[] = []
  const value: StartupDeps = {
    fetchSession: vi.fn(async () => { calls.push('session'); return session }),
    fetchAccount: vi.fn(async () => { calls.push('account'); return accountFor(viewer.id, ['acme']) }),
    fetchBootstrap: vi.fn(async (key: string) => { calls.push(`bootstrap:${key}`); return makeBootstrap() }),
    ...overrides,
  }
  return { value, calls }
}

describe('startup ordering', () => {
  beforeEach(() => { localStorage.clear(); clearNavigationCache() })

  it('requests session and account together before either settles', async () => {
    const resolvers: Array<() => void> = []
    const hold = <T,>(result: T) => () => new Promise<T>(resolve => resolvers.push(() => resolve(result)))
    const fetchSession = vi.fn(hold(session)), fetchAccount = vi.fn(hold(accountFor(viewer.id, ['acme'])))
    const { value } = deps({ fetchSession, fetchAccount })
    const { ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    expect(fetchSession).toHaveBeenCalledTimes(1)
    expect(fetchAccount).toHaveBeenCalledTimes(1)
    resolvers.forEach(resolve => resolve())
    await expect(ready).resolves.toMatchObject({ session })
  })

  it('hands the requests begun before the first render to the app, once, and only for the same page', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const early = deps(), late = deps()
    beginStartup(early.value, { requestedWorkspaceKey: 'acme', isRoot: false })
    const taken = takeStartup(late.value, { requestedWorkspaceKey: 'acme', isRoot: false })
    expect(late.value.fetchSession).not.toHaveBeenCalled()
    expect(early.value.fetchSession).toHaveBeenCalledTimes(1)
    await expect(taken.ready).resolves.toMatchObject({ session })
    // Taken once: a second mount (or another page) starts its own.
    takeStartup(late.value, { requestedWorkspaceKey: 'acme', isRoot: false })
    expect(late.value.fetchSession).toHaveBeenCalledTimes(1)
    const stale = deps(), fresh = deps()
    beginStartup(stale.value, { requestedWorkspaceKey: 'acme', isRoot: false })
    const other = takeStartup(fresh.value, { requestedWorkspaceKey: 'acme', isRoot: false, projection: 'issue-detail' })
    expect(fresh.value.fetchSession).toHaveBeenCalledTimes(1)
    await expect(other.ready).resolves.toMatchObject({ session })
  })

  it('does not speculate for a workspace key this device has not used', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value } = deps()
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'other', isRoot: false })
    await ready
    expect(speculative).toBeUndefined()
    expect(value.fetchBootstrap).not.toHaveBeenCalled()
  })

  it('cancels an early request when navigation changes the surface under the same projection', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const first = deps(), next = deps()
    const input = { requestedWorkspaceKey: 'acme', isRoot: false }
    const early = beginStartup(first.value, { ...input, routeKey: '/acme/settings/members' })
    const taken = takeStartup(next.value, { ...input, routeKey: '/acme/settings/general' })
    expect(early.speculative?.controller.signal.aborted).toBe(true)
    expect(next.value.fetchBootstrap).toHaveBeenCalledOnce()
    await taken.ready
    taken.speculative?.release()
  })

  it('does not speculate when nothing was remembered', async () => {
    const { value } = deps()
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await ready
    expect(speculative).toBeUndefined()
    expect(value.fetchBootstrap).not.toHaveBeenCalled()
  })

  it('starts the remembered workspace bootstrap with session and account, and keeps it when membership matches', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value, calls } = deps()
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false, projection: 'issue-detail' })
    expect([...calls].sort()).toEqual(['account', 'bootstrap:acme', 'session'])
    expect(value.fetchBootstrap).toHaveBeenCalledWith('acme', 'issue-detail', expect.any(AbortSignal), true)
    expect(speculative?.key).toBe(`${viewer.id}:acme:issue-detail`)
    await ready
    expect(speculative?.controller.signal.aborted).toBe(false)
  })

  it('speculates on the remembered workspace from the root route', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value } = deps()
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: '', isRoot: true })
    await ready
    expect(speculative?.key).toBe(`${viewer.id}:acme:full`)
    expect(speculative?.controller.signal.aborted).toBe(false)
  })

  it('discards the speculative request when membership is gone', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value } = deps({ fetchAccount: async () => accountFor(viewer.id, ['elsewhere']) })
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await ready
    expect(speculative?.controller.signal.aborted).toBe(true)
  })

  it('discards the speculative request when another account is signed in', async () => {
    rememberWorkspace('someone-else', 'acme')
    const { value } = deps()
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await ready
    expect(speculative?.controller.signal.aborted).toBe(true)
  })

  it('discards it and fails when the viewer is logged out', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value } = deps({ fetchAccount: async () => { throw new ApiError('no', 401) } })
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await expect(ready).rejects.toBeInstanceOf(ApiError)
    expect(speculative?.controller.signal.aborted).toBe(true)
  })

  it('does not raise unhandled rejections when the speculative call is refused', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const { value } = deps({ fetchBootstrap: async () => { throw new ApiError('forbidden', 403) } })
    const { speculative, ready } = startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await ready
    await expect(settleBootstrapRequest(speculative!, async () => makeBootstrap())).resolves.toBeTruthy()
  })

  it('retries a refused speculative request normally and passes other errors through', async () => {
    rememberWorkspace(viewer.id, 'acme')
    const retry = vi.fn(async () => makeBootstrap())
    const refused = startStartup(deps({ fetchBootstrap: async () => { throw new ApiError('nope', 404) } }).value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await refused.ready
    await settleBootstrapRequest(refused.speculative!, retry)
    expect(retry).toHaveBeenCalledTimes(1)
    const broken = startStartup(deps({ fetchBootstrap: async () => { throw new ApiError('boom', 500) } }).value, { requestedWorkspaceKey: 'acme', isRoot: false })
    await broken.ready
    await expect(settleBootstrapRequest(broken.speculative!, retry)).rejects.toMatchObject({ status: 500 })
    expect(retry).toHaveBeenCalledTimes(1)
  })
})

describe('navigation cache writes', () => {
  beforeEach(() => { localStorage.clear(); clearNavigationCache() })

  it('serialise after the current task, not synchronously', async () => {
    const data = makeBootstrap()
    writeNavigationCacheWhenIdle(viewer.id, data.workspace.urlKey, data)
    expect(readNavigationCache(viewer.id, data.workspace.urlKey)).toBeUndefined()
    await new Promise(resolve => setTimeout(resolve, 10))
    expect(readNavigationCache(viewer.id, data.workspace.urlKey)?.workspace.urlKey).toBe(data.workspace.urlKey)
  })

  it('are cancelled by logout', async () => {
    const data = makeBootstrap()
    writeNavigationCacheWhenIdle(viewer.id, data.workspace.urlKey, data)
    clearNavigationCache()
    await new Promise(resolve => setTimeout(resolve, 10))
    expect(readNavigationCache(viewer.id, data.workspace.urlKey)).toBeUndefined()
  })

  it('forgets the remembered workspace on logout', () => {
    rememberWorkspace(viewer.id, 'acme')
    clearNavigationCache()
    const { value } = deps()
    expect(startStartup(value, { requestedWorkspaceKey: 'acme', isRoot: false }).speculative).toBeUndefined()
  })
})

it('bounds a bootstrap started in a hidden tab to thirty seconds', async () => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const request = createBootstrapRequest('workspace', () => new Promise(() => {}))
  const result = request.promise.catch(error => error)
  try {
    await vi.advanceTimersByTimeAsync(29_999)
    expect(request.controller.signal.aborted).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    expect(request.controller.signal.aborted).toBe(true)
    await expect(result).resolves.toMatchObject({ name: 'AbortError' })
  } finally {
    request.controller.abort()
    request.release()
    visibility.mockRestore()
    vi.useRealTimers()
  }
})

it('starts a fresh deadline when a refused speculative bootstrap is repeated', async () => {
  vi.useFakeTimers()
  const request = createBootstrapRequest('workspace', async () => { throw new ApiError('no', 403) }, true)
  try {
    await expect(request.promise).rejects.toMatchObject({ status: 403 })
    request.release()
    await vi.advanceTimersByTimeAsync(15_000)
    const result = settleBootstrapRequest(request, () => new Promise(() => {})).catch(error => error)
    await vi.advanceTimersByTimeAsync(29_999)
    expect(request.controller.signal.aborted).toBe(false)
    await vi.advanceTimersByTimeAsync(1)
    expect(request.controller.signal.aborted).toBe(true)
    await expect(result).resolves.toMatchObject({ name: 'AbortError' })
  } finally {
    request.controller.abort()
    request.release()
    vi.useRealTimers()
  }
})

it.each([200, 403, 404])('opens a remembered workspace while hidden (speculative status %i)', async status => {
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  rememberWorkspace(viewer.id, 'acme')
  const data = makeBootstrap()
  const fetchBootstrap = vi.fn(async () => {
    if (status !== 200) throw new ApiError('no', status)
    return data
  })
  const retry = vi.fn(async () => data)
  const { speculative, ready } = startStartup(deps({ fetchBootstrap }).value, { requestedWorkspaceKey: 'acme', isRoot: false })
  try {
    expect(fetchBootstrap).toHaveBeenCalledOnce()
    await ready
    await expect(settleBootstrapRequest(speculative!, retry)).resolves.toBe(data)
    expect(retry).toHaveBeenCalledTimes(status === 200 ? 0 : 1)
  } finally {
    speculative?.controller.abort()
    visibility.mockRestore()
    clearNavigationCache()
  }
})
