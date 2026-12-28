import { readFileSync } from 'node:fs'
import { act, render, screen, waitFor } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { ComponentProps } from 'react'
import { I18nProvider } from '@/i18n/i18n'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { makeBootstrap, project } from '@/test/fixtures'
import { SyncClient } from '@/lib/sync-client'
import { beginProjectEdit, beginProjectRead, confirmProjectReads } from '@/lib/project-journal'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { ApiError, cancelPendingReads, request } from '@/lib/api-client'
import { classifyRealtimeEvent } from '@/lib/realtime-dispatch'
import { mergeWorkspaceDirectory } from '@/lib/issue-detail-cache'
import { projectWindowsFellBack } from '@/lib/project-window-fallback'
import type { ProjectQueryPage } from '@/lib/api'
import type { BootstrapData, Project, SavedView, SyncManifest } from '@/types/flow'
import type { ProjectsDataViewProps } from './projects-data-view'
import type { ProjectsPageSurface } from './projects-page-surface'
import { DEFAULT_PROJECTS_DISPLAY } from './projects-display-model'

const captured = vi.hoisted(() => ({ data: undefined as ProjectsDataViewProps | undefined, surface: undefined as ComponentProps<typeof ProjectsPageSurface> | undefined }))
const api = vi.hoisted(() => ({ listProjectRecords: vi.fn(), fetchSyncManifest: vi.fn(), fetchSyncBatch: vi.fn(), readQueryWindow: vi.fn() }))
vi.mock('@/lib/api', async original => ({ ...await original<typeof import('@/lib/api')>(), ...api }))
vi.mock('@/lib/query-window-api', async original => ({ ...await original<typeof import('@/lib/query-window-api')>(), readQueryWindow: api.readQueryWindow }))
vi.mock('./projects-data-view', () => ({ ProjectsDataView: (props: ProjectsDataViewProps) => { captured.data = props; return null } }))
vi.mock('./projects-page-surface', () => ({ ProjectsPageSurface: (props: ComponentProps<typeof ProjectsPageSurface>) => { captured.surface = props; return <>{props.children}</> } }))
vi.mock('./new-project-dialog', () => ({ NewProjectDialog: () => null }))
vi.mock('./project-updates-preview', () => ({ ProjectUpdatesPreview: () => null }))

import { ProjectsPage } from './projects-page'

function scope() {
  const core = makeBootstrap({ projects: [], favorites: [], subscriptions: [], savedViews: [] })
  const manifest: SyncManifest = { schema: 2, workspaceId: core.workspace.id, viewerId: core.viewer.id, authzEpoch: 'epoch-1', head: '0', capabilities: ['sync-v2', 'query-windows-v1'], core, collections: { project: { revision: '1', complete: false } } }
  const client = new SyncClient(manifest, core.workspace.urlKey)
  client.surface = 'projects-page'
  api.fetchSyncManifest.mockResolvedValue(manifest)
  return { data: client.adapt(), client }
}

function page(data: BootstrapData, projects = data.projects, options: Partial<Pick<ComponentProps<typeof ProjectsPage>, 'savedView' | 'scopeTeamId' | 'teamParents' | 'projectUpdates' | 'teams'>> = {}) {
  return <I18nProvider><WorkspaceStoreProvider data={data} session={null} account={null}><ProjectsPage projects={projects} projectStatuses={data.projectStatuses} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} customerData={data} {...options}/></WorkspaceStoreProvider></I18nProvider>
}

const ids = () => captured.data!.groups.flatMap(group => group.projects.map(project => project.id))
beforeEach(() => {
  localStorage.clear()
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  api.listProjectRecords.mockReset().mockImplementation(async (query: { cursor?: string; limit?: number }) => {
    const start = Number(query.cursor ?? 0)
    return { items: Array.from({ length: query.limit ?? 100 }, (_, index) => ({ ...project, id: `p-${start + index}`, name: `Project ${start + index}`, position: start + index })), total: 23210, hasMore: true, nextCursor: String(start + 100) }
  })
  api.fetchSyncBatch.mockImplementation(async (_workspace: string, keys: Array<{ kind: string; id: string }>) => ({ authzEpoch: 'epoch-1', items: keys.map(key => ({ key, version: '1', completeness: 'summary', value: { ...project, id: key.id, name: `Project ${key.id.slice(2)}`, position: Number(key.id.slice(2)) } })) }))
  api.readQueryWindow.mockImplementation(async (_workspace, _kind, query, cursor) => {
    const page = await api.listProjectRecords({ cursor, limit: 100, includeTotal: true, filter: query.filters })
    return { ...page, schema: 1, revision: '99', versions: Object.fromEntries(page.items.map((item: { id: string }) => [item.id, '1'])), authzEpoch: 'epoch-1', offset: Number(cursor ?? 0), counts: { health: { 'on-track': 23210 } }, insights: { health: [{ value: 'on-track', label: 'On track', count: 23210 }] } }
  })
})
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); vi.unstubAllEnvs(); vi.unstubAllGlobals(); vi.clearAllMocks() })

const orderCases: {
  projects: (Partial<Project> & { id: string })[]
  latestUpdates: Record<string, string>
  cases: { ordering: string; asc: string[]; desc: string[] }[]
} = JSON.parse(readFileSync('../api/cmd/server/testdata/project-order.json', 'utf8'))

describe.each(['en-US', 'zh-CN'])('Project ordering in %s', locale => {
  const projects = orderCases.projects.map(row => ({ ...project, updatedAt: '2027-01-01T00:00:00Z', ...row }))
  beforeEach(() => {
    localStorage.setItem('flow:locale', locale)
    document.documentElement.dataset.locale = locale
  })
  afterEach(() => { delete document.documentElement.dataset.locale })

  for (const { ordering, ...expected } of orderCases.cases) {
    for (const orderingDirection of ['asc', 'desc'] as const) {
      const display = { ...DEFAULT_PROJECTS_DISPLAY, ordering, orderingDirection }
      const savedView: SavedView = {
        id: 'date-order', name: ordering, description: '', scope: 'personal', view: 'all', resource: 'projects',
        filters: [], display, createdAt: '2026-02-01T00:00:00Z', updatedAt: '2026-02-01T00:00:00Z',
      }
      const want = expected[orderingDirection]
      it(`keeps the saved ${ordering} order ${orderingDirection}`, () => {
        const data = makeBootstrap({ projects })
        const projectUpdates = Object.fromEntries(Object.entries(orderCases.latestUpdates).map(([id, createdAt]) => [id, [
          { id, projectId: id, createdAt, health: project.health, user: data.viewer, body: '', reactions: {}, comments: [], attachments: [] },
        ]]))
        const mounted = render(page(data, projects, { projectUpdates, savedView }))
        expect(captured.surface!.displaySettings).toMatchObject({ ordering, orderingDirection })
        expect(ids()).toEqual(want)
        const column = ordering === 'Health updated' ? 'healthUpdated' : ordering === 'Start date' ? 'startDate' : 'targetDate'
        expect(captured.data!.sort).toEqual({ column, direction: orderingDirection })
        mounted.unmount()
        if (ordering !== 'Health updated') {
          const grouped = { ...savedView, display: { ...display, grouping: ordering, groupOrder: orderingDirection } }
          render(page(data, projects, { projectUpdates, savedView: grouped }))
          expect(ids()).toEqual(want)
        }
      })

      it(`pages through ${ordering} ${orderingDirection} with the saved key`, async () => {
        const { data } = scope()
        api.listProjectRecords.mockImplementation(({ cursor }) => {
          const offset = Number(cursor ?? 0)
          const items = want.slice(offset, offset + 4).map(id => projects.find(row => row.id === id)!)
          const hasMore = offset + items.length < want.length
          return { items, total: want.length, hasMore, nextCursor: hasMore ? String(offset + items.length) : undefined,
            groups: [{ id: 'all-projects', total: want.length }], latestUpdates: orderCases.latestUpdates }
        })
        render(page(data, [], { savedView }))
        for (const offset of [0, 4, 8]) {
          if (offset) await act(async () => { screen.getByRole('button', { name: /^(Next page|下一页)$/ }).click() })
          await waitFor(() => expect(ids()).toEqual(want.slice(offset, offset + 4)))
          expect(api.readQueryWindow.mock.calls.at(-1)![2].display).toMatchObject({ ordering, orderingDirection })
          if (ordering === 'Health updated') {
            for (const row of captured.data!.groups[0].projects) expect(row.healthUpdatedAt).toBe(orderCases.latestUpdates[row.id])
          }
        }
        expect(screen.getByRole('button', { name: /^(Next page|下一页)$/ })).toBeDisabled()
      })
    }
  }
})

