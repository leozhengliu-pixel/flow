import { useIdentifierColumnWidth } from "@/components/my-issues/identifier-column"
import { clearStoredNavigation, readNavigationCache, writeNavigationCache } from '@/lib/navigation-cache'
import * as surfaces from '@/lib/resource-window-adapters'
import { ApiError, currentReadSession } from '@/lib/api-client'
import * as api from '@/lib/api'
import { cyclePath, myIssuesPath, workspaceSavedViewPath, pulseViewPath } from '@/lib/app-routes'
import { issueBreadcrumbs } from '@/lib/issue-navigation-context'
import { toast } from '@/lib/toast'
import * as resume from '@/lib/local-store-resume'
import { resetDraftAutosaves } from '@/lib/draft-autosave'
import type { Editor } from '@tiptap/react'
import * as stores from '@/lib/local-store-db'
import { startLocalStoreStartup } from './local-store-startup'
import { act, fireEvent, render, screen } from '@testing-library/react'
import { Link, MemoryRouter, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { Composer } from '@/components/editor/composer'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import { AuthenticationPolicyPage } from '@/components/auth/authentication-policy-page'
import { OrganizationNotFound } from '@/components/workspace/organization-not-found'
import { currentActionDialog } from '@/components/ui/action-dialog-service'
import { ActionDialogHost } from '@/components/ui/action-dialogs'
import { registerSessionEditor } from '@/lib/session-cache-registry'
import { queueIssueWrite } from '@/lib/issue-mutation-queue'

let receive: (event: { type: string; aggregateId?: string; payload: { entity?: typeof saved; draftIds?: string[] } }) => Promise<void>
vi.mock('@/hooks/use-workspace-realtime', () => ({ useWorkspaceRealtime: ({ onRemoteSync }: { onRemoteSync: typeof receive }) => {
  receive = onRemoteSync
  return { connected: false, presence: [] }
} }))
vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(), Sidebar: ({ onLogout }: { onLogout: () => void }) =>
    <><Link to="/workspace/my-issues">Leave issue</Link><button onClick={onLogout}>End session</button></>,
}))
vi.mock('@/lib/route-pages', async () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const { AuthPage } = await import('./components/auth/auth-page')
  const { InviteLinkAccept } = await import('./components/auth/invite-link-accept')
  return {
    CreateIssueDialog: page, PulsePage: page, IssueExplorerPage: page, DetailPane: Object.assign(({ data }: { data: ReturnType<typeof makeBootstrap> }) => data.issues[0]?.id === 'issue_12'
      ? <Composer drafts={data.drafts} draftType="comment" draftResourceId="issue_12" draftTitle="Test issue" draftMetadata={{ resourceType: 'issue' }}/>
      : <div>Issue editor</div>, { preload: page.preload }), ProjectDetailPage: page, InviteLinkAccept, CommandMenu: page, BulkActionBar: page,
    SettingsPage: ({ onLogout, onWorkspaceUpdate }: { onLogout: () => void; onWorkspaceUpdate: (input: { name: string }) => void }) =>
      <><button onClick={onLogout}>Sign out</button><button onClick={() => onWorkspaceUpdate({ name: 'Updated' })}>Update workspace</button></>,
    AuthPage: (props: Parameters<typeof AuthPage>[0]) => useLocation().pathname.startsWith('/invite/') ? <AuthPage {...props}/> : <div>Signed out</div>,
    CycleDetailPage: ({ cycle }: { cycle: { name: string } }) => <h1 data-testid="cycle-title">{cycle.name}</h1>,
    WorkspaceOnboarding: () => <div>Create workspace</div>,
    MyIssuesPage: ({ data, onUpdateIssues, onNavigateView }: {
      data: ReturnType<typeof makeBootstrap>
      onUpdateIssues: (ids: string[], input: { priority: number }) => Promise<unknown>
      onNavigateView: (view: string, href: string) => void
    }) => <main>
      <button onClick={() => void onUpdateIssues(['issue-1'], { priority: 1 }).catch(() => {})}>Edit batch</button>
      <button onClick={() => onNavigateView('assigned', '/other/my-issues')}>Switch</button>
      <button onClick={() => onNavigateView('assigned', '/workspace/issue/TST-12')}>Open issue</button>
      {data.drafts?.map(draft => draft.body)}
      {data.workspace.urlKey} {data.issues.map(issue => issue.title).join(',')}
    </main>,
  }
})

afterEach(() => {
  window.history.replaceState(null, '', '/')
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  clearStoredNavigation()
  localStorage.clear()
})

function Location() {
  return <output>{useLocation().pathname}</output>
}

async function openPage(path: string, bootstrap?: (init: RequestInit) => Promise<Response>) {
  const data = makeBootstrap({ userSettings: {} })
  const sessionViewer = vi.fn(() => viewer)
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: sessionViewer() })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url.startsWith('/api/invite-links/preview/')) return Response.json({ token: 'link', workspace: data.workspace })
    if (url === '/api/issue-records/bootstrap') return bootstrap?.(init) ?? Response.json(data)
    if (url === '/api/issue-records/TST-1') return Response.json(data.issues[0])
    if (url === '/api/auth/logout') return new Response(null, { status: 204 })
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><Location/><Routes>
      <Route path="/join/:token" element={<App/>}/>
      <Route path="*" element={<App/>}/>
    </Routes></I18nProvider></MemoryRouter>)
  })
  return sessionViewer
}

it('keeps the invitation open as a guest after signing out', async () => {
  await openPage('/join/link')
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Sign out' })) })
  expect(screen.getByRole('status')).toHaveTextContent('/join/link')
  expect(screen.getByRole('button', { name: 'Log in' })).toBeVisible()
})

it('keeps the settings sign-out redirect to login', async () => {
  await openPage('/workspace/settings/account/preferences')
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Sign out' })) })
  expect(screen.getByRole('status')).toHaveTextContent('/login')
})

