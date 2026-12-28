import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import { expireProjectProgress } from '@/components/project-detail/use-project-progress-history'
import { I18nProvider } from '@/i18n/i18n'
import { toast } from '@/lib/toast'
import { projectPath } from '@/lib/app-routes'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { completed, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { ProgressSeries } from '@/components/project-detail/project-progress-data'
import type { RealtimeEvent, TeamSettings } from '@/types/flow'

vi.mock('@nivo/line', () => ({
  ResponsiveLine: ({ data }: { data: ProgressSeries[] }) =>
    <><output data-testid="completed">{data.find(series => series.id === 'Completed')?.data.at(-1)?.y}</output>
      <output data-testid="scope">{data.find(series => series.id === 'Scope')?.data.at(-1)?.y}</output></>,
}))

// Keep the viewport on the first page of the first nonempty status group.
vi.mock('react-virtuoso', async original => ({
  ...await original<typeof import('react-virtuoso')>(),
  GroupedVirtuoso: ({ groupCounts, groupContent, itemContent }: { groupContent: (group: number) => ReactNode; groupCounts: number[]; itemContent: (index: number, group: number) => ReactNode }) => {
    const group = groupCounts.findIndex(count => count > 0)
    return group < 0 ? null : <>{groupContent(group)}{itemContent(0, group)}</>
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

const stats = () => document.querySelector('.project-details-sidebar__stats')
const chart = () => screen.getByTestId('completed')
const inbox = () => screen.getByRole('link', { name: /^Inbox/ })

async function openPage(tab: 'issues' | 'overview', triageAndEstimates = false, paged = true, idle = 0, initialEstimate?: number) {
  await ProjectDetailPage.preload()
  vi.useFakeTimers()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
  const updatedAt = '2026-08-03T18:00:00Z'
  vi.setSystemTime(Date.parse(updatedAt) - 3000)
  const createdAt = '2026-08-01T00:00:00Z'
  const openProject = { ...project, startDate: '2026-08-01', createdAt, updatedAt: createdAt, issueCount: 2000 }
  const settings = { teamId: 'team-1', triageEnabled: true, estimateType: 'fibonacci' } as TeamSettings
  const data = makeBootstrap({
    issueCollectionPaged: paged, issues: [], projects: [openProject], states: [started, completed],
    teamMembers: [{ userId: viewer.id, teamId: 'team-1', role: 'member', joinedAt: openProject.updatedAt }],
    teamSettings: triageAndEstimates ? { [settings.teamId]: settings } : {},
    cycleSettings: {}, favorites: [], documents: [], reviews: [], drafts: [], savedViews: [], notifications: [],
    integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  // Both groups stay populated. Only the first 100 started rows and their replacement are needed.
  const reference = { id: project.id, name: project.name, icon: project.icon, color: project.color }
  const rows = Array.from({ length: 101 }, (_, i) => makeIssue({
    id: `issue-${i + 1}`, identifier: `TST-${i + 1}`, number: i + 1, title: `Task ${i + 1}`, estimate: i ? undefined : initialEstimate, project: reference, labels: [], version: 1,
  }))
  const edited = { ...rows[0], state: completed, updatedAt, completedAt: updatedAt, version: 2 }
  if (!paged) {
    data.issues = rows.slice(0, 2)
    openProject.issueCount = 2
  }
  const server = { total: openProject.issueCount, done: paged ? 100 : 0, historyDone: paged ? 100 : 0, unread: 0, extraPoints: (initialEstimate ?? 1) - 1, excluded: 0 }
  const complete = () => {
    rows.shift()
    server.done++
    server.unread++
  }
  const summary = `/api/issue-records/project-summary?projectId=${project.id}`
  const history = `/api/projects/${project.id}/progress-history?from=${openProject.startDate}`
  const groups = '/api/issue-records/groups'
  const records = '/api/issue-records'
  const badge = '/api/notifications?limit=1'
  const triage = groups + '?groupBy=team'
  const points = groups + '?aggregate=estimatePoints'
  let counts: Record<string, number> = {}
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const { pathname: path, searchParams } = new URL(url, location.origin)
    let key = path === groups || path === records ? path : url
    if (path === groups && searchParams.get('groupBy') === 'team') key = triage
    if (path === groups && searchParams.get('aggregate') === 'estimatePoints') key = points
    counts[key] = (counts[key] ?? 0) + 1
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (path === '/api/issue-records/bootstrap') return Response.json(data)
    if (path === '/api/issue-records/visibility') return Response.json({ ids: data.issues.map(issue => issue.id) })
    if (path === records + '/' + edited.id && init.method === 'PATCH') {
      expect(JSON.parse(String(init.body))).toMatchObject({ stateId: completed.id })
      complete()
      return Response.json(edited)
    }
    if (path === records + '/' + edited.id) return Response.json(rows[0])
    const { total, done, historyDone } = server
    if (key === summary) {
      const totals = { total, started: total - done - idle, completed: done }
      return Response.json({ ...totals, labels: {}, assignees: { [viewer.id]: totals }, milestones: { '': totals } })
    }
    if (key === history) {
      const series = (value: number) => [{ date: '2026-08-03', value }]
      return Response.json({ issueCountHistory: series(total), scopeHistory: series(total + server.extraPoints - server.excluded), completedScopeHistory: series(historyDone),
        inProgressScopeHistory: series(total - historyDone), progressHistory: series(historyDone / total) })
    }
    if (key === triage) return Response.json({ groups: [] })
    if (path === groups) {
      const group = (value: string, count: number) => ({ value, count, ...(key === points && { estimatePoints: count + (value === started.id ? server.extraPoints : 0) }) })
      return Response.json({ groups: [group(started.id, total - done), group(completed.id, done)] })
    }
    if (path === records) return Response.json({ items: rows.slice(0, 100), hasMore: true, nextCursor: 'next' })
    if (key === badge) return Response.json({ unreadCount: server.unread })
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[projectPath(data.workspace.urlKey, project, tab)]}><I18nProvider><App /></I18nProvider></MemoryRouter>)
  })
  await advance(3000)
  expect(counts[history]).toBe(1)
  expect(screen.getByText(tab === 'issues' ? 'Task 1' : 'Write first project update')).toBeVisible()
  counts = {}

  const deliver = async (event: RealtimeEvent, wait = 80) => {
    const acknowledge = vi.fn<realtime.RealtimeAcknowledge>()
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, acknowledge))
    await advance(wait)
    expect(acknowledge).toHaveBeenCalledOnce()
  }
  const issueEvent = { id: '41', type: 'issue.updated', actorId: teammate.id, aggregateId: edited.id, createdAt: updatedAt, payload: { entity: edited } }
  const worker = () => deliver({ id: '42', type: 'project.updated', aggregateId: project.id, createdAt: new Date().toISOString(),
    payload: { progressHistory: true, entity: { ...openProject, issueCount: 0 } } })
  return { data, rows, server, complete, counts, history, summary, groups, records, badge, triage, points, deliver, issueEvent, worker, stream }
}

it('keeps the project removal deadline while hidden', async () => {
  const { server, counts, summary, deliver, issueEvent } = await openPage('overview')
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await deliver(issueEvent)
  expect(counts[summary]).toBeUndefined()
  server.total--
  await deliver({ ...issueEvent, id: '42', type: 'issue.deleted', payload: { deleted: true } })
  expect(stats()).toHaveTextContent('Scope1999')
  expect(counts[summary]).toBe(1)
})

it('reports only the final project failure when another edit is waiting', async () => {
  const { deliver, issueEvent, summary } = await openPage('overview')
  const error = vi.spyOn(toast, 'error').mockReturnValue('error')
  const original = fetch
  let finish!: (response: Response) => void
  const read = vi.fn<() => Promise<Response>>()
    .mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce(Response.json({ error: 'Latest' }, { status: 503 }))
  vi.stubGlobal('fetch', (url: string, init: RequestInit) => url === summary ? read() : original(url, init))
  await deliver(issueEvent)
  await deliver({ ...issueEvent, id: '42', payload: { entity: { ...issueEvent.payload.entity, version: 3 } } })
  await act(async () => finish(Response.json({ error: 'Earlier' }, { status: 403 })))
  await advance(2500)
  expect(read).toHaveBeenCalledTimes(2)
  expect(error.mock.calls).toEqual([['Could not load project issue totals', { description: 'Latest' }]])
})

it('combines live project totals, catches up on return and counts own edits immediately', async () => {
  const { server, counts, summary, deliver, issueEvent } = await openPage('overview')
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  const change = (version: number, actorId = teammate.id) => {
    server.done++
    return deliver({ ...issueEvent, id: String(50 + version), actorId, payload: { entity: { ...issueEvent.payload.entity, version } } })
  }
  for (let i = 2; i < 22; i++) {
    await change(i)
    await advance(420)
    if (i === 8) expect(counts[summary]).toBeGreaterThan(1)
  }
  await advance(2500)
  expect(counts[summary]).toBeLessThanOrEqual(6)
  expect(stats()).toHaveTextContent('Completed120')
  const before = counts[summary]
  visibility.mockReturnValue('hidden')
  await change(22)
  await advance(3500)
  await change(23)
  expect(counts[summary]).toBe(before)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(100)
  expect(stats()).toHaveTextContent('Completed122')
  expect(counts[summary]).toBe(before + 1)
  await change(24)
  await change(25, viewer.id)
  expect(stats()).toHaveTextContent('Completed124')
  await advance(3000)
  expect(counts[summary]).toBe(before + 2)
})

it('refreshes inline history when paged status totals change without a worker announcement', async () => {
  const { server, complete, counts, history, deliver, issueEvent } = await openPage('overview')
  complete()
  server.historyDone = server.done
  await deliver(issueEvent)
  await advance(4000)
  expect(stats()).toHaveTextContent('Scope2000Started1899Completed101')
  expect(chart()).toHaveTextContent('101')
  expect(counts[history]).toBe(1)
})

it('refreshes inline chart scope on cancellation and restoration with unchanged totals', async () => {
  const { rows, server, counts, history, deliver, issueEvent } = await openPage('overview', false, true, 1)
  const scope = () => screen.getByTestId('scope')
  expect(scope()).toHaveTextContent('2000')
  for (const type of ['canceled', 'unstarted'] as const) {
    server.excluded = type === 'canceled' ? 1 : 0
    const state = { ...started, type, id: type, name: type }
    const entity = { ...rows[0], version: rows[0].version + 1, state }
    rows[0] = entity
    await deliver({ ...issueEvent, id: type, payload: { entity } })
    await advance(4000)
    expect(stats()).toHaveTextContent('Scope2000Started1899Completed100')
    expect(scope()).toHaveTextContent(String(2000 - server.excluded))
    expect(counts[history]).toBe(type === 'canceled' ? 1 : 2)
  }
})

it('refreshes the badge when the viewer edits the same issue before a notifying edit drains', async () => {
  const { complete, counts, badge, stream, issueEvent } = await openPage('overview')
  complete()
  const own = { ...issueEvent, actorId: viewer.id, id: '42', payload: { entity: { ...issueEvent.payload.entity, version: 3, title: 'Updated' } } }
  for (const event of [issueEvent, own]) {
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  }
  await advance(80)
  await advance(2000)
  expect(counts[badge]).toBe(1)
  expect(inbox()).toHaveTextContent('1')
})

it.each([
  { tab: 'issues', delay: 1000, triageAndEstimates: false },
  { tab: 'overview', delay: 1000, triageAndEstimates: false },
  { tab: 'issues', delay: 3000, triageAndEstimates: true },
  { tab: 'overview', delay: 3000, triageAndEstimates: true },
] as const)('counts reads on project $tab after another viewer completes one of 2,000 issues (progress after $delay ms)', async ({ tab, delay, triageAndEstimates }) => {
  const { server, complete, counts, history, summary, groups, records, badge, triage, points, deliver, issueEvent, worker } = await openPage(tab, triageAndEstimates)
  complete()
  await deliver(issueEvent)
  await advance(delay - 80)
  const editReads = {
    [summary]: 1,
    ...(tab === 'issues' && { [groups]: 1, [records]: 1 }),
    ...(triageAndEstimates && { [triage]: 1 }),
    ...(triageAndEstimates && tab === 'issues' && { [points]: 1 }),
  }
  const beforeWorker = { ...counts }
  if (tab === 'issues') expect(screen.getByText('Task 2')).toBeVisible()

  // The worker only changes history, leaving the project's edit timestamp intact.
  expect(chart()).toHaveTextContent('100')
  server.historyDone = server.done
  await worker()
  await advance(3000)
  expect(stats()).toHaveTextContent('Scope2000Started1899Completed101')
  expect(chart()).toHaveTextContent('101')
  expect(inbox()).toHaveTextContent('1')
  expect(counts).toEqual({ ...editReads, [history]: 1, [badge]: 1 })
  expect(beforeWorker).toEqual({ ...editReads, ...(delay > 2000 && { [badge]: 1 }) })
})

it.each(['move in', 'move out', 'delete'])('refreshes the visible row and totals after a remote %s', async kind => {
  const { server, rows, deliver, issueEvent } = await openPage('issues')
  const incoming = kind === 'move in'
  const changed = incoming ? { ...rows[0], id: 'incoming', identifier: 'TST-2001', title: 'Added' } : { ...rows[0], project: undefined }
  if (incoming) rows.unshift(changed)
  else rows.shift()
  server.total += incoming ? 1 : -1
  await deliver(kind === 'delete' ? { ...issueEvent, type: 'issue.deleted', payload: { deleted: true } }
    : { ...issueEvent, aggregateId: changed.id, payload: { entity: { ...changed, version: 2, updatedAt: issueEvent.createdAt } } })
  await advance(500)
  expect(stats()).toHaveTextContent(incoming ? 'Scope2001Started1901Completed100' : 'Scope1999Started1899Completed100')
  expect(screen.getByText(incoming ? 'Added' : 'Task 2')).toBeVisible()
})

it.each(['title', 'priority', 'estimate'] as const)('shows a remote %s edit with correct totals', async field => {
  const { server, rows, deliver, issueEvent, counts, points, records, groups, history } = await openPage('issues', true)
  const changes = { title: { title: 'Renamed' }, priority: { priority: 1, priorityLabel: 'Urgent' }, estimate: { estimate: 5 } }
  rows[0] = { ...rows[0], ...changes[field], version: 2, updatedAt: issueEvent.createdAt }
  if (field === 'estimate') {
    expect(screen.getByLabelText('1900 estimate points')).toBeVisible()
    server.extraPoints = 4
  }
  await deliver({ ...issueEvent, payload: { entity: rows[0] } })
  await advance(500)
  expect(stats()).toHaveTextContent('Scope2000Started1900Completed100')
  if (field === 'estimate') {
    expect(counts[points]).toBe(1)
    expect(counts[groups]).toBeUndefined()
    expect(counts[records]).toBeUndefined()
  }
  if (field === 'title') expect(screen.getByText('Renamed')).toBeVisible()
  if (field === 'priority') expect(screen.getByRole('combobox', { name: 'Urgent Priority' })).toBeVisible()
  expect(screen.getByLabelText(field === 'estimate' ? '1904 estimate points' : '1900 estimate points')).toBeVisible()
  expect(counts[history]).toBeUndefined()
  await advance(4000)
  expect(counts[history]).toBe(field === 'estimate' ? 1 : undefined)
  expect(screen.getByTestId('scope')).toHaveTextContent(field === 'estimate' ? '2004' : '2000')
})

it('updates totals after the viewer saves a status without waiting for an echo', async () => {
  const { server, worker } = await openPage('issues')
  fireEvent.click(screen.getByLabelText('Change status. Current status is In progress'))
  fireEvent.click(screen.getByRole('option', { name: /Done/ }))
  await advance(500)
  expect(server.done).toBe(101)
  expect(screen.getByText('Task 2')).toBeVisible()
  expect(stats()).toHaveTextContent('Scope2000Started1899Completed101')
  server.historyDone = server.done
  await worker()
  expect(chart()).toHaveTextContent('101')
})

it.each(['resync', 'reopen'])('reads the latest chart on %s after a missed progress event', async recovery => {
  const { server, deliver, complete, issueEvent } = await openPage('overview')
  complete()
  await deliver(issueEvent)
  server.historyDone = server.done
  expect(chart()).toHaveTextContent('100')
  if (recovery === 'resync') await deliver({ id: '43', type: 'resync', createdAt: issueEvent.createdAt })
  else {
    fireEvent.click(screen.getByLabelText('Collapse progress section'))
    fireEvent.click(screen.getByLabelText('Expand progress section'))
    await advance(500)
  }
  expect(chart()).toHaveTextContent('101')
})

it('updates the badge for a notifying issue edit after the worker has already run', async () => {
  const { server, deliver, complete, issueEvent, worker, badge, counts } = await openPage('overview')
  server.historyDone = 101
  await worker()
  await advance(2500)
  expect(counts[badge]).toBeUndefined()
  complete()
  await deliver({ ...issueEvent, id: '43' })
  await advance(2500)
  expect(counts[badge]).toBe(1)
  expect(inbox()).toHaveTextContent('1')
  expect(chart()).toHaveTextContent('101')
})

it('rechecks visible totals and history on gaining and losing private team access', async () => {
  const { data, server, deliver } = await openPage('overview')
  const team = { ...data.teams[0], id: 'team-2', key: 'PRV', name: 'Restricted', private: true }
  const membership = { ...data.teamMembers[0], teamId: team.id }
  for (const gain of [true, false]) {
    data.teams = gain ? [data.teams[0], team] : [data.teams[0]]
    data.teamMembers = gain ? [data.teamMembers[0], membership] : [data.teamMembers[0]]
    server.total = gain ? 2001 : 2000
    server.done = gain ? 101 : 100
    server.historyDone = server.done
    await deliver({ id: gain ? '41' : '42', type: 'team_member.updated', aggregateId: team.id, createdAt: new Date().toISOString() }, 1100)
    expect(stats()).toHaveTextContent(gain ? 'Scope2001Started1900Completed101' : 'Scope2000Started1900Completed100')
    expect(chart()).toHaveTextContent(gain ? '101' : '100')
  }
})

it('derives counts from all local issues in a small workspace', async () => {
  const { deliver, issueEvent, counts, summary } = await openPage('overview', false, false)
  expect(stats()).toHaveTextContent('Scope2Started2Completed0')
  await deliver(issueEvent)
  expect(stats()).toHaveTextContent('Scope2Started1Completed1')
  await deliver({ ...issueEvent, id: '42', type: 'issue.deleted', payload: { deleted: true } })
  expect(stats()).toHaveTextContent('Scope1Started1Completed0')
  expect(counts[summary]).toBeUndefined()
})

it.each([
  { tab: 'overview', state: started }, { tab: 'overview', state: completed }, { tab: 'issues', state: started },
] as const)('refreshes $tab chart scope after clearing an estimate outside bootstrap in $state.name', async ({ state, tab }) => {
  const { rows, server, counts, history, deliver, issueEvent } = await openPage(tab, true, true, 0, 5)
  expect(screen.getByTestId('scope')).toHaveTextContent('2004')
  server.extraPoints = 0
  const entity = { ...rows[0], state, estimate: undefined, version: 2, updatedAt: issueEvent.createdAt }
  await deliver({ ...issueEvent, payload: { entity } })
  await advance(4000)
  expect(counts[history]).toBe(1)
  expect(screen.getByTestId('scope')).toHaveTextContent('2000')
})

it('rereads inline progress when an issue edit joins a pending resync', async () => {
  const { server, history, counts, stream, issueEvent } = await openPage('overview')
  const send = (event: RealtimeEvent) => act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  send({ type: 'resync', id: '40', createdAt: issueEvent.createdAt })
  await advance(20)
  expect(counts[history]).toBe(1)
  server.extraPoints = 4
  send({ ...issueEvent, payload: { entity: { ...issueEvent.payload.entity, state: started, estimate: 5 } } })
  await advance(100)
  expect(counts[history]).toBe(2)
  expect(screen.getByTestId('scope')).toHaveTextContent('2004')
})

it('refreshes queued totals on a short tab return and cancels the trailing read', async () => {
  const { counts, summary, deliver, issueEvent } = await openPage('overview')
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  await deliver(issueEvent)
  await deliver({ ...issueEvent, id: '42', payload: { entity: { ...issueEvent.payload.entity, version: 3 } } })
  expect(counts[summary]).toBe(1)
  visibility.mockReturnValue('hidden')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(200)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(50)
  expect(counts[summary]).toBe(2)
  await advance(3000)
  expect(counts[summary]).toBe(2)
})