describe('ProjectsPage integration', () => {
  it.each(['Target date', 'Start date', 'Health updated'])('orders a shared project within each team by %s', async ordering => {
    const { data } = scope()
    const alpha = { ...data.teams[0], id: 'alpha', name: 'Alpha' }
    const beta = { ...alpha, id: 'beta', name: 'Beta' }
    const shared = { ...project, id: 'shared', teamIds: ['alpha', 'beta'], startDate: '2026-06-01', targetDate: '2026-06-30' }
    const early = { ...project, id: 'early', teamIds: ['beta'], startDate: '2026-01-01', targetDate: '2026-01-31' }
    const savedView: SavedView = {
      id: 'teams', name: 'Teams', description: '', scope: 'personal', view: 'all', filters: [],
      display: { ...DEFAULT_PROJECTS_DISPLAY, grouping: 'Team', ordering },
      createdAt: '', updatedAt: '',
    }
    api.listProjectRecords.mockResolvedValue({
      items: [shared, early], total: 2, hasMore: false,
      groups: [{ id: 'team-alpha', name: 'Alpha', total: 1 }, { id: 'team-beta', name: 'Beta', total: 1 }],
      latestUpdates: { shared: '2026-06-01T00:00:00Z', early: '2026-01-01T00:00:00Z' },
    })
    render(page(data, [], { savedView, teams: [alpha, beta] }))
    await waitFor(() => expect(captured.data!.groups).toHaveLength(2))
    expect(captured.data!.groups.map(group => group.projects.map(row => row.id))).toEqual([['shared'], ['early', 'shared']])
    expect(captured.data!.groups[1].windowTotal).toBe(2)
    expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
  })

  it.each(['local', 'window'])('ignores a hidden start subgroup in the %s timeline', async mode => {
    const june = { ...project, id: 'june', startDate: '2026-01-01', targetDate: '2026-06-30' }
    const march = { ...project, id: 'march', startDate: '2026-02-01', targetDate: '2026-03-31' }
    const data = mode === 'local' ? makeBootstrap({ projects: [june, march] }) : scope().data
    const savedView: SavedView = {
      id: 'ungrouped', name: 'Ungrouped', description: '', scope: 'personal', view: 'all', filters: [],
      display: { ...DEFAULT_PROJECTS_DISPLAY, layout: 'timeline', grouping: 'No grouping', subGrouping: 'Start date', ordering: 'Target date' },
      createdAt: '', updatedAt: '',
    }
    api.listProjectRecords.mockResolvedValue({ items: [march, june], total: 2, hasMore: false })
    render(page(data, data.projects, { savedView }))
    if (mode === 'window') {
      await waitFor(() => expect(api.readQueryWindow).toHaveBeenCalledTimes(1))
      expect(api.readQueryWindow.mock.calls[0][2].display.subGrouping).toBe('No grouping')
    }
    await waitFor(() => expect(captured.data!.loading).toBe(false))
    expect(captured.data!.groups[0].subgroups).toBeUndefined()
    expect(ids()).toEqual(['march', 'june'])
  })

  it('appends exactly the next directory page when capability negotiation falls back', async () => {
    const data = makeBootstrap({ projects: [] })
    const mounted = render(page(data))
    await waitFor(() => expect(ids()).toEqual(Array.from({ length: 100 }, (_, index) => `p-${index}`)))
    await act(async () => { await captured.data!.onLoadMore!() })
    expect(ids()).toEqual(Array.from({ length: 200 }, (_, index) => `p-${index}`))
    expect(api.listProjectRecords.mock.calls[0][0].includeTotal).toBeUndefined()
    expect(api.fetchSyncManifest).not.toHaveBeenCalled()
    mounted.unmount()
    api.listProjectRecords.mockClear()
    render(page(data, Array.from({ length: 101 }, (_, index) => ({ ...project, id: `seed-${index}` }))))
    expect(ids()).toHaveLength(101)
    expect(api.listProjectRecords).not.toHaveBeenCalled()
  })

  it('lists active projects only: archived projects stay in the archive', async () => {
    const data = makeBootstrap({ projects: [] })
    render(page(data))
    await waitFor(() => expect(ids()).toHaveLength(100))
    expect(api.listProjectRecords.mock.calls.every(([query]) => query.archived === 'false')).toBe(true)
    api.listProjectRecords.mockClear()
    // Local data (seeded projects, or one archived while the page is open) leaves archived projects out too.
    render(page(data, [{ ...project, id: 'active' }, { ...project, id: 'archived', archivedAt: '2026-11-20T00:00:00Z' }]))
    expect(ids()).toEqual(['active'])
  })

  it('uses the compatibility directory counts when a paged refresh fills the project lookup', async () => {
    const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
    const lookup = Array.from({ length: 101 }, (_, index) => ({ ...project, id: `p-${index}`, issueCount: 0 }))
    let resolvePage!: (page: ProjectQueryPage) => void
    api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { resolvePage = resolve }))
    const mounted = render(page(data, lookup))
    await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalledTimes(1))
    expect(ids()).toEqual([])
    expect(captured.data!.loading).toBe(true)

    mounted.rerender(page({ ...data, projects: [...lookup] }))
    await act(async () => resolvePage({ items: [{ ...lookup[0], issueCount: 4 }], hasMore: false, total: 1 }))
    expect(ids()).toEqual(['p-0'])
    expect(captured.data!.groups[0].projects[0].issueCount).toBe(4)
    expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  })

  it('ignores seed-array length and replaces rather than appending the next window', async () => {
    const { data } = scope()
    render(page(data, Array(150).fill(project)))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    expect(ids()).toHaveLength(100)
    expect(api.listProjectRecords.mock.calls.every(([query]) => query.limit === 100)).toBe(true)
    expect(api.listProjectRecords.mock.calls.some(([query]) => query.includeTotal === true && query.limit === 100)).toBe(true)
    // The window pager owns advancement. Infinite-scroll append is disabled.
    expect(captured.data!.hasMore).toBe(false)
    const next = document.querySelector<HTMLButtonElement>('[aria-label="Next page"]')!
    await act(async () => { next.click() })
    await waitFor(() => expect(ids()[0]).toBe('p-100'))
    expect(ids()).toHaveLength(100)
    expect(document.querySelector('.scale-p19-project-pager')?.textContent).toContain('23210')
    act(() => captured.surface!.onFilterOpenChange!(true))
    expect(api.listProjectRecords.mock.calls.some(([query]) => query.limit === 1)).toBe(false)
  })

  it('retries a failed compatibility directory page in the same workspace', async () => {
    const data = makeBootstrap({ projects: [] })
    let resolvePage!: (page: ProjectQueryPage) => void
    const pending = new Promise<ProjectQueryPage>(resolve => { resolvePage = resolve })
    api.listProjectRecords.mockRejectedValueOnce(new ApiError('Directory unavailable', 503)).mockReturnValueOnce(pending)
    render(page(data))
    await waitFor(() => expect(captured.data!.error).toBe('Directory unavailable'))
    expect(captured.data!.loading).toBe(false)

    act(() => captured.data!.onRetry!())
    await waitFor(() => expect(captured.data!.loading).toBe(true))
    expect(captured.data!.error).toBeNull()
    expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
    expect(api.listProjectRecords.mock.calls[1][0]).toMatchObject({ limit: 100 })
    expect(api.listProjectRecords.mock.calls[1][2]).toBe(data.workspace.urlKey)
    await act(async () => resolvePage({ items: [project], hasMore: false, total: 1 }))
    expect(ids()).toEqual([project.id])
  })

  it.each([404, 405, 501])('switches an unsupported Projects query window to compatibility reads in place (%i)', async status => {
    const { data, client } = scope()
    api.readQueryWindow.mockRejectedValueOnce(new ApiError('Window unavailable', status))
    render(page(data))
    // The page reads the paged project directory; the workspace snapshot and its sync client stay.
    await waitFor(() => expect(ids()).toEqual(Array.from({ length: 100 }, (_, index) => `p-${index}`)))
    expect(projectWindowsFellBack(client)).toBe(true)
    expect(client.disposed).toBe(false)
    expect(client.legacyRequired).toBe(false)
    expect(api.readQueryWindow).toHaveBeenCalledTimes(1)
    expect(api.listProjectRecords.mock.calls.at(-1)![0]).toMatchObject({ limit: 100, archived: 'false' })
  })

  it.each([400, 500, 503])('retries a failed Projects query window without reloading the workspace (%i)', async status => {
    const { data, client } = scope()
    api.readQueryWindow.mockRejectedValueOnce(new ApiError('Server error', status))
    render(page(data))
    await waitFor(() => expect(api.readQueryWindow).toHaveBeenCalledTimes(1))
    expect(projectWindowsFellBack(client)).toBe(false)
    expect(client.legacyRequired).toBe(false)
    expect(api.listProjectRecords).not.toHaveBeenCalled()
    await waitFor(() => expect(captured.data!.error).toBe('Server error'))
    act(() => captured.data!.onRetry!())
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    expect(api.readQueryWindow).toHaveBeenCalledTimes(2)
    expect(client.disposed).toBe(false)
    expect(projectWindowsFellBack(client)).toBe(false)
  })

  it('shows the restarted first page before Next when a sync refresh arrives during cursor recovery', async () => {
    const { data, client } = scope()
    const mounted = render(page(data))
    const next = screen.getByRole<HTMLButtonElement>('button', { name: 'Next page' })
    await waitFor(() => expect(next).toBeEnabled())
    let recoverySignal: AbortSignal | undefined
    let resume!: () => void
    const read = api.readQueryWindow.getMockImplementation()!
    api.readQueryWindow.mockRejectedValueOnce(new ApiError('cursor changed', 409))
      .mockImplementationOnce((_workspace, _kind, _query, _cursor, signal: AbortSignal) => {
        recoverySignal = signal
        return new Promise(resolve => { resume = () => resolve(read(_workspace, _kind, _query, _cursor, signal)) })
      })
    act(() => next.click())
    await waitFor(() => expect(recoverySignal).toBeDefined())

    // Scanning past an unrelated transaction leaves recovery alone.
    act(() => client.applyChanges({ authzEpoch: 'epoch-1', head: '1', next: '1', transactions: [], resyncRequired: false, hasMore: false }))
    mounted.rerender(page(client.adapt(data)))
    expect(recoverySignal?.aborted).toBe(false)
    act(() => client.applyChanges({
      authzEpoch: 'epoch-1', head: '2', next: '2', resyncRequired: false, hasMore: false,
      transactions: [{ txId: 'refresh', seq: '2', upserts: [], removals: [], invalidations: ['project'] }],
    }))
    mounted.rerender(page(client.adapt(data)))
    expect(recoverySignal?.aborted).toBe(false)
    api.listProjectRecords.mockResolvedValueOnce({ items: [{ ...project, id: 'moved-to-first' }], total: 101, hasMore: true, nextCursor: '100' })
    await act(async () => resume())
    await waitFor(() => expect(next).toBeEnabled())
    expect(ids()).toEqual(['moved-to-first'])
    expect(api.readQueryWindow.mock.calls.map(call => call[3])).toEqual([undefined, '100', undefined])
    expect(screen.getByRole('button', { name: 'Previous page' })).toBeDisabled()
    await act(async () => next.click())
    await waitFor(() => expect(ids()[0]).toBe('p-100'))
    expect(captured.data!.loadingMore).toBe(false)
    expect(client.disposed).toBe(false)
  })

  it('retains selected IDs for a bulk operation after changing pages', async () => {
    const { data } = scope()
    render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    act(() => captured.data!.onSelectionChange!(['p-0']))
    expect(document.querySelector('[aria-label="1 selected projects"]')).not.toBeNull()
    await act(async () => { document.querySelector<HTMLButtonElement>('[aria-label="Next page"]')!.click() })
    await waitFor(() => expect(ids()[0]).toBe('p-100'))
    expect(captured.data!.selectedIds).toEqual(['p-0'])
    expect(document.querySelector('[aria-label="1 selected projects"]')).not.toBeNull()
  })

  it('shows optimistic edits and current summaries without another directory read', async () => {
    const { data, client } = scope()
    const mounted = render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    const reads = api.listProjectRecords.mock.calls.length
    const current = client.adapt(data)
    mounted.rerender(page({ ...current, projects: current.projects.map(item => item.id === 'p-0' ? { ...item, name: 'Optimistic name' } : item) }))
    expect(captured.data!.groups.flatMap(group => group.projects)[0].name).toBe('Optimistic name')
    act(() => client.install([{ key: { kind: 'project', id: 'p-0' }, version: '2', completeness: 'summary', value: { ...project, id: 'p-0', name: 'Server name' } }]))
    mounted.rerender(page(client.adapt(current)))
    expect(captured.data!.groups.flatMap(group => group.projects)[0].name).toBe('Server name')
    act(() => client.install([{ key: { kind: 'project', id: 'p-0' }, version: '3', completeness: 'deleted' }]))
    mounted.rerender(page(client.adapt(current)))
    expect(ids()).not.toContain('p-0')
    expect(api.listProjectRecords).toHaveBeenCalledTimes(reads)
  })

  it('updates off-page bulk names and hides deleted selections without refetching the page', async () => {
    const { data, client } = scope()
    const mounted = render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    act(() => captured.data!.onSelectionChange!(['p-0']))
    await act(async () => { document.querySelector<HTMLButtonElement>('[aria-label="Next page"]')!.click() })
    await waitFor(() => expect(ids()[0]).toBe('p-100'))
    const reads = api.listProjectRecords.mock.calls.length
    act(() => client.install([{ key: { kind: 'project', id: 'p-0' }, version: '2', completeness: 'summary', value: { ...project, id: 'p-0', name: 'Renamed off page' } }]))
    mounted.rerender(page(client.adapt(data)))
    act(() => document.querySelector<HTMLButtonElement>('[aria-label="Open project command menu"]')!.click())
    expect(screen.getByRole('dialog').textContent).toContain('Renamed off page')
    act(() => client.install([{ key: { kind: 'project', id: 'p-0' }, version: '3', completeness: 'deleted' }]))
    mounted.rerender(page(client.adapt(data)))
    await waitFor(() => expect(document.querySelector('[aria-label="1 selected projects"]')).toBeNull())
    expect(captured.data!.selectedIds).toEqual(['p-0'])
    expect(api.listProjectRecords).toHaveBeenCalledTimes(reads)
  })

  it('hides off-result selections after changing filters, as the legacy page does', async () => {
    const { data } = scope()
    render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    act(() => captured.data!.onSelectionChange!(['p-0']))
    expect(document.querySelector('[aria-label="1 selected projects"]')).not.toBeNull()
    api.listProjectRecords.mockResolvedValue({ items: [], total: 0, hasMore: false })
    act(() => captured.surface!.onAddFilter!('Status', { id: 'Planned', label: 'Planned' }))
    await waitFor(() => expect(captured.data!.loading).toBe(false))
    await waitFor(() => expect(document.querySelector('[aria-label="1 selected projects"]')).toBeNull())
    expect(captured.data!.selectedIds).toEqual(['p-0'])
  })

  it('queries timeline and global ordering without a legacy handoff', async () => {
    const { data, client } = scope()
    render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    act(() => captured.surface!.onChangeDisplay!({ ...DEFAULT_PROJECTS_DISPLAY, layout: 'timeline' }))
    await waitFor(() => expect(api.readQueryWindow.mock.calls.some(([, , query]) => query.display.layout === 'timeline')).toBe(true))
    expect(client.legacyRequired).toBe(false)
    expect(client.disposed).toBe(false)
  })

  it('uses complete server insight counts in the open panel', async () => {
    const { data, client } = scope()
    const mounted = render(page(data))
    await waitFor(() => expect(ids()[0]).toBe('p-0'))
    act(() => captured.surface!.onToggleSidebar!())
    await waitFor(() => expect(captured.surface!.sidebarOpen).toBe(true))
    expect(screen.getByRole('complementary', { name: 'Project insights' })).toHaveTextContent('23210')
    expect(client.legacyRequired).toBe(false)
    mounted.unmount()
  })

  it('sends saved insight predicates to the server query', async () => {
    const { data, client } = scope()
    const savedView = { id: 'insight-view', name: 'At risk', filters: [{ kind: 'health', value: 'at-risk' }] } as unknown as NonNullable<ComponentProps<typeof ProjectsPage>['savedView']>
    render(<I18nProvider><WorkspaceStoreProvider data={data} session={null} account={null}><ProjectsPage projects={[]} projectStatuses={data.projectStatuses} users={data.users} teams={data.teams} workspaceKey={data.workspace.urlKey} savedView={savedView}/></WorkspaceStoreProvider></I18nProvider>)
    await waitFor(() => expect(api.readQueryWindow.mock.calls.some(([, , query]) => query.insight?.value === 'at-risk')).toBe(true))
    expect(client.legacyRequired).toBe(false)
  })
})