it('stays on the page after cancelling and allows a second logout', async () => {
  const path = '/workspace/settings/account/preferences'
  await openPage(path)
  render(<ActionDialogHost/>)
  const unregister = registerSessionEditor(async () => false, vi.fn())
  const click = async (name: string) => {
    await act(async () => { fireEvent.click(screen.getByRole('button', { name })) })
  }
  try {
    await click('Sign out')
    expect(screen.getByRole('dialog')).toHaveTextContent('Could not save your changes')
    await click('Cancel')
    expect(screen.getByRole('status')).toHaveTextContent(path)
    await click('Sign out')
    await click('Log out')
    expect(screen.getByRole('status')).toHaveTextContent('/login')
  } finally { unregister() }
})

const logoutPages = ['/workspace/settings/account/preferences', '/join/link', 'authentication policy', 'missing workspace']

async function openLogoutPage(path: string) {
  localStorage.setItem('flow:locale', 'zh-CN')
  if (path.startsWith('/')) await openPage(path)
  else {
    vi.stubGlobal('fetch', async () => Response.json({ reason: 'no_access', allowedAuthServices: [] }))
    await act(async () => {
      render(<I18nProvider>{path === 'authentication policy'
        ? <AuthenticationPolicyPage code="authentication_method_required"/>
        : <OrganizationNotFound orgKey="missing"/>}</I18nProvider>)
    })
  }
}

it.each(logoutPages)('reports a failed logout in Chinese on %s', async path => {
  await openLogoutPage(path)
  const notice = vi.spyOn(toast, 'error').mockReturnValue(0)
  vi.spyOn(api, 'logoutAccount').mockRejectedValueOnce(new ApiError('Unavailable', 503))
  const button = screen.getByRole('button', { name: /Sign out|退出登录|使用其他方式登录/ })
  await act(async () => { fireEvent.click(button) })
  expect(notice).toHaveBeenCalledExactlyOnceWith('退出登录失败')
  expect(button).toBeEnabled()
})

it.each(logoutPages)('shows the Chinese logout question on %s', async path => {
  await openLogoutPage(path)
  render(<ActionDialogHost/>)
  const unregister = registerSessionEditor(async () => false, vi.fn())
  try {
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: /Sign out|退出登录|使用其他方式登录/ })) })
    const request = currentActionDialog()
    expect(screen.getByRole('dialog', { name: '放弃更改？' })).toHaveTextContent('无法保存你的更改')
    expect(screen.getByRole('button', { name: '退出登录' })).toBeVisible()
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(request).toMatchObject({ title: '放弃更改？', description: '无法保存你的更改', confirmLabel: '退出登录', cancelLabel: '取消' })
  } finally { unregister() }
})

it('reaches login when an expired session ends during a save', async () => {
  await openPage('/workspace/settings/account/preferences')
  render(<ActionDialogHost/>)
  const unregister = registerSessionEditor(async () => {
    await stores.invalidateLocalStoreResponse('/api/auth/session', new Response(null, { status: 401 }), '')
    return false
  }, vi.fn())
  try {
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Sign out' })) })
    const dialog = screen.queryByRole('dialog')
    if (dialog) fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(dialog).toBeNull()
    expect(screen.getByRole('status')).toHaveTextContent('/login')
  } finally { unregister() }
})

it('closes the open logout question when a peer ends the session', async () => {
  await openPage('/workspace/settings/account/preferences')
  render(<ActionDialogHost/>)
  const unregister = registerSessionEditor(async () => false, vi.fn())
  try {
    await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Sign out' })) })
    expect(screen.getByRole('dialog')).toBeVisible()
    await act(async () => {
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
    })
    const dialog = screen.queryByRole('dialog')
    if (dialog) fireEvent.click(screen.getByRole('button', { name: 'Cancel' }))
    expect(dialog).toBeNull()
    expect(screen.getByText('Signed out')).toBeVisible()
  } finally { unregister() }
})

it('clears queued writes and shows the signed-out page on a peer logout', async () => {
  await openPage('/workspace/settings/account/preferences')
  let release!: () => void
  const first = queueIssueWrite('i', () => new Promise<void>(resolve => { release = resolve }))
  const send = vi.fn(async () => {})
  const next = queueIssueWrite('i', send).catch(error => error)
  await act(async () => {
    window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
    release()
    await first
  })
  expect(await next).toMatchObject({ status: 401 })
  expect(send).not.toHaveBeenCalled()
  expect(screen.getByText('Signed out')).toBeVisible()
})

it('ends the old view on a confirmed peer sign-in and keeps the new viewer’s store', async () => {
  const sessionViewer = await openPage('/workspace/settings/account/preferences')
  sessionViewer.mockReturnValueOnce({ ...viewer, id: 'next' })
  const key = 'flow:local-store:flow-ls:next:workspace'
  const index = JSON.stringify({ workspaceKey: 'workspace', token: 'fixture', authzEpoch: '1' })
  localStorage.setItem(key, index)
  await act(async () => {
    window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'next' }))
  })
  expect(sessionViewer).toHaveBeenCalledTimes(2)
  expect(screen.getByText('Signed out')).toBeVisible()
  expect(localStorage.getItem(key)).toBe(index)
})

it('keeps the current view when the server still names the same viewer after a peer sign-in notice', async () => {
  const sessionViewer = await openPage('/workspace/settings/account/preferences')
  expect(localStorage.getItem('flow:local-store:viewer')).toBe(viewer.id)
  await act(async () => {
    window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:viewer', newValue: 'next' }))
  })
  expect(sessionViewer).toHaveBeenCalledTimes(2)
  expect(screen.getByRole('button', { name: 'Sign out' })).toBeVisible()
  expect(screen.getByRole('status')).toHaveTextContent('/workspace/settings/account/preferences')
})

