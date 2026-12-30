import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { useState } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { CycleDetailPage } from '@/components/cycles/cycle-detail-page'
import { PagedIssueList } from '@/components/issue-explorer/paged-issue-list'
import { clearPagedIssueListCache } from '@/components/issue-explorer/paged-issue-list-cache'
import { myIssuesMembership } from '@/components/my-issues/use-my-issues-controller'
import { ReleasesPage } from '@/components/releases/releases-page'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { mergeWorkspaceDirectory } from '@/lib/issue-detail-cache'
import { classifyRealtimeEvent } from '@/lib/realtime-dispatch'
import { applyEntityPlan } from '@/lib/realtime-entity-sync'
import { FakeEventSource } from '@/test/fake-event-source'
import { backlog, makeBootstrap, makeIssue, project, started, viewer } from '@/test/fixtures'
import type { Cycle, Release, ReleasePipeline } from '@/types/flow'
import { useWorkspaceRealtime } from './use-workspace-realtime'

vi.mock('@/lib/realtime-storage', () => ({ storageChannel: () => undefined, holdRealtimeLease: () => vi.fn() }))
vi.mock('@/lib/local-store-outbox', () => ({ connectLocalOutbox: () => ({ owner: vi.fn(), close: vi.fn() }) }))
vi.mock('@/components/cycles/use-cycle-graph', () => ({ useCycleGraph: () => ({}) }))

const dates = { createdAt: '2026-10-01', updatedAt: '2026-10-01' }
const cycle: Cycle = {
  ...dates, id: 'c1', teamId: 'team-1', name: 'Cycle 1', number: 1, status: 'completed', startsAt: '2026-10-01', endsAt: '2026-10-14',
  description: '', capacity: 80, favorite: false, resources: [],
}
const pipeline: ReleasePipeline = {
  ...dates, id: 'p1', slugId: 'harbor', name: 'Harbor', type: 'scheduled', stages: ['Testing'], stageStatuses: { Testing: 'inProgress' },
  teamIds: [cycle.teamId], production: true, position: 0, pathFilters: [], autoGenerateReleaseNotes: false,
}
const rows = Array.from({ length: 80 }, (_, i) => makeIssue({
  id: 'i' + i, title: 'Signal ' + i, number: i + 1, identifier: 'TST-' + (i + 1), sortOrder: i, state: i % 2 ? started : backlog, project, cycleId: cycle.id,
}))
const release: Release = {
  ...dates, id: 'r1', slugId: 'signals', name: 'Signals', pipelineId: pipeline.id, stage: 'Testing', status: 'inProgress',
  issueIds: rows.map(row => row.id), resources: [], projectIds: [project.id], subscriberIds: [], creator: viewer, position: 0, version: '', description: '',
}
const local = makeBootstrap({ favorites: [], issues: rows, teamMembers: [], teamSettings: {}, cycleSettings: {}, cycles: [cycle], releasePipelines: [pipeline], releases: [release], issueCollectionPaged: false })
const paged = mergeWorkspaceDirectory(local, { ...local, issues: [], issueCollectionPaged: true })
const queries = {
  Team: { teamId: cycle.teamId, includeSubTeams: true },
  'My issues': { filter: myIssuesMembership('assigned', paged) },
  Project: { projectId: project.id },
  'Saved view': { filter: { field: 'priority', values: ['2'] } },
}
type List = 'Release' | 'Cycle' | keyof typeof queries

function Page({ list, retained }: { list: List; retained: boolean }) {
  const [directory, setDirectory] = useState(paged)
  const data = retained ? local : directory
  useWorkspaceRealtime({
    workspaceKey: data.workspace.urlKey, viewerId: viewer.id, route: '/workspace/' + list,
    snapshot: data, localWorkspaceId: data.workspace.id, baselineCursor: retained ? '40' : undefined,
    onRemoteSync: async event => {
      const action = classifyRealtimeEvent(event, true)
      if (action.kind === 'entity') setDirectory(current => applyEntityPlan(current, action.plan, event))
    },
  })
  const actions = { onOpenSidebar: vi.fn(), onReload: vi.fn(), onNavigate: vi.fn() }
  return <>
    <output>{data.projects[0].name}</output>
    {list === 'Release' ? <ReleasesPage {...actions} data={data} pipelineSlug={pipeline.slugId} releaseSlug={release.slugId}/>
      : retained ? null
      : list === 'Cycle' ? <CycleDetailPage {...actions} data={data} cycle={cycle} team={data.teams[0]} onBack={vi.fn()}
          onUpdateCycle={vi.fn()} onStartCycle={vi.fn()} onUpdateIssue={vi.fn()} onCreateIssue={vi.fn()}/>
      : <PagedIssueList data={data} query={{ ...queries[list], groupBy: 'none' }} onOpenIssueRecord={vi.fn()}/>}
  </>
}

