import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import type { ComponentProps } from 'react'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, teammate, viewer } from '@/test/fixtures'
import type { SharedRealtimeOptions } from '@/lib/shared-realtime'

let stream: SharedRealtimeOptions
vi.mock('@/lib/shared-realtime', () => ({
  connectSharedRealtime: (options: SharedRealtimeOptions) => {
    stream = options
    return () => {}
  },
}))
let members: typeof import('@/components/settings/workspace-members-page')
// The members page reaches route-pages through the workspace menu, so loading it inside this factory would wait on itself.
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const SettingsPage = (props: ComponentProps<typeof members.WorkspaceMembersPage>) => <members.WorkspaceMembersPage {...props}/>
  return { SettingsPage: Object.assign(SettingsPage, { preload: page.preload }), AuthPage: page, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
})

beforeAll(async () => { members = await import('@/components/settings/workspace-members-page') })

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.unstubAllGlobals()
  Reflect.deleteProperty(navigator, 'sendBeacon')
  document.documentElement.style.fontSize = ''
  localStorage.clear()
  sessionStorage.clear()
})

async function openMembers(change: 'bootstrap' | 'viewer' | 'other' | 'mixed' | 'epoch' | 'live', firstRead?: number | Promise<Response>) {
  vi.useFakeTimers()
  Object.defineProperty(navigator, 'sendBeacon', { value: () => true, configurable: true })
  const core = makeBootstrap()
  const manifest = { schema: 2, viewerId: viewer.id, workspaceId: core.workspace.id, core, authzEpoch: 'epoch', head: '1', capabilities: ['resource-windows'], collections: {} }
  let connected = false, manifests = 0
  const settings = vi.fn((): Response | Promise<Response> => Response.json({ userId: viewer.id, fontSize: 'Large' }))
  if (firstRead) settings.mockReturnValueOnce(typeof firstRead === 'number' ? Response.json({}, { status: firstRead }) : firstRead)
  vi.stubGlobal('fetch', async (path: string, init: RequestInit) => {
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: core.workspace }] })
    if (path === '/api/account/settings' && init.method !== 'PATCH') return settings()
    if (path.startsWith('/api/sync/manifest')) return ++manifests === 1 ? Response.json(manifest) : new Promise<Response>(() => {})
    if (path.startsWith('/api/sync/changes')) {
      const after = new URL(path, location.origin).searchParams.get('after')
      const advanced = change !== 'live' && (connected || change === 'bootstrap')
      const head = advanced ? '2' : '1'
      const ours = advanced && after === '1' && change !== 'other'
      return Response.json({ next: head, head, transactions: [], hasMore: false, authzEpoch: connected && change === 'epoch' ? 'other' : 'epoch',
        resyncRequired: connected && change === 'mixed', viewerSettingsChanged: ours || undefined })
    }
    if (path.startsWith('/api/resource-windows/') || path.startsWith('/api/sync/records')) {
      const items = path.includes('collection=members') ? [{ data: { user: teammate, role: 'member', status: 'active', joinedAt: '2026-11-12' } }] : []
      return Response.json({ items, next: '', hasMore: false, revision: '1', authzEpoch: 'epoch' })
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/members']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  const input = screen.getByLabelText('Search by name or email')
  input.focus()
  fireEvent.change(input, { target: { value: 'Team' } })
  await act(async () => {
    connected = true
    stream.onStatus(true)
  })
  const acknowledge = vi.fn(() => {})
  if (change === 'live') await act(async () => {
    const event = { id: '2', type: 'user_settings.updated', aggregateId: viewer.id }
    stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, acknowledge)
    await vi.advanceTimersByTimeAsync(80)
  })
  return { input, settings, acknowledge, manifests: () => manifests }
}

it.each(['bootstrap', 'viewer', 'live'] as const)('applies %s settings without replacing the directory', async change => {
  const { input, settings, manifests } = await openMembers(change)
  expect(settings).toHaveBeenCalledOnce()
  expect(document.documentElement.style.fontSize).toBe('18px')
  expect(manifests()).toBe(1)
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Team')
})