function announce(data: BootstrapData, force = false) {
  window.dispatchEvent(new CustomEvent('flow:project-directory', { detail: { workspaceKey: data.workspace.urlKey, force } }))
}

it('reconciles changed team access once across the loaded pages without clearing other rows', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const other = { ...data.teams[0], id: 'other' }
  const shared = { ...project, id: 'shared', teamIds: [other.id, 'team-1'] }
  const kept = { ...project, id: 'kept', teamIds: [other.id] }
  const gained = { ...project, id: 'gained', teamIds: ['new'] }
  const first = {
    items: [project, shared], hasMore: true, nextCursor: 'old', total: 3,
    customers: [{ id: 'former', name: 'Former customer' }],
    customerSummaries: { [project.id]: { customers: [{ id: 'former' }] } },
  }
  api.listProjectRecords.mockResolvedValueOnce(first).mockResolvedValueOnce({ items: [kept], hasMore: false, total: 3 })
  const mounted = render(page({ ...data, teams: [...data.teams, other] }))
  await waitFor(() => expect(ids()).toHaveLength(2))
  await act(async () => { await captured.data!.onLoadMore!() })
  vi.useFakeTimers()
  // A rename, a reorder and a privacy change for a member leave the same teams readable.
  mounted.rerender(page({ ...data, teams: [other, { ...data.teams[0], private: true, name: 'Renamed' }] }))
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)

  let finish!: (page: ProjectQueryPage) => void
  const customers = () => JSON.stringify(captured.surface!.customerFilterOptions)
  expect(customers()).toContain('Former customer')
  api.listProjectRecords.mockResolvedValueOnce({ items: [shared, gained], hasMore: true, total: 3, nextCursor: 'fresh' })
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  const next = { ...data, teams: [other, { ...other, id: 'new' }], projects: [shared, kept, gained] }
  for (let index = 0; index < 20; index++) mounted.rerender(page({ ...next, teams: [...next.teams] }))
  expect(customers()).not.toContain('Former customer')
  expect(ids().sort()).toEqual(['kept', 'shared'])
  await advance(2000)
  expect(api.listProjectRecords.mock.calls.slice(2).map(([query]) => query.cursor)).toEqual([undefined, 'fresh'])
  expect(ids().sort()).toEqual(['kept', 'shared'])
  await act(async () => finish({ items: [kept], hasMore: false, total: 3 }))
  expect(ids().sort()).toEqual(['gained', 'kept', 'shared'])
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
})

