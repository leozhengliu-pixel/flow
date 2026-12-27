import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import App from './App'
import { PagedIssueCache } from '@/components/issue-explorer/paged-issue-cache'
import * as lists from '@/components/issue-explorer/paged-issue-list-cache'
import type { MyIssuesBulkActionBarProps } from '@/components/my-issues/my-issues-bulk-action-bar'
import { I18nProvider } from '@/i18n/i18n'
import { REMOVE_ALL_LABELS } from '@/lib/labels'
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
    GroupedVirtuoso: ({ groupCounts, itemContent, groupContent }: { groupContent: (group: number) => ReactNode; groupCounts: number[]; itemContent: (index: number, group: number) => ReactNode }) => {
      const [index, setIndex] = useState(0)
      const group = groupCounts.findIndex(count => count > 0)
      return group < 0 ? null : <>{groupContent(group)}<button onClick={() => setIndex(index + 1)}>Scroll</button>{itemContent(index, group)}</>
    },
  }
})

vi.mock('@/components/my-issues/my-issues-bulk-action-bar', () => ({
  MyIssuesBulkActionBar: ({ selectedIssues, onAction, onClear }: MyIssuesBulkActionBarProps) => selectedIssues.length ? <>
    <output>{selectedIssues.length} selected</output>
    <button onClick={onClear}>Clear selection</button>
    <button onClick={() => onAction('labels', selectedIssues, REMOVE_ALL_LABELS)}>Remove all labels</button>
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

async function openProject(failRead = false, holdRead?: Promise<void>, holdPatch?: Promise<void>) {
  vi.useFakeTimers()
  vi.setSystemTime(Date.parse('2026-08-03T18:00:00Z'))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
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
  const reads: string[] = []
  const pages = issues.map(issue => ({ ...issue, labels: [] as typeof issue.labels }))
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
      return Response.json({ items: [{ ...pages[index], isSummary: true, subscriberIds: [] }],
        hasMore: index < 2, nextCursor: index < 2 ? String(index + 1) : undefined })
    }
    const issue = issues.find(row => path === records + '/' + row.id)
    if (issue && init.method === 'PATCH') {
      const change = JSON.parse(String(init.body))
      patches.push({ id: issue.id, change })
      await holdPatch
      if (change.expectedVersion !== issue.version) return Response.json({ code: 'VERSION_CONFLICT', error: 'Conflict', current: issue }, { status: 409 })
      return Response.json({ ...issue, ...change, version: issue.version + 1 })
    }
    if (issue) reads.push(issue.id)
    if (issue && failRead) return Response.json({ error: 'Unavailable' }, { status: 404 })
    const response = Response.json(issue ?? [])
    if (issue) await holdRead
    return response
  })
  const route = projectPath(data.workspace.urlKey, project, 'issues')
  await act(async () => { render(<MemoryRouter initialEntries={[route]}><I18nProvider><App /></I18nProvider></MemoryRouter>) })
  await flush()
  return { cache, patches, reads, pages, issues, stream }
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

it.each(['Subscribe', 'Label'])('reports a failed full record read for %s and keeps the selection', async action => {
  const { patches } = await openProject(true)
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(error.mock.calls.map(([message]) => message)).toContain('Could not load issue')
  expect(patches).toHaveLength(0)
  expect(screen.getByText(action)).toBeVisible()
})

it('drops a hidden status group from the selection', async () => {
  await openProject()
  await selectRow(1)
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Hide group' }))
  await flush()
  expect(screen.queryByText('Task 1')).toBeNull()
  expect(screen.queryByText('1 selected')).toBeNull()
})

it('drops a refreshed row but keeps the selection from an evicted page', async () => {
  const { pages, patches } = await openProject()
  await selectRow(1)
  await selectRow(2)
  pages[1] = pages[2]
  act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace' } })) })
  await act(async () => { await vi.advanceTimersByTimeAsync(500) })
  await flush()
  expect(screen.getByText('Task 3')).toBeVisible()
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual(['row-1'])
})

function deferred() {
  let release!: () => void
  const promise = new Promise<void>(resolve => { release = resolve })
  return { promise, release }
}

it.each(['read', 'write'])('respects the new selection during a pending %s', async stage => {
  const gate = deferred()
  const { patches, reads } = await openProject(false, stage === 'read' ? gate.promise : undefined, stage === 'write' ? gate.promise : undefined)
  await selectRow(2)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(reads).toEqual(['row-2'])
  if (stage === 'write') expect(patches).toHaveLength(1)
  fireEvent.click(screen.getByText('Clear selection'))
  await selectRow(3)
  gate.release()
  await flush()
  expect(patches).toHaveLength(stage === 'read' ? 0 : 1)
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.at(-1)?.id).toBe('row-3')
})

it.each(['Label', 'Subscribe'])('checks the version that supplied the list for %s', async action => {
  const gate = deferred()
  const { issues, stream, patches, reads } = await openProject(false, gate.promise)
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(reads).toEqual(['row-2'])
  const entity = issues[1] = { ...issues[1], version: 3, labels: [], subscriberIds: [] }
  const event = { id: '41', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  gate.release()
  await flush()
  expect(patches[0].change.expectedVersion).toBe(2)
  expect(error.mock.calls.map(([message]) => message)).toContain('Issue changed in another session')
  expect(screen.getByText('1 selected')).toBeVisible()
})

it.each([
  ['Subscribe', 1, { subscriberIds: [viewer.id, teammate.id] }],
  ['Label', 1, { labelIds: [label.id, 'extra'] }],
  ['Remove all subscribers', 2, { subscriberIds: [] }],
  ['Remove all labels', 2, { labelIds: [] }],
] as const)('needs no detail read for %s on row %i', async (action, number, change) => {
  const { patches, reads } = await openProject(true)
  await selectRow(number)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(reads).toEqual([])
  expect(patches).toEqual([{ id: 'row-' + number, change: { ...change, expectedVersion: number } }])
})

it('uses the labels already present on a page without a detail read', async () => {
  const { patches, pages, reads } = await openProject(true)
  pages[1].labels = [label]
  await selectRow(2)
  fireEvent.click(screen.getByText('Label'))
  await flush()
  expect(reads).toEqual([])
  expect(patches).toEqual([{ id: 'row-2', change: { labelIds: [label.id, 'extra'], expectedVersion: 2 } }])
})

it('removes a moved issue even after its page was evicted', async () => {
  const { issues, stream, patches } = await openProject()
  await selectRow(1)
  await selectRow(2)
  const entity = { ...issues[0], version: 2, project: undefined }
  const event = { id: '41', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual(['row-2'])
})
