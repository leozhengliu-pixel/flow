import { act, render, renderHook } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import { DashboardsPage } from '@/components/dashboards/dashboards-page'
import { readInsightPages } from '@/components/issue-explorer/use-insight-source'
import { useProjectProgressHistory } from '@/components/project-detail/use-project-progress-history'
import { useDesktopNotifications } from '@/hooks/use-desktop-notifications'
import { readScopedIssueRecords } from '@/hooks/use-scoped-issue-records'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { listReviews } from './api'
import { readUpdateWindow } from './query-window-api'
import { readResourceCollection } from './resource-window-transport'

afterEach(() => { vi.useRealTimers(); vi.unstubAllGlobals() })

it.each(['reviews', 'resources', 'fragments', 'history', 'desktop', 'dashboards', 'insights', 'scope'])('paces successive empty pages for %s', async kind => {
  vi.useFakeTimers()
  const { signal } = new AbortController()
  const windowPage = { schema: 1, offset: 0, total: 1, revision: '1', authzEpoch: 'epoch' }
  let count = 0
  vi.stubGlobal('fetch', async (url: string) => {
    if (kind === 'fragments' && !url.includes('update=')) {
      return Response.json({ ...windowPage, items: [{ id: 'one' }], details: { one: true }, hasMore: false })
    }
    const next = String(++count)
    await new Promise(resolve => setTimeout(resolve, 100))
    const more = { hasMore: true, nextCursor: next }
    if (kind === 'reviews') return Response.json([], { headers: { 'X-Next-Cursor': next } })
    if (kind === 'fragments') return Response.json({ ...windowPage, ...more, encoding: 'base64-json', data: '' })
    if (kind === 'resources') return Response.json({ ...windowPage, items: [], next, hasMore: true })
    if (kind === 'history') return Response.json({ before: String(10000 - count), issueCountHistory: [], scopeHistory: [], completedScopeHistory: [], inProgressScopeHistory: [], progressHistory: [] })
    if (kind === 'desktop') return Response.json({ ...more, notifications: [] })
    return Response.json({ ...more, items: [] })
  })
  const data = makeBootstrap({ issueCollectionPaged: true })
  if (kind === 'reviews') void listReviews('workspace')
  if (kind === 'resources') void readResourceCollection('workspace', 'trash', signal)
  if (kind === 'fragments') void readUpdateWindow('workspace', 'p', undefined, signal)
  if (kind === 'history') renderHook(() => useProjectProgressHistory('workspace', 'viewer', 'p', '2026-01-01', '1'))
  if (kind === 'insights') void readInsightPages({}, signal, 'workspace')
  if (kind === 'scope') void readScopedIssueRecords({}, 'workspace', signal)
  if (kind === 'desktop') {
    vi.stubGlobal('Notification', { permission: 'granted' })
    data.notificationPreferences = { [data.viewer.id]: { desktop: { enabled: true } } } as typeof data.notificationPreferences
    renderHook(() => useDesktopNotifications(data))
  }
  if (kind === 'dashboards') {
    const noop = vi.fn()
    render(<MemoryRouter><I18nProvider><DashboardsPage data={data} dashboardsHref="/" onNavigate={noop} onExploreIssues={noop} onOpenResource={noop} onOpenSidebar={noop} onOpenCreate={noop} onOpenWidget={noop} resourceHref={() => '/'}/></I18nProvider></MemoryRouter>)
  }
  await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
  expect(count).toBe(6)
})