afterEach(() => {
  cleanup()
  clearPagedIssueListCache()
  FakeEventSource.all = []
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

it.each(['Release', 'Team', 'My issues', 'Project', 'Saved view', 'Cycle'] as const)('keeps the scrolled %s list when leaving the retained stream', async list => {
  vi.stubGlobal('EventSource', FakeEventSource)
  vi.stubGlobal('BroadcastChannel', undefined)
  Object.defineProperty(navigator, 'sendBeacon', { value: vi.fn(), configurable: true })
  vi.stubGlobal('fetch', async () => Response.json({ items: [], unreadCount: 0 }))
  vi.spyOn(api, 'recordRecentResource').mockResolvedValue(undefined)
  vi.spyOn(api, 'updatePresence').mockResolvedValue([])
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: rows.length }] })
  const read = vi.spyOn(api, 'listIssueRecords').mockResolvedValueOnce({ items: rows, total: rows.length, hasMore: false })
    .mockImplementation(() => new Promise(() => {}))
  const view = (retained: boolean) => <MemoryRouter><I18nProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 600, itemHeight: 44 }}>
      <Page list={list} retained={retained}/>
    </VirtuosoMockContext.Provider>
  </I18nProvider></MemoryRouter>
  const { container, rerender } = render(view(true))
  act(() => FakeEventSource.all[0].onopen?.())
  const scroll = async () => {
    await waitFor(() => expect(container.querySelectorAll('[data-issue-row-id]').length).toBeGreaterThan(8))
    const node = container.querySelector<HTMLElement>('[data-virtuoso-scroller]')!
    fireEvent.scroll(node, { target: { scrollTop: 300 } })
    return node
  }
  const before = list === 'Release' ? await scroll() : undefined
  rerender(view(false))
  const scroller = before ?? await scroll()
  const stream = FakeEventSource.all[1]
  const check = () => {
    expect(scroller.isConnected).toBe(true)
    expect(scroller.scrollTop).toBe(300)
    expect(scroller.querySelectorAll('[data-issue-row-id]').length).toBeGreaterThan(0)
  }
  check()
  act(() => stream.onopen?.())
  check()
  act(() => stream.emit('connected_1', { type: 'connected', payload: { cursor: 41 } }))
  act(() => stream.emit('edit', { type: 'project.updated', seq: 41, aggregateId: project.id, payload: { entity: { ...project, name: 'Inspection 1' } } }))
  await screen.findByText('Inspection 1', { selector: 'output' })
  check()
  expect(stream.url).toContain('since=40')
  expect(read).toHaveBeenCalledOnce()
  if (list === 'Release') {
    const [gone, kept] = Array.from(scroller.querySelectorAll<HTMLElement>('[data-issue-row-id]'), row => row.dataset.issueRowId!)
    const items = rows.filter(row => row.id !== gone).map(row => row.id === kept ? { ...row, title: 'Confirmed signal' } : row)
    let finish!: () => void
    read.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ items, total: items.length, hasMore: false }) }))
    act(() => stream.emit('remove', { type: 'issue.deleted', seq: 42, aggregateId: gone }))
    await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
    expect(scroller.querySelector(`[data-issue-row-id="${gone}"]`)).toBeNull()
    expect(scroller.querySelector(`[data-issue-row-id="${kept}"]`)).toBeInTheDocument()
    check()
    await act(async () => finish())
    expect(await screen.findByText('Confirmed signal')).toBeVisible()
    expect(scroller.querySelector(`[data-issue-row-id="${gone}"]`)).toBeNull()
    check()
  }
  act(() => stream.emit('reset', { type: 'workspace.resync_required' }))
  expect(scroller.isConnected).toBe(false)
})
