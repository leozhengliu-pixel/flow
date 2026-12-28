import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import type { ReactNode } from 'react'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import * as dialogs from '@/components/ui/action-dialog-service'
import App from './App'
import { deleteLimitMessage } from '@/components/issue-explorer/issue-explorer-model'
import { PagedIssueCache } from '@/components/issue-explorer/paged-issue-cache'
import * as lists from '@/components/issue-explorer/paged-issue-list-cache'
import type { MyIssuesBulkActionBarProps } from '@/components/my-issues/my-issues-bulk-action-bar'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { REMOVE_ALL_LABELS } from '@/lib/labels'
import { clearSessionCaches } from '@/lib/session-cache-registry'
import { cancelPendingReads } from '@/lib/api-client'
import { cyclePath, projectPath, teamIssuesPath } from '@/lib/app-routes'
import { resetIssueMutationQueue } from '@/lib/issue-mutation-queue'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { CycleDetailPage, IssueExplorerPage, ProjectDetailPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { toast } from '@/lib/toast'
import { backlog, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { IssueUpdateInput, TeamSettings } from '@/types/flow'

const calls = vi.hoisted(() => ({ list: vi.fn(), bar: vi.fn() }))

// Each scroll moves the viewport to the next cursor page.
vi.mock('react-virtuoso', async original => {
  const { useState } = await import('react')
  return {
    ...await original<typeof import('react-virtuoso')>(),
    GroupedVirtuoso: ({ groupCounts, itemContent, groupContent }: { groupContent: (group: number) => ReactNode; groupCounts: number[]; itemContent: (index: number, group: number) => ReactNode }) => {
      calls.list()
      const [index, setIndex] = useState(0)
      const group = groupCounts.findIndex(count => count > 0)
      return group < 0 ? null : <>{groupContent(group)}<button onClick={() => setIndex(index + 1)}>Scroll</button>
        {index > 0 && <button onClick={() => setIndex(index - 1)}>Previous row</button>}{itemContent(index, group)}</>
    },
  }
})

vi.mock('@/components/my-issues/my-issues-bulk-action-bar', () => ({
  MyIssuesBulkActionBar: ({ selectedIssues, onAction, onClear }: MyIssuesBulkActionBarProps) => { calls.bar(selectedIssues); return selectedIssues.length ? <>
    <output>{selectedIssues.length} selected</output>
    <button onClick={() => onAction('delete', selectedIssues)}>Delete selection</button>
    <button onClick={() => onAction('copyDescriptionMarkdown', selectedIssues)}>Copy descriptions</button>
    <button onClick={onClear}>Clear selection</button>
    <button onClick={() => onAction('labels', selectedIssues, REMOVE_ALL_LABELS)}>Remove all labels</button>
    <button onClick={() => onAction('subscribers', selectedIssues, 'third')}>Add third</button>
    <button onClick={() => onAction('estimate', selectedIssues, '5')}>Estimate five</button>
    <button onClick={() => onAction('priority', selectedIssues, '1')}>Prioritize</button>
    <button onClick={() => onAction('subscribers', selectedIssues, teammate.id)}>Subscribe</button>
    <button onClick={() => onAction('removeSubscribers', selectedIssues)}>Remove all subscribers</button>
    <button onClick={() => onAction('labels', selectedIssues, 'extra')}>Label</button>
    {['A', 'B', 'C'].map(id => <button key={id} onClick={() => onAction('labels', selectedIssues, id)}>Pick {id}</button>)}
  </> : null },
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

async function openProject(failRead = false, holdRead?: Promise<void>, holdPatch?: Promise<void>, mode = 'default', pageSize?: number) {
  const summary = mode === 'cycle-summary'
  if (summary) mode = 'cycle'
  vi.useFakeTimers()
  vi.setSystemTime(Date.parse('2026-08-03T18:00:00Z'))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    return () => {}
  })
  const cache = new PagedIssueCache(mode === 'offscreen' ? 3 : mode === 'loaded' || mode === 'filtered' ? 2 : 1)
  vi.spyOn(lists, 'issueListState').mockReturnValue({ cache, groups: [] })
  const createdAt = '2026-08-01T00:00:00Z'
  const cycle = { id: 'cycle-1', name: 'Sprint', teamId: 'team-1', number: 1, status: 'current' as const, description: '',
    startsAt: '2026-08-01T00:00:00Z', endsAt: '2026-08-14T00:00:00Z', capacity: 5, resources: [], favorite: false, createdAt, updatedAt: createdAt }
  const nested = mode === 'nested' || mode === 'nested-hidden'
  const filtered = mode === 'filtered'
  const milestone = { id: 'm1', projectId: project.id, name: 'First', description: '', createdAt, updatedAt: createdAt }
  if (mode === 'team') await IssueExplorerPage.preload()
  const estimating = mode === 'cycle' || mode === 'points'
  if (nested) localStorage.setItem(`flow:project:${project.id}:issues:display`, JSON.stringify({ nestedSubIssues: true, hiddenGroupIds: mode === 'nested-hidden' ? [started.id] : [] }))
  if (mode === 'cycle') await CycleDetailPage.preload()
  const issues = Array.from({ length: mode.startsWith('large') ? Number(mode.slice(5)) : mode === 'hundred' ? 100 : mode === 'many' ? 10 : mode === 'offscreen' ? 4 : 3 }, (_, i) => i + 1).map(number => makeIssue({
    ...(mode === 'cycle' && { cycleId: cycle.id }),
    ...(mode === 'offscreen' && { estimate: 3 }),
    ...(filtered && { cycleId: cycle.id, projectMilestoneId: milestone.id, labels: [label, { ...label, id: 'extra' }] }),
    ...(nested && (number === 1 ? { state: backlog, subIssueIds: ['row-2'] } : number === 2 ? { parentId: 'row-1' } : {})),
    id: `row-${number}`, identifier: `TST-${number}`, number, version: mode === 'versionless' && number === 2 ? 0 : number, title: `Task ${number}`, project,
  }))
  const data = makeBootstrap({
    issues: mode.startsWith('large') ? [] : [summary ? { ...issues[0], isSummary: true, description: '' } : issues[0]], issueCollectionPaged: mode !== 'cycle', states: nested ? [backlog, started] : [started],
    cycles: mode === 'cycle' ? [cycle] : [], issueSlas: [], slaRules: [], members: [],
    projects: [{ ...project, ...(filtered && { milestones: [milestone] }), issueCount: 3, createdAt, updatedAt: createdAt }],
    teamMembers: [{ teamId: issues[0].team.id, userId: viewer.id, role: 'member', joinedAt: createdAt }],
    labels: [label, ...['A', 'B', 'C'].map(id => ({ ...label, id, name: id, groupId: undefined })), { ...label, id: 'extra', name: 'Extra', groupId: undefined }],
    teamSettings: estimating ? { 'team-1': { teamId: 'team-1', estimateType: 'fibonacci' } as TeamSettings } : {}, cycleSettings: {}, favorites: [], documents: [], reviews: [], drafts: [], savedViews: [],
    notifications: [], integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  const reads: string[] = [], deletes: string[] = []
  const batches: unknown[] = []
  const signals: AbortSignal[] = []
  const totals: number[] = []
  const summaries = vi.fn(() => Response.json({ total: 3, started: 3, labels: {}, milestones: {}, assignees: {} }))
  let points = 3
  const pages = issues.map(issue => ({ ...issue, labels: filtered ? issue.labels : [] as typeof issue.labels }))
  const patches: { id: string; change: IssueUpdateInput }[] = []
  const reply = vi.fn(async (_id: string, _change: IssueUpdateInput): Promise<Response | undefined> => undefined)
  const apply = (issue: typeof issues[number], change: IssueUpdateInput) => {
    const ids = new Set<string>(change.labelIds ?? issue.labels.map(item => item.id))
    if (change.clearLabels) ids.clear()
    change.removedLabelIds?.forEach(id => ids.delete(id))
    change.addedLabelIds?.forEach(id => ids.add(id))
    issue.labels = data.labels.filter(item => ids.has(item.id))
    const subscribers = new Set(change.subscriberIds ?? issue.subscriberIds)
    if (change.clearSubscribers) subscribers.clear()
    change.removedSubscriberIds?.forEach(id => subscribers.delete(id))
    change.addedSubscriberIds?.forEach(id => subscribers.add(id))
    issue.subscriberIds = [...subscribers]
    issue.version++
    return issue
  }
  const records = '/api/issue-records'
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const { pathname: path, searchParams } = new URL(url, location.origin)
    if (path === records + '/batch') {
      const body = JSON.parse(String(init.body))
      batches.push(body)
      await holdPatch
      return await reply('batch', body.update) ?? Response.json(issues.filter(row => body.issueIds.includes(row.id)).map(row => apply(row, body.update)))
    }
    if (path === records + '/batch/delete') {
      deletes.push(path)
      const body = JSON.parse(String(init.body))
      batches.push(body)
      const staleIds = issues.filter(issue => body.issueIds.includes(issue.id) && body.expectedVersions[issue.id] !== issue.version).map(issue => issue.id)
      if (staleIds.length) return Response.json({ code: 'VERSION_CONFLICT', staleIds }, { status: 409 })
      await holdPatch
      return new Response(null, { status: 204 })
    }
    if (init.method === 'DELETE') { deletes.push(path); await holdPatch; return new Response(null, { status: 204 }) }
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer, workspaces: [{ workspace: data.workspace }] })
    if (path === records + '/bootstrap') return Response.json(data)
    if (path === records + '/visibility') return Response.json({ ids: data.issues.map(issue => issue.id) })
    if (path === records + '/project-summary') return summaries()
    if (path === '/api/cycles/cycle-1/graph') {
      totals.push(points)
      return Response.json({ cycleId: cycle.id, summary: { scope: points, started: 1, completed: 0 }, days: [], breakdown: { assignees: [], labels: [], projects: [] } })
    }
    if (path === records + '/groups') {
      if (searchParams.has('aggregate')) totals.push(points)
      return Response.json({ groups: [{ value: nested ? backlog.id : started.id, count: issues.length, ...(estimating && { estimatePoints: points }) }] })
    }
    if (path === records) {
      const filter = JSON.parse(searchParams.get('filter') ?? 'null')
      if (filter?.field === 'id') return Response.json({ items: issues.filter(issue => filter.values.includes(issue.id)).map(issue => ({ ...issue, isSummary: true })), hasMore: false })
      if (pageSize) {
        const start = Number(searchParams.get('cursor')), end = start + pageSize
        return Response.json({ items: pages.slice(start, end).map(row => ({ ...row, isSummary: true })), hasMore: end < pages.length, nextCursor: String(end) })
      }
      if (mode.startsWith('large')) return Response.json({ items: pages.map(row => ({ ...row, isSummary: true })), hasMore: false })
      if (mode === 'hundred') return Response.json({ items: pages, hasMore: false })
      // A cursor still points past the same issue after a preceding row is removed.
      const cursor = Number(searchParams.get('cursor'))
      const index = pages.findIndex(row => row.number > cursor)
      if (index < 0) return Response.json({ items: [], hasMore: false })
      if (nested && !index) return Response.json({ items: [pages[0]], descendants: [pages[1]], hasMore: true, nextCursor: '2' })
      return Response.json({ items: [{ ...pages[index], isSummary: true, subscriberIds: [] }],
        hasMore: index < pages.length - 1, nextCursor: index < pages.length - 1 ? String(pages[index].number) : undefined })
    }
    const issue = issues.find(row => path === records + '/' + row.id)
    if (issue && init.method === 'PATCH') {
      const change = JSON.parse(String(init.body))
      patches.push({ id: issue.id, change })
      await holdPatch
      const refusal = await reply(issue.id, change)
      if (refusal) return refusal
      if (change.clearSubscribers || change.addedSubscriberIds || change.removedSubscriberIds || change.clearLabels || change.addedLabelIds || change.removedLabelIds || change.labelIds && change.expectedVersion === issue.version) return Response.json(apply(issues.find(row => row.id === issue.id)!, change))
      if (change.estimate) points = 7
      if (change.expectedVersion !== issue.version) return Response.json({ code: 'VERSION_CONFLICT', error: 'Conflict', current: issue }, { status: 409 })
      return Response.json({ ...issue, ...change, version: issue.version + 1 })
    }
    if (issue) { reads.push(issue.id); signals.push(init.signal!) }
    if (issue && failRead) return Response.json({ error: 'Unavailable' }, { status: 404 })
    const response = Response.json(issue ?? [])
    if (issue) await holdRead
    return response
  })
  const route = mode === 'team' ? teamIssuesPath(data.workspace.urlKey, 'TST', 'active')
    : mode === 'cycle' ? cyclePath(data.workspace.urlKey, 'TST', cycle) : projectPath(data.workspace.urlKey, project, 'issues') + (filtered ? '?projectMilestoneId=m1' : '')
  const originalURL = location.href
  if (filtered) history.replaceState(null, '', route)
  await act(async () => { render(<MemoryRouter initialEntries={[route]}><Link to={projectPath(data.workspace.urlKey, project, 'overview')}>Leave issues</Link><I18nProvider><App /></I18nProvider></MemoryRouter>) })
  await flush()
  if (filtered) history.replaceState(null, '', originalURL)
  return { cache, patches, reads, deletes, batches, signals, pages, issues, stream, totals, summaries, reply }
}

async function selectRow(number: number) {
  if (number > 1) {
    fireEvent.click(screen.getByText('Scroll'))
    await flush()
  }
  expect(screen.getByText(`Task ${number}`)).toBeVisible()
  fireEvent.click(screen.getByRole('checkbox', { name: 'Select issue' }))
}

it('renders the cycle switcher rings with valid SVG properties', async () => {
  const errors = vi.spyOn(console, 'error')
  await openProject(false, undefined, undefined, 'cycle')
  const switcher = screen.getByRole('button', { name: 'Open cycle' })
  expect(switcher.querySelectorAll('circle[stroke-width][stroke-dasharray][stroke-dashoffset]')).toHaveLength(2)
  expect(errors.mock.calls.flat().join(' ')).not.toContain('Invalid DOM property')
})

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

it('keeps both simultaneous subscriber additions when a teammate commits first', async () => {
  const gate = deferred()
  const { issues, patches } = await openProject(false, undefined, gate.promise)
  await selectRow(1)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  issues[0] = { ...issues[0], subscriberIds: [viewer.id, 'third'], version: 2 }
  gate.release()
  await flush()
  expect(issues[0].subscriberIds).toEqual([viewer.id, 'third', teammate.id])
  expect(patches).toEqual([{ id: 'row-1', change: { addedSubscriberIds: [teammate.id] } }])
})

it('adds a subscriber without replacing the existing subscribers of a cached row', async () => {
  const { patches, issues } = await openProject()
  issues[0] = { ...issues[0], subscriberIds: [viewer.id, 'unseen'] }
  await selectRow(1)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(patches).toEqual([{ id: 'row-1', change: { addedSubscriberIds: [teammate.id] } }])
  expect(issues[0].subscriberIds).toEqual([viewer.id, 'unseen', teammate.id])
})

it.each([
  ['Subscribe', { addedSubscriberIds: [teammate.id] }],
  ['Label', { addedLabelIds: ['extra'] }],
] as const)('keeps existing values when applying %s from a project summary', async (action, change) => {
  const { patches, batches, issues, reads } = await openProject()
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], update: change }])
  expect(reads).toEqual([])
  expect(patches).toEqual([])
  if (action === 'Label') expect(issues.slice(0, 2).map(row => row.labels.map(item => item.id))).toEqual([[label.id, 'extra'], [label.id, 'extra']])
  else expect(issues.slice(0, 2).map(row => row.subscriberIds)).toEqual(Array(2).fill([viewer.id, teammate.id]))
})