it('refreshes on a team gain alone and ignores an older read after a loss', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const kept = { ...project, id: 'kept', teamIds: [] }
  const before = { ...data, teams: [], projects: [kept] }
  const after = { ...data, projects: [kept, project] }
  const initial = { items: [kept], hasMore: false, total: 1 }
  const restored = { items: after.projects, hasMore: false, total: 2 }
  api.listProjectRecords.mockResolvedValueOnce(initial).mockResolvedValueOnce(restored)
  const mounted = render(page(before))
  await waitFor(() => expect(ids()).toEqual(['kept']))
  vi.useFakeTimers()
  mounted.rerender(page(after))
  await advance(2000)
  expect(ids()).toContain(project.id)
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve })).mockResolvedValueOnce(initial)
  act(() => announce(data))
  await advance(2000)
  mounted.rerender(page(before))
  expect(ids()).toEqual(['kept'])
  await act(async () => finish(restored))
  expect(ids()).toEqual(['kept'])
  await advance(2000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
})

it('uses refreshed workspace rows directly when the older list holds all projects', () => {
  const projects = Array.from({ length: 101 }, (_, index) => ({ ...project, id: `kept-${index}`, teamIds: [] }))
  const data = makeBootstrap({ projects: [project, ...projects], issueCollectionPaged: false })
  const mounted = render(page(data))
  expect(ids()).toContain(project.id)
  mounted.rerender(page({ ...data, teams: [], projects }))
  expect(ids()).toHaveLength(101)
  expect(ids()).not.toContain(project.id)
  mounted.rerender(page(data))
  expect(ids()).toContain(project.id)
  expect(api.listProjectRecords).not.toHaveBeenCalled()
})

it('keeps authorized workspace rows when a team event switches the older list to paging', async () => {
  const kept = { ...project, id: 'kept', teamIds: [] }
  const data = makeBootstrap({ projects: [project, kept], issueCollectionPaged: false })
  const mounted = render(page(data))
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  mounted.rerender(page({ ...data, teams: [], projects: [kept], issueCollectionPaged: true }))
  expect(ids()).toEqual(['kept'])
  await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalledTimes(1))
  await act(async () => finish({ items: [kept], total: 1, hasMore: false }))
  expect(ids()).toEqual(['kept'])
})

it('retains the loaded depth when workspace rows become paged after a team change', async () => {
  const kept = Array.from({ length: 101 }, (_, index) => ({ ...project, id: `kept-${index}`, teamIds: [] }))
  const data = makeBootstrap({ projects: [project, ...kept], issueCollectionPaged: false })
  const mounted = render(page(data))
  api.listProjectRecords.mockResolvedValueOnce({ items: kept.slice(0, 100), total: 101, hasMore: true, nextCursor: '100' })
    .mockResolvedValueOnce({ items: kept.slice(100), total: 101, hasMore: false })
  mounted.rerender(page({ ...data, teams: [], projects: kept, issueCollectionPaged: true }))
  await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalledTimes(2))
  expect(ids()).toHaveLength(101)
  expect(ids()).not.toContain(project.id)
})