it('advances past other members’ settings without fetching the viewer’s settings', async () => {
  const { input, settings, manifests } = await openMembers('other')
  expect(settings).not.toHaveBeenCalled()
  expect(manifests()).toBe(1)
  expect(input).toHaveFocus()
})

it.each(['viewer', 'live'] as const)('retries a failed %s settings read without a new event or a new manifest', async change => {
  const { input, settings, manifests } = await openMembers(change, 500)
  expect(settings).toHaveBeenCalledOnce()
  expect(input).toHaveFocus()
  await act(async () => { await vi.advanceTimersByTimeAsync(1100) })
  expect(settings).toHaveBeenCalledTimes(2)
  expect(document.documentElement.style.fontSize).toBe('18px')
  expect(manifests()).toBe(1)
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Team')
})

it.each(['mixed', 'epoch'] as const)('keeps the normal reset for %s changes', async change => {
  const { input, settings, manifests } = await openMembers(change)
  expect(input).not.toBeInTheDocument()
  expect(settings).not.toHaveBeenCalled()
  expect(manifests()).toBe(2)
})

it('cancels pending settings retries when the viewer leaves', async () => {
  const { settings } = await openMembers('viewer', 500)
  await act(async () => { window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'done' })) })
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect(settings).toHaveBeenCalledOnce()
})

// A 401 ends the session before the read settles. Only workspace refusals reload the manifest.
it.each([401, 403, 404])('resets on a %s catch-up settings refusal without retrying', async status => {
  const { input, settings, manifests } = await openMembers('viewer', status)
  expect(input).not.toBeInTheDocument()
  expect(manifests()).toBe(status === 401 ? 1 : 2)
  await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
  expect(settings).toHaveBeenCalledOnce()
})

it.each([401, 403, 404])('returns a %s live refusal to the stream for recovery', async status => {
  const { input, settings, acknowledge, manifests } = await openMembers('live', status)
  expect(acknowledge).not.toHaveBeenCalled()
  await act(async () => { await vi.advanceTimersByTimeAsync(1100) })
  expect(input).not.toBeInTheDocument()
  expect(manifests()).toBe(status === 401 ? 1 : 2)
  expect(settings).toHaveBeenCalledOnce()
})

it('resets when the independent retry of a live settings read is refused', async () => {
  const { input, settings, manifests } = await openMembers('live', 503)
  settings.mockReturnValueOnce(Response.json({}, { status: 403 }))
  await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
  expect(settings).toHaveBeenCalledTimes(2)
  expect(input).not.toBeInTheDocument()
  expect(manifests()).toBe(2)
})

it('does not retry a permanent settings error', async () => {
  const { input, settings } = await openMembers('viewer', 400)
  await act(async () => { await vi.advanceTimersByTimeAsync(3000) })
  expect(settings).toHaveBeenCalledOnce()
  expect(input).toHaveFocus()
})

it.each(['viewer', 'live'] as const)('keeps a local save made during a %s read and refreshes the other preferences', async change => {
  let finish!: (response: Response) => void
  const previous = new Promise<Response>(resolve => { finish = resolve })
  const { input, settings } = await openMembers(change, previous)
  settings.mockReturnValueOnce(Response.json({ userId: viewer.id, fontSize: 'Small', underlineLinks: true }))
  await act(async () => {
    const detail = { workspaceKey: 'workspace', settings: { userId: viewer.id, fontSize: 'Small' } }
    window.dispatchEvent(new CustomEvent('flow:user-settings-updated', { detail }))
  })
  await act(async () => { finish(Response.json({ userId: viewer.id, fontSize: 'Large' })) })
  expect(document.documentElement.style.fontSize).toBe('14px')
  expect(document.documentElement.classList.contains('settings-underline-links')).toBe(true)
  expect(input).toHaveFocus()
})