const unsupportedSubscriber = () => Response.json({ error: 'Unsupported field "addedSubscriberIds"' }, { status: 400 })
const unsupportedLabel = () => Response.json({ error: 'Unsupported field "addedLabelIds"' }, { status: 400 })

it.each(['Subscribe', 'Label'])('keeps the selection after a refused %s when full records are unavailable', async action => {
  const { patches, reply, reads } = await openProject(true)
  reply.mockImplementation(async () => action === 'Label' ? unsupportedLabel() : unsupportedSubscriber())
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  await act(async () => { await vi.advanceTimersByTimeAsync(11000) })
  expect(reads).toEqual([])
  expect(error.mock.calls.map(([message]) => message)).toContain(action === 'Label' ? 'Could not update selected issue labels' : 'Could not update selected issues')
  expect(patches.map(item => item.change)).toEqual(Array(4).fill(action === 'Label' ? add('extra') : { addedSubscriberIds: [teammate.id] }))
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
  filterHighPriority()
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

it.each(['Label', 'Subscribe'])('keeps concurrent changes when %s meets a version conflict', async action => {
  const gate = deferred()
  const { issues, stream, patches, reads, reply } = await openProject(false, gate.promise)
  reply.mockResolvedValueOnce(action === 'Label' ? unsupportedLabel() : unsupportedSubscriber()).mockImplementationOnce(async () =>
    Response.json({ code: 'VERSION_CONFLICT', current: issues[1] }, { status: 409 }))
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(reads).toEqual([])
  const entity = issues[1] = { ...issues[1], version: 3, labels: [], subscriberIds: [] }
  const event = { id: '41', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  gate.release()
  await flush()
  await act(async () => { await vi.advanceTimersByTimeAsync(11000) })
  expect(patches.map(item => item.change)).toEqual(Array(2).fill(action === 'Label' ? add('extra') : { addedSubscriberIds: [teammate.id] }))
  expect(issues[1].labels).toEqual([])
  expect(issues[1].subscriberIds).toEqual([])
  expect(error.mock.calls.map(([message]) => message)).toContain('Issue changed in another session')
  expect(screen.getByText('1 selected')).toBeVisible()
})

it.each([
  ['Subscribe', 1, { addedSubscriberIds: [teammate.id] }],
  ['Label', 1, { addedLabelIds: ['extra'] }],
  ['Remove all subscribers', 2, { clearSubscribers: true }],
  ['Remove all labels', 2, { clearLabels: true }],
] as const)('needs no detail read for %s on row %i', async (action, number, change) => {
  const { patches, reads } = await openProject(true)
  await selectRow(number)
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(reads).toEqual([])
  expect(patches).toEqual([{ id: 'row-' + number, change }])
})

it('uses the labels already present on a page without a detail read', async () => {
  const { patches, pages, reads } = await openProject(true)
  pages[1].labels = [label]
  await selectRow(2)
  fireEvent.click(screen.getByRole('button', { name: 'Label' }))
  await flush()
  expect(reads).toEqual([])
  expect(patches).toEqual([{ id: 'row-2', change: { addedLabelIds: ['extra'] } }])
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

it('cancels pending subscriber reads on a session change', async () => {
  filterHighPriority()
  const gate = deferred()
  const { reads, patches } = await openProject(false, gate.promise)
  await selectRow(2)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(reads).toEqual(['row-2'])
  cancelPendingReads()
  gate.release()
  await flush()
  expect(patches).toEqual([])
})

it('keeps the displayed add-label intent when the same label arrives before the read', async () => {
  const { issues, patches } = await openProject()
  await selectRow(2)
  issues[1] = { ...issues[1], version: 3, labels: [label, { ...label, id: 'extra', groupId: undefined }] }
  fireEvent.click(screen.getByRole('button', { name: 'Label' }))
  await flush()
  expect(patches).toEqual([{ id: 'row-2', change: { addedLabelIds: ['extra'] } }])
})

it('serializes subscriber changes and clears the live set in click order', async () => {
  const write = deferred()
  const { reads, patches, issues } = await openProject(false, undefined, write.promise)
  await selectRow(2)
  for (const action of ['Subscribe', 'Remove all subscribers', 'Add third']) fireEvent.click(screen.getByText(action))
  await flush()
  expect(patches).toHaveLength(1)
  write.release()
  await flush()
  expect(reads).toEqual([])
  expect(patches.map(item => item.change)).toEqual([{ addedSubscriberIds: [teammate.id] }, { clearSubscribers: true }, { addedSubscriberIds: ['third'] }])
  expect(issues[1].subscriberIds).toEqual(['third'])
})

it('drops the nested child when its displayed root group is hidden', async () => {
  await openProject(false, undefined, undefined, 'nested')
  await selectRow(2)
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Hide group' }))
  await flush()
  expect(screen.queryByText('Task 2')).toBeNull()
  expect(screen.queryByText('1 selected')).toBeNull()
})

it('starts at most six detail reads for a large subscriber selection', async () => {
  filterHighPriority()
  const gate = deferred()
  const { reads, patches, batches } = await openProject(false, gate.promise, undefined, 'many')
  for (let n = 2; n <= 10; n++) await selectRow(n)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  const active = reads.length
  gate.release()
  await flush()
  expect(active).toBeLessThanOrEqual(6)
  expect(reads).toHaveLength(9)
  expect(patches).toHaveLength(0)
  expect(batches).toEqual([{ issueIds: Array.from({ length: 9 }, (_, i) => 'row-' + (i + 2)), update: { addedSubscriberIds: [teammate.id] } }])
})

it.each(['points', 'cycle'])('refreshes %s after a delayed estimate confirmation', async mode => {
  const gate = deferred()
  const { totals, patches } = await openProject(false, undefined, gate.promise, mode)
  const settle = async () => { await act(async () => { await vi.advanceTimersByTimeAsync(500) }) }
  await settle()
  expect(totals.at(-1)).toBe(3)
  await selectRow(1)
  fireEvent.click(screen.getByText('Estimate five'))
  await flush()
  await settle()
  expect(patches[0].change.estimate).toBe(5)
  gate.release()
  await flush()
  await settle()
  expect(totals.at(-1)).toBe(7)
})

it('aborts a pending list edit on leaving the issues tab', async () => {
  filterHighPriority()
  const gate = deferred()
  const { signals, patches } = await openProject(false, gate.promise)
  await selectRow(2)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(signals[0].aborted).toBe(false)
  fireEvent.click(screen.getByText('Leave issues'))
  await flush()
  expect(screen.queryByText('Subscribe')).toBeNull()
  gate.release()
  await flush()
  expect(signals[0].aborted).toBe(true)
  expect(patches).toEqual([])
})

it.each([false, true])('checks a nested selection under its visible parent at delete confirmation (archived=%s)', async archived => {
  const error = vi.spyOn(toast, 'error')
  const { issues, reads, deletes, batches } = await openProject(false, undefined, undefined, 'nested-hidden')
  const gate = deferred()
  vi.spyOn(dialogs, 'confirmAction').mockReturnValue(gate.promise.then(() => true))
  await selectRow(2)
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Delete selection'))
  if (archived) issues[1] = { ...issues[1], version: 4, archivedAt: new Date().toISOString() }
  gate.release()
  await flush()
  expect(reads).toEqual([])
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(batches).toEqual([{ issueIds: ['row-2'], expectedVersions: { 'row-2': 2 } }])
  if (archived) expect(error).toHaveBeenCalledExactlyOnceWith('Issue changed in another session')
  else expect(error).not.toHaveBeenCalled()
  expect(screen.queryByText('1 selected')).toBeNull()
})

it('drops an evicted child when a newer record changes its parent', async () => {
  const { cache, issues, stream, patches } = await openProject(false, undefined, undefined, 'nested')
  await selectRow(2)
  await selectRow(3)
  expect(cache.records().map(issue => issue.id)).toEqual(['row-3'])
  expect(screen.getByText('2 selected')).toBeVisible()
  const entity = { ...issues[1], parentId: 'new-parent', version: 4 }
  const event = { id: '42', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual(['row-3'])
})

it('ends stalled detail reads after thirty seconds and allows another action', async () => {
  filterHighPriority()
  const gate = deferred()
  const { signals, patches } = await openProject(false, gate.promise)
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText('Subscribe'))
  await act(async () => { await vi.advanceTimersByTimeAsync(29_999) })
  expect(signals[0].aborted).toBe(false)
  await act(async () => { await vi.advanceTimersByTimeAsync(1) })
  expect(signals[0].aborted).toBe(true)
  expect(error).toHaveBeenCalledWith('Could not load issue')
  fireEvent.click(screen.getByText('Prioritize'))
  gate.release()
  await flush()
  expect(patches.map(patch => patch.change)).toEqual([{ priority: 1, expectedVersion: 2 }])
})

it.each(['update', 'matching update', 'deletion', 'refresh', 'ID-only update', 'removal', 'batch'])('omits an evicted row after a remote %s in a filtered project', async kind => {
  filterHighPriority()
  const { issues, stream, patches, cache } = await openProject()
  for (const number of [1, 2, 3]) await selectRow(number)
  expect(cache.records().map(issue => issue.id)).toEqual(['row-3'])
  expect(screen.getByText('3 selected')).toBeVisible()
  if (kind === 'refresh') {
    act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace' } })) })
  } else {
    const entity = { ...issues[1], version: 4, ...(kind === 'matching update' ? { title: 'Revised' } : { priority: 4, priorityLabel: 'Low' }) }
    const type = kind === 'deletion' ? 'issue.deleted' : kind === 'batch' ? 'issue.batch_updated' : 'issue.updated'
    const payload = kind === 'batch' ? { issueIds: [entity.id] } : kind === 'removal' ? { removedIssueIds: [entity.id] }
      : kind === 'ID-only update' ? {} : { entity }
    const event = { id: '43', type, aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload }
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  }
  await act(async () => { await vi.advanceTimersByTimeAsync(kind === 'refresh' ? 500 : 100) })
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id).sort()).toEqual(['row-1', 'row-3'])
})

it('checks the selection again after confirming deletion', async () => {
  const { deletes } = await openProject()
  const error = vi.spyOn(toast, 'error')
  const gate = deferred()
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockReturnValue(gate.promise.then(() => true))
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText('Delete selection'))
  expect(confirm).toHaveBeenCalledOnce()
  act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace', issueId: 'row-1' } })) })
  gate.release()
  await flush()
  expect(deletes).toEqual([])
  expect(screen.getByText('1 selected')).toBeVisible()
  expect(error).toHaveBeenCalledExactlyOnceWith('Selection changed. Nothing was deleted.')
})

function filterHighPriority() {
  localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    { id: 'high', field: 'priority', fieldLabel: 'Priority', operator: 'is', value: '2', valueLabel: 'High' },
  ]))
}