it.each(['before mount', 'during account load', 'during store cleanup'])('rechecks startup after a peer sign-out %s without announcing the old viewer', async phase => {
  const path = '/workspace/settings/account/preferences'
  const data = makeBootstrap({ userSettings: {} })
  const account = () => Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
  const session = vi.fn().mockResolvedValueOnce(Response.json({ user: viewer }))
    .mockImplementation(async () => new Response(null, { status: 401 }))
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const bootstrap = vi.fn().mockImplementation(async () => account())
  if (phase === 'during account load') bootstrap.mockImplementationOnce(async () => { await pending; return account() })
  const cleanup = vi.spyOn(stores, 'clearUnlistedLocalStores')
  if (phase === 'during store cleanup') cleanup.mockReturnValueOnce(pending)
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return session()
    if (url === '/api/account/bootstrap') return bootstrap()
    return Response.json(data)
  })
  const mount = () => render(<MemoryRouter initialEntries={[path]}><I18nProvider><App/></I18nProvider></MemoryRouter>)
  try {
    if (phase === 'before mount') {
      window.history.replaceState(null, '', path)
      await act(async () => { await startLocalStoreStartup({ appReady: Promise.resolve(), routePreload: Promise.resolve(), renderApp: () => {} }) })
    } else await act(async () => { mount() })
    expect(session).toHaveBeenCalledOnce()
    if (phase === 'during store cleanup') expect(cleanup).toHaveBeenCalledOnce()
    await act(async () => {
      window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
      finish()
      if (phase === 'before mount') mount()
    })
    expect.soft(localStorage.getItem('flow:local-store:viewer')).toBeNull()
    expect(session).toHaveBeenCalledTimes(2)
    expect(bootstrap).toHaveBeenCalledTimes(2)
    expect(screen.getByText('Signed out')).toBeVisible()
  } finally {
    cleanup.mockRestore()
    window.history.replaceState(null, '', '/')
  }
})

const advance = async (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

it.each([503, 429, 'offline'])('recovers a workspace after the quick tries (%s)', async status => {
  vi.useFakeTimers()
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap')
    .mockRejectedValue(typeof status === 'number' ? new ApiError('busy', status) : new TypeError('offline'))
  await openPage('/workspace/settings/account/preferences')
  for (const delay of [400, 400, 30_000, 60_000, 60_000, 60_000, 60_000, 60_000]) await advance(delay)
  expect(read).toHaveBeenCalledTimes(9)
  await advance(59_999)
  expect(read).toHaveBeenCalledTimes(9)
  read.mockResolvedValue(makeBootstrap({ userSettings: {} }))
  await advance(1)
  expect(screen.getByRole('button', { name: 'Sign out' })).toBeVisible()
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(10)
})

it.each(['online', 'visibilitychange', 'Retry'])('retries the document workspace once on %s', async event => {
  vi.useFakeTimers()
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/document/plan-abc')
  for (const delay of [400, 400, 1000, 2000, 4000]) await advance(delay)
  const before = read.mock.calls.length
  const retry = screen.getByRole('button', { name: 'Retry' })
  expect(screen.getByText('Unable to load workspace')).toBeVisible()
  await act(async () => {
    if (event === 'Retry') fireEvent.click(retry)
    else {
      const target = event === 'online' ? window : document
      target.dispatchEvent(new Event(event))
      target.dispatchEvent(new Event(event))
    }
  })
  await advance(2000)
  expect(read).toHaveBeenCalledTimes(before + 1)
  expect(screen.getByText('Unable to load workspace')).toBeVisible()
})

it.each([401, 403, 404])('stops workspace recovery on %i', async status => {
  vi.useFakeTimers()
  writeNavigationCache(viewer.id, 'workspace', makeBootstrap({ userSettings: {} }))
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap')
    .mockRejectedValueOnce(new ApiError('busy', 503))
    .mockRejectedValue(new ApiError('refused', status))
  await openPage('/workspace/settings/account/preferences')
  await advance(400)
  expect(read).toHaveBeenCalledTimes(2)
  window.dispatchEvent(new Event('online'))
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(2)
})

it('cancels the cached workspace wait before signing out', async () => {
  vi.useFakeTimers()
  writeNavigationCache(viewer.id, 'workspace', makeBootstrap({ userSettings: {} }))
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/settings/account/preferences')
  const before = read.mock.calls.length
  let finish!: () => void
  vi.stubGlobal('fetch', () => new Promise<Response>(resolve => { finish = () => resolve(new Response(null, { status: 204 })) }))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Sign out' })))
  try {
    window.dispatchEvent(new Event('online'))
    await advance(3000)
    expect(read).toHaveBeenCalledTimes(before)
  } finally { await act(async () => finish()) }
})

it('pauses bootstrap retries while hidden and wakes once within two seconds', async () => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/document/plan-abc')
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  window.dispatchEvent(new Event('online'))
  await advance(5000)
  expect(read).toHaveBeenCalledTimes(1)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(999)
  expect(read).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(read).toHaveBeenCalledTimes(2)
})

it('honors the workspace retry deadline without an inner busy loop', async () => {
  vi.useFakeTimers()
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockImplementation((_key, _surface, legacy) => legacy())
  const busy = vi.fn(async () => Response.json({}, { status: 503, headers: { 'Retry-After': '90' } }))
  await openPage('/workspace/document/plan-abc', busy)
  await advance(89_999)
  expect(busy).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(busy).toHaveBeenCalledTimes(2)
  expect(read).toHaveBeenCalledTimes(2)
})

it('shows loading feedback and recovers when a timed out workspace read resolves late', async () => {
  vi.useFakeTimers()
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/document/plan-abc')
  await advance(400)
  await advance(400)
  let finish!: () => void
  read.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve(makeBootstrap()) }))
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(0)
  expect(screen.queryByText('Unable to load workspace')).toBeNull()
  await advance(30_001)
  await act(async () => finish())
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(0)
  expect(read).toHaveBeenCalledTimes(5)
})

it('keeps Retry usable if a timed out background read never settles', async () => {
  vi.useFakeTimers()
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/document/plan-abc')
  await advance(400)
  await advance(400)
  read.mockImplementationOnce(() => new Promise(() => {}))
  await advance(30_000)
  expect(read).toHaveBeenCalledTimes(4)
  await advance(30_001)
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(0)
  expect(read).toHaveBeenCalledTimes(5)
})