it('picks up projects that lose their last team even when the readable teams stay the same', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const existing = { ...project, id: 'existing', teamIds: [] }
  const gained = { ...project, id: 'gained', teamIds: [] }
  const initial = { items: [existing, project], total: 2, hasMore: false }
  api.listProjectRecords.mockResolvedValueOnce(initial)
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(2))
  vi.useFakeTimers()
  // The initial lookup holds only favorites. Filling it or purging an
  // unrelated team must not re-read projects already in the directory.
  const unchanged = { ...data, teams: [...data.teams], projects: [...initial.items, { ...gained, archivedAt: '2026-01-01' }] }
  mounted.rerender(page(unchanged))
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  const next = { ...data, teams: [...data.teams], projects: [...initial.items, gained] }
  api.listProjectRecords.mockResolvedValueOnce({ items: next.projects, total: 3, hasMore: false })
  mounted.rerender(page(next))
  mounted.rerender(page({ ...next, teams: [...next.teams], projects: [...next.projects] }))
  expect(ids()).toHaveLength(2)
  await advance(2000)
  expect(ids().sort()).toEqual(['existing', 'gained', project.id])
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
})

it('refreshes a loaded project when its last team disappears from its row', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const linked = { ...project, teamIds: ['archived'] }
  const unassigned = { ...project, teamIds: [] }
  api.listProjectRecords.mockResolvedValueOnce({ items: [linked], total: 1, hasMore: false })
    .mockResolvedValueOnce({ items: [unassigned], total: 1, hasMore: false })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toEqual([project.id]))
  vi.useFakeTimers()
  mounted.rerender(page({ ...data, teams: [...data.teams], projects: [unassigned] }))
  await advance(2000)
  expect(captured.data!.groups[0].projects[0].teamIds).toEqual([])
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
})

it('coalesces successive authorized directory changes from anonymous team events', async () => {
  let data = makeBootstrap({ projects: [project], issueCollectionPaged: true })
  api.listProjectRecords.mockResolvedValueOnce({ items: [project], total: 1, hasMore: false })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toEqual([project.id]))
  vi.useFakeTimers()
  for (const type of ['team.updated', 'team.settings_updated', 'team.archived', 'team.unarchived', 'team.deleted']) {
    expect(classifyRealtimeEvent({ id: type, type, createdAt: '2026-12-23' }, true)).toEqual({ kind: 'metadata', visibility: true })
    const team = { ...data.teams[0], id: type }
    const gained = { ...project, id: type, teamIds: type === 'team.deleted' ? [] : [team.id] }
    const teams = type === 'team.deleted' ? [...data.teams] : [...data.teams, team]
    data = mergeWorkspaceDirectory(data, { ...data, teams, projects: [...data.projects, gained] })
    mounted.rerender(page(data))
    await advance(100)
  }
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  api.listProjectRecords.mockResolvedValueOnce({ items: data.projects, total: data.projects.length, hasMore: false })
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  expect(ids().sort()).toEqual(data.projects.map(item => item.id).sort())
})

it.each(['saved', 'team', 'milestone'])('skips gains outside a %s project list', async kind => {
  const data = makeBootstrap({ projects: [project], issueCollectionPaged: true })
  const field = kind === 'milestone' ? 'milestones' : 'teams'
  const savedView = { id: 'one-team', name: 'One team', filters: [{ id: field, field, operator: 'is', values: [{ id: 'team-1' }] }] } as unknown as NonNullable<ComponentProps<typeof ProjectsPage>['savedView']>
  const options = kind === 'team' ? { scopeTeamId: 'team-1' } : { savedView }
  const items = kind === 'milestone' ? [] : [project]
  api.listProjectRecords.mockResolvedValueOnce({ items, total: items.length, hasMore: false })
  const mounted = render(page(data, data.projects, options))
  await waitFor(() => expect(captured.data!.loading).toBe(false))
  vi.useFakeTimers()
  const other = { ...data.teams[0], id: 'other' }
  const next = { ...data, teams: [...data.teams, other], projects: [project, { ...project, id: 'elsewhere', teamIds: ['other'] }] }
  mounted.rerender(page(next, next.projects, options))
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  const unassigned = [...next.projects, { ...project, id: 'unassigned', teamIds: [] }]
  mounted.rerender(page({ ...next, teams: [...next.teams] }, unassigned, options))
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  expect(ids()).toEqual(items.map(item => item.id))
})

it('keeps an archived team out of subsequent directory pages until access returns', async () => {
  const kept = { ...project, id: 'kept', teamIds: [] }
  const data = makeBootstrap({ viewerRole: 'admin', projects: [kept, project], issueCollectionPaged: true })
  // The directory can return all projects for admins who read every active team.
  api.listProjectRecords.mockResolvedValue({ items: data.projects, total: 2, hasMore: false })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(2))
  vi.useFakeTimers()
  mounted.rerender(page({ ...data, teams: [], projects: [kept] }))
  await advance(2000)
  expect(ids()).toEqual(['kept'])
  mounted.rerender(page(data))
  await advance(2000)
  expect(ids()).toContain(project.id)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
})

it('refreshes loaded directory pages once per burst and follows edits during the read', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  await act(async () => { await captured.data!.onLoadMore!() })
  expect(ids()).toHaveLength(200)
  vi.useFakeTimers()
  try {
    let finish!: (value: ProjectQueryPage) => void
    api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
    for (let i = 0; i < 20; i++) {
      await act(async () => { announce(data); await vi.advanceTimersByTimeAsync(50) })
    }
    expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
    await act(async () => finish({ items: [{ ...project, id: 'new' }], total: 101, hasMore: true, nextCursor: '100' }))
    expect(ids()).toContain('new')
    expect(ids()).toContain('p-199')
    expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
    api.listProjectRecords.mockResolvedValueOnce({ items: [{ ...project, id: 'final' }], total: 1, hasMore: false })
    await act(async () => { await vi.advanceTimersByTimeAsync(1999) })
    expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
    await act(async () => { await vi.advanceTimersByTimeAsync(1) })
    expect(ids()).toEqual(['final'])
    expect(api.listProjectRecords).toHaveBeenCalledTimes(5)

    api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
    await act(async () => { announce(data); await vi.advanceTimersByTimeAsync(2000) })
    expect(api.listProjectRecords).toHaveBeenCalledTimes(6)
    act(() => announce(data))
    mounted.unmount()
    await act(async () => { finish({ items: [], total: 0, hasMore: false }); await vi.advanceTimersByTimeAsync(3000) })
    expect(api.listProjectRecords).toHaveBeenCalledTimes(6)
  } finally { vi.useRealTimers() }
})

it('clears immediately on a scope change and discards an older directory response', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  let finish!: (value: ProjectQueryPage) => void
  api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  let more!: Promise<unknown>
  act(() => { more = Promise.resolve(captured.data!.onLoadMore!()) })
  api.listProjectRecords.mockRejectedValueOnce(new ApiError('Denied', 403))
  act(() => announce(data, true))
  expect(ids()).toEqual([])
  await act(async () => { finish({ items: [project], total: 1, hasMore: false }); await more })
  await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalledTimes(3))
  expect(ids()).toEqual([])
})

it('drops the directory on a refused background refresh', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  api.listProjectRecords.mockRejectedValueOnce(new ApiError('Denied', 401))
  act(() => announce(data))
  await waitFor(() => expect(ids()).toEqual([]))
})

it('refreshes the entire loaded prefix during cooldown and keeps it until the last page arrives', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  await act(async () => { await captured.data!.onLoadMore!(); await captured.data!.onLoadMore!() })
  expect(ids()).toHaveLength(300)
  vi.useFakeTimers()
  await act(async () => announce(data))
  expect(api.listProjectRecords).toHaveBeenCalledTimes(6)
  const before = ids()
  let finish!: (page: ProjectQueryPage) => void
  const read = api.listProjectRecords.getMockImplementation()!
  api.listProjectRecords.mockImplementationOnce(read).mockImplementationOnce(read)
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  await act(async () => announce(data))
  await advance(1999)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(6)
  await advance(1)
  expect(api.listProjectRecords.mock.calls.slice(6).map(([query]) => query.cursor)).toEqual([undefined, '100', '200'])
  expect(ids()).toEqual(before)
  await act(async () => finish({ items: [{ ...project, position: 200 }], total: 201, hasMore: false }))
  expect(ids()).toEqual([...before.slice(0, 200), project.id])
})