it.each([
  ['Subscribe', 'project'],
  ['Subscribe', 'team'],
  ['Subscribe', 'priority'],
])('checks the selected %s row when its %s changes before the detail read', async (action, field) => {
  filterHighPriority()
  const { issues, patches, reads } = await openProject()
  const error = vi.spyOn(toast, 'error')
  await selectRow(1)
  await selectRow(2)
  const row = issues[1]
  const change = field === 'project' ? { project: { ...project, id: 'other' } }
    : field === 'team' ? { team: { ...row.team, id: 'other' } } : { priority: 4 as const }
  issues[1] = { ...row, ...change, version: 3 }
  fireEvent.click(screen.getByText(action))
  await flush()
  expect(reads).toEqual(['row-2'])
  expect(patches.map(patch => patch.id)).toEqual(['row-1'])
  expect(error).toHaveBeenCalledWith('Issue changed in another session')
})

it.each(['team', 'priority'])('omits a filtered label target after its %s changes', async field => {
  filterHighPriority()
  const { issues, stream, patches, batches, reads } = await openProject()
  for (const n of [1, 2, 3]) await selectRow(n)
  const row = issues[1]
  const change = field === 'team' ? { team: { ...row.team, id: 'other' } } : { priority: 4 as const }
  const entity = issues[1] = { ...row, ...change, version: 4 }
  const event = { id: '43', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  const start = reads.length
  await pick('A')
  expect(reads).toHaveLength(start)
  expect(patches).toEqual([])
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-3'], update: add('A') }])
})

it.each([true, false])('keeps a failed copy selected until retry succeeds (clipboard item=%s)', async supported => {
  const { issues } = await openProject()
  class Item {
    data: Record<string, Promise<Blob>>
    constructor(data: Record<string, Promise<Blob>>) { this.data = data }
  }
  const copied: string[] = []
  vi.stubGlobal('ClipboardItem', supported ? Item : undefined)
  Object.assign(navigator, { clipboard: {
    writeText: async (text: string) => { copied.push(text) },
    write: async ([item]: Item[]) => { copied.push(await (await item.data['text/plain']).text()) },
  } })
  const error = vi.spyOn(toast, 'error')
  vi.spyOn(api, 'fetchIssueRecord').mockRejectedValueOnce(new Error('offline'))
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText('Copy descriptions'))
  await flush()
  expect(error).toHaveBeenCalledExactlyOnceWith('Could not load issue')
  expect(copied).toEqual([])
  expect(screen.queryByText('2 selected')).toBeInTheDocument()
  fireEvent.click(screen.getByText('Copy descriptions'))
  await flush()
  expect(copied).toEqual([issues.slice(0, 2).map(issue => issue.description).join('\n\n')])
  expect(screen.queryByText('2 selected')).toBeNull()
})