it.each([false, true])('opens a workspace in a hidden tab and defers only the retry (busy %s)', async busy => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockResolvedValue(makeBootstrap({ userSettings: {} }))
  if (busy) read.mockRejectedValueOnce(new ApiError('busy', 503))
  await openPage('/workspace/settings/account/preferences')
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(1)
  if (busy) {
    expect(screen.queryByText('Sign out')).toBeNull()
    visibility.mockReturnValue('visible')
    document.dispatchEvent(new Event('visibilitychange'))
    await advance(2000)
    expect(read).toHaveBeenCalledTimes(2)
  }
  expect(screen.getByRole('button', { name: 'Sign out' })).toBeVisible()
})

it.each(['discard', 'timeout'])('resumes a due workspace retry after cancelling %s', async reason => {
  vi.useFakeTimers()
  writeNavigationCache(viewer.id, 'workspace', makeBootstrap({ userSettings: {} }))
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/settings/account/preferences')
  render(<ActionDialogHost/>)
  const before = read.mock.calls.length
  const unregister = registerSessionEditor(async () => reason !== 'discard', vi.fn())
  vi.stubGlobal('fetch', () => new Promise<Response>(() => {}))
  try {
    await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Sign out' })))
    await advance(5000)
    expect(read).toHaveBeenCalledTimes(before)
    await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Cancel' })))
    expect(read).toHaveBeenCalledTimes(before + 1)
    expect(screen.getByText('Sign out')).toBeVisible()
  } finally { unregister() }
})

it.each([403, 500, 'offline'])('keeps the workspace read session and resumes a due retry after logout fails (%s)', async status => {
  vi.useFakeTimers()
  writeNavigationCache(viewer.id, 'workspace', makeBootstrap({ userSettings: {} }))
  const read = vi.spyOn(surfaces, 'fetchResourceSurfaceBootstrap').mockRejectedValue(new ApiError('busy', 503))
  await openPage('/workspace/settings/account/preferences')
  const session = currentReadSession()
  const before = read.mock.calls.length
  let finish!: () => void
  vi.stubGlobal('fetch', () => new Promise<Response>((resolve, reject) => {
    finish = () => typeof status === 'number' ? resolve(new Response(null, { status })) : reject(new TypeError('offline'))
  }))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Sign out' })))
  await advance(3000)
  expect(read).toHaveBeenCalledTimes(before)
  await act(async () => finish())
  expect(session.aborted).toBe(false)
  expect(read).toHaveBeenCalledTimes(before + 1)
  expect(screen.getByText('Sign out')).toBeVisible()
})

it.each([204, 401])('ends reads as soon as logout confirms the session ended (%i)', async status => {
  await openPage('/workspace/settings/account/preferences')
  const session = currentReadSession()
  let finish!: () => void
  vi.spyOn(stores, 'clearLocalStores').mockImplementationOnce(() => new Promise<never[]>(resolve => { finish = () => resolve([]) }))
  vi.stubGlobal('fetch', async () => new Response(null, { status }))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Sign out' })))
  try { expect(session.aborted).toBe(true) }
  finally { await act(async () => finish?.()) }
  expect(screen.getByRole('status')).toHaveTextContent('/login')
})

it.each([429, 503])('keeps startup cached and repeats only when visible after Retry-After (%i)', async status => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const data = makeBootstrap({ userSettings: {} })
  writeNavigationCache(viewer.id, 'other', { ...data, workspace: { ...data.workspace, urlKey: 'other' } })
  const session = vi.fn(async () => Response.json({ user: viewer }))
  const account = vi.fn(async () => Response.json({ viewer, workspaces: [{ workspace: data.workspace }] }))
  const busy = () => Response.json({}, { status, headers: { 'Retry-After': '10' } })
  session.mockResolvedValueOnce(busy())
  account.mockResolvedValueOnce(busy())
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return session()
    if (url === '/api/account/bootstrap') return account()
    return Response.json(data)
  })
  await act(async () => { render(<MemoryRouter initialEntries={['/workspace/settings/account/preferences']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  await advance(5000)
  expect(screen.queryByText('Signed out')).toBeNull()
  expect(readNavigationCache(viewer.id, 'other')).toBeDefined()
  expect(session).toHaveBeenCalledOnce()
  expect(account).toHaveBeenCalledOnce()
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(4999)
  expect(account).toHaveBeenCalledOnce()
  visibility.mockReturnValue('hidden')
  await advance(5000)
  expect(session).toHaveBeenCalledOnce()
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(2000)
  expect(account).toHaveBeenCalledTimes(2)
  expect(screen.getByText('Sign out')).toBeVisible()
})

it.each([200, 500, 422, 404])('retries the same issue workspace projection once and handles a %i response', async status => {
  vi.useFakeTimers()
  const read = vi.fn(async (_init: RequestInit) => Response.json({}, { status: 500 }))
  await openPage('/workspace/issue/TST-1/test-issue', read)
  await advance(400)
  await advance(400)
  expect(read).toHaveBeenCalledTimes(3)
  expect(screen.getByText('Unable to load workspace')).toBeVisible()
  read.mockImplementation(async () => Response.json(status === 200 ? makeBootstrap({ userSettings: {}, comments: {} }) : {}, { status }))
  await act(async () => fireEvent.click(screen.getByRole('button', { name: 'Retry' })))
  expect.soft(read).toHaveBeenCalledTimes(4)
  expect.soft(new Headers(read.mock.calls[3][0].headers).get('X-Flow-Projection')).toBe('issue-detail')
  expect.soft(read.mock.calls[3][0].signal).toBeInstanceOf(AbortSignal)
  if (status === 404) expect(screen.getByText('This workspace does not exist.')).toBeVisible()
  else if (status === 200) expect(screen.getByText('Issue editor')).toBeVisible()
  else expect(screen.getByText('Unable to load workspace')).toBeVisible()
  await advance(60_000)
  expect(read).toHaveBeenCalledTimes(4)
})

it('assigns older issue drafts only after startup verifies the session and account', async () => {
  const key = 'flow:create-issue-draft:team-1'
  const target = `flow:issue-draft:${viewer.id}:team-1`
  localStorage.setItem(key, JSON.stringify({ teamId: 'team-1', title: 'Before the update' }))
  const path = '/workspace/settings/account/preferences'
  const data = makeBootstrap({ userSettings: {} })
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') {
      await pending
      return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    }
    return Response.json(data)
  })
  await act(async () => { render(<MemoryRouter initialEntries={[path]}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  expect(localStorage.getItem(target)).toBeNull()
  await act(async () => { finish() })
  expect(localStorage.getItem(target)).toContain('Before the update')
  expect(localStorage.getItem(key)).toBeNull()
})

it.each([[true, false], [false, false], [true, true], [false, true]])('applies a paged batch reply only in its original workspace (switch: %s, conflict: %s)', async (change, conflict) => {
  const notice = vi.spyOn(toast, 'error').mockReturnValue(0)
  const first = makeBootstrap({ issueCollectionPaged: true, userSettings: {}, issues: [] })
  const other = { ...first, workspace: { ...first.workspace, id: 'second', urlKey: 'other' } }
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const batch = vi.fn(async () => {
    await pending
    const current = [makeIssue({ title: 'Batch reply', version: 2 })]
    return conflict ? Response.json({ code: 'VERSION_CONFLICT', current }, { status: 409 }) : Response.json(current)
  })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [first, other].map(({ workspace }) => ({ workspace })) })
    if (url === '/api/issue-records/bootstrap') return Response.json(new Headers(init.headers).get('X-Workspace-Key') === 'other' ? other : first)
    if (url === '/api/issue-records/batch') return batch()
    return Response.json([])
  })
  await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}><I18nProvider><App/></I18nProvider></MemoryRouter>) })
  await act(async () => { fireEvent.click(screen.getByText('Edit batch')) })
  expect(batch).toHaveBeenCalledOnce()
  if (change) await act(async () => { fireEvent.click(screen.getByText('Switch')) })
  const page = screen.getByRole('main')
  expect(page).toHaveTextContent(change ? 'other' : 'workspace')
  await act(async () => { finish() })
  if (change) expect(page).not.toHaveTextContent('Batch reply')
  else expect(page).toHaveTextContent('Batch reply')
  expect(notice).toHaveBeenCalledTimes(conflict && !change ? 1 : 0)
})

