import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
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
vi.mock('@/lib/route-pages', async () => {
  const { WorkspaceMembersPage } = await import('@/components/settings/workspace-members-page')
  const page = Object.assign(() => null, { preload: async () => {} })
  return { SettingsPage: WorkspaceMembersPage, AuthPage: page, CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page }
})

afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
  localStorage.clear()
})

const search = 'Search by name or email'
async function openMembers(epoch: string | null = 'epoch', rows: 'load' | 'hold' | 'changed' | 'repeat' | 'follower' | 409 = 'load') {
  const core = makeBootstrap()
  const manifest = { schema: 2, viewerId: viewer.id, workspaceId: core.workspace.id, core, authzEpoch: 'epoch', head: '1', capabilities: ['sync-v2', 'resource-windows'], collections: {} }
  Object.defineProperty(navigator, 'sendBeacon', { value: vi.fn(() => true), configurable: true })
  let manifests = 0, changes = 0, legacy = 0
  let release!: (value: Response) => void
  const replacement = new Promise<Response>(resolve => { release = resolve })
  const pending = new Promise<Response>(() => {})
  vi.stubGlobal('fetch', async (path: string) => {
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: core.workspace }] })
    if (path.startsWith('/api/sync/manifest')) {
      manifests++
      if (rows === 'repeat' && manifests > 2) return Response.json({ ...manifest, head: String(manifests) })
      return manifests === 1 ? Response.json(manifest) : manifests === 2 ? replacement : pending
    }
    if (path.startsWith('/api/sync/changes')) {
      const resyncRequired = ++changes === 2 || rows === 'repeat' && changes % 2 === 0
      const head = String(manifests + Number(resyncRequired))
      return Response.json({ next: head, head, authzEpoch: resyncRequired ? epoch ?? undefined : 'epoch', transactions: [], hasMore: false, resyncRequired })
    }
    if (path.startsWith('/api/resource-windows/') || path.startsWith('/api/sync/records')) {
      if (rows === 409 && manifests > 1) return Response.json({}, { status: 409 })
      if (rows === 'hold' && manifests > 1) return pending
      const user = { ...teammate, displayName: manifests === 1 ? 'Team before' : 'Team after' }
      const items = path.includes('collection=members') ? [{ data: { user, role: 'member', status: 'active', joinedAt: '2026-11-12' } }] : []
      return Response.json({ items, next: '', hasMore: false, revision: '1', authzEpoch: rows === 'changed' && manifests > 1 ? 'new' : 'epoch' })
    }
    if (path.startsWith('/api/issue-records/bootstrap')) { legacy++; return pending }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/settings/members']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  const input = screen.getByLabelText(search)
  input.focus()
  fireEvent.change(input, { target: { value: 'Team' } })
  expect(screen.getByText('Team before')).toBeVisible()
  const directory = input.closest('.settings-workspace-members')!
  directory.scrollTop = 120
  await act(async () => {
    if (rows === 'follower') {
      stream.onMessage({ data: JSON.stringify({ id: 'join', type: 'resync' }), lastEventId: '', followerBaseline: true }, () => {})
      await vi.advanceTimersByTimeAsync(80)
    } else stream.onStatus(true)
  })
  expect(manifests).toBe(2)
  return {
    input, manifest: { ...manifest, head: '2' },
    finish: (response: Response) => act(async () => { release(response) }),
    legacyReads: () => legacy,
    reads: () => ({ changes, manifests }),
  }
}

it('keeps the focused members search through a same-epoch replacement and publishes the new rows', async () => {
  const { input, manifest, finish, reads } = await openMembers()
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Team')
  expect(screen.getByText('Team before')).toBeVisible()
  await finish(Response.json(manifest))
  expect(screen.getByText('Team after')).toBeVisible()
  expect(screen.queryByText('Team before')).toBeNull()
  expect(screen.getByLabelText(search)).toBe(input)
  expect(input).toHaveFocus()
  expect(input).toHaveValue('Team')
  expect(input.closest('.settings-workspace-members')?.scrollTop).toBe(120)
  expect(reads()).toEqual({ changes: 3, manifests: 2 })
})