it.each(['visible', 'loaded', 'excluded'])('checks membership after a remote edit sorted by last update (%s)', async kind => {
  filterHighPriority()
  localStorage.setItem(`flow:project:${project.id}:issues:display`, JSON.stringify({ ordering: 'updated' }))
  const { issues, pages, stream, cache } = await openProject(false, undefined, undefined, kind)
  await selectRow(2)
  if (kind === 'loaded') {
    fireEvent.click(screen.getByText('Scroll'))
    await flush()
    expect(screen.getByText('Task 3')).toBeVisible()
  }
  expect(cache.records().some(row => row.id === 'row-2')).toBe(true)
  const entity = { ...issues[1], version: 4, updatedAt: new Date().toISOString(), priority: kind === 'excluded' ? 4 as const : 2 as const }
  pages[1] = kind === 'excluded' ? pages[2] : entity
  const event = { id: '44', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: entity.updatedAt, payload: { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(Boolean(screen.queryByText('1 selected'))).toBe(kind !== 'excluded')
  await act(async () => { await vi.advanceTimersByTimeAsync(500) })
  await flush()
  expect(Boolean(screen.queryByText('1 selected'))).toBe(kind !== 'excluded')
})

it.each(['ID', 'batch IDs', 'summary', 'summary with unchanged sort key', 'summary without project'])('waits for the cached page to answer after receiving only %s', async kind => {
  filterHighPriority()
  const { issues, pages, stream } = await openProject()
  await selectRow(2)
  const stays = kind === 'batch IDs' || kind === 'summary without project'
  pages[1] = stays ? { ...pages[1], version: 4, title: 'Refreshed' } : pages[2]
  const row = issues[1]
  if (kind === 'ID') {
    act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace', issueId: row.id } })) })
  } else {
    const entity = { ...row, version: 4, isSummary: true, priority: kind === 'summary' ? 4 : row.priority,
      project: kind === 'summary without project' ? undefined : row.project }
    const batch = kind === 'batch IDs'
    const event = { id: '45', type: batch ? 'issue.batch_updated' : 'issue.updated', aggregateId: row.id,
      actorId: teammate.id, createdAt: new Date().toISOString(), payload: batch ? { issueIds: [row.id] } : { entity } }
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
    await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  }
  expect(screen.queryByText('1 selected')).toBeInTheDocument()
  await act(async () => { await vi.advanceTimersByTimeAsync(500) })
  await flush()
  expect(screen.getByText(stays ? 'Refreshed' : 'Task 3')).toBeVisible()
  expect(Boolean(screen.queryByText('1 selected'))).toBe(stays)
})

it.each([true, false])('keeps a selection after editing its priority only while it matches (filtered=%s)', async filtered => {
  if (filtered) filterHighPriority()
  const { patches } = await openProject()
  await selectRow(1)
  fireEvent.click(screen.getByRole('combobox', { name: 'High Priority' }))
  fireEvent.click(screen.getByRole('option', { name: /Urgent/ }))
  await flush()
  expect(patches).toEqual([{ id: 'row-1', change: { priority: 1, expectedVersion: 1 } }])
  expect(Boolean(screen.queryByText('1 selected'))).toBe(!filtered)
})

it.each([
  ['milestone', { projectMilestoneId: 'm2' }],
  ['status', { state: backlog }],
  ['assignee', { assignee: teammate }],
  ['label', { labels: [label] }],
  ['cycle', { cycleId: undefined }],
  ['project', { project: undefined }],
  ['summary', { isSummary: true, projectMilestoneId: 'm2' }],
  ['batch', {}],
] as const)('excludes a cached row after its %s changes', async (field, change) => {
  localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    ['status', started.id], ['assignee', teammate.id], ['labels', label.id, 'extra'], ['cycle', 'cycle-1'],
  ].map(([field, value, ...rest]) => ({
    id: field, field, fieldLabel: field, value, valueLabel: value,
    operator: field === 'assignee' ? 'isNot' : field === 'labels' ? 'includesAll' : 'is',
    values: [value, ...rest].map(value => ({ value, valueLabel: value })),
  }))))
  const { issues, cache, stream, patches } = await openProject(false, undefined, undefined, 'filtered')
  expect(screen.getByLabelText('Clear milestone filter')).toBeVisible()
  await selectRow(1)
  await selectRow(2)
  expect(cache.contains('row-1')).toBe(true)
  expect(screen.getByText('2 selected')).toBeVisible()
  const entity = { ...issues[0], version: 4, ...change }
  const batch = field === 'batch'
  const event = { id: '46', type: batch ? 'issue.batch_updated' : 'issue.updated', aggregateId: entity.id,
    actorId: teammate.id, createdAt: new Date().toISOString(), payload: batch ? { issueIds: [entity.id] } : { entity } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual(['row-2'])
})

it('reloads project totals for an unheld batch and keeps evicted group selections', async () => {
  const { stream, summaries, cache } = await openProject()
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  fireEvent.click(screen.getByText('Scroll'))
  await flush()
  fireEvent.click(screen.getByText('Scroll'))
  await flush()
  expect(cache.contains('row-2')).toBe(false)
  expect(screen.getByText('3 selected')).toBeVisible()
  expect(summaries).toHaveBeenCalledOnce()
  const issueIds = Array.from({ length: 51 }, (_, i) => 'other-' + i)
  const event = { id: '47', type: 'issue.batch_updated', aggregateId: 'batch', actorId: teammate.id, createdAt: new Date().toISOString(), payload: { issueIds } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(500) })
  expect(summaries).toHaveBeenCalledTimes(2)
  expect(screen.queryByText('3 selected')).toBeInTheDocument()
})