const saved = {
  id: 'draft-12', type: 'comment', resourceId: 'issue_12', userId: viewer.id, body: 'Before the update',
  title: 'Test issue', metadata: { resourceType: 'issue' }, createdAt: '', updatedAt: '',
}

async function openStoredIssues(start: 'prepared' | 'resumed' | 'ordinary', response = 'saved', rows = [saved]) {
  resetDraftAutosaves()
  const path = '/workspace/my-issues'
  window.history.replaceState(null, '', path)
  const issue = makeIssue({ id: saved.resourceId, identifier: 'TST-12', number: 12 })
  const data = makeBootstrap({ drafts: [], userSettings: {}, issues: [issue], comments: {} })
  const other = { ...data, workspace: { ...data.workspace, id: 'second', urlKey: 'other' } }
  const startup = {
    data, valid: () => true, consume: () => true, session: { user: viewer },
    account: { viewer, workspaces: [data, other].map(({ workspace }) => ({ workspace })) },
    checkpoint: { viewerId: viewer.id, workspaceKey: 'workspace', workspaceId: data.workspace.id, baseline: 'saved', resume: { eventCursor: '12' } },
  } as resume.LocalStartup
  if (start === 'resumed') vi.spyOn(resume, 'authorizedPreload').mockResolvedValueOnce(startup)
  if (start === 'ordinary') vi.spyOn(resume, 'loadLocalWorkspace').mockResolvedValueOnce(data)
  let finish!: () => void
  const pending = new Promise<void>(resolve => { finish = resolve })
  const actualList = api.listDrafts
  const list = vi.spyOn(api, 'listDrafts').mockImplementation(async key => {
    if (key !== 'workspace') return []
    if (start !== 'ordinary') await pending
    if (response === 'fail' && list.mock.calls.length === 1) throw new Error('offline')
    return [{ ...saved, userId: 'other', id: 'elsewhere', body: 'Other account' }, ...rows]
  })
  if (response === 'paged') list.mockImplementation(actualList)
  if (response === 'retry') list.mockRejectedValueOnce(new Error('offline'))
  if (response === 'busy') list.mockRejectedValueOnce(Object.assign(new ApiError('Unavailable', 429), { retryAfterMs: 3000 }))
  vi.stubGlobal('fetch', async (url: string) => {
    if (response === 'paged' && url === '/api/drafts') return Response.json([saved], { headers: { 'X-Next-Cursor': 'next' } })
    if (response === 'paged' && url === '/api/drafts?cursor=next') {
      if (list.mock.calls.length === 1) return Response.json({}, { status: 429, headers: { 'Retry-After': '3' } })
      return Response.json([{ ...saved, id: 'later', body: 'Later page' }])
    }
    if (url === '/api/auth/logout') return new Response(null, { status: 204 })
    if (url === '/api/auth/session') return Response.json(startup.session)
    if (url === '/api/account/bootstrap') return Response.json(startup.account)
    if (url === '/api/issue-records/bootstrap') return Response.json(other)
    if (url === '/api/issue-records/TST-12') return Response.json(issue)
    return Response.json([])
  })
  const { userId: _, ...legacy } = saved
  localStorage.setItem('flow:composer-draft:comment:issue_12', JSON.stringify(legacy))
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><App prepared={start === 'prepared' ? { current: startup } : undefined}/></I18nProvider></MemoryRouter>)
  })
  expect(screen.getByRole('main')).toHaveTextContent('Test issue')
  return { list, finish: () => act(async () => finish()) }
}

it.each(['prepared', 'resumed', 'ordinary'] as const)('loads viewer drafts once on %s local startup', async start => {
  const { list, finish } = await openStoredIssues(start)
  expect(list).toHaveBeenCalledOnce()
  await finish()
  expect(screen.getByRole('main')).toHaveTextContent(saved.body)
  expect(screen.getByRole('main')).not.toHaveTextContent('Other account')
  expect(list).toHaveBeenCalledOnce()
})

