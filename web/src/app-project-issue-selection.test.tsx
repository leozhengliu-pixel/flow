import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import App from './App'
import { PagedIssueCache } from '@/components/issue-explorer/paged-issue-cache'
import * as lists from '@/components/issue-explorer/paged-issue-list-cache'
import type { MyIssuesBulkActionBarProps } from '@/components/my-issues/my-issues-bulk-action-bar'
import { I18nProvider } from '@/i18n/i18n'
import { projectPath } from '@/lib/app-routes'
import { resetIssueMutationQueue } from '@/lib/issue-mutation-queue'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { toast } from '@/lib/toast'
import { label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { IssueUpdateInput } from '@/types/flow'

// Each scroll moves the viewport to the next cursor page.
vi.mock('react-virtuoso', async original => {
  const { useState } = await import('react')
  return {
    ...await original<typeof import('react-virtuoso')>(),
    GroupedVirtuoso: ({ groupCounts, itemContent }: { groupCounts: number[]; itemContent: (index: number, group: number) => ReactNode }) => {
      const [index, setIndex] = useState(0)
      return <><button onClick={() => setIndex(index + 1)}>Scroll</button>{itemContent(index, groupCounts.findIndex(count => count > 0))}</>
    },
  }
})

vi.mock('@/components/my-issues/my-issues-bulk-action-bar', () => ({
  MyIssuesBulkActionBar: ({ selectedIssues, onAction }: MyIssuesBulkActionBarProps) => selectedIssues.length ? <>
    <button onClick={() => onAction('priority', selectedIssues, '1')}>Prioritize</button>
    <button onClick={() => onAction('subscribers', selectedIssues, teammate.id)}>Subscribe</button>
    <button onClick={() => onAction('removeSubscribers', selectedIssues)}>Remove all subscribers</button>
    <button onClick={() => onAction('labels', selectedIssues, 'extra')}>Label</button>
  </> : null,
}))

beforeAll(async () => { await ProjectDetailPage.preload() })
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
  await act(async () => { await vi.advanceTimersByTimeAsync(50) })
}

async function openProject(failRead = false) {
  vi.useFakeTimers()
  vi.setSystemTime(Date.parse('2026-08-03T18:00:00Z'))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  vi.spyOn(realtime, 'connectSharedRealtime').mockReturnValue(() => {})
  const cache = new PagedIssueCache(1)
  vi.spyOn(lists, 'issueListState').mockReturnValue({ cache, groups: [] })
  const createdAt = '2026-08-01T00:00:00Z'
  const issues = [1, 2, 3].map(number => makeIssue({
    id: `row-${number}`, identifier: `TST-${number}`, number, version: number, title: `Task ${number}`, project,
  }))
  const data = makeBootstrap({
    issues: [issues[0]], issueCollectionPaged: true, states: [started],
    projects: [{ ...project, issueCount: 3, createdAt, updatedAt: createdAt }],
    teamMembers: [{ teamId: issues[0].team.id, userId: viewer.id, role: 'member', joinedAt: createdAt }],
    labels: [label, { ...label, id: 'extra', name: 'Extra', groupId: undefined }],
    teamSettings: {}, cycleSettings: {}, favorites: [], documents: [], reviews: [], drafts: [], savedViews: [],
    notifications: [], integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  const patches: { id: string; change: IssueUpdateInput }[] = []
  const records = '/api/issue-records'
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const { pathname: path, searchParams } = new URL(url, location.origin)
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (path === records + '/bootstrap') return Response.json(data)
    if (path === records + '/visibility') return Response.json({ ids: data.issues.map(issue => issue.id) })
    if (path === records + '/project-summary') return Response.json({ total: 3, started: 3, labels: {}, milestones: {}, assignees: {} })
    if (path === records + '/groups') return Response.json({ groups: [{ value: started.id, count: 3 }] })
    if (path === records) {
      const index = Number(searchParams.get('cursor'))
      return Response.json({ items: [{ ...issues[index], isSummary: true, labels: [], subscriberIds: [] }],
        hasMore: index < 2, nextCursor: index < 2 ? String(index + 1) : undefined })
    }
    const issue = issues.find(row => path === records + '/' + row.id)
    if (issue && init.method === 'PATCH') {
      const change = JSON.parse(String(init.body))
      patches.push({ id: issue.id, change })
      return Response.json({ ...issue, ...change, version: issue.version + 1 })
    }
    if (issue && failRead) return Response.json({ error: 'Unavailable' }, { status: 404 })
    return Response.json(issue ?? [])
  })
  const route = projectPath(data.workspace.urlKey, project, 'issues')
  await act(async () => { render(<MemoryRouter initialEntries={[route]}><I18nProvider><App /></I18nProvider></MemoryRouter>) })
  await flush()
  return { cache, patches }
}

async function selectRow(number: number) {
  if (number > 1) {
    fireEvent.click(screen.getByText('Scroll'))
    await flush()
  }
  expect(screen.getByText(`Task ${number}`)).toBeVisible()
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select issue' }))
}

it('patches three individual project selections across three pages after eviction', async () => {
  const { cache, patches } = await openProject()
  for (const number of [1, 2, 3]) await selectRow(number)
  expect(cache.records().map(issue => issue.id)).toEqual(['row-3'])
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches).toHaveLength(3)
  expect(patches).toEqual(expect.arrayContaining([1, 2, 3].map(number =>
    ({ id: `row-${number}`, change: { priority: 1, expectedVersion: number } }))))
})

it('adds a subscriber without replacing the existing subscribers of a cached row', async () => {
  const { patches } = await openProject()
  await selectRow(1)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(patches).toEqual([{ id: 'row-1', change: { subscriberIds: [viewer.id, teammate.id], expectedVersion: 1 } }])
})

it.each([
  ['Subscribe', { subscriberIds: [viewer.id, teammate.id] }],
  ['Label', { labelIds: [label.id, 'extra'] }],
] as const)('keeps existing values when applying %s from a project summary', async (action, change) => {
  const { patches } = await openProject()
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(patches).toHaveLength(2)
  expect(patches).toEqual(expect.arrayContaining([1, 2].map(number =>
    ({ id: `row-${number}`, change: { ...change, expectedVersion: number } }))))
})

it.each(['Subscribe', 'Label', 'Remove all subscribers'])('reports a failed full record read for %s and keeps the selection', async action => {
  const { patches } = await openProject(true)
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(error.mock.calls.map(([message]) => message)).toContain('Could not load issue')
  expect(patches).toHaveLength(0)
  expect(screen.getByText(action)).toBeVisible()
})