it('keeps subscribers on a paged team issue', async () => {
  const { patches, issues } = await openProject(false, undefined, undefined, 'team')
  await selectRow(2)
  issues[1] = { ...issues[1], version: 4 }
  const read = vi.spyOn(api, 'fetchIssueRecord')
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(patches).toEqual([{ id: 'row-2', change: { addedSubscriberIds: [teammate.id] } }])
  expect(issues[1].subscriberIds).toEqual([viewer.id, teammate.id])
  expect(read).not.toHaveBeenCalled()
})

it('keeps the team selection on a refused subscriber change', async () => {
  const { patches, reply, reads } = await openProject(true, undefined, undefined, 'team')
  reply.mockResolvedValueOnce(Response.json({ error: 'Unavailable' }, { status: 403 }))
  const error = vi.spyOn(toast, 'error')
  await selectRow(2)
  fireEvent.click(screen.getByText('Subscribe'))
  await flush()
  expect(error).toHaveBeenCalledWith('Could not update selected issues')
  expect(reads).toEqual([])
  expect(patches).toEqual([{ id: 'row-2', change: { addedSubscriberIds: [teammate.id] } }])
  expect(screen.getByText('1 selected')).toBeVisible()
})

it.each(['team', 'cycle'])('keeps the %s selection on a failed copy', async mode => {
  const { issues } = await openProject(false, undefined, undefined, mode === 'cycle' ? 'cycle-summary' : mode)
  const error = vi.spyOn(toast, 'error')
  vi.stubGlobal('ClipboardItem', undefined)
  const writeText = vi.fn()
  Object.assign(navigator, { clipboard: { writeText } })
  await selectRow(mode === 'cycle' ? 1 : 2)
  vi.spyOn(api, 'fetchIssueRecord').mockRejectedValueOnce(new Error('offline'))
  fireEvent.click(screen.getByText('Copy descriptions'))
  await flush()
  expect(error).toHaveBeenCalledWith('Could not load issue')
  expect(writeText).not.toHaveBeenCalled()
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Copy descriptions'))
  await flush()
  expect(writeText).toHaveBeenCalledWith(issues[mode === 'cycle' ? 0 : 1].description)
  expect(screen.queryByText('1 selected')).toBeNull()
})

it('drops a cached selection when its required label is deleted', async () => {
  localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    { id: 'label', field: 'labels', fieldLabel: 'Label', value: label.id, valueLabel: label.name, operator: 'is' },
  ]))
  const { cache } = await openProject(false, undefined, undefined, 'filtered')
  await selectRow(2)
  fireEvent.click(screen.getByText('Scroll'))
  await flush()
  expect(cache.contains('row-2')).toBe(true)
  expect(screen.getByText('1 selected')).toBeVisible()
  act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace', labelIds: [label.id] } })) })
  expect(screen.queryByText('1 selected')).toBeNull()
})

it.each(['offscreen', 'collapsed', 'moved', 'archived'])('refreshes the %s selection after a delete conflict', async mode => {
  if (mode === 'collapsed') filterHighPriority()
  else localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    { id: 'points', field: 'estimate', fieldLabel: 'Estimate', value: '3', valueLabel: '3', operator: 'is' },
  ]))
  const { cache, issues, reads, deletes, patches } = await openProject(false, undefined, undefined, mode === 'collapsed' ? 'loaded' : 'offscreen')
  const error = vi.spyOn(toast, 'error')
  const gate = deferred()
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockReturnValue(gate.promise.then(() => true))
  await selectRow(1)
  await selectRow(2)
  const index = mode === 'collapsed' ? 1 : 0
  if (mode === 'collapsed') {
    act(() => { window.dispatchEvent(new CustomEvent('flow-issue-query-invalidated', { detail: { workspaceKey: 'workspace', issueIds: ['row-2'] } })) })
    fireEvent.click(screen.getByLabelText('Collapse group'))
    await act(async () => { await vi.advanceTimersByTimeAsync(500) })
  }
  expect(cache.contains(issues[index].id)).toBe(true)
  expect(screen.queryByText(issues[index].title)).toBeNull()
  expect(screen.getByText('2 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Delete selection'))
  expect(confirm).toHaveBeenCalledWith('Delete 2 issues?', expect.anything())
  expect(reads).toEqual([])
  const change = mode === 'collapsed' ? { priority: 4 as const } : mode === 'moved' ? { project: undefined }
    : mode === 'archived' ? { archivedAt: new Date().toISOString() } : { estimate: 5 }
  issues[index] = { ...issues[index], version: 5, ...change }
  gate.release()
  await flush()
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(reads).toEqual([])
  expect(error).toHaveBeenCalledWith('Issue changed in another session')
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual([issues[1 - index].id])
})

it('keeps the selection when a confirmed delete read fails', async () => {
  const { deletes } = await openProject(false, undefined, undefined, 'versionless')
  const error = vi.spyOn(toast, 'error')
  vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  await selectRow(1)
  await selectRow(2)
  vi.spyOn(api, 'fetchIssueRecord').mockRejectedValueOnce(new Error('offline'))
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(deletes).toEqual([])
  expect(error).toHaveBeenCalledWith('Could not load issue')
  expect(screen.getByText('2 selected')).toBeVisible()
})

it.each([1, 2])('clears just the successful priority edits with %i offscreen', async count => {
  const gate = deferred()
  const { patches, cache } = await openProject(false, undefined, gate.promise, 'offscreen')
  const rows = count === 1 ? [2, 3] : [1, 2]
  for (const number of rows) await selectRow(number)
  if (count === 2) {
    fireEvent.click(screen.getByText('Scroll'))
    await flush()
  }
  for (const number of rows) expect(cache.contains('row-' + number)).toBe(true)
  expect(screen.getByText('2 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id).sort()).toEqual(rows.map(number => 'row-' + number))
  if (count === 1) await selectRow(4)
  gate.release()
  await flush()
  if (count === 1) {
    expect(screen.getByText('1 selected')).toBeVisible()
    expect(screen.getByRole('checkbox', { name: 'Select issue' })).toBeChecked()
  } else expect(screen.queryByText('Prioritize')).toBeNull()
})

it.each([0, 1])('checks both displayed versions without an invalidation (edited index %i)', async index => {
  const { issues, reads, deletes, batches } = await openProject()
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  await selectRow(1)
  await selectRow(2)
  issues[index] = { ...issues[index], title: 'Edited elsewhere', version: 9 }
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(reads).toEqual([])
  expect(confirm).toHaveBeenCalledOnce()
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], expectedVersions: { 'row-1': 1, 'row-2': 2 } }])
  expect(screen.getByText('2 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(batches[1]).toEqual({ issueIds: ['row-1', 'row-2'], expectedVersions: { 'row-1': 1, 'row-2': 2, [issues[index].id]: 9 } })
  expect(screen.queryByText('Delete selection')).toBeNull()
})

it('sends a parent and selected child together once for an open confirmation', async () => {
  const gate = deferred()
  const { batches, deletes } = await openProject(false, undefined, undefined, 'nested')
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockReturnValue(gate.promise.then(() => true))
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  gate.release()
  await flush()
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(confirm).toHaveBeenCalledOnce()
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], expectedVersions: { 'row-1': 1, 'row-2': 2 } }])
  expect(screen.queryByText('Delete selection')).toBeNull()
})

it('stops when a project reread still has no version', async () => {
  const { reads, deletes } = await openProject(false, undefined, undefined, 'versionless')
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(confirm).toHaveBeenCalledOnce()
  expect(reads).toEqual(['row-2'])
  expect(deletes).toEqual([])
  expect(error).toHaveBeenCalledExactlyOnceWith('Could not load issue')
  expect(screen.getByText('2 selected')).toBeVisible()
})

it.each([
  'These issues contain too much data to delete at once. Try a smaller selection.',
  'Try a smaller selection to check inherited issue permissions',
  'Issue deletion is limited to 1000 records',
])('shows the reason for a refused deletion and keeps the selection (%s)', async reason => {
  await openProject()
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  vi.spyOn(api, 'batchDeleteIssues').mockRejectedValueOnce(new api.ApiError(reason, 413))
  await selectRow(1)
  await selectRow(2)
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(error).toHaveBeenCalledExactlyOnceWith(reason === 'Issue deletion is limited to 1000 records' ? deleteLimitMessage : reason)
  expect(screen.getByText('2 selected')).toBeVisible()
})