const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

it('backs off failed directory refreshes and resumes on reconnect without replacing loaded rows', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  vi.useFakeTimers()
  const read = api.listProjectRecords.getMockImplementation()!
  api.listProjectRecords.mockRejectedValue(new ApiError('Busy', 503))
  await act(async () => announce(data))
  let count = 2
  for (const delay of [2000, 4000, 8000, 16000, 30000, 30000]) {
    expect(captured.data!.error).toBeNull()
    expect(ids()).toHaveLength(100)
    await advance(delay - 1)
    expect(api.listProjectRecords).toHaveBeenCalledTimes(count)
    await advance(1)
    expect(api.listProjectRecords).toHaveBeenCalledTimes(++count)
  }
  await advance(2000)
  api.listProjectRecords.mockImplementation(read).mockResolvedValueOnce({ items: [project], total: 1, hasMore: false })
  await act(async () => { window.dispatchEvent(new Event('online')) })
  expect(ids()).toEqual([project.id])
  await advance(30000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(count + 1)
})

it('clears hidden rows at once and restores all loaded pages once visible', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  await act(async () => { await captured.data!.onLoadMore!() })
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  await act(async () => announce(data))
  expect(ids()).toHaveLength(200)
  act(() => { announce(data, true); announce(data, true) })
  expect(ids()).toEqual([])
  await advance(4000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(ids()).toHaveLength(200)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
  act(() => { announce(data, true); announce(data, true) })
  expect(ids()).toEqual([])
  await advance(1999)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(4)
  await advance(1)
  expect(ids()).toHaveLength(200)
})

it.each([false, true])('restarts a retired directory immediately and preserves load more (%s)', async more => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  let retire!: (page: ProjectQueryPage) => void
  let finish!: (page: ProjectQueryPage) => void
  if (more) api.listProjectRecords.mockResolvedValueOnce({ items: [project], hasMore: true, nextCursor: '100' })
  api.listProjectRecords
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { retire = resolve }))
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  render(page(data))
  if (more) {
    await waitFor(() => expect(ids()).toEqual([project.id]))
    act(() => { void captured.data!.onLoadMore!() })
  }
  await waitFor(() => expect(api.listProjectRecords).toHaveBeenCalledTimes(more ? 2 : 1))
  vi.useFakeTimers()
  await act(async () => {
    clearSessionCaches(data.viewer.id, data.workspace.urlKey)
    retire({ items: [{ ...project, id: 'retired' }], hasMore: true, nextCursor: '999', total: 200,
      customers: [{ id: 'retired', name: 'Retired customer' }] } as ProjectQueryPage)
  })
  expect(api.listProjectRecords).toHaveBeenCalledTimes(more ? 3 : 2)
  expect(ids()).toEqual(more ? [project.id] : [])
  expect(more ? captured.data!.loadingMore : captured.data!.loading).toBe(true)
  await act(async () => finish({ items: [project], hasMore: true, nextCursor: '101', total: 201 }))
  expect(ids()).toContain(project.id)
  expect(ids().includes('p-200')).toBe(more)
  expect(JSON.stringify(captured.surface!.customerFilterOptions)).not.toContain('Retired customer')
  expect(api.listProjectRecords.mock.calls.map(([query]) => query.cursor)).toEqual(more ? [undefined, '100', undefined, '101'] : [undefined, undefined])
  await advance(3000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(more ? 4 : 2)
})

it('rebuilds a requested extra page after a team closes during load more', async () => {
  const kept = { ...project, id: 'kept', teamIds: [] }
  const data = makeBootstrap({ projects: [kept, project], issueCollectionPaged: true })
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords
    .mockResolvedValueOnce({ items: [kept, project], hasMore: true, nextCursor: '100', total: 201 })
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
    .mockResolvedValueOnce({ items: [kept], hasMore: true, nextCursor: '101', total: 102 })
    .mockResolvedValueOnce({ items: [{ ...kept, id: 'extra' }], hasMore: false, total: 102 })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(2))
  vi.useFakeTimers()
  act(() => { void captured.data!.onLoadMore!() })
  mounted.rerender(page({ ...data, teams: [], projects: [kept] }))
  await act(async () => finish({ items: [project], hasMore: false, total: 101 }))
  expect(ids()).toEqual(['kept'])
  await advance(2000)
  expect(ids().sort()).toEqual(['extra', 'kept'])
  expect(api.listProjectRecords.mock.calls.map(([query]) => query.cursor)).toEqual([undefined, '100', undefined, '101'])
})

it('keeps the saved summary through an overlapping fallback refresh', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  api.listProjectRecords.mockResolvedValueOnce({ items: [{ ...project, summary: 'old' }], hasMore: false })
  render(page(data))
  const summary = () => captured.data!.groups[0].projects[0].summary
  await waitFor(() => expect(ids()).toEqual([project.id]))
  expect(summary()).toBe('old')
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  act(() => announce(data))
  const saved = { ...project, summary: 'saved' }
  const edit = beginProjectEdit(data, project.id, { summary: saved.summary })
  await act(async () => {
    edit.complete(saved)
    finish({ items: [saved], hasMore: false, total: 1 })
  })
  expect(summary()).toBe('saved')
  clearSessionCaches(data.viewer.id, data.workspace.urlKey)
})

it('keeps a scroll request while refreshing the directory', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords.mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
  act(() => announce(data))
  act(() => { captured.data!.onLoadMore!() })
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  await act(async () => finish({ items: [project], hasMore: true, nextCursor: '101', total: 201 }))
  expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
  expect(ids()).toContain('p-200')
})

it.each([401, 403])('keeps seed rows cleared after %i even on reconnect', async status => {
  const data = makeBootstrap({ projects: [project], issueCollectionPaged: false })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  vi.useFakeTimers()
  api.listProjectRecords.mockRejectedValueOnce(new ApiError('Denied', status))
  await act(async () => { await captured.data!.onLoadMore!() })
  expect(ids()).toEqual([])
  mounted.rerender(page(data, [...data.projects]))
  await act(async () => { window.dispatchEvent(new Event('online')) })
  await advance(60000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  expect(ids()).toEqual([])
})

it('drops previous workspace rows and customers before the next directory answer', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  api.listProjectRecords.mockResolvedValueOnce({ items: [project], customers: [{ id: 'former', name: 'Former customer' }], total: 1, hasMore: false })
  const mounted = render(page(data))
  await waitFor(() => expect(ids()).toEqual([project.id]))
  const customers = () => JSON.stringify(captured.surface!.customerFilterOptions)
  expect(customers()).toContain('Former customer')
  mounted.rerender(page({ ...data, workspace: { ...data.workspace, urlKey: 'other' } }))
  expect(ids()).toEqual([])
  expect(customers()).not.toContain('Former customer')
})

async function openFallback() {
  const { data, client } = scope()
  api.readQueryWindow.mockRejectedValueOnce(new ApiError('Window unavailable', 501))
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  expect(projectWindowsFellBack(client)).toBe(true)
  vi.useFakeTimers()
  let n = 0
  const send = (deletedId?: string) => act(async () => {
    const seq = String(++n)
    const removals = deletedId ? [{ key: { kind: 'project', id: deletedId }, version: seq }] : []
    expect(client.applyFrame({ schema: 2, authzEpoch: 'epoch-1', transaction: {
      seq, txId: seq, upserts: [], removals, invalidations: deletedId ? [] : ['issues'],
    } })).toBe(true)
  })
  return { send, client }
}

it('refreshes fallback counts on the first issue deadline and then at most once in 30 seconds', async () => {
  const { send } = await openFallback()
  const result = (issueCount: number) => ({ items: [{ ...project, issueCount }], total: 1, hasMore: false })
  api.listProjectRecords.mockResolvedValueOnce(result(4)).mockResolvedValueOnce(result(5))
  await send()
  await advance(1500)
  await send()
  await advance(499)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(captured.data!.groups[0].projects[0].issueCount).toBe(4)
  await send()
  await advance(29999)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  await advance(1)
  expect(captured.data!.groups[0].projects[0].issueCount).toBe(5)
})