it.each(['prepared', 'ordinary'] as const)('retries incomplete drafts after the server pause on %s startup', async start => {
  vi.useFakeTimers()
  const { list } = await openStoredIssues(start, 'paged')
  await advance(0)
  expect(list).toHaveBeenCalledOnce()
  const page = screen.getByRole('main')
  expect(page).toHaveTextContent(saved.body)
  await act(async () => { await receive({ type: 'draft.deleted', aggregateId: saved.id, payload: {} }) })
  await advance(2999)
  expect(list).toHaveBeenCalledOnce()
  await advance(1001)
  expect(page).toHaveTextContent('Later page')
  expect(page).not.toHaveTextContent(saved.body)
  expect(list).toHaveBeenCalledTimes(2)
})

it('retries the first deferred draft read after the server pause', async () => {
  vi.useFakeTimers()
  const { list, finish } = await openStoredIssues('prepared', 'busy')
  await finish()
  await advance(2999)
  expect(list).toHaveBeenCalledOnce()
  await advance(1)
  expect(list).toHaveBeenCalledTimes(2)
  expect(screen.getByRole('main')).toHaveTextContent(saved.body)
})

it.each([400, 429])('handles a first-page %i during a scheduled draft retry', async status => {
  vi.useFakeTimers()
  const { list } = await openStoredIssues('prepared', 'paged')
  await advance(0)
  list.mockRejectedValueOnce(Object.assign(new ApiError('Unavailable', status), { retryAfterMs: 5000 }))
  await advance(3000)
  expect(list).toHaveBeenCalledTimes(2)
  expect(screen.getByRole('main')).toHaveTextContent(saved.body)
  await advance(4999)
  expect(list).toHaveBeenCalledTimes(2)
  await advance(1)
  if (status === 429) {
    // The third attempt uses the existing 30-second pause.
    await advance(24_999)
    expect(list).toHaveBeenCalledTimes(2)
    await advance(1)
    expect(list).toHaveBeenCalledTimes(3)
    expect(screen.getByRole('main')).toHaveTextContent('Later page')
  } else {
    await act(async () => { await receive({ type: 'draft.created', payload: { entity: { ...saved, id: 'new' } } }) })
    await advance(60_000)
    expect(list).toHaveBeenCalledTimes(2)
  }
})

it('keeps a full draft replacement when an earlier startup list arrives', async () => {
  const { list, finish } = await openStoredIssues('prepared')
  list.mockResolvedValueOnce([{ ...saved, id: 'new', body: 'Replacement' }])
  await act(async () => { await receive({ type: 'drafts.deleted', payload: {} }) })
  const page = screen.getByRole('main')
  expect(page).toHaveTextContent('Replacement')
  await finish()
  expect(page).toHaveTextContent('Replacement')
  expect(page).not.toHaveTextContent(saved.body)
  expect(list).toHaveBeenCalledTimes(2)
})

it('merges startup drafts by revision and remembers single and bulk deletions', async () => {
  const row = (id: string, body: string, revision: number) => ({ ...saved, id, body, updatedAt: `2026-01-01T00:00:00.00000000${revision}Z` })
  const { list, finish } = await openStoredIssues('prepared', 'saved', [
    saved, row('a', 'Old page', 1), row('b', 'New page', 2),
    row('c', 'Deleted singly', 1), row('d', 'Deleted together', 1),
  ])
  await act(async () => {
    await receive({ type: 'draft.deleted', aggregateId: 'c', payload: {} })
    await receive({ type: 'draft.created', payload: { entity: row('new', 'Just created', 1) } })
    await receive({ type: 'draft.updated', payload: { entity: row('a', 'New event', 2) } })
    await receive({ type: 'draft.updated', payload: { entity: row('b', 'Old event', 1) } })
    await receive({ type: 'drafts.deleted', payload: { draftIds: ['d'] } })
  })
  await finish()
  const page = screen.getByRole('main')
  for (const body of [saved.body, 'Just created', 'New event', 'New page']) expect(page.textContent?.split(body)).toHaveLength(2)
  expect(page).not.toHaveTextContent(/Old page|Old event|Deleted singly|Deleted together|Other account/)
  expect(list).toHaveBeenCalledOnce()
})

async function openStoredComment() {
  await act(async () => { fireEvent.click(screen.getByText('Open issue')) })
  return screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
}

it.each(['untouched', 'typed', 'same', 'cleared', 'retry', 'replaced'])('restores a late issue comment after local startup (%s)', async action => {
  const create = vi.spyOn(api, 'createDraft').mockResolvedValue({ ...saved, id: 'new' })
  const update = vi.spyOn(api, 'updateDraft').mockResolvedValue(saved)
  const { list, finish } = await openStoredIssues('prepared', action)
  expect(list).toHaveBeenCalledOnce()
  const box = await openStoredComment()
  expect(box).toHaveTextContent(/^$/)
  vi.useFakeTimers()
  const typed = action === 'typed' || action === 'same'
  const words = action === 'same' ? saved.body : 'New words'
  if (typed || action === 'cleared') act(() => { box.editor.commands.insertContent(words) })
  if (action === 'cleared') act(() => { box.editor.commands.clearContent() })
  if (action === 'replaced') {
    await act(async () => { await receive({ type: 'draft.created', payload: { entity: { ...saved, id: 'latest', body: 'Latest' } } }) })
    expect(box.textContent).toBe('Latest')
  }
  await advance(500)
  if (typed) expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ body: words }), 'workspace')
  await finish()
  expect(list).toHaveBeenCalledTimes(action === 'retry' ? 2 : 1)
  await advance(500)
  expect(box.textContent).toBe(typed ? words : action === 'cleared' ? '' : action === 'replaced' ? 'Latest' : saved.body)
  expect(update).not.toHaveBeenCalled()
  expect(create).toHaveBeenCalledTimes(typed ? 1 : 0)
  act(() => { box.editor.commands.insertContent('!') })
  await advance(500)
  if (action === 'cleared') {
    expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ body: '!' }), 'workspace')
    expect(update).not.toHaveBeenCalled()
  } else {
    expect(update).toHaveBeenCalledWith(typed ? 'new' : action === 'replaced' ? 'latest' : saved.id, expect.objectContaining({ body: box.textContent }), 'workspace')
    expect(create).toHaveBeenCalledTimes(typed ? 1 : 0)
  }
})