it.each(['priority conflict', 'estimate conflict', 'missing'])('prunes only the offscreen row (%s during deletion)', async kind => {
  if (kind === 'estimate conflict') localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    { id: 'points', field: 'estimate', fieldLabel: 'Estimate', value: '3', valueLabel: '3', operator: 'is' },
  ]))
  else filterHighPriority()
  const { issues, deletes, patches } = await openProject(false, undefined, undefined, 'offscreen')
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  await selectRow(1)
  await selectRow(2)
  expect(screen.queryByText('Task 1')).toBeNull()
  expect(screen.getByText('2 selected')).toBeVisible()
  if (kind !== 'missing') {
    vi.spyOn(api, 'batchDeleteIssues').mockImplementationOnce(async () => {
      issues[0] = { ...issues[0], version: 8, ...(kind === 'estimate conflict' ? { estimate: 5 } : { priority: 4 as const }) }
      throw Object.assign(new api.ApiError('Conflict', 409), { staleIds: ['row-1'] })
    })
  } else {
    issues.shift()
    vi.spyOn(api, 'batchDeleteIssues').mockRejectedValueOnce(new api.ApiError('Missing', 404))
  }
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(deletes).toEqual([])
  expect.soft(error).toHaveBeenCalledExactlyOnceWith(kind === 'missing' ? 'Could not delete issues' : 'Issue changed in another session')
  expect(screen.getByText('1 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Prioritize'))
  await flush()
  expect(patches.map(patch => patch.id)).toEqual(['row-2'])
})

it('opens project confirmation immediately and reads only the unknown version on acceptance', async () => {
  const gate = deferred()
  const { issues, reads, batches } = await openProject(false, undefined, undefined, 'versionless')
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockReturnValue(gate.promise.then(() => true))
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  await selectRow(1)
  await selectRow(2)
  issues[1] = { ...issues[1], version: 4 }
  fireEvent.click(screen.getByText('Delete selection'))
  expect.soft(confirm).toHaveBeenCalledOnce()
  expect.soft(reads).toEqual([])
  expect(batches).toEqual([])
  issues[0] = { ...issues[0], version: 8 }
  issues[1] = { ...issues[1], version: 5 }
  gate.release()
  await flush()
  expect(reads).toEqual(['row-2'])
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], expectedVersions: { 'row-1': 1, 'row-2': 5 } }])
  expect(error).toHaveBeenCalledExactlyOnceWith('Issue changed in another session')
  expect(screen.getByText('2 selected')).toBeVisible()
})

it('allows another confirmation while the first single deletion is pending', async () => {
  const gate = deferred()
  const { deletes } = await openProject(false, undefined, gate.promise)
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValueOnce(true).mockResolvedValue(false)
  await selectRow(1)
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  fireEvent.click(screen.getByText('Clear selection'))
  await selectRow(2)
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  gate.release()
  await flush()
  expect(confirm).toHaveBeenCalledTimes(2)
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(screen.getByText('1 selected')).toBeVisible()
})

it('sends exactly one request for 100 versioned project issues', async () => {
  const gate = deferred()
  const { batches, issues } = await openProject(false, undefined, gate.promise, 'hundred')
  vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  expect(screen.getByText('100 selected')).toBeVisible()
  const requests = vi.spyOn(globalThis, 'fetch')
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  const sent = requests.mock.calls.map(([url, init]) => [url, init?.method])
  gate.release()
  await flush()
  expect(sent).toEqual([['/api/issue-records/batch/delete', 'POST']])
  expect(batches).toEqual([{ issueIds: issues.map(issue => issue.id), expectedVersions: Object.fromEntries(issues.map(issue => [issue.id, issue.version])) }])
  expect(screen.queryByText('Delete selection')).toBeNull()
})

it('reconfirms the nested group after a teammate deletes a selected issue during confirmation', async () => {
  const { stream, batches, deletes, reads } = await openProject(false, undefined, undefined, 'nested')
  const gate = deferred()
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockReturnValueOnce(gate.promise.then(() => true)).mockResolvedValue(true)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  expect(screen.getByText('3 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Delete selection'))
  expect(confirm).toHaveBeenCalledOnce()
  const event = { id: '48', type: 'issue.deleted', aggregateId: 'row-3', actorId: teammate.id, createdAt: new Date().toISOString(), payload: { issueIds: ['row-3'] } }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(80) })
  expect(screen.getByText('2 selected')).toBeVisible()
  gate.release()
  await flush()
  expect(error).toHaveBeenCalledExactlyOnceWith('Selection changed. Nothing was deleted.')
  expect(deletes).toEqual([])
  expect(screen.getByText('2 selected')).toBeVisible()
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(confirm).toHaveBeenCalledTimes(2)
  expect(deletes).toEqual(['/api/issue-records/batch/delete'])
  expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], expectedVersions: { 'row-1': 1, 'row-2': 2 } }])
  expect(reads).toEqual([])
  expect(screen.queryByText('Delete selection')).toBeNull()
})

it('keeps the selection without rereading issues when the server lacks batch deletion', async () => {
  const { reads, deletes } = await openProject(false)
  vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  await selectRow(1)
  await selectRow(2)
  const fetch = vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(new Response(null, { status: 404 }))
  fireEvent.click(screen.getByText('Delete selection'))
  await flush()
  expect(fetch.mock.calls[0][0]).toBe('/api/issue-records/batch/delete')
  expect(error).toHaveBeenCalledExactlyOnceWith('Could not delete issues')
  expect(screen.getByText('2 selected')).toBeVisible()
  expect(reads).toEqual([])
  expect(deletes).toEqual([])
})

const add = (id: string) => ({ addedLabelIds: [id] })
const remove = (id: string) => ({ removedLabelIds: [id] })
async function pick(value: string) {
  fireEvent.click(screen.getByText(value === '-' ? 'Remove all labels' : 'Pick ' + value))
  await flush()
}

it.each([
  ['ABC', [add('A'), add('B'), add('C')], [label.id, 'A', 'B', 'C']],
  ['AAA', [add('A'), remove('A'), add('A')], [label.id, 'A']],
  ['ABB', [add('A'), add('B'), remove('B')], [label.id, 'A']],
  ['A-B', [add('A'), { clearLabels: true }, add('B')], ['B']],
] as const)('keeps each choice in %s while the first reply is pending', async (keys, changes, expected) => {
  const gate = deferred()
  const { issues, patches } = await openProject(false, undefined, gate.promise)
  await selectRow(1)
  for (const key of keys) await pick(key)
  expect(patches).toHaveLength(1)
  gate.release()
  await flush()
  expect(patches.map(item => item.change)).toEqual(changes)
  expect(issues[0].labels.map(item => item.id)).toEqual(expected)
  expect(screen.queryByText('1 selected')).toBeNull()
})

const separate = () => Response.json({ error: 'Separate edits', code: 'SEPARATE_EDITS_REQUIRED' }, { status: 409 })
it.each(['Label', 'Subscribe'].flatMap(action => ['lost', 'truncated', 'partial'].map(reply => [action, reply])))(
  'reconciles %s on both rows after reconnect with a %s batch reply', async (action, reply) => {
    localStorage.setItem(`flow:project:${project.id}:issues:display`, JSON.stringify({ properties: ['labels'] }))
    const { cache, batches, issues, patches } = await openProject(false, undefined, undefined, 'loaded')
    await selectRow(1)
    await selectRow(2)
    const serve = globalThis.fetch
    let online = true, blocked = 0
    Object.defineProperty(navigator, 'onLine', { get: () => online })
    const writes: string[] = []
    vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
      const batch = url === '/api/issue-records/batch'
      if (batch || init.method === 'PATCH') writes.push(url)
      if (!online) {
        if (new URL(url, location.origin).searchParams.has('filter')) blocked++
        throw new TypeError('Failed to fetch')
      }
      const result = await serve(url, init)
      if (!batch) return result
      online = false
      window.dispatchEvent(new Event('offline'))
      if (reply === 'lost') throw new TypeError('Failed to fetch')
      if (reply === 'truncated') return new Response((await result.text()).slice(0, -1), { status: 200 })
      return Response.json((await result.json()).slice(0, 1))
    })
    fireEvent.click(screen.getByText(action))
    await flush()
    await act(async () => { await vi.advanceTimersByTimeAsync(5000) })
    expect(blocked).toBeGreaterThan(0)
    online = true
    await act(async () => {
      window.dispatchEvent(new Event('online'))
      await vi.advanceTimersByTimeAsync(2000)
    })
    const update = action === 'Label' ? add('extra') : { addedSubscriberIds: [teammate.id] }
    expect(batches).toEqual([{ issueIds: ['row-1', 'row-2'], update }])
    expect(writes).toEqual(['/api/issue-records/batch'])
    expect(patches).toEqual([])
    for (const issue of issues.slice(0, 2)) {
      const row = cache.records().find(item => item.id === issue.id)
      expect(row?.version).toBe(issue.version)
      if (action === 'Label') expect(row?.labels.map(item => item.id)).toEqual([label.id, 'extra'])
      else expect(row?.subscriberIds).toEqual([viewer.id, teammate.id])
    }
    expect(screen.queryByText(/^\d+ selected$/)).toBeNull()
    expect(screen.getByText('Task 2')).toBeVisible()
    if (action === 'Label') expect(screen.getByLabelText(/Change labels.*Extra/)).toBeVisible()
    fireEvent.click(screen.getByText('Previous row'))
    expect(screen.getByText('Task 1')).toBeVisible()
    if (action === 'Label') expect(screen.getByLabelText(/Change labels.*Extra/)).toBeVisible()
    else {
      await selectRow(1)
      await selectRow(2)
      expect(calls.bar).toHaveBeenLastCalledWith(['row-1', 'row-2'].map(id =>
        expect.objectContaining({ id, subscriberIds: [viewer.id, teammate.id] })))
    }
  })