it('keeps a member filter menu open as refreshed rows arrive', async () => {
  const user = userEvent.setup()
  const { manifest, finish } = await openMembers()
  await user.click(screen.getByRole('button', { name: 'Member filter' }))
  const menu = screen.getByRole('menu')
  await finish(Response.json(manifest))
  expect(screen.getByText('Team after')).toBeInTheDocument()
  expect(screen.getByRole('menu')).toBe(menu)
  await user.keyboard('{Escape}')
})

it('retires the directory before a retry if access changes while reading rows', async () => {
  const { manifest, finish, reads } = await openMembers('epoch', 'changed')
  await finish(Response.json(manifest))
  expect(reads().manifests).toBe(3)
  expect(screen.queryByLabelText(search)).toBeNull()
})

it.each(['changed', '', null])('clears the directory immediately for changes epoch "%s"', async epoch => {
  const { input } = await openMembers(epoch)
  expect(input).not.toBeInTheDocument()
})

it.each([401, 403, 404, 409, 500])('drops the directory when the replacement returns %s', async status => {
  const { finish } = await openMembers()
  await finish(Response.json({}, { status }))
  expect(screen.queryByLabelText(search)).toBeNull()
})

it.each(['viewer', 'workspace', 'epoch', 'missing epoch'])('drops the old page when the replacement changes %s', async change => {
  const { input, manifest, finish } = await openMembers('epoch', change === 'epoch' ? 'hold' : 'load')
  if (change === 'viewer') {
    manifest.viewerId = teammate.id
    manifest.core.viewer = teammate
  } else if (change === 'workspace') {
    manifest.workspaceId = 'different'
    manifest.core.workspace = { ...manifest.core.workspace, id: 'different' }
  } else manifest.authzEpoch = change === 'epoch' ? 'next' : ''
  await finish(Response.json(manifest))
  expect(input).not.toBeInTheDocument()
  expect(screen.queryByText('Team after')).toBeNull()
})

it('drops the old rows before a directory conflict retries', async () => {
  const { input, manifest, finish, reads } = await openMembers('epoch', 409)
  await finish(Response.json(manifest))
  expect(reads().manifests).toBe(3)
  expect(input).not.toBeInTheDocument()
})

it('clears the directory before the compatibility read finishes', async () => {
  const { input, finish, legacyReads } = await openMembers()
  await finish(Response.json({}, { status: 501 }))
  expect(legacyReads()).toBe(1)
  expect(input).not.toBeInTheDocument()
})

it.each([
  'sign-out', 'disconnect', 'refused stream', 'workspace_member.removed', 'workspace_member.suspended',
  'workspace_member.updated', 'team.updated', 'team.settings_updated', 'team_member.updated', 'workspace.resync_required', 'resync',
])('invalidates an outstanding replacement on %s', async reason => {
  const follower = reason === 'refused stream'
  if (follower) vi.useFakeTimers()
  const { manifest, finish, input } = await openMembers('epoch', follower ? 'follower' : 'load')
  expect(input).toHaveFocus()
  await act(async () => {
    if (reason === 'sign-out') window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'done' }))
    else if (reason === 'disconnect' || follower) stream.onStatus(false)
    else {
      const event = { id: 'signal', type: reason, aggregateId: viewer.id, payload: { private: true } }
      stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, () => {})
    }
  })
  expect(screen.queryByLabelText(search)).toBeNull()
  await finish(Response.json(manifest))
  expect(screen.queryByText('Team after')).toBeNull()
})

it('drops the directory throughout backoff and switches to compatibility reads on exhaustion', async () => {
  vi.useFakeTimers()
  const { manifest, finish, reads, legacyReads } = await openMembers('epoch', 'repeat')
  await finish(Response.json(manifest))
  for (let reset = 2; reset <= 7; reset++) {
    expect(screen.getByLabelText(search)).toBeVisible()
    await act(async () => { stream.onStatus(true) })
    if (reset < 3) continue
    expect(screen.queryByLabelText(search)).toBeNull()
    expect(reads().manifests).toBe(reset)
    if (reset < 7) await act(async () => { await vi.advanceTimersByTimeAsync(1000 * 2 ** (reset - 3)) })
  }
  expect(legacyReads()).toBe(1)
})
