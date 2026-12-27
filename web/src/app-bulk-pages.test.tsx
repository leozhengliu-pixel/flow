import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import type { ComponentProps } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { toast } from '@/lib/toast'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import App from './App'
import type { PagedIssueList } from '@/components/issue-explorer/paged-issue-list'
import type { MyIssuesListProps } from '@/components/my-issues/my-issues-list'
import type { MyIssuesBulkActionBarProps } from '@/components/my-issues/my-issues-bulk-action-bar'
import { I18nProvider } from '@/i18n/i18n'
import { updateIssue } from '@/lib/api'
import { cyclePath, projectPath } from '@/lib/app-routes'
import { resetIssueMutationQueue } from '@/lib/issue-mutation-queue'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { CycleDetailPage, ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { makeBootstrap, makeIssue, project, viewer } from '@/test/fixtures'
import type { Issue, IssueUpdateInput } from '@/types/flow'

// Drive the page handlers without rendering a picker for each of the 100 rows.
vi.mock('@/components/my-issues/my-issues-list', async original => ({
  ...await original<typeof import('@/components/my-issues/my-issues-list')>(),
  MyIssuesList: ({ groups, onSelectIssue }: MyIssuesListProps) => {
    const rows = groups.flatMap(group => group.issues)
    return <>
      <button onClick={() => rows.forEach(row => onSelectIssue!(row.id, true, false))}>Select rows</button>
      {rows.map(row => <output key={row.id} data-testid={row.id}>{row.priority}</output>)}
    </>
  },
}))

let pages: Issue[]
vi.mock('@/components/issue-explorer/paged-issue-list', () => ({
  PagedIssueList: ({ onLoadedIssuesChange, onSelectIssue }: ComponentProps<typeof PagedIssueList>) =>
    <button onClick={() => {
      onLoadedIssuesChange!(pages)
      pages.forEach(row => onSelectIssue!(row.id, true, false))
    }}>Select rows</button>,
}))

vi.mock('@/components/my-issues/my-issues-bulk-action-bar', () => ({
  MyIssuesBulkActionBar: ({ selectedIssues, onAction }: MyIssuesBulkActionBarProps) => selectedIssues.length ? <>
    <button onClick={() => onAction('priority', selectedIssues, '1')}>Prioritize {selectedIssues.length}</button>
    <button onClick={() => onAction('labels', selectedIssues, 'label-1')}>Toggle label</button>
  </> : null,
}))

beforeAll(async () => { await Promise.all([ProjectDetailPage.preload(), CycleDetailPage.preload()]) })
afterEach(() => {
  cleanup()
  clearNavigationCache()
  resetIssueMutationQueue()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
  localStorage.clear()
  sessionStorage.clear()
})

async function flush() {
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
}

async function select(page: 'project' | 'cycle', count: number, options: { mixed?: boolean; paged?: boolean; refuse?: string; hold?: Promise<void> } = {}) {
  vi.useFakeTimers()
  vi.setSystemTime(Date.parse('2026-08-03T18:00:00Z'))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  vi.spyOn(realtime, 'connectSharedRealtime').mockReturnValue(() => {})
  const team = makeIssue().team
  const teams = [team, { ...team, id: 'team-2', key: 'TWO', name: 'Second' }]
  const createdAt = '2026-08-01T00:00:00Z'
  const cycle = { id: 'cycle-1', name: 'Sprint', teamId: team.id, number: 1, status: 'current' as const,
    description: '', startsAt: createdAt, endsAt: '2026-08-14T00:00:00Z', capacity: 5,
    resources: [], favorite: false, createdAt, updatedAt: createdAt }
  pages = Array.from({ length: count }, (_, i) => makeIssue({
    id: `row-${i}`, number: i + 1, identifier: `TST-${i + 1}`, version: i + 1, project, cycleId: cycle.id,
    team: options.mixed && i === 1 ? teams[1] : team,
  }))
  const data = makeBootstrap({
    issues: options.paged ? pages.slice(0, 1) : pages, issueCollectionPaged: !!options.paged, teams, cycles: [cycle],
    projects: [{ ...project, teamIds: teams.map(item => item.id), issueCount: count, createdAt, updatedAt: createdAt }],
    teamMembers: teams.map(item => ({ teamId: item.id, userId: viewer.id, role: 'member', joinedAt: createdAt })),
    teamSettings: {}, cycleSettings: {}, favorites: [], documents: [], reviews: [], drafts: [], savedViews: [],
    notifications: [], integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  const batches: { issueIds: string[]; update: IssueUpdateInput }[] = []
  const patches: IssueUpdateInput[] = []
  const records = '/api/issue-records'
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const path = new URL(url, location.origin).pathname
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (path === records) return Response.json({ items: pages, hasMore: false })
    if (path === records + '/bootstrap') return Response.json(data)
    if (path === records + '/visibility') return Response.json({ ids: data.issues.map(issue => issue.id) })
    if (path === records + '/project-summary') return Response.json({ total: count, started: count, labels: {}, milestones: {}, assignees: {} })
    if (path.endsWith('/graph')) return Response.json({ summary: { scope: count, completed: 0 }, days: [], breakdown: {} })
    if (path === records + '/batch' && init.method === 'POST') {
      const body = JSON.parse(String(init.body))
      batches.push(body)
      await options.hold
      if (body.issueIds.includes(options.refuse)) return Response.json({ error: 'Refused' }, { status: 403 })
      return Response.json(pages.filter(row => body.issueIds.includes(row.id)).map(row => ({ ...row, ...body.update, version: row.version + 1 })))
    }
    const issue = pages.find(row => path === records + '/' + row.id)
    if (issue && init.method === 'PATCH') {
      const update = JSON.parse(String(init.body))
      patches.push(update)
      return Response.json({ ...issue, ...update, version: issue.version + 1 })
    }
    return Response.json(issue ?? [])
  })
  const key = data.workspace.urlKey
  const route = page === 'project' ? projectPath(key, project, 'issues') : cyclePath(key, team.key, cycle)
  await act(async () => { render(<MemoryRouter initialEntries={[route]}><I18nProvider><App /></I18nProvider></MemoryRouter>) })
  await flush()
  fireEvent.click(screen.getByText('Select rows'))
  return { batches, patches }
}

it.each(['project', 'cycle'] as const)('sends one batch for 100 selected %s issues', async page => {
  const { batches, patches } = await select(page, 100)
  fireEvent.click(screen.getByText('Prioritize 100'))
  await flush()
  expect({ posts: batches.length, patches: patches.length }).toEqual({ posts: 1, patches: 0 })
  expect(batches[0].update).toEqual({ priority: 1 })
  expect(batches[0].issueIds.sort()).toEqual(pages.map(issue => issue.id).sort())
  expect(screen.queryByText('Prioritize 100')).toBeNull()
})

it('includes project selections loaded outside the bootstrap groups', async () => {
  const { batches, patches } = await select('project', 3, { paged: true })
  expect(screen.getByText(/^Prioritize/).textContent).toBe('Prioritize 3')
  fireEvent.click(screen.getByText('Prioritize 3'))
  await flush()
  expect(batches[0].issueIds.sort()).toEqual(['row-0', 'row-1', 'row-2'])
  expect(patches).toHaveLength(0)
})

it('splits a mixed project selection by team and then by 100', async () => {
  const { batches, patches } = await select('project', 102, { mixed: true })
  fireEvent.click(screen.getByText('Prioritize 102'))
  await flush()
  expect(batches.map(body => body.issueIds.length).sort((a, b) => a - b)).toEqual([1, 1, 100])
  expect(batches.map(body => body.issueIds)).toContainEqual(['row-1'])
  expect(batches.flatMap(body => body.issueIds).sort()).toEqual(pages.map(issue => issue.id).sort())
  expect(patches).toHaveLength(0)
})

it('undoes only the refused team’s optimistic edit and retains the selection', async () => {
  let release!: () => void
  const hold = new Promise<void>(resolve => { release = resolve })
  const error = vi.spyOn(toast, 'error')
  const { batches, patches } = await select('project', 3, { mixed: true, refuse: 'row-1', hold })
  fireEvent.click(screen.getByText('Prioritize 3'))
  await flush()
  const priorities = () => pages.map(row => screen.getByTestId(row.id).textContent)
  expect(priorities()).toEqual(['1', '1', '1'])
  release()
  await flush()
  expect(priorities()).toEqual(['1', '2', '1'])
  expect(batches).toHaveLength(2)
  expect(patches).toHaveLength(0)
  expect(error).toHaveBeenCalledWith('Could not update issues', expect.anything())
  expect(screen.getByText('Prioritize 3')).toBeVisible()
})

it('previews paged cycle edits and undoes the whole batch when one issue is refused', async () => {
  let release!: () => void
  const hold = new Promise<void>(resolve => { release = resolve })
  const { batches, patches } = await select('cycle', 2, { paged: true, refuse: 'row-1', hold })
  fireEvent.click(screen.getByText('Prioritize 2'))
  await flush()
  const priorities = () => pages.map(row => screen.getByTestId(row.id).textContent)
  expect(priorities()).toEqual(['1', '1'])
  release()
  await flush()
  expect(priorities()).toEqual(['2', '2'])
  expect(batches).toHaveLength(1)
  expect(patches).toHaveLength(0)
  expect(screen.getByText('Prioritize 2')).toBeVisible()
})

it('uses the confirmed cycle batch version for a following single edit', async () => {
  const { batches, patches } = await select('cycle', 2)
  fireEvent.click(screen.getByText('Prioritize 2'))
  await flush()
  await updateIssue('row-1', { priority: 2, expectedVersion: 2 }, 'workspace')
  expect(patches).toEqual([{ priority: 2, expectedVersion: 3 }])
  expect(batches).toHaveLength(1)
})

it.each(['cycle', 'project'] as const)('keeps per-row label toggles on %s issues', async page => {
  const { batches, patches } = await select(page, 2)
  fireEvent.click(screen.getByText('Toggle label'))
  await flush()
  expect(batches).toHaveLength(0)
  expect(patches).toHaveLength(2)
  expect(patches.map(body => body.labelIds)).toEqual([[], []])
})