it.each(['unconfirmed', 'timeout'])('keeps only the unmatched issue selected after a batch (%s)', async mode => {
  const error = vi.spyOn(toast, 'error')
  const { issues, reply, batches, patches } = await openProject(false, undefined, undefined, 'loaded')
  await selectRow(1)
  await selectRow(2)
  reply.mockImplementationOnce(async () => {
    issues[0].labels.push({ ...label, id: 'A', name: 'A', groupId: undefined })
    issues[0].version++
    if (mode === 'timeout') return new Promise<Response>(() => {})
    return Response.json({ code: 'write_unconfirmed' }, { status: 503 })
  })
  await pick('A')
  if (mode === 'timeout') await act(async () => { await vi.advanceTimersByTimeAsync(31_000) })
  expect(error).toHaveBeenCalledExactlyOnceWith('The server could not confirm this change. It may have been saved.')
  expect(screen.getByText('1 selected')).toBeVisible()
  await pick('B')
  expect(batches).toHaveLength(1)
  expect(patches).toEqual([{ id: 'row-2', change: add('B') }])
})

it('keeps all ten pages selected after a refusal during an earlier positive check', async () => {
  const gate = deferred(), last = deferred()
  const { issues, batches, stream, reply, pages } = await openProject(false, undefined, gate.promise, 'large1000', 100)
  const list = api.listIssueRecords, chunks: number[] = []
  vi.spyOn(api, 'listIssueRecords').mockImplementation(async (...args) => {
    const page = await list(...args)
    if (args[0]?.filter?.field === 'id') {
      chunks.push(page.items.length)
      if (chunks.length === 2) await last.promise
    }
    return page
  })
  const select = async () => {
    fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
    fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
    await flush()
    expect(screen.queryByText('1000 selected')).toBeVisible()
  }
  await select()
  await pick('A')
  const event = { id: '41', type: 'issue.shared', aggregateId: 'elsewhere', actorId: teammate.id, createdAt: new Date().toISOString(), payload: {} }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  gate.release()
  await flush()
  expect(chunks).toEqual([500, 500])
  pages.splice(0, pages.length, ...issues)
  await select()
  reply.mockImplementation(async () => Response.json({}, { status: 403 }))
  await pick('A')
  const removal = { issueIds: issues.map(row => row.id), update: remove('A') }
  expect(batches[1]).toEqual(removal)
  expect(screen.queryByText('1000 selected')).toBeVisible()
  const requests = vi.spyOn(globalThis, 'fetch')
  last.release()
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect.soft(document.querySelector('output')?.textContent).toBe('1000 selected')
  expect.soft(requests.mock.calls.filter(([url]) => String(url).includes('/groups'))).toHaveLength(0)
  await pick('A')
  expect((batches[2] as { issueIds: string[] }).issueIds).toHaveLength(1000)
  expect(batches[2]).toEqual(removal)
  expect(chunks).toEqual([500, 500])
})

it('ends a timeout check between chunks when permissions change', async () => {
  const { stream, reply } = await openProject(false, undefined, undefined, 'large501')
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  const gate = deferred(), chunks: number[] = []
  const list = api.listIssueRecords
  vi.spyOn(api, 'listIssueRecords').mockImplementation(async (...args) => {
    const page = await list(...args)
    if (args[0]?.filter?.field === 'id') {
      chunks.push(page.items.length)
      await gate.promise
    }
    return page
  })
  reply.mockImplementationOnce(() => new Promise<Response>(() => {}))
  await pick('A')
  await act(async () => { await vi.advanceTimersByTimeAsync(31_000) })
  expect(chunks).toEqual([500])
  const event = { id: '41', type: 'issue.permissions_updated', actorId: teammate.id, createdAt: new Date().toISOString(), payload: {} }
  act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
  await act(async () => { await vi.advanceTimersByTimeAsync(1) })
  gate.release()
  await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
  expect(chunks).toEqual([500])
})

it.each([2, 501])('keeps a newer refusal selected across the last timeout read of %i issues', async size => {
  const { issues, reply, batches, patches } = await openProject(false, undefined, undefined, 'large' + size)
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  const last = deferred(), refusal = deferred()
  const chunks: number[] = []
  const list = api.listIssueRecords
  vi.spyOn(api, 'listIssueRecords').mockImplementation(async (...args) => {
    const page = await list(...args)
    if (args[0]?.filter?.field === 'id') {
      chunks.push(page.items.length)
      if (page.items.at(-1)?.id === issues.at(-1)?.id) await last.promise
    }
    return page
  })
  reply.mockImplementationOnce(async () => {
    for (const row of issues) {
      row.labels.push({ ...label, id: 'A', name: 'A', groupId: undefined })
      row.version++
    }
    return new Promise<Response>(() => {})
  }).mockImplementationOnce(async () => {
    if (size === 501) await refusal.promise
    return Response.json({}, { status: 403 })
  })
  await pick('A')
  await act(async () => { await vi.advanceTimersByTimeAsync(31_000) })
  expect(chunks).toEqual(size === 501 ? [500, 1] : [2])
  await pick('B')
  expect(batches).toHaveLength(2)
  last.release()
  await flush()
  refusal.release()
  await flush()
  expect(screen.queryByText(size + ' selected')).toBeVisible()
  await pick('C')
  expect(batches.at(-1)).toEqual({ issueIds: issues.map(row => row.id), update: add('C') })
  expect(patches).toHaveLength(0)
})

it('checks the missing subscriber result while keeping queued label choices on both rows', async () => {
  const gate = deferred()
  const { issues, reply, batches, patches } = await openProject()
  const error = vi.spyOn(toast, 'error')
  reply.mockImplementationOnce(async () => {
    await gate.promise
    for (const row of issues.slice(0, 2)) {
      row.subscriberIds = [viewer.id, teammate.id]
      row.version++
    }
    return Response.json([issues[0]])
  })
  await selectRow(1)
  await selectRow(2)
  const requests = vi.spyOn(globalThis, 'fetch')
  fireEvent.click(screen.getByText('Subscribe'))
  await pick('A')
  await pick('A')
  expect(batches).toHaveLength(1)
  gate.release()
  await flush()
  expect(reply.mock.calls.map(([, input]) => input)).toEqual([{ addedSubscriberIds: [teammate.id] }, add('A'), remove('A')])
  expect(error).toHaveBeenCalledExactlyOnceWith('The server could not confirm this change. It may have been saved.')
  const filters = requests.mock.calls.map(([url]) => new URL(String(url), location.origin).searchParams.get('filter'))
  expect(filters.some(filter => filter && JSON.parse(filter).field === 'id' && JSON.parse(filter).values.join() === 'row-2')).toBe(true)
  expect(screen.getByText('1 selected')).toBeVisible()
  await pick('B')
  expect(patches).toEqual([{ id: 'row-2', change: add('B') }])
})