it.each(['before', 'after', 'untouched'])('saves independently of a failed lookup and retries on reconnect (%s)', async action => {
  const create = vi.spyOn(api, 'createDraft').mockResolvedValue({ ...saved, id: 'new' })
  const update = vi.spyOn(api, 'updateDraft').mockResolvedValue(saved)
  const { list, finish } = await openStoredIssues('prepared', 'fail')
  const box = await openStoredComment()
  vi.useFakeTimers()
  const type = async () => {
    act(() => { box.editor.commands.insertContent('New words') })
    await advance(500)
  }
  if (action === 'before') await type()
  expect(create).toHaveBeenCalledTimes(action === 'before' ? 1 : 0)
  await finish()
  if (action === 'after') await type()
  if (action !== 'untouched') expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ body: 'New words' }), 'workspace')
  const online = vi.spyOn(navigator, 'onLine', 'get')
  for (const connected of [false, true]) {
    online.mockReturnValue(connected)
    await act(async () => { window.dispatchEvent(new Event(connected ? 'online' : 'offline')) })
  }
  expect(list).toHaveBeenCalledTimes(2)
  expect(box.textContent).toBe(action === 'untouched' ? saved.body : 'New words')
  expect(update).not.toHaveBeenCalled()
  act(() => { box.editor.commands.insertContent('!') })
  await advance(500)
  expect(update).toHaveBeenCalledWith(action === 'untouched' ? saved.id : 'new', expect.objectContaining({ body: box.textContent }), 'workspace')
})

it.each(['Leave issue', 'End session'])('saves the comment while the draft list hangs (%s)', async action => {
  const create = vi.spyOn(api, 'createDraft').mockResolvedValue({ ...saved, id: 'new' })
  const { list, finish } = await openStoredIssues('prepared')
  const box = await openStoredComment()
  vi.useFakeTimers()
  act(() => { box.editor.commands.insertContent('New words') })
  await act(async () => { fireEvent.click(screen.getByText(action)) })
  expect(create).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ body: 'New words' }), 'workspace')
  expect(box).not.toBeInTheDocument()
  expect(screen.getByText(action === 'Leave issue' ? 'Open issue' : 'Signed out')).toBeVisible()
  expect(list).toHaveBeenCalledOnce()
  await finish()
  expect(create).toHaveBeenCalledOnce()
})

it.each(['sign-out', 'switch'])('ignores a late viewer draft after %s', async action => {
  const { list, finish } = await openStoredIssues('prepared')
  expect(list).toHaveBeenCalledOnce()
  await act(async () => {
    if (action === 'switch') fireEvent.click(screen.getByText('Switch'))
    else window.dispatchEvent(new StorageEvent('storage', { key: 'flow:local-store:session-ended', newValue: 'end' }))
  })
  await finish()
  expect(screen.getByText(action === 'switch' ? /other Test issue/ : 'Signed out')).toBeVisible()
  expect(screen.queryByText(saved.body, { exact: false })).toBeNull()
})

it('opens the first workspace from a mail invitation after sign-in', async () => {
  const data = makeBootstrap({ userSettings: {} })
  const membership = { workspace: data.workspace, role: 'Member' }
  let joined = false
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: joined ? [membership] : [] })
    if (url === '/api/auth/providers') return Response.json({ email: true, providers: [] })
    if (url === '/api/invitations/preview/mail') return Response.json({ ...membership, email: viewer.email, role: 'member' })
    if (url === '/api/invitations/accept') {
      joined = JSON.parse(String(init.body)).token === 'mail'
      return Response.json(membership)
    }
    if (joined && url === '/api/issue-records/bootstrap') return Response.json(data)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/invite/mail']}><I18nProvider><Location/><App/></I18nProvider></MemoryRouter>)
  })
  await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Join workspace' })) })
  expect(screen.getByRole('status')).toHaveTextContent('/workspace/my-issues/assigned')
  expect(screen.getByText(`workspace ${data.issues[0].title}`)).toBeVisible()
})

it('opens a numbered cycle link in its team and keeps the cycle in the issue trail', async () => {
  const data = makeBootstrap({ userSettings: {}, teamSettings: {}, cycleSettings: {}, teamMembers: [], members: [], favorites: [], savedViews: [], documents: [] })
  const team = data.teams[0]
  const other = { ...team, key: 'OTH', id: 'other' }
  data.teams = [other, team]
  const cycle = {
    id: 'release', teamId: team.id, number: 1, name: 'Release week', status: 'current' as const,
    description: '', startsAt: '2026-08-01', endsAt: '2026-08-07', capacity: 5, resources: [],
    favorite: false, createdAt: '2026-07-31', updatedAt: '2026-07-31',
  }
  data.cycles = [{ ...cycle, id: 'planning', name: 'Planning week', teamId: other.id }, cycle]
  const path = cyclePath(data.workspace.urlKey, team.key, cycle)
  await openPage(path, async () => Response.json(data))
  expect.soft(screen.getByTestId('cycle-title')).toHaveTextContent(cycle.name)
  expect(issueBreadcrumbs(data, data.issues[0], path).at(-1)).toMatchObject({ label: cycle.name, href: path })
})

