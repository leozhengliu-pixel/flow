import * as glyphs from '@/components/ui/agent-glyph'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import * as layout from '@/components/layout/use-sidebar-layout'
import { pulseUnread } from '@/components/pulse/pulse-unread'
import { I18nProvider } from '@/i18n/i18n'
import { clearStoredNavigation } from '@/lib/navigation-cache'
import * as realtime from '@/lib/shared-realtime'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'

vi.mock('@/lib/route-pages', async () => {
  const page = Object.assign(() => null, { preload: async () => {} })
  const { WorkspaceSearchPage } = await import('@/components/search/workspace-search-page')
  return {
    CreateIssueDialog: page, DetailPane: page, ProjectDetailPage: page, CommandMenu: page, BulkActionBar: page,
    WorkspaceSearchPage,
    IssueExplorerPage: ({ data }: { data: BootstrapData }) => <output>{data.issues[0]?.title}</output>,
  }
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  clearStoredNavigation()
  localStorage.clear()
})

it('keeps the sidebar still through a heartbeat, a teammate edit, unread metadata and search input', async () => {
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  const renders = vi.spyOn(layout, 'useSidebarLayout')
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
  const history = vi.spyOn(glyphs, 'AgentHistoryGlyph')
  const issue = makeIssue({ version: 1 })
  const data = makeBootstrap({
    issueCollectionPaged: true, issues: [issue], comments: {}, userSettings: {},
    teamMembers: [], teamSettings: {}, cycleSettings: {}, favorites: [], favoriteFolders: [],
    reviews: [], drafts: [], notifications: [], members: [], documents: [], savedViews: [], loops: [],
  })
  let heartbeat!: () => void
  vi.stubGlobal('fetch', async (url: string) => {
    if (url === '/api/auth/session') return Response.json({ user: viewer })
    if (url === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (url === '/api/issue-records/bootstrap') return Response.json(data)
    if (url.startsWith('/api/realtime/presence')) await new Promise<void>(resolve => { heartbeat = resolve })
    if (url.startsWith('/api/notifications')) return Response.json({ unreadCount: 0, notifications: [] })
    if (url.startsWith('/api/pulse/unread')) return Response.json({ count: 0 })
    if (url.startsWith('/api/search')) return Response.json({ results: [], history: [], recent: [] })
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={['/workspace/issues/all']}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  expect(screen.getByText(issue.title)).toBeVisible()
  expect(renders).toHaveBeenCalled()
  renders.mockClear()
  await act(async () => heartbeat())
  expect(history).toHaveBeenCalled()
  history.mockClear()
  expect.soft(renders, 'presence').toHaveBeenCalledTimes(0)
  renders.mockClear()
  await act(async () => {
    const event = { id: '43', type: 'issue.updated', actorId: teammate.id, aggregateId: issue.id,
      payload: { issue: { ...issue, title: 'Revised title', version: 2 } } }
    stream.onMessage({ lastEventId: event.id, data: JSON.stringify(event) }, vi.fn<realtime.RealtimeAcknowledge>())
  })
  expect(await screen.findByText('Revised title')).toBeVisible()
  expect.soft(renders, 'teammate edit').toHaveBeenCalledTimes(0)
  expect.soft(history).not.toHaveBeenCalled()
  renders.mockClear()
  act(() => pulseUnread.set({ count: 0, latestAt: '2026-12-22T01:00:00Z' }, 'workspace'))
  expect.soft(renders, 'unchanged Pulse badge').toHaveBeenCalledTimes(0)

  renders.mockClear()
  act(() => { window.dispatchEvent(new CustomEvent('flow:user-settings-updated', {
    detail: { workspaceKey: 'workspace', settings: { userId: viewer.id, interfaceTheme: 'Dark' } },
  })) })
  expect(document.documentElement.dataset.theme).toBe('dark')
  expect.soft(renders, 'theme changes through the document').toHaveBeenCalledTimes(0)

  const trigger = screen.getByRole('button', { name: 'Chat history' })
  fireEvent.click(trigger)
  expect(trigger).toHaveAttribute('aria-expanded', 'true')
  fireEvent.click(trigger)
  fireEvent.click(screen.getByRole('button', { name: 'Search' }))
  const input = await screen.findByPlaceholderText(/Search issues, projects/)
  renders.mockClear()
  fireEvent.change(input, { target: { value: 'a' } })
  expect(input).toHaveValue('a')
  expect(renders).toHaveBeenCalledTimes(0)
})
