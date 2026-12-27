import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { I18nProvider } from '@/i18n/i18n'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import * as detail from '@/lib/issue-detail-boot'
import * as realtime from '@/lib/shared-realtime'
import { makeBootstrap, makeIssue, viewer } from '@/test/fixtures'
import type { BootstrapData, IssueUpdateInput } from '@/types/flow'

let edit: (input: IssueUpdateInput) => Promise<void>

vi.mock('@/components/layout/sidebar', async original => ({
  ...await original<typeof import('@/components/layout/sidebar')>(), Sidebar: () => null,
}))
vi.mock('@/lib/route-pages', () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const DetailPane = Object.assign(({ data, onUpdate }: { data: BootstrapData; onUpdate: typeof edit }) => {
    edit = onUpdate
    return <div>{data.workspace.name} editor</div>
  }, { preload: page.preload })
  return { DetailPane, CreateIssueDialog: page, ProjectDetailPage: page, CommandMenu: page, BulkActionBar: page }
})

afterEach(() => {
  cleanup()
  vi.useRealTimers()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  clearStoredNavigation()
  localStorage.clear()
})

it('finishes a paged resync across a document permission update', async () => {
  vi.useFakeTimers()
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  const pane = vi.spyOn(detail, 'issueDetailPane')
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
  const data = makeBootstrap({ issueCollectionPaged: true, comments: {}, userSettings: {} })
  const issue = data.issues[0]
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  const bootstrap = vi.fn(async () => {
    await pending
    return Response.json({ ...data, workspace: { ...data.workspace, name: 'Updated' } },
      { headers: { 'X-Flow-Change-Cursor': '42' } })
  })
  bootstrap.mockResolvedValueOnce(Response.json(data))
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return bootstrap()
    if (url === '/api/issue-records/visibility') return Response.json({ ids: [issue.id] })
    if (url.endsWith('/context')) return Response.json({ issue, comments: [], activities: [], relatedIssues: [] })
    if (url.startsWith('/api/issue-records/')) return Response.json(issue)
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/issue/TST-1/test-issue']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  expect(screen.getByText('Workspace editor')).toBeVisible()
  const recovered = vi.fn<realtime.RealtimeAcknowledge>()
  await act(async () => {
    stream.onMessage({ lastEventId: '40', data: JSON.stringify({ id: '40', type: 'resync' }) }, recovered)
    await vi.advanceTimersByTimeAsync(80)
  })
  expect(bootstrap).toHaveBeenCalledTimes(2)
  expect(pane.mock.lastCall?.[0].accessPending).toBe(true)
  await act(async () => {
    stream.onMessage({ lastEventId: '41', data: JSON.stringify({ id: '41', type: 'document.permissions_updated', aggregateId: 'doc' }) }, vi.fn<realtime.RealtimeAcknowledge>())
    release()
    await vi.advanceTimersByTimeAsync(1100)
  })
  expect.soft(recovered).toHaveBeenCalledExactlyOnceWith('42')
  expect.soft(pane.mock.lastCall?.[0].accessPending).toBe(false)
  expect(screen.queryByText('Updated editor')).toBeVisible()
})

it.each(['pending', 'delayed'])('uses the original issue version for a %s edit across workspaces', async timing => {
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  vi.spyOn(realtime, 'connectSharedRealtime').mockReturnValue(() => {})
  const first = makeBootstrap({ issues: [makeIssue({ version: 7 })], comments: {}, userSettings: {} })
  const other = makeBootstrap({
    workspace: { ...first.workspace, id: 'second', urlKey: 'other', name: 'Other' },
    issues: [makeIssue({ version: 1 })], comments: {}, userSettings: {},
  })
  const sent: [string, number][] = []
  let finish!: () => void
  const saving = new Promise<void>(resolve => { finish = resolve })
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [first, other].map(({ workspace }) => ({ workspace })) })
    const data = new Headers(init.headers).get('X-Workspace-Key') === 'other' ? other : first
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/issue-records/')) {
      if (init.method === 'PATCH') {
        sent.push([data.workspace.urlKey, JSON.parse(String(init.body)).expectedVersion])
        if (data === first) await saving
      }
      return Response.json(data.issues[0])
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/issue/TST-1/test-issue']}><I18nProvider>
      <Link to="/other/issue/TST-1/test-issue">Switch workspace</Link><App/>
    </I18nProvider></MemoryRouter>)
  })
  expect(screen.getByText('Workspace editor')).toBeVisible()
  const saveFirst = edit
  let pending!: Promise<void>
  const start = () => { pending = saveFirst({ priority: 1 }) }
  if (timing === 'pending') await act(async () => start())
  await act(async () => { fireEvent.click(screen.getByText('Switch workspace')) })
  expect(screen.getByText('Other editor')).toBeVisible()
  if (timing === 'delayed') await act(async () => start())
  await act(async () => {
    await edit({ priority: 3 })
    finish()
    await pending
  })
  expect(sent).toEqual([['workspace', 7], ['other', 1]])
})