it.each(['failed request', 'membership change'])('retries a former workspace address after a %s', async reason => {
  const data = makeBootstrap({ userSettings: {} })
  const path = myIssuesPath('former', 'created')
  const account = { viewer, workspaces: [{ workspace: data.workspace }] }
  const joined = { ...data.workspace, id: 'new', urlKey: 'joined' }
  const lookup = vi.fn()
    .mockImplementationOnce(() => reason === 'failed request' ? Response.json({}, { status: 400 }) : Response.json(account))
    .mockImplementation(() => Response.json({ ...account, renamedWorkspaceId: reason === 'failed request' ? data.workspace.id : joined.id }))
  history.replaceState(null, '', path)
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap?previousKey=former') return lookup()
    if (url === '/api/account/bootstrap') return new Headers(init.headers).get('X-Workspace-Key') === 'former'
      ? Response.json({}, { status: 404 }) : Response.json(account)
    if (url === '/api/workspaces/workspace') {
      account.workspaces.push({ workspace: joined })
      return Response.json(data)
    }
    if (url === '/api/issue-records/bootstrap') return Response.json(new Headers(init.headers).get('X-Workspace-Key') === 'joined' ? { ...data, workspace: joined } : data)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><Location/>
      <Link to="/workspace/settings/account/preferences">Workspace settings</Link><Link to={path}>Former address</Link><App/>
    </I18nProvider></MemoryRouter>)
  })
  expect(screen.getByText('This workspace does not exist.')).toBeVisible()
  expect(lookup).toHaveBeenCalledOnce()
  await act(async () => { fireEvent.click(screen.getByText('Workspace settings')) })
  if (reason === 'membership change') await act(async () => { fireEvent.click(screen.getByText('Update workspace')) })
  await act(async () => { fireEvent.click(screen.getByText('Former address')) })
  expect(lookup).toHaveBeenCalledTimes(2)
  expect(screen.getByRole('status')).toHaveTextContent(myIssuesPath(reason === 'failed request' ? 'workspace' : 'joined', 'created'))
})

it.each([true, false])('waits for one former key lookup and uses the latest address (found %s)', async found => {
  const data = makeBootstrap({ userSettings: {} })
  const account = { viewer, workspaces: [{ workspace: data.workspace }] }
  const path = myIssuesPath('old', 'created')
  const suffix = '?filter=a%26b#last'
  function Address() {
    const { pathname, search, hash } = useLocation()
    return <>
      <output data-testid="address">{pathname + search + hash}</output>
      <Link to={path + suffix}>Filter issues</Link>
      <Link to={path + '#another'}>Another section</Link>
    </>
  }
  let answer!: () => void
  const pending = new Promise<void>(resolve => { answer = resolve })
  const lookup = vi.fn(async () => {
    await pending
    return Response.json({ ...account, renamedWorkspaceId: found ? data.workspace.id : undefined })
  })
  history.replaceState(null, '', path)
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap?previousKey=old') return lookup()
    if (url === '/api/account/bootstrap') return new Headers(init.headers).get('X-Workspace-Key') === 'old'
      ? Response.json({}, { status: 404 }) : Response.json(account)
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><Address/><App/></I18nProvider></MemoryRouter>)
  })
  await act(async () => { fireEvent.click(screen.getByText('Filter issues')) })
  expect.soft(document.querySelector('.organization-not-found')).toBeNull()
  await act(async () => answer())
  if (found) {
    expect(screen.getByTestId('address')).toHaveTextContent(myIssuesPath(data.workspace.urlKey, 'created') + suffix)
  } else {
    expect(screen.getByText('This workspace does not exist.')).toBeVisible()
    await act(async () => { fireEvent.click(screen.getByText('Another section')) })
  }
  expect(lookup).toHaveBeenCalledOnce()
})

it('reopens a former workspace address with its original query and fragment', async () => {
  const data = makeBootstrap({ userSettings: {} })
  const account = { viewer, workspaces: [{ workspace: data.workspace }] }
  const suffix = '?filter=one%26two#section'
  const path = myIssuesPath('before', 'created') + suffix
  function Address() {
    const { pathname, search, hash } = useLocation()
    return <output>{pathname + search + hash}</output>
  }
  history.replaceState(null, '', path)
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url.startsWith('/api/account/bootstrap') && new Headers(init.headers).get('X-Workspace-Key') === 'before') {
      return Response.json({}, { status: 404 })
    }
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json(account)
    if (url === '/api/account/bootstrap?previousKey=before') return Response.json({ ...account, renamedWorkspaceId: data.workspace.id })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[path]}><I18nProvider><Address/><App/></I18nProvider></MemoryRouter>)
  })
  expect(screen.getByRole('status')).toHaveTextContent(myIssuesPath(data.workspace.urlKey, 'created') + suffix)
  expect(screen.getByText(`workspace ${data.issues[0].title}`)).toBeVisible()
})

it('resolves a generic saved view link to the matching Pulse feed', async () => {
  const data = makeBootstrap({ userSettings: {}, savedViews: [{
    id: 'feed', slugId: 'news', resource: 'pulse', scope: 'personal', name: 'News', view: 'all',
    description: '', createdAt: '', updatedAt: '', display: {}, filters: [],
  }] })
  data.workspaceSettings.featureFlags.pulse = true
  const path = workspaceSavedViewPath(data.workspace.urlKey, 'news')
  history.replaceState(null, '', path)
  await openPage(path, async () => Response.json(data))
  expect(screen.getByRole('status')).toHaveTextContent(pulseViewPath(data.workspace.urlKey, 'feed'))
})

it('forgets the list place when leaving a workspace even with no list in the destination', async () => {
  const data = makeBootstrap({ userSettings: {} })
  const other = { ...data.workspace, id: 'second', urlKey: 'other' }
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [data.workspace, other].map(workspace => ({ workspace })) })
    if (url === '/api/issue-records/bootstrap') return Response.json(new Headers(init.headers).get('X-Workspace-Key') === 'other' ? { ...data, workspace: other } : data)
    return Response.json([])
  })
  function List() {
    const { probe } = useIdentifierColumnWidth([])
    return <>{probe}<div data-testid="history-list" data-virtuoso-scroller role="list"/></>
  }
  function Controls() {
    const navigate = useNavigate()
    return <><button onClick={() => navigate(-1)}>Back to list</button>{useLocation().pathname.startsWith('/workspace/') && <List/>}</>
  }
  await act(async () => { render(<MemoryRouter initialEntries={['/workspace/my-issues']}><I18nProvider><App/><Controls/></I18nProvider></MemoryRouter>) })
  screen.getByTestId('history-list').scrollTop = 329
  await act(async () => { fireEvent.click(screen.getByText('Switch')) })
  expect(screen.getByRole('main')).toHaveTextContent('other')
  await act(async () => { fireEvent.click(screen.getByText('Back to list')) })
  expect(screen.getByTestId('history-list').scrollTop).toBe(0)
})