it.each([['row-1', true], ['row-2', false]] as const)('keeps only %s selected after its first pick fails (failure first=%s)', async (failed, first) => {
  const gate = deferred()
  const { issues, reply, batches, patches } = await openProject()
  reply.mockImplementation(async (id, change) => {
    if (id === 'batch') return separate()
    if (change.addedLabelIds?.includes('A')) {
      if ((id === failed) !== first) await gate.promise
      if (id === failed) return Response.json({ error: 'Invalid' }, { status: 400 })
    }
  })
  const error = vi.spyOn(toast, 'error')
  await selectRow(1)
  await selectRow(2)
  await pick('A')
  await pick('B')
  gate.release()
  await flush()
  expect(batches).toHaveLength(2)
  expect(patches).toHaveLength(4)
  expect(issues.slice(0, 2).map(issue => issue.labels.map(item => item.id))).toEqual(
    issues.slice(0, 2).map(issue => issue.id === failed ? [label.id, 'B'] : [label.id, 'A', 'B']))
  expect(error).toHaveBeenCalledOnce()
  expect(screen.getByText('1 selected')).toBeVisible()
  await pick('C')
  expect(patches.at(-1)).toEqual({ id: failed, change: add('C') })
})

it.each([true, false])('keeps a concurrent label after closing the selection (realtime=%s)', async live => {
  const gate = deferred()
  const { issues, stream, patches } = await openProject(false, undefined, gate.promise)
  await selectRow(1)
  await pick('A')
  fireEvent.click(screen.getByText('Clear selection'))
  const entity = issues[0] = { ...issues[0], version: 2, labels: [label, { ...label, id: 'C', name: 'C', groupId: undefined }] }
  if (live) {
    const event = { id: '41', type: 'issue.updated', aggregateId: entity.id, actorId: teammate.id, createdAt: new Date().toISOString(), payload: { entity } }
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: event.id }, vi.fn<realtime.RealtimeAcknowledge>()))
    await flush()
  }
  gate.release()
  await flush()
  expect(patches.map(item => item.change)).toEqual([add('A')])
  expect(issues[0].labels.map(item => item.id)).toEqual([label.id, 'A', 'C'])
})

it('keeps the confirmed filtered row while its removal is pending', async () => {
  localStorage.setItem(`flow:project:${project.id}:issues:filters`, JSON.stringify([
    { id: 'label', field: 'labels', fieldLabel: 'Label', value: 'extra', valueLabel: 'Extra', operator: 'is' },
  ]))
  const gate = deferred()
  const { patches, cache } = await openProject(false, undefined, gate.promise, 'filtered')
  await selectRow(1)
  fireEvent.click(screen.getByRole('button', { name: 'Label' }))
  await flush()
  expect(screen.getByText('Task 1')).toBeVisible()
  expect(cache.records()[0].labels.map(item => item.id)).toContain('extra')
  gate.release()
  await flush()
  expect(patches).toEqual([{ id: 'row-1', change: remove('extra') }])
})

it('does not start separate edits after sign-out', async () => {
  const gate = deferred()
  const { reply, patches, batches } = await openProject(false, undefined, gate.promise)
  reply.mockResolvedValueOnce(separate())
  await selectRow(1)
  await selectRow(2)
  await pick('A')
  await pick('B')
  act(() => clearSessionCaches(viewer.id))
  gate.release()
  await flush()
  expect(batches).toHaveLength(1)
  expect(patches).toEqual([])
})

it.each([300, 1000, 1001])('checks the label request limit for %i paged issues', async size => {
  const gate = deferred()
  const { batches, issues, patches, reads } = await openProject(false, undefined, gate.promise, 'large' + size)
  fireEvent.contextMenu(screen.getByLabelText('Collapse group'))
  fireEvent.click(screen.getByRole('menuitem', { name: 'Select all in group' }))
  await flush()
  expect(screen.getByText(size + ' selected')).toBeVisible()
  const requests = vi.spyOn(globalThis, 'fetch')
  calls.bar.mockClear()
  calls.list.mockClear()
  await pick('A')
  const sent = requests.mock.calls.map(([url, init]) => [url, init?.method])
  const counts = [reads.length, patches.length, batches.length, calls.bar.mock.calls.length, calls.list.mock.calls.length]
  gate.release()
  await flush()
  if (size > 1000) {
    expect(sent).toEqual([])
    expect(screen.getByText(size + ' selected')).toBeVisible()
    return
  }
  expect(sent).toEqual([['/api/issue-records/batch', 'POST']])
  expect(counts).toEqual([0, 0, 1, 0, 0])
  expect(batches).toEqual([{ issueIds: issues.map(issue => issue.id), update: add('A') }])
})

it('keeps only surviving issues selected after a label batch reports a missing issue', async () => {
  const { issues, pages, patches, reply, cache } = await openProject(false, undefined, undefined, 'loaded')
  const error = vi.spyOn(toast, 'error')
  await selectRow(1)
  await selectRow(2)
  issues.splice(1, 1)
  pages.splice(1, 1)
  reply.mockResolvedValueOnce(Response.json({ error: 'Issue not found' }, { status: 404 }))
  await pick('A')
  expect(error).toHaveBeenCalledWith('Could not update selected issue labels')
  expect(screen.queryByText('2 selected')).toBeNull()
  expect(screen.getByText('1 selected')).toBeVisible()
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(cache.contains('row-2')).toBe(false)
  expect(screen.queryByText('Task 2')).toBeNull()
  await pick('B')
  expect(patches).toEqual([{ id: 'row-1', change: add('B') }])
  expect(issues[0].labels.map(item => item.id)).toEqual([label.id, 'B'])
})

it.each([1, 2])('bounds the whole label retry and reads back the selection for %i issues', async count => {
  const { patches, batches, reply, issues } = await openProject()
  const error = vi.spyOn(toast, 'error')
  const gate = deferred()
  const targets = issues.slice(0, count)
  const old = Response.json(count === 1 ? targets[0] : targets)
  reply.mockResolvedValueOnce(unsupportedLabel()).mockImplementationOnce(async () => {
    await gate.promise
    return old
  })
  for (let i = 1; i <= count; i++) await selectRow(i)
  await pick('A')
  await act(async () => { await vi.advanceTimersByTimeAsync(3100) })
  await pick('B')
  expect(patches.length + batches.length).toBe(2)
  const requests = vi.spyOn(globalThis, 'fetch')
  await act(async () => { await vi.advanceTimersByTimeAsync(27000) })
  expect(reply.mock.calls.map(([, input]) => input)).toEqual([add('A'), add('A'), add('B')])
  expect(error).toHaveBeenCalledExactlyOnceWith('The server could not confirm this change. It may have been saved.')
  expect(requests.mock.calls.some(([url]) => {
    const filter = new URL(String(url), location.origin).searchParams.get('filter')
    return filter && JSON.parse(filter).field === 'id'
  })).toBe(true)
  gate.release()
  await flush()
  expect(targets.map(row => row.labels.map(item => item.id))).toEqual(Array(count).fill([label.id, 'B']))
  expect(screen.getByText(count + ' selected')).toBeVisible()
})

it('keeps the intent when an updated peer accepts the retry', async () => {
  const { patches, reads, reply, issues } = await openProject()
  await selectRow(2)
  issues[1].version = 8
  reply.mockResolvedValueOnce(unsupportedLabel())
  await pick('A')
  await act(async () => { await vi.advanceTimersByTimeAsync(11000) })
  expect(reads).toEqual([])
  expect(patches.map(item => item.change)).toEqual([add('A'), add('A')])
  expect(issues[1].labels.map(item => item.id)).toEqual([label.id, 'A'])
})

it.each([400, 409, 503])('does not repeat a batch after a different %s response', async status => {
  const { patches, batches, reply } = await openProject()
  await selectRow(1)
  await selectRow(2)
  reply.mockResolvedValueOnce(Response.json({ error: 'Unsupported field "other"' }, { status }))
  await pick('A')
  expect(batches).toHaveLength(1)
  expect(patches).toEqual([])
  expect(screen.getByText('2 selected')).toBeVisible()
})

it.each([1, 2])('retries only the unsupported label choice for %i issues and keeps the refused selection', async count => {
  const { patches, batches, reads, reply, issues } = await openProject()
  const error = vi.spyOn(toast, 'error')
  for (let i = 1; i <= count; i++) await selectRow(i)
  reply.mockImplementation(async () => unsupportedLabel())
  await pick('A')
  await act(async () => { await vi.advanceTimersByTimeAsync(11000) })
  const ids = issues.slice(0, count).map(row => row.id)
  expect(reads).toEqual([])
  expect(patches).toEqual(count === 1 ? Array(4).fill({ id: ids[0], change: add('A') }) : [])
  expect(batches).toEqual(count === 2 ? Array(4).fill({ issueIds: ids, update: add('A') }) : [])
  expect(screen.getByText(count + ' selected')).toBeVisible()
  expect(error).toHaveBeenCalledExactlyOnceWith('Could not update selected issue labels')
  reply.mockResolvedValue(undefined)
  await pick('A')
  expect(reply.mock.calls.at(-1)?.[1]).toEqual(add('A'))
  expect(screen.queryByText(count + ' selected')).toBeNull()
})
