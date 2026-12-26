import { act, cleanup, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { expireProjectProgress } from '@/components/project-detail/use-project-progress-history'
import { I18nProvider } from '@/i18n/i18n'
import { projectPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { completed, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { RealtimeEvent, TeamSettings } from '@/types/flow'

// Keep the viewport on the first page of the first nonempty status group.
vi.mock('react-virtuoso', async original => ({
  ...await original<typeof import('react-virtuoso')>(),
  GroupedVirtuoso: ({ groupCounts, itemContent }: { groupCounts: number[]; itemContent: (index: number, group: number) => ReactNode }) => {
    const group = groupCounts.findIndex(count => count > 0)
    return group < 0 ? null : itemContent(0, group)
  },
}))

afterEach(() => {
  cleanup()
  clearNavigationCache()
  expireProjectProgress('workspace')
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
  localStorage.clear()
  sessionStorage.clear()
})

async function advance(ms: number) {
  await act(async () => { await vi.advanceTimersByTimeAsync(ms) })
}

it.each([
  { tab: 'issues', delay: 1000, triageAndEstimates: false },
  { tab: 'overview', delay: 1000, triageAndEstimates: false },
  { tab: 'issues', delay: 3000, triageAndEstimates: true },
  { tab: 'overview', delay: 3000, triageAndEstimates: true },
] as const)('counts reads on project $tab after another viewer completes one of 2,000 issues (progress after $delay ms)', async ({ tab, delay, triageAndEstimates }) => {
  await ProjectDetailPage.preload()
  vi.useFakeTimers()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
  const updatedAt = '2026-08-03T00:00:00Z'
  vi.setSystemTime(Date.parse(updatedAt) - 3000)
  const createdAt = '2026-08-01T00:00:00Z'
  const openProject = { ...project, startDate: '2026-08-01', createdAt, updatedAt: createdAt, issueCount: 2000 }
  const settings = { teamId: 'team-1', triageEnabled: true, estimateType: 'fibonacci' } as TeamSettings
  const data = makeBootstrap({
    issueCollectionPaged: true, issues: [], projects: [openProject], states: [started, completed],
    teamMembers: [{ userId: viewer.id, teamId: 'team-1', role: 'member', joinedAt: openProject.updatedAt }],
    teamSettings: triageAndEstimates ? { [settings.teamId]: settings } : {},
    cycleSettings: {}, favorites: [], documents: [], reviews: [], drafts: [], savedViews: [], notifications: [],
    integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  // Both groups stay populated. Only the first 100 started rows and their replacement are needed.
  const initialCompleted = 100
  const reference = { id: project.id, name: project.name, icon: project.icon, color: project.color }
  const rows = Array.from({ length: 101 }, (_, i) => makeIssue({
    id: `issue-${i + 1}`, identifier: `TST-${i + 1}`, number: i + 1, title: `Task ${i + 1}`, project: reference, labels: [], version: 1,
  }))
  const edited = { ...rows[0], state: completed, updatedAt, completedAt: updatedAt, version: 2 }
  let moved = 0
  const summary = `/api/issue-records/project-summary?projectId=${project.id}`
  const history = `/api/projects/${project.id}/progress-history?from=${openProject.startDate}`
  const groups = '/api/issue-records/groups'
  const records = '/api/issue-records'
  const badge = '/api/notifications?limit=1'
  const triage = groups + '?groupBy=team'
  const points = groups + '?aggregate=estimatePoints'
  let historyDone = initialCompleted
  let counts: Record<string, number> = {}
  vi.stubGlobal('fetch', async (url: string) => {
    const { pathname: path, searchParams } = new URL(url, location.origin)
    let key = path === groups || path === records ? path : url
    if (path === groups && searchParams.get('groupBy') === 'team') key = triage
    if (path === groups && searchParams.get('aggregate') === 'estimatePoints') key = points
    counts[key] = (counts[key] ?? 0) + 1
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (path === '/api/issue-records/bootstrap') return Response.json(data)
    const done = initialCompleted + moved
    if (key === summary) {
      const totals = { total: 2000, started: 2000 - done, completed: done }
      return Response.json({ ...totals, labels: {}, assignees: { [viewer.id]: totals }, milestones: { '': totals } })
    }
    if (key === history) {
      const series = (value: number) => [{ date: '2026-08-03', value }]
      return Response.json({ issueCountHistory: series(2000), scopeHistory: series(2000), completedScopeHistory: series(historyDone),
        inProgressScopeHistory: series(2000 - historyDone), progressHistory: series(historyDone / 2000) })
    }
    if (key === triage) return Response.json({ groups: [] })
    if (path === groups) {
      const group = (value: string, count: number) => ({ value, count, ...(key === points && { estimatePoints: count }) })
      return Response.json({ groups: [group(started.id, 2000 - done), group(completed.id, done)] })
    }
    if (path === records) return Response.json({ items: rows.slice(moved, moved + 100), hasMore: true, nextCursor: 'next' })
    if (key === badge) return Response.json({ unreadCount: moved })
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[projectPath(data.workspace.urlKey, project, tab)]}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  await advance(3000)
  expect(counts[history]).toBe(1)
  expect(screen.getByText(tab === 'issues' ? 'Task 1' : 'Write first project update')).toBeVisible()
  counts = {}

  const deliver = async (event: RealtimeEvent) => {
    const acknowledge = vi.fn<realtime.RealtimeAcknowledge>()
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, acknowledge))
    await advance(80)
    expect(acknowledge).toHaveBeenCalledOnce()
  }
  moved = 1
  await deliver({ id: '41', type: 'issue.updated', actorId: teammate.id, aggregateId: edited.id, createdAt: updatedAt, payload: { entity: edited } })
  await advance(delay - 80)
  const editReads = {
    [history]: 2, [summary]: 1,
    ...(tab === 'issues' && { [groups]: 1, [records]: 1 }),
    ...(triageAndEstimates && { [triage]: 1 }),
    ...(triageAndEstimates && tab === 'issues' && { [points]: 1 }),
  }
  expect(counts).toEqual({ ...editReads, ...(delay > 2000 && { [badge]: 1 }) })
  if (tab === 'issues') expect(screen.getByText('Task 2')).toBeVisible()

  // The worker only changes history, leaving the project's edit timestamp intact.
  historyDone = initialCompleted + moved
  await deliver({ id: '42', type: 'project.updated', aggregateId: project.id, createdAt: new Date().toISOString(),
    payload: { progressHistory: true, entity: { ...openProject, issueCount: 0 } } })
  await advance(3000)
  expect(document.querySelector('.project-details-sidebar__stats')).toHaveTextContent('Scope2000Started1899Completed101')
  expect(counts).toEqual({ ...editReads, [history]: 3, [summary]: 2, [badge]: delay > 2000 ? 2 : 1 })
})