it('keeps known deletions out of fallback rows through a failed refresh and a stale page', async () => {
  const { send, client } = await openFallback()
  api.listProjectRecords.mockRejectedValueOnce(new ApiError('Invalid request', 400))
  await send('p-0')
  expect(ids()).not.toContain('p-0')
  expect(ids()).toHaveLength(99)
  await send('p-1')
  expect(ids()).toHaveLength(98)
  await advance(2000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
  expect(ids()).toHaveLength(98)
  act(() => client.install([{ key: { kind: 'project', id: 'p-2' }, version: '3', completeness: 'deleted' }]))
  expect(ids()).not.toContain('p-2')
})

it.each([false, true])('spaces repeated retirements and finishes the requested directory depth (more=%s)', async more => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const retire = async () => {
    clearSessionCaches(data.viewer.id, data.workspace.urlKey)
    return { items: [{ ...project, id: 'retired' }], hasMore: false }
  }
  if (more) api.listProjectRecords.mockResolvedValueOnce({ items: [project], hasMore: true, nextCursor: 'old' })
  api.listProjectRecords
    .mockImplementationOnce(retire)
    .mockImplementationOnce(retire)
    .mockImplementationOnce(retire)
    .mockResolvedValueOnce({ items: [project], hasMore: true, nextCursor: 'fresh' })
    .mockResolvedValueOnce({ items: [{ ...project, id: 'next' }], hasMore: false })
  vi.useFakeTimers()
  render(page(data))
  await act(async () => { vi.advanceTimersToNextFrame() })
  if (more) await act(async () => { await captured.data!.onLoadMore!() })
  const initial = more ? 3 : 2
  expect(api.listProjectRecords).toHaveBeenCalledTimes(initial)
  expect(ids()).toEqual(more ? [project.id] : [])
  await advance(1999)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(initial)
  await advance(1)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(initial + 1)
  expect(ids()).toEqual(more ? [project.id] : [])
  await advance(2000)
  expect(ids().sort()).toEqual(more ? ['next', project.id] : [project.id])
  expect(captured.data!.loading).toBe(false)
  expect(captured.data!.loadingMore).toBe(false)
  await advance(4000)
  expect(api.listProjectRecords.mock.calls.map(([query]) => query.cursor)).toEqual(
    more ? [undefined, 'old', undefined, undefined, undefined, 'fresh'] : [undefined, undefined, undefined, undefined],
  )
})

it.each(['rows', 'error', 'denied'])('checks the committed team or filter before applying directory %s', async outcome => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  let finish!: (value: ProjectQueryPage) => void
  let fail!: (error: Error) => void
  api.listProjectRecords
    .mockReturnValueOnce(new Promise<ProjectQueryPage>((resolve, reject) => { finish = resolve; fail = reject }))
    .mockResolvedValueOnce({ items: [{ ...project, id: 'current' }], hasMore: false })
  vi.useFakeTimers()
  const mounted = render(page(data))
  await advance(20)
  // Model the interval after commit but before passive cleanup aborts this request.
  const signal = api.listProjectRecords.mock.calls[0][1]
  const abort = AbortController.prototype.abort
  vi.spyOn(AbortController.prototype, 'abort').mockImplementation(function (this: AbortController, reason) {
    if (this.signal !== signal) abort.call(this, reason)
  })
  if (outcome === 'rows') mounted.rerender(page(data, [], { scopeTeamId: 'team-1' }))
  else act(() => captured.surface!.onAddFilter!('Status', { id: 'In progress', label: 'In progress' }))
  expect(signal.aborted).toBe(false)
  await act(async () => {
    if (outcome === 'rows') finish({ items: [project], customers: [{ id: 'old', name: 'Old customer' }], total: 2, hasMore: true, nextCursor: 'old' } as ProjectQueryPage)
    else fail(new ApiError('Old request', outcome === 'denied' ? 403 : 500))
  })
  expect(ids()).toEqual([])
  expect(JSON.stringify(captured.surface!.customerFilterOptions)).not.toContain('Old customer')
  expect(captured.data!.hasMore).toBe(false)
  expect(captured.data!.error).toBeNull()
  expect(captured.data!.loading).toBe(true)
  await advance(20)
  expect(ids()).toEqual(['current'])
})

it.each(['save', 'bootstrap', 'matching', 'already saved'])('rechecks only directory text replaced during a read (%s)', async timing => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const saved = { ...project, summary: 'saved' }
  const later = { ...project, summary: 'later' }
  const summary = () => captured.data!.groups[0].projects[0].summary
  let finish!: (page: ProjectQueryPage) => void
  api.listProjectRecords
    .mockReturnValueOnce(new Promise<ProjectQueryPage>(resolve => { finish = resolve }))
    .mockResolvedValue({ items: [later], hasMore: false })
  vi.useFakeTimers()
  const edit = beginProjectEdit(data, project.id, { summary: saved.summary })
  const header = 'X-Flow-Journal-Head'
  const receipt = new Response(null, { headers: { [header]: 'A'.repeat(43) + '.7' } })
  edit.observe(receipt)
  if (timing === 'bootstrap' || timing === 'already saved') edit.complete(saved)
  render(page(data))
  await advance(20)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  if (timing === 'bootstrap') {
    const read = beginProjectRead(data.workspace.urlKey, {})
    read.observe(receipt)
    confirmProjectReads(mergeWorkspaceDirectory(data, read.record({ ...data, projects: [saved] })))
  } else if (timing !== 'already saved') edit.complete(saved)
  await act(async () => finish({ items: [timing === 'matching' ? saved : later], total: 1, hasMore: false }))
  expect(summary()).toBe(timing === 'already saved' ? 'later' : 'saved')
  await advance(1999)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(1)
  await advance(1)
  expect(summary()).toBe(timing === 'matching' ? 'saved' : 'later')
  await advance(10000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(timing === 'save' || timing === 'bootstrap' ? 2 : 1)
  clearSessionCaches(data.viewer.id, data.workspace.urlKey)
})

it('rechecks a summary saved while the next directory page waited for visibility', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const first = { items: [{ ...project, id: 'first' }], hasMore: true, nextCursor: 'next' }
  const later = { items: [{ ...project, summary: 'later' }], hasMore: false }
  const summary = () => captured.data!.groups.flatMap(group => group.projects).find(row => row.id === project.id)?.summary
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  api.listProjectRecords.mockResolvedValueOnce(first).mockResolvedValueOnce({ items: [project], hasMore: false })
    .mockImplementationOnce(async () => { visibility.mockReturnValue('hidden'); return first })
    .mockResolvedValueOnce(later).mockResolvedValueOnce(first).mockResolvedValueOnce(later)
  render(page(data))
  await advance(20)
  await act(async () => { await captured.data!.onLoadMore!() })
  const saved = { ...project, summary: 'saved' }
  const edit = beginProjectEdit(data, project.id, { summary: saved.summary })
  await act(async () => announce(data))
  expect(api.listProjectRecords).toHaveBeenCalledTimes(3)
  edit.complete(saved)
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(summary()).toBe('saved')
  await advance(2000)
  expect(summary()).toBe('later')
  await advance(10000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(6)
  clearSessionCaches(data.viewer.id, data.workspace.urlKey)
})

it.each(['window', 'directory'])('loads the first Projects page while hidden without waiting for a frame (%s)', async mode => {
  vi.useFakeTimers()
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const data = mode === 'window' ? scope().data : makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await advance(0)
  expect(ids()).toHaveLength(100)
  expect(api.readQueryWindow).toHaveBeenCalledTimes(mode === 'window' ? 1 : 0)
  expect(api.listProjectRecords).toHaveBeenCalledOnce()
  act(() => announce(data))
  await advance(60_000)
  expect(api.listProjectRecords).toHaveBeenCalledOnce()
})

it('drops a pending directory refresh when signing out while hidden', async () => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  render(page(data))
  await waitFor(() => expect(ids()).toHaveLength(100))
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  act(() => announce(data))
  await advance(3000)
  await act(async () => cancelPendingReads())
  visibility.mockReturnValue('visible')
  await act(async () => { document.dispatchEvent(new Event('visibilitychange')) })
  expect(api.listProjectRecords).toHaveBeenCalledOnce()
})

it.each(['window', 'manifest', 'directory', 'online'])('makes one Projects opening attempt and recovers on wake (%s)', async mode => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue(mode === 'online' ? 'visible' : 'hidden')
  const data = mode === 'window' || mode === 'manifest' ? scope().data : makeBootstrap({ projects: [], issueCollectionPaged: true })
  const busy = vi.fn(async () => new Response(null, { status: 503, headers: { 'Retry-After': '1' } }))
  vi.stubGlobal('fetch', busy)
  if (mode === 'manifest') api.fetchSyncManifest.mockImplementationOnce((_, signal) => request('/api/sync/manifest', { signal }))
  else if (mode === 'window') api.readQueryWindow.mockImplementationOnce((_, _kind, _query, _cursor, signal) => request('/api/sync/records', { signal }))
  else api.listProjectRecords.mockImplementationOnce((_, signal) => request('/api/projects', { signal }))
  render(page(data))
  await advance(mode === 'online' ? 30 : 5000)
  expect(busy).toHaveBeenCalledOnce()
  visibility.mockReturnValue('visible')
  await act(async () => {
    if (mode === 'online') window.dispatchEvent(new Event('online'))
    else document.dispatchEvent(new Event('visibilitychange'))
  })
  await advance(2100)
  expect(ids()).toHaveLength(100)
  expect(busy).toHaveBeenCalledOnce()
})

it.each(['loss', 'gain'])('reconciles descendant team access on a parent project list (%s)', async change => {
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const parent = data.teams[0]
  const child = { ...parent, id: 'child' }
  const leaf = { ...parent, id: 'leaf' }
  const nested = { ...project, teamIds: [leaf.id] }
  const scoped = (access: boolean) => page({ ...data, teams: access ? [parent, child, leaf] : [parent, child] },
    access ? [nested] : [], { scopeTeamId: parent.id, teamParents: access ? { child: parent.id, leaf: child.id } : { child: parent.id } })
  const full = {
    items: [nested], total: 1, hasMore: false, customers: [{ id: 'customer', name: 'Leaf customer' }],
    customerSummaries: { [nested.id]: { customers: [{ id: 'customer' }] } },
  }
  const empty = { items: [], total: 0, hasMore: false }
  const losing = change === 'loss'
  api.listProjectRecords.mockResolvedValueOnce(losing ? full : empty).mockResolvedValueOnce(losing ? empty : full)
  const mounted = render(scoped(losing))
  await waitFor(() => expect(captured.data!.loading).toBe(false))
  const customers = () => JSON.stringify(captured.surface!.customerFilterOptions)
  if (losing) expect(customers()).toContain('Leaf customer')
  vi.useFakeTimers()
  mounted.rerender(scoped(!losing))
  expect(customers()).not.toContain('Leaf customer')
  await advance(2000)
  expect(api.listProjectRecords).toHaveBeenCalledTimes(2)
  expect(ids()).toEqual(losing ? [] : [nested.id])
  if (!losing) expect(customers()).toContain('Leaf customer')
})

async function useDirectoryHttp() {
  api.listProjectRecords.mockImplementation((await vi.importActual<typeof import('@/lib/api')>('@/lib/api')).listProjectRecords)
  vi.useFakeTimers()
}

it.each(['open', 'next'])('clears the fallback directory on an HTTP 401 during %s', async stage => {
  await useDirectoryHttp()
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const fetch = vi.fn(async () => new Response(null, { status: 401 }))
  if (stage === 'next') fetch.mockResolvedValueOnce(Response.json({
    items: [project], total: 2, hasMore: true, nextCursor: 'second',
    customers: [{ id: 'former', name: 'Former customer' }],
    customerSummaries: { [project.id]: { customers: [{ id: 'former' }] } },
  }))
  vi.stubGlobal('fetch', fetch)
  render(page(data))
  await advance(30)
  const customers = () => JSON.stringify(captured.surface!.customerFilterOptions)
  if (stage === 'next') {
    expect(ids()).toEqual([project.id])
    expect(customers()).toContain('Former customer')
    await act(async () => { await captured.data!.onLoadMore!() })
  }
  expect(ids()).toEqual([])
  expect(customers()).not.toContain('Former customer')
  expect(captured.data!.loading).toBe(false)
  expect(captured.data!.loadingMore).toBe(false)
  expect(captured.data!.hasMore).toBe(false)
  await advance(60_000)
  expect(fetch).toHaveBeenCalledTimes(stage === 'open' ? 1 : 2)
})

it('requests a single comma-separated fallback team scope with active, readable descendants', async () => {
  await useDirectoryHttp()
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const parent = data.teams[0]
  const teams = [parent, { ...parent, id: 'child' }, { ...parent, id: 'leaf' }, { ...parent, id: 'outside' },
    { ...parent, id: 'retired', retiredAt: '2026-01-01' }]
  const teamParents = { child: parent.id, leaf: 'child', retired: parent.id, absent: parent.id }
  const requests: string[][] = []
  vi.stubGlobal('fetch', async (url: string) => {
    const values = new URL(url, location.origin).searchParams.getAll('teamId')
    requests.push(values)
    const items = values[0].split(',').includes('leaf') ? [{ ...project, teamIds: ['leaf'] }] : []
    return Response.json({ items, total: items.length, hasMore: false })
  })
  const mounted = render(page({ ...data, teams }, [], { scopeTeamId: parent.id, teamParents }))
  await advance(30)
  expect(requests).toHaveLength(1)
  expect(requests[0]).toHaveLength(1)
  expect(requests[0][0].split(',').sort()).toEqual(['child', 'leaf', parent.id].sort())
  expect(ids()).toEqual([project.id])
  mounted.rerender(page({ ...data, teams: [...teams].reverse() }, [], { scopeTeamId: parent.id, teamParents }))
  await advance(3000)
  expect(requests).toHaveLength(1)
})

it('starts the fallback directory again without the old cursor on a hierarchy-only change', async () => {
  await useDirectoryHttp()
  const data = makeBootstrap({ projects: [], issueCollectionPaged: true })
  const parent = data.teams[0]
  const teams = [parent, { ...parent, id: 'child' }]
  const scoped = (teamParents: Record<string, string>) => page({ ...data, teams }, [], { scopeTeamId: parent.id, teamParents })
  const requests: URLSearchParams[] = []
  vi.stubGlobal('fetch', async (url: string) => {
    const params = new URL(url, location.origin).searchParams
    requests.push(params)
    const child = params.get('teamId')?.split(',').includes('child')
    const items = [{ ...project, id: child ? 'nested' : 'parent', teamIds: [child ? 'child' : parent.id] }]
    return Response.json({ items, total: 2, hasMore: true, nextCursor: child ? 'new' : 'old' })
  })
  const mounted = render(scoped({}))
  await advance(30)
  expect(ids()).toEqual(['parent'])
  mounted.rerender(scoped({ child: parent.id }))
  await advance(30)
  expect(requests).toHaveLength(2)
  expect(ids()).toEqual(['nested'])
  await act(async () => { await captured.data!.onLoadMore!() })
  mounted.rerender(scoped({}))
  await advance(30)
  expect(requests.map(params => params.get('cursor'))).toEqual([null, null, 'new', null])
  expect(requests[3].get('teamId')).toBe(parent.id)
  expect(ids()).toEqual(['parent'])
})
