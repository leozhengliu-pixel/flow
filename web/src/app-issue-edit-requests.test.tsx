import { act, cleanup, fireEvent, render, renderHook, screen } from '@testing-library/react'
import { Fragment, type ReactNode } from 'react'
import { Link, MemoryRouter } from 'react-router-dom'
import { afterEach, beforeAll, expect, it, vi } from 'vitest'
import App from './App'
import * as dialogs from '@/components/ui/action-dialog-service'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { useCycleGraph } from '@/components/cycles/use-cycle-graph'
import { ActivityTimeline } from '@/components/activity/activity-timeline'
import { I18nProvider } from '@/i18n/i18n'
import { cyclePath, issuePath, myIssuesPath, teamIssuesPath } from '@/lib/app-routes'
import { INBOX_STATE_CAPABILITY, inboxUnread } from '@/lib/inbox-unread'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import * as store from '@/lib/local-store-db'
import type { LocalStoreAuthority } from '@/lib/local-store-model'
import type { LocalSlice } from '@/lib/local-store-slice-model'
import * as resume from '@/lib/local-store-resume'
import type { OutboxEdit, OutboxOutcome } from '@/lib/local-store-outbox-model'
import type { IssueUpdateInput } from '@/types/flow'
import { connectLocalOutbox, queueDurableIssueEdit } from '@/lib/local-store-outbox'
import { resetIssueMutationQueue } from '@/lib/issue-mutation-queue'
import { toast } from '@/lib/toast'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { CycleDetailPage, DetailPane, IssueExplorerPage, MyIssuesPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import * as workspaceStore from '@/store/workspace-store'
import { completed, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import type { ActivityEvent, BootstrapData, Comment, Issue, WorkflowState } from '@/types/flow'

vi.mock('@/lib/route-pages', async original => ({
  ...await original<typeof import('@/lib/route-pages')>(),
  AuthTokenPage: ({ onAuthenticated }: { onAuthenticated: (session: { user: typeof viewer }, path: string) => void }) =>
    <button onClick={() => onAuthenticated({ user: teammate }, '/workspace/my-issues')}>Sign in</button>,
}))

// Mount the first page in each populated group, including the board columns.
vi.mock('react-virtuoso', async original => ({
  ...await original<typeof import('react-virtuoso')>(),
  GroupedVirtuoso: ({ groupCounts, groupContent, itemContent }: {
    groupCounts: number[]; groupContent: (group: number) => ReactNode; itemContent: (index: number, group: number) => ReactNode
  }) => groupCounts.map((count, group) => <Fragment key={group}>
    {groupContent(group)}
    {count > 0 && itemContent(groupCounts.slice(0, group).reduce((sum, n) => sum + n, 0), group)}
  </Fragment>),
  Virtuoso: ({ totalCount, data, itemContent }: {
    totalCount?: number; data?: unknown[]; itemContent: (index: number, item?: unknown) => ReactNode
  }) => data ? data.map((item, i) => <Fragment key={i}>{itemContent(i, item)}</Fragment>) : totalCount ? itemContent(0) : null,
}))

beforeAll(async () => {
  await Promise.all([DetailPane, MyIssuesPage, IssueExplorerPage, CycleDetailPage].map(page => page.preload()))
})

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

async function advance(ms: number) {
  await act(async () => { await vi.advanceTimersByTimeAsync(ms) })
}

function stubLocalStore(data: BootstrapData, authority: LocalStoreAuthority, local: boolean) {
  const workspaceKey = data.workspace.urlKey
  let meta: store.LocalMeta | undefined = local ? {
    ...authority, workspaceKey, schema: 2, build: 'fixture', baseline: 'saved',
    bootstrapAt: 0, lastAccessAt: 0, fullCollections: ['issue'], bytes: 0,
    resume: { schema: 2, revision: `4:${authority.head}`, eventCursor: authority.head, issueCount: 3, issueFingerprint: 0 },
  } : undefined
  // Stand in for disk only. Preserve the retained list when the cycle
  // bootstrap tries to seed a shadow over it (LocalStoreDB.seed).
  let slice: LocalSlice<unknown> | undefined
  const shadowWrites: unknown[] = []
  const db = {
    readSlice: async () => ({ meta, slice }),
    writeSlice: async (value: LocalSlice<unknown>) => { slice = value },
    valid: true, close() {}, shareSliceReads() {}, rememberHead() {},
    pendingEdits: async () => [], appendEdit: async () => true,
    readMeta: async () => meta, readRows: async () => undefined, readIssueChunk: async () => undefined,
    writeWithinBudget: async (_growth: number, write: (budget: number) => Promise<store.LocalMeta>) => write(store.LOCAL_STORE_BUDGET),
    seed: async (scope: LocalStoreAuthority, details: store.LocalMeta) => {
      if (!meta?.resume) return meta = { ...details, ...scope, schema: 2 }
    },
    apply: async (old: store.LocalMeta, head: string, bytes: number, writes: unknown[]) => {
      shadowWrites.push(...writes)
      return meta = { ...old, head, bytes }
    },
    applyIssues: async (old: store.LocalMeta, head: string, next: Pick<store.LocalResume, 'revision' | 'eventCursor'>) =>
      meta = { ...old, head, resume: { ...old.resume!, ...next } },
  }
  const disk = db as unknown as store.LocalStoreDB
  vi.spyOn(store.LocalStoreDB, 'open').mockResolvedValue(disk)
  if (local) {
    vi.spyOn(store.LocalStoreDB, 'withRetained').mockImplementation((_scope, work) => work(disk))
    vi.spyOn(store, 'hasLocalStore').mockReturnValue(true)
    vi.spyOn(store, 'retainedLocalHead').mockReturnValue(authority)
    vi.spyOn(store.LocalStoreDB, 'openRetained').mockResolvedValue(disk)
    if (!data.issueCollectionPaged) {
      vi.spyOn(resume, 'loadLocalWorkspace').mockResolvedValue(data)
      vi.spyOn(resume, 'localStoreLoadedWorkspace').mockReturnValue({ checkpoint: meta!, seeded: false })
    }
  }
  return { db, shadowWrites, head: () => meta?.head }
}

const pages = ['issue', 'issue-v2', 'unaffected', 'assigned', 'list', 'board', 'cycle', 'closed'] as const
const cases = pages.flatMap(page => [false, true].flatMap(local =>
  (['none', 'created', 'state'] as const).map(inbox => ({ page, local, inbox }))))

type Batch = { issueIds: string[]; expectedVersions?: Record<string, number>; update: { priority: number } }
type Probe = {
  setupLabels?: (rows: Issue[], data: BootstrapData) => void
  edit?: (id: string, input: IssueUpdateInput, key: string | null) => Promise<Response>
  pending?: OutboxEdit[]
  titleSave?: (body: { title: string }) => Promise<Response>
  recordLabels?: Issue['labels']
  editReply?: (issue: Issue, body: unknown) => Issue
  truncatedGraph?: boolean
  remove?: (body: unknown, workspace: string | null, method?: string) => Promise<Response>
  labelGate?: Promise<void>
  labelWrites?: unknown[]
  missingVersion?: boolean
  switched?: boolean
  versionReadStatus?: number
  refreshSignal?: AbortSignal | null
  preview?: boolean
  singles?: string[]
  batches?: Batch[]; deletedId?: string; visibilityChecks?: number; holdHistory?: Promise<void>; historySignal?: AbortSignal | null; visible?: boolean; failHistory?: boolean; failVisibility?: boolean; failGraph?: boolean }
async function openPage({ page, local, inbox }: typeof cases[number], probe: Probe = {}) {
  const overlay = inbox === 'state'
  vi.useFakeTimers()
  const media = window.matchMedia
  vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...media(query), matches: query === DESKTOP_LAYOUT_QUERY || Boolean(probe.preview && query === '(min-width: 801px)') }))
  vi.stubGlobal('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} })
  vi.stubGlobal('navigator', { language: 'en', userAgent: navigator.userAgent, sendBeacon: vi.fn() })
  const createdAt = '2026-08-03T18:00:00Z'
  vi.setSystemTime(Date.parse(createdAt))
  const cycle = { id: 'cycle-1', name: 'Sprint', teamId: 'team-1', number: 1, status: 'current' as const,
    description: '', startsAt: '2026-08-01T00:00:00Z', endsAt: '2026-08-14T00:00:00Z', capacity: 5,
    resources: [], favorite: false, createdAt, updatedAt: createdAt }
  const todo: WorkflowState = { ...started, id: 'todo', name: 'Todo', type: 'unstarted', position: 0 }
  const mine = page === 'assigned' || page === 'unaffected'
  const row = (number: number, fields: Partial<Issue> = {}) => makeIssue({
    number, id: `issue-${number}`, identifier: `TST-${number}`, title: `Task ${number}`,
    cycleId: mine ? undefined : cycle.id, version: 1, labels: [], ...fields,
  })
  let issue = row(1, { assignee: page === 'unaffected' ? teammate : viewer })
  const rest = [row(2, { state: todo, priority: 1, priorityLabel: 'Urgent' }), row(3)]
  const cycleBoard = page === 'cycle' || page === 'closed'
  const v2 = page === 'issue-v2'
  const detail = page === 'issue' || v2
  const list = !cycleBoard && !detail
  const retainedList = list && local
  const data = makeBootstrap({
    issueCollectionPaged: !retainedList, issues: retainedList ? [issue, ...rest] : [],
    ...(probe.labelGate && { labels: ['Alpha', 'Beta'].map(id => ({ id, name: id, color: '#aaa' })) }),
    members: [], projectTemplates: [], projectRelations: [], agentSessions: [], agentSkills: [], customEmojis: [],
    threadSubscriptions: [], issueSlas: [], slaRules: [], cycles: [cycle], states: [todo, started, completed], teamSettings: {}, cycleSettings: {},
    teamMembers: [{ userId: viewer.id, teamId: cycle.teamId, role: 'member', joinedAt: createdAt }],
    favorites: [], documents: [], reviews: [], drafts: [], savedViews: [], notifications: [],
    integrationConnections: [], comments: {}, userSettings: {}, customers: [], customerRequests: [],
  })
  probe.setupLabels?.([issue, ...rest], data)
  const workspaceKey = data.workspace.urlKey
  const other = { ...data.workspace, id: 'other-id', urlKey: 'other' }
  const team = issue.team.key
  const route = cycleBoard ? cyclePath(workspaceKey, team, cycle) : mine ? myIssuesPath(workspaceKey)
    : list ? teamIssuesPath(workspaceKey, team, 'active') : issuePath(workspaceKey, issue)
  localStorage.setItem(`${workspaceKey}:cycle-view:${cycle.teamId}:display`, '{"layout":"board"}')
  if (probe.preview) localStorage.setItem(`${workspaceKey}:issue-explorer:team:${cycle.teamId}:details`, 'true')
  if (page === 'board') localStorage.setItem(`${workspaceKey}:issue-explorer:team:${cycle.teamId}:active:display`,
    '{"layout":"board","ordering":"importance","nestedSubIssues":false}')

  if (probe.setupLabels) localStorage.setItem(workspaceKey + ':issue-explorer:team:team-1:active:display', JSON.stringify({
    properties: ['labels', 'priority', 'status'], nestedSubIssues: false,
    ...(page === 'board' && { layout: 'board', grouping: 'labelGroup', labelGroupId: 'type', ordering: 'manual', showEmptyGroups: true }),
  }))
  let seq = 40
  const authority = { viewerId: viewer.id, workspaceId: data.workspace.id, authzEpoch: '2', head: String(seq) }
  const stamp = () => ({ revision: `4:${seq}`, eventCursor: String(seq) })
  const capabilities = overlay ? ['sync-v2', INBOX_STATE_CAPABILITY] : ['sync-v2']
  const transaction = () => ({
    seq: String(seq), txId: String(seq), invalidations: [], removals: [],
    upserts: [{ key: { kind: 'issues', id: issue.id }, version: String(seq),
      projection: 'summary', detailStale: true, data: { ...issue, description: undefined, isSummary: true } }],
  })
  const transactions = new Map<number, ReturnType<typeof transaction>>()
  const after: string[] = []
  const disk = stubLocalStore(probe.setupLabels ? structuredClone(data) : data, authority, local)
  if (probe.pending) {
    vi.spyOn(store, 'retainedLocalAuthority').mockReturnValue({ workspaceKey, authzEpoch: '2', token: 'local' })
    const edits = probe.pending, outcomes = new Map<string, OutboxOutcome>()
    Object.assign(disk.db, {
      pendingEdits: async () => [...edits],
      appendEdit: async (edit: OutboxEdit) => { edits.push(edit); return true },
      markEditSent: async (id: string) => {
        const edit = edits.find(edit => edit.id === id)
        if (!edit) return
        const previous = { ...edit }
        edit.sent = true
        return previous
      },
      settleEdit: async (edit: OutboxEdit, outcome: OutboxOutcome) => {
        const index = edits.findIndex(item => item.id === edit.id)
        if (index < 0) return false
        outcomes.set(edit.id, outcome)
        edits.splice(index, 1)
        return true
      },
      editOutcome: async (id: string) => outcomes.get(id),
      clearSettledEdits: async () => {},
    })
  }
  let stream!: realtime.SharedRealtimeOptions
  vi.spyOn(realtime, 'connectSharedRealtime').mockImplementation(options => {
    stream = options
    options.onRole?.('leader')
    return () => {}
  })
  let unreadCount = 0
  const comments: Comment[] = []
  const activities: ActivityEvent[] = []
  const records = '/api/issue-records'
  const changes = '/api/sync/changes'
  const journalKey = changes + (local ? '?mode=issues' : '?surface=local-store')
  const manifest = '/api/sync/manifest'
  const badge = '/api/notifications?limit=1'
  const record = records + '/' + issue.id
  const history = record + '/history'
  const actions = record + '/comment-actions'
  const graph = `/api/cycles/${cycle.id}/graph`
  const groups = records + '/groups'
  let counts: Record<string, number> = {}
  const removed = new Set<string>()
  vi.stubGlobal('fetch', async (url: string, init: RequestInit) => {
    const { pathname: path, searchParams: params } = new URL(url, location.origin)
    if (init.method === 'DELETE') { probe.singles?.push(path); return new Response(null, { status: 204 }) }
    if (path === records + '/batch/delete' && probe.remove) {
      const response = await probe.remove(JSON.parse(String(init.body)), new Headers(init.headers).get('X-Workspace-Key'), init.method)
      if (response.status === 204) for (const id of JSON.parse(String(init.body)).issueIds) removed.add(id)
      if (response.status === 409) issue = { ...issue, version: 7, title: 'Updated first task' }
      return response
    }
    if (new Headers(init?.headers).get('X-Workspace-Key') === other.urlKey) {
      if (path === records + '/bootstrap') return Response.json({ ...data, workspace: other, issues: [], cycles: [] })
      if (path === groups) return Response.json({ groups: [] })
      if (path === records) return Response.json({ items: [], hasMore: false })
      if (url === badge) return Response.json({ unreadCount: 0 })
      return Response.json([])
    }
    let key = path === records || path === manifest ? path : url
    if (path === groups) key = groups + '?groupBy=' + params.get('groupBy')
    if (path === changes && params.get('surface') === 'local-store') {
      key = changes + (params.get('mode') === 'issues' ? '?mode=issues' : '?surface=local-store')
    }
    if (!init?.method || init.method === 'GET') counts[key] = (counts[key] ?? 0) + 1
    if (path === '/api/auth/session') return Response.json({ user: viewer })
    if (path === '/api/account/bootstrap') return Response.json({ viewer: probe.switched ? teammate : viewer, workspaces: [{ workspace: data.workspace }, { workspace: other }] })
    if (path === records + '/bootstrap') return Response.json(probe.switched ? { ...data, viewer: teammate } : data, { headers: { 'X-Flow-Local-Store': JSON.stringify(authority) } })
    if (path === manifest) return Response.json({ schema: 2, ...authority, ...stamp(), head: String(seq),
      core: data, collections: {}, capabilities: params.has('mode') ? ['local-store-issues-v1', ...(probe.batches ? ['local-store-outbox-v1'] : [])] : v2 ? capabilities : [] })
    if (path === changes) {
      const head = String(seq)
      const cursor = params.get('after')!
      after.push(cursor)
      return Response.json({ ...stamp(), head, next: head, authzEpoch: authority.authzEpoch, hasMore: false, resyncRequired: false,
        transactions: [...transactions.values()].filter(tx => Number(tx.seq) > Number(cursor)) })
    }
    if (probe.edit && init.method === 'PATCH' && path.startsWith(records + '/')) {
      return probe.edit(path.split('/').at(-1)!, JSON.parse(String(init.body)), new Headers(init.headers).get('X-Flow-Local-Mutation'))
    }
    if (path === record && init.method === 'PATCH' && probe.labelGate) {
      const change = JSON.parse(String(init.body))
      probe.labelWrites!.push(change)
      await probe.labelGate
      issue = { ...issue, version: issue.version + 1, labels: data.labels.filter(item => change.labelIds?.includes(item.id) ||
        change.addedLabelIds?.includes(item.id) || issue.labels.some(old => old.id === item.id) && !change.removedLabelIds?.includes(item.id)) }
      return Response.json(issue)
    }
    if (path === record && init.method === 'PATCH' && probe.titleSave) return probe.titleSave(JSON.parse(String(init.body)))
    if (path === record && init.method === 'PATCH' && probe.editReply) {
      issue = probe.editReply(issue, JSON.parse(String(init.body)))
      return Response.json(issue)
    }
    if (path === record && probe.versionReadStatus) {
      if (probe.versionReadStatus === 404) probe.deletedId = issue.id
      return Response.json({}, { status: probe.versionReadStatus })
    }
    if (path === records + '/' + issue.identifier || path === record) return probe.visible === false ? Response.json({}, { status: 404 }) : Response.json(probe.recordLabels ? { ...issue, labels: probe.recordLabels } : issue)
    if (path === records + '/visibility') probe.visibilityChecks = (probe.visibilityChecks ?? 0) + 1
    if (path === records + '/visibility' && probe.failVisibility) return Response.json({}, { status: 500 })
    if (path === records + '/visibility') return Response.json({ ids: probe.visible ? [issue.id] : [] })
    if (path === history) {
      if (probe.failHistory) return Response.json({}, { status: 404 })
      probe.historySignal = init.signal
      if (probe.holdHistory) await probe.holdHistory
      return Response.json({ comments, activities })
    }
    if (path === graph && probe.failGraph) return Response.json({}, { status: 404 })
    if (path === actions) return Response.json([])
    if (url === badge) return Response.json({ unreadCount })
    if (path === '/api/notifications/state') return Response.json({ revision: '0', unreadCount: 0, invalidated: false })
    if (path === graph) return Response.json({ cycleId: cycle.id, truncated: probe.truncatedGraph, summary: { scope: 3, completed: 0, started: issue.state.id === started.id ? 2 : 1 },
      days: [], breakdown: { assignees: [], labels: [], projects: [] } })
    if (path === records + '/batch' && probe.batches) {
      const body: Batch = JSON.parse(String(init.body))
      if (!probe.batches.length) issue = { ...issue, priority: 4, priorityLabel: 'Low', version: 2 }
      probe.batches.push(body)
      const selected = [issue, ...rest].filter(row => body.issueIds.includes(row.id))
      const current = selected.filter(row => body.expectedVersions && body.expectedVersions[row.id] !== row.version)
      if (current.length) return Response.json({ code: 'VERSION_CONFLICT', error: 'Conflict', current, staleIds: current.map(row => row.id) }, { status: 409 })
      for (const row of selected) Object.assign(row, body.update, { priorityLabel: 'Medium', version: row.version + 1 })
      return Response.json(selected)
    }
    if (path === records || path === groups) {
      // No sub-issues. A positive hierarchy probe switches My issues to a tree.
      if (params.get('filter')?.includes('hasSubIssues')) return Response.json({ groups: [] })
      if (path === records && JSON.parse(params.get('filter') ?? 'null')?.field === 'id') {
        probe.refreshSignal = init.signal
      }
      const rows = [issue, ...rest].filter(item => !removed.has(item.id) && item.id !== probe.deletedId && (!mine || item.assignee?.id === viewer.id))
      if (probe.recordLabels && rows[0]) rows[0] = { ...rows[0], isSummary: true }
      if (probe.missingVersion && rows[0]?.id === issue.id) rows[0] = { ...rows[0], version: 0 }
      const by = params.get('groupBy')
      const group = (item: Issue) => by === 'cases' ? item.priority === 1 ? 'focus-urgent' : 'focus-active'
        : by === 'none' ? 'all' : item.state.id
      const result = new Map<string, Issue[]>()
      for (const item of rows) result.set(group(item), [...result.get(group(item)) ?? [], item])
      if (path === groups) return Response.json({ groups: Array.from(result, ([value, items]) => ({ value, count: items.length })) })
      return Response.json({ items: params.has('groupValue') ? result.get(params.get('groupValue')!) ?? [] : rows, hasMore: false })
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[route]}>
      <Link to="/auth/token">Switch account</Link>
      <Link to={myIssuesPath(other.urlKey)}>Switch workspace</Link>
      <Link to={myIssuesPath(workspaceKey)}>Local list</Link>
      <Link to={route}>Return to page</Link>
      <Link to={issuePath(workspaceKey, issue)}>Open first issue</Link>
      <I18nProvider><App /></I18nProvider>
    </MemoryRouter>)
  })
  await advance(3000)
  if (page === 'closed') fireEvent.click(screen.getByLabelText('Close cycle details'))
  await advance(500)
  expect(document.body.textContent).toContain(page === 'unaffected' ? 'Task 2' : issue.title)
  if (page === 'unaffected') expect(document.body.textContent).not.toContain(issue.title)
  expect(Boolean(document.querySelector('[aria-label="Issue board"]'))).toBe(cycleBoard || page === 'board')
  if (cycleBoard) expect(Boolean(document.querySelector('[data-cycle-progress]'))).toBe(page === 'cycle')
  if (detail) expect(counts[actions] ?? 0).toBe(0)
  expect(stream).toBeDefined()
  expect(Boolean(stream.localStore?.issueView)).toBe(retainedList)
  expect(stream.url().includes('sync=2')).toBe(v2)
  // Hold the entity stream fixed when testing a recipient capability on a
  // legacy route. Only the extra issue-v2 cases use a synthetic v2 manifest.
  if (overlay && !v2) act(() => inboxUnread.configure({ workspaceKey, viewerId: viewer.id, capabilities }))
  expect(inboxUnread.overlayEnabled(workspaceKey, viewer.id)).toBe(overlay)
  const send = (type: string, payload: unknown, aggregateId = issue.id, actor = teammate.id) => {
    transactions.set(seq, transaction())
    const id = type + seq
    const actorId = type === 'sync.delta' || type.startsWith('notification.') ? undefined : actor
    const event = { id, type, payload, actorId, aggregateId, createdAt: new Date().toISOString() }
    const ack: realtime.RealtimeAcknowledge = vi.fn<(cursor?: string) => void>()
    if (!type.startsWith('notification.')) ack.cursor = String(seq)
    act(() => stream.onMessage({ data: JSON.stringify(event), lastEventId: id }, ack))
    return ack
  }
  // Separate the five observations with quiet periods. Only the burst
  // alternates priority every 200 ms, ten times on the same cached row.
  const measure = async (kind: 'status' | 'priority' | 'order' | 'comment' | 'burst') => {
    counts = {}
    for (let i = 0; i < (kind === 'burst' ? 10 : 1); i++) {
      seq++
      const updatedAt = new Date().toISOString()
      if (kind === 'comment') {
        comments.push({ id: 'comment-1', version: 1, body: 'New reply', createdAt: updatedAt, reactions: {}, user: teammate })
      } else {
        const patch = kind === 'status' ? { state: todo } : kind === 'order' ? { sortOrder: 5 }
          : issue.priority === 1 ? { priority: 2, priorityLabel: 'High' } : { priority: 1, priorityLabel: 'Urgent' }
        issue = { ...issue, ...patch, updatedAt, version: issue.version + 1 }
        if (kind !== 'order') activities[0] = {
          type: 'issue.updated', id: 'activity', actor: teammate, createdAt: updatedAt,
          metadata: kind === 'status' ? { state: todo.name, stateBefore: started.name } : { priority: issue.priorityLabel },
        }
      }
      // In a live batch the separate notification can precede the edit.
      // A cursor replay includes only the durable edit. Exercise both.
      if (kind === 'comment' || inbox === 'created' && kind !== 'order') unreadCount++
      const notice = { id: 'notice-' + seq, recipientId: viewer.id, issueId: issue.id, createdAt: updatedAt, actor: teammate }
      const live = inbox === 'created' && kind !== 'order'
        ? send('notification.created', { entity: notice }, notice.id) : undefined
      const ack = v2 ? send('sync.delta', { schema: 2, authzEpoch: authority.authzEpoch, transaction: transaction() })
        : kind === 'comment' ? send('comment.created', { entity: issue, commentId: comments[0].id })
        : send('issue.updated', { entity: issue })
      const recipient = overlay && kind === 'comment'
        ? send('notification.state', { revision: '1', unreadCount: 1, invalidated: false }, viewer.id) : undefined
      await advance(80)
      await advance(120)
      expect(ack).toHaveBeenCalledOnce()
      if (live) expect(live).toHaveBeenCalledOnce()
      if (recipient) expect(recipient).toHaveBeenCalledOnce()
    }
    // Include deferred refreshes, including the two-second Inbox timer.
    await advance(3000)
    await advance(500)
    return counts
  }
  // Direct detail bypasses shadow seeding. A cycle cannot replace a
  // retained issue list with a paged shadow.
  const journal = list || (detail ? local : !local)
  const shared = (n: number) => ({
    ...(!overlay && { [badge]: inbox === 'created' && n === 10 ? 5 : 1 }),
    ...(journal && { [journalKey]: !local && n === 10 ? 3 : n }),
    ...(detail && { [history]: !v2 && n === 10 ? 3 : n }),
    ...(detail && local && { [manifest]: !v2 && n === 10 ? 3 : n }),
    ...(v2 && { [record]: n, ...(comments.length && { [actions]: n }) }),
  })
  const refresh = (n: number) => ({
    [groups + '?groupBy=' + (mine ? 'cases' : 'status')]: n,
    ...(page !== 'board' && { [groups + '?groupBy=none']: n }),
    [records]: 2 * n,
  })
  counts = {}
  after.length = 0
  function edit(actor = teammate.id, state = issue.state) {
    seq++
    issue = { ...issue, state, version: issue.version + 1, priority: issue.priority === 1 ? 2 : 1, updatedAt: new Date().toISOString() }
    send('issue.updated', { entity: issue }, issue.id, actor)
  }
  function editSecond() {
    seq++
    rest[0] = { ...rest[0], title: 'Second edit', priority: 2, priorityLabel: 'High', version: 2 }
    send('issue.updated', { entity: rest[0] }, rest[0].id)
    rest[0] = { ...rest[0], title: 'Second edit confirmed', version: 3 }
  }
  const revoke = () => act(() => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, force: true, issueId: issue.id } }))
  })
  const changeDates = (dates: Partial<Pick<typeof cycle, 'startsAt' | 'endsAt'>>) => {
    data.cycles[0] = { ...data.cycles[0], ...dates }
    send('team.settings_updated', {}, cycle.teamId)
  }
  const estimation = (estimateCountUnestimated: boolean) => {
    const settings = { teamId: cycle.teamId, timezone: 'Asia/Tokyo', estimateType: 'fibonacci', estimateCountUnestimated } as BootstrapData['teamSettings'][string]
    data.teamSettings[cycle.teamId] = settings
    send('team.settings_updated', { timezone: settings.timezone }, cycle.teamId)
  }
  const confirmStatus = () => {
    seq++
    issue = { ...issue, version: issue.version + 1, statusChangedAt: new Date().toISOString() }
    send('issue.updated', { entity: issue })
  }
  return { counts: () => counts, data, confirmStatus, comments, retainedView: () => stream.localStore?.issueView, connected: (value: boolean) => act(() => stream.onStatus(value)), probe, estimation, changeDates, send, measure, shared, refresh, graph, actions, detail, journal, retainedList, disk,
    unread: () => unreadCount, cursor: () => stream.cursor?.(), head: () => String(seq),
    workspace: () => stream.workspaceKey, edit, editSecond, changeStatus: () => edit(teammate.id, todo), revoke, after,
    unshare: () => send('issue.unshared', {}), reads: (path: string) => counts[path] ?? 0, groups: groups + '?groupBy=status', history }
}

it.each([false, true])('reuses the paged fallback on issue navigation only with a live stream (connected=%s)', async live => {
  const { data, reads, connected } = await openPage({ page: 'list', local: false, inbox: 'none' })
  connected(true)
  if (!live) connected(false)
  data.teams = [{ ...data.teams[0], name: 'Renamed team' }]
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(500)
  expect(reads('/api/issue-records/bootstrap')).toBe(live ? 0 : 1)
  expect(document.body).toHaveTextContent(live ? 'Test team' : 'Renamed team')
})

it.each(['link', 'row'])('keeps fresh issue names on a %s visit until a live rename arrives', async source => {
  const { data, reads, connected, send } = await openPage({ page: 'list', local: false, inbox: 'none' }, { recordLabels: [{ ...label, name: 'Berry' }] })
  connected(true)
  fireEvent.click(source === 'row' ? document.querySelector('[data-issue-row-id="issue-1"]')! : screen.getByText('Open first issue'))
  await advance(500)
  expect(reads('/api/issue-records/bootstrap')).toBe(0)
  const properties = document.querySelector('aside.issue-properties')
  expect.soft(properties).toHaveTextContent('Berry')
  data.labels = [{ ...label, name: 'Blueberry' }]
  send('label.updated', { label: data.labels[0] }, label.id)
  await advance(100)
  expect(properties).toHaveTextContent('Blueberry')
  await advance(1000)
  expect(reads('/api/issue-records/bootstrap')).toBe(1)
  expect(properties).toHaveTextContent('Blueberry')
})

it('keeps newer names from an edit until the matching directory entries change', async () => {
  const editReply = vi.fn((issue: Issue) => ({
    ...issue, title: 'Updated task', version: 2, labels: [{ ...label, name: 'Berry' }, { ...label, id: 'new', name: 'Fresh' }],
    state: { ...started, type: 'completed' as const, name: 'Shipped' }, assignee: { ...viewer, displayName: 'Ari', name: 'Ari' },
  }))
  const { data, send, reads } = await openPage({ page: 'issue', local: false, inbox: 'none' }, { editReply })
  const field = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/react').Editor }
  act(() => { field.editor.commands.setContent('Updated task') })
  await advance(2000)
  expect(editReply).toHaveBeenCalledWith(expect.anything(), { title: 'Updated task', expectedVersion: 1 })
  const properties = document.querySelector('aside.issue-properties')
  expect(properties).toHaveTextContent('Fresh')
  for (const value of ['Berry', 'Shipped', 'Ari']) expect.soft(properties).toHaveTextContent(value)
  data.labels = [{ ...label, name: 'Blueberry' }]
  send('label.updated', { label: data.labels[0] }, label.id)
  await advance(100)
  expect(properties).toHaveTextContent('Blueberry')
  await advance(1000)
  expect(reads('/api/issue-records/bootstrap')).toBe(1)
  expect(properties).toHaveTextContent('Blueberry')
})

it.each(['staging', 'unconfirmed', 'unrelated'])('checks bulk versions according to the local edit in progress (%s)', async state => {
  const batches: Batch[] = []
  const scope = { viewerId: viewer.id, workspaceId: 'workspace-1', workspaceKey: 'workspace' }
  vi.spyOn(store, 'retainedLocalAuthority').mockReturnValue({ workspaceKey: scope.workspaceKey, authzEpoch: '2', token: 'local' })
  await openPage({ page: 'list', local: true, inbox: 'none' }, { batches })
  for (const n of [1, 2]) fireEvent.click(document.querySelector(`[data-issue-row-id="issue-${n}"] [role="checkbox"]`)!)
  fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
  fireEvent.click(screen.getByText('Change priority...'))
  const pending = queueDurableIssueEdit(scope, state === 'unrelated' ? 'issue-3' : 'issue-1', { expectedVersion: 1, priority: 4 })
  if (state !== 'staging') await pending
  fireEvent.click(screen.getByRole('option', { name: 'Medium' }))
  const durable = await pending
  expect(durable).toBeDefined()
  void durable!.acknowledged.catch(() => {})
  await advance(500)
  expect(batches).toHaveLength(1)
  if (state === 'unrelated') expect(batches[0].expectedVersions).toEqual({ 'issue-1': 1, 'issue-2': 1 })
  else expect(batches[0]).not.toHaveProperty('expectedVersions')
})

it.each([{ page: 'list', local: false }, { page: 'assigned', local: false }, { page: 'list', local: true }] as const)(
  'keeps the $page selection and uses the conflict row on the next click (retained=$local)', async ({ page, local }) => {
    const batches: Batch[] = []
    const notice = vi.spyOn(toast, 'error').mockReturnValue(0)
    await openPage({ page, local, inbox: 'none' }, { batches })
    const row = (n: number) => document.querySelector(`[data-issue-row-id="issue-${n}"]`)!
    for (const n of [1, 2]) fireEvent.click(row(n).querySelector('[role="checkbox"]')!)
    const change = async () => {
      fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
      fireEvent.click(screen.getByText('Change priority...'))
      fireEvent.click(screen.getByRole('option', { name: 'Medium' }))
      await advance(500)
    }
    await change()
    expect(batches.map(body => body.expectedVersions)).toEqual([{ 'issue-1': 1, 'issue-2': 1 }])
    expect(notice).toHaveBeenCalledExactlyOnceWith('Issue changed in another session', { description: 'Review the selected issues and try again.' })
    expect(row(1)).toHaveAttribute('aria-label', expect.stringContaining('Low Priority'))
    expect(row(2)).toHaveAttribute('aria-label', expect.stringContaining('Urgent Priority'))
    expect(screen.getByLabelText('2 selected issues')).toBeVisible()
    await change()
    expect(batches[1].expectedVersions).toEqual({ 'issue-1': 2, 'issue-2': 1 })
    expect(batches).toHaveLength(2)
    expect(screen.queryByLabelText('2 selected issues')).toBeNull()
    expect(row(1)).toHaveAttribute('aria-label', expect.stringContaining('Medium Priority'))
  })

it.each(cases)('counts foreign edits on $page (retained=$local inbox=$inbox)', async ({ page, local, inbox }) => {
  const { measure, shared, refresh, graph, actions, detail, journal, retainedList, disk, unread, cursor, head } =
    await openPage({ page, local, inbox })
  const assigned = !local && page === 'assigned'
  const byPriority = !local && page === 'list'
  const byOrder = !local && page === 'board'
  const chart = page === 'cycle' ? { [graph]: 1 } : {}
  const single = shared(1)
  expect(await measure('status')).toEqual({ ...single, ...chart, ...((assigned || byPriority || byOrder) && refresh(1)) })
  if (page === 'cycle') expect(document.querySelector('[data-cycle-progress]')).toHaveTextContent('Started1')
  expect(await measure('priority')).toEqual({ ...single, ...((assigned || byPriority) && refresh(1)) })
  expect(await measure('order')).toEqual({ ...single, ...((assigned || byOrder) && refresh(1)) })
  expect(await measure('comment')).toEqual({ ...shared(1), ...(detail && { [actions]: 1 }) })
  expect(inboxUnread.state.count).toBe(inbox === 'created' ? 3 : 1)
  expect(screen.getByRole('link', { name: /^Inbox/ })).toHaveTextContent(String(unread()))
  if (detail) expect(document.body.textContent).toContain('New reply')
  expect(await measure('burst')).toEqual({ ...shared(10), ...((assigned || byPriority) && refresh(3)) })
  expect(inboxUnread.state.count).toBe(unread())
  expect(disk.shadowWrites).toEqual([])
  if (journal) expect(disk.head()).toBe(head())
  if (retainedList) expect(cursor()).toBe(head())
})

it('counts issue action reads when the writer replaces an optimistic comment', async () => {
  const reads: string[] = []
  vi.stubGlobal('fetch', async (url: string) => {
    reads.push(url)
    return Response.json([])
  })
  const issue = makeIssue()
  const temporary = { id: 'optimistic-1', version: 0, user: viewer, body: 'New reply', reactions: {}, createdAt: issue.updatedAt }
  const timeline = (comments: Comment[]) => <MemoryRouter><I18nProvider>
    <ActivityTimeline events={[]} comments={comments} viewerId={viewer.id} parentId={issue.id}
      onReply={vi.fn()} onEdit={vi.fn()} onDelete={vi.fn()} onReaction={vi.fn()} />
  </I18nProvider></MemoryRouter>
  const view = render(timeline([]))
  const endpoint = `/api/issue-records/${issue.id}/comment-actions`
  expect(reads.splice(0)).toEqual([])
  await act(async () => view.rerender(timeline([temporary])))
  expect(reads.splice(0)).toEqual([endpoint])
  await act(async () => view.rerender(timeline([{ ...temporary, id: 'comment-1', version: 1 }])))
  expect(reads).toEqual([endpoint])
})

it('keeps the first graph deadline, reads the last change and drops pending reads on access or scope changes', async () => {
  vi.useFakeTimers()
  const reads: string[] = []
  vi.stubGlobal('fetch', async (url: string) => {
    reads.push(url)
    return Response.json({})
  })
  const view = renderHook(({ id, key }: { id?: string; key: string }) => useCycleGraph(id, key),
    { initialProps: { id: 'one' as string | undefined, key: 'initial' } })
  await advance(250)
  reads.length = 0
  for (let i = 0; i < 11; i++) {
    view.rerender({ id: 'one', key: String(i) })
    await advance(200)
    if (i === 1) expect(reads).toEqual(['/api/cycles/one/graph'])
    if (i === 5) expect(reads.length).toBeGreaterThan(1)
  }
  const before = reads.length
  await advance(250)
  expect(reads.length).toBe(before + 1)
  reads.length = 0
  view.rerender({ id: 'one', key: 'pending' })
  view.rerender({ id: undefined, key: 'lost access' })
  await advance(1000)
  expect(reads).toEqual([])
  view.rerender({ id: 'one', key: 'pending' })
  view.rerender({ id: 'two', key: 'new workspace' })
  await advance(250)
  view.rerender({ id: 'two', key: 'pending' })
  view.unmount()
  await advance(1000)
  expect(reads).toEqual(['/api/cycles/two/graph'])
})

it('bounds foreign list reads, refreshes after the last edit and cancels on access loss or leave', async () => {
  const { edit, reads, groups, revoke } = await openPage({ page: 'list', local: false, inbox: 'none' })
  const wave = () => reads(groups)
  for (let i = 0; i < 10; i++) {
    edit()
    await advance(80)
    await advance(80)
    if (i === 0) expect(wave()).toBe(1)
    if (i === 1) expect(wave()).toBe(1)
    if (i === 5) expect(wave()).toBe(2)
    await advance(40)
  }
  await advance(300)
  expect(wave()).toBe(3)
  edit()
  await advance(80)
  edit(viewer.id)
  await advance(80)
  await advance(80)
  expect(wave()).toBe(4)
  await advance(1200)
  const burst = async () => {
    for (let i = 0; i < 2; i++) {
      edit()
      await advance(80)
      await advance(120)
    }
  }
  await burst()
  expect(wave()).toBe(5)
  revoke()
  await advance(0)
  expect(wave()).toBe(6)
  await advance(1200)
  expect(wave()).toBe(6)
  await burst()
  cleanup()
  await advance(1200)
  expect(wave()).toBe(7)
})

it.each([false, true])('bounds foreign history reads and cancels on access loss or leave (retained=%s)', async local => {
  const { edit, reads, history, revoke, measure } = await openPage({ page: 'issue', local, inbox: 'none' })
  const change = async (actor?: string) => {
    edit(actor)
    await advance(80)
    await advance(120)
  }
  for (let i = 0; i < 10; i++) {
    await change()
    if (i === 0 || i === 1) expect(reads(history)).toBe(1)
    if (i === 5) expect(reads(history)).toBe(2)
  }
  expect(reads(history)).toBe(3)
  await change()
  await change(viewer.id)
  expect(reads(history)).toBe(4)
  await advance(1200)
  expect(reads(history)).toBe(4)
  await change()
  await change()
  revoke()
  await advance(1200)
  expect(reads(history)).toBe(5)
  await change()
  await change()
  expect((await measure('comment'))[history]).toBe(1)
  expect(document.body.textContent).toContain('New reply')
  await change()
  await change()
  cleanup()
  await advance(1200)
  expect(reads(history)).toBe(2)
})

it('bounds paged journal reads and advances from the last committed cursor', async () => {
  const { edit, after, disk, head, unshare } = await openPage({ page: 'list', local: false, inbox: 'none' })
  for (let i = 0; i < 10; i++) {
    edit()
    await advance(50)
    if (i === 0 || i === 1) expect(after).toEqual(['40'])
    if (i === 5) expect(after).toEqual(['40', '41'])
    await advance(150)
  }
  expect(after).toEqual(['40', '41', '45'])
  expect(disk.head()).toBe(head())
  edit()
  await advance(200)
  edit(viewer.id)
  await advance(50)
  expect(disk.head()).toBe(head())
  await advance(1000)
  expect(after).toHaveLength(4)
  edit()
  await advance(200)
  edit()
  await advance(200)
  unshare()
  await advance(50)
  expect(disk.head()).toBe(head())
  expect(after).toHaveLength(6)
  cleanup()
  await advance(1200)
  expect(after).toHaveLength(6)
})

it('shares the paged journal window with progress announcements but wakes for a project edit', async () => {
  const { edit, send, after, disk, head } = await openPage({ page: 'list', local: false, inbox: 'none' })
  for (const state of [completed, started, completed]) {
    edit(teammate.id, state)
    await advance(100)
    send('project.updated', { entity: project, progressHistory: true }, project.id, '')
    await advance(100)
  }
  expect(after).toEqual(['40'])
  await advance(370)
  expect(after).toEqual(['40', '41'])
  expect(disk.head()).toBe(head())
  edit()
  send('project.updated', { entity: project }, project.id)
  await advance(50)
  expect(disk.head()).toBe(head())
})

it('drops a pending paged journal wakeup when leaving the workspace', async () => {
  const { edit, after } = await openPage({ page: 'board', local: false, inbox: 'none' })
  edit()
  await advance(200)
  edit()
  await advance(200)
  cleanup()
  await advance(1200)
  expect(after).toEqual(['40'])
})

it.each(['issue', 'list', 'cycle'] as const)('leaves no queued reads in the old workspace from %s', async page => {
  const { edit, changeStatus, after, reads, history, groups, workspace } = await openPage({ page, local: false, inbox: 'none' })
  edit()
  await advance(80)
  await advance(120)
  if (page === 'cycle') changeStatus()
  else edit()
  await advance(80)
  const previous = () => [reads(history), reads(groups), after.length, reads('/api/cycles/cycle-1/graph')]
  const before = previous()
  fireEvent.click(screen.getByText('Switch workspace'))
  await advance(0)
  await advance(1500)
  expect(workspace()).toBe('other')
  expect(previous()).toEqual(before)
})

async function pendingReads(page: 'issue' | 'list') {
  const app = await openPage({ page, local: false, inbox: 'none' })
  for (let i = 0; i < 2; i++) {
    app.edit()
    await advance(80)
    await advance(120)
  }
  return app
}

it.each(['queued', 'running'])('renews %s issue history on return', async stage => {
  const { probe, history, reads } = await pendingReads('issue')
  let release = () => {}
  if (stage === 'running') {
    probe.holdHistory = new Promise<void>(resolve => { release = resolve })
    await advance(620)
  }
  const before = stage === 'running' ? 2 : 1
  expect(reads(history)).toBe(before)
  fireEvent.click(screen.getByText('Local list'))
  await advance(200)
  release()
  await advance(1000)
  expect(reads(history)).toBe(before)
  fireEvent.click(screen.getByText('Return to page'))
  await advance(300)
  expect(reads(history)).toBe(before + 1)
})

it.each([true, false])('renews history after a permission event on another issue only if visible (%s)', async visible => {
  const { probe, send, reads, history } = await pendingReads('issue')
  probe.visible = visible
  send('issue.permissions_updated', {}, 'issue-2')
  await advance(80)
  await advance(1200)
  expect(reads(history)).toBe(visible ? 2 : 1)
})

it('offers a retry when a visibility check interrupts the first history read and fails', async () => {
  let release!: () => void
  const { probe, send, reads, history } = await openPage({ page: 'issue', local: false, inbox: 'none' },
    { holdHistory: new Promise<void>(resolve => { release = resolve }), failVisibility: true })
  expect(probe.historySignal?.aborted).toBe(false)
  send('issue.permissions_updated', {}, 'issue-2')
  await advance(80)
  expect(probe.historySignal?.aborted).toBe(true)
  release()
  await advance(100)
  expect(document.body.textContent).toContain('Could not load issue history')
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(100)
  expect(reads(history)).toBe(1)
  expect(document.body.textContent).not.toContain('Could not load issue history')
})

it('advances the pending journal on navigation inside the workspace', async () => {
  const { disk, head, after } = await pendingReads('list')
  expect(after).toEqual(['40'])
  fireEvent.click(screen.getByText('Local list'))
  await advance(50)
  expect(disk.head()).toBe(head())
  await advance(1200)
  expect(after).toEqual(['40', '41'])
})

it.each(['pageshow', 'focus'])('catches up the hidden journal on %s', async event => {
  const { disk, head, after } = await pendingReads('list')
  window.dispatchEvent(new Event('pagehide'))
  await advance(1200)
  expect(after).toEqual(['40'])
  window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: event === 'pageshow' }))
  if (event === 'focus') window.dispatchEvent(new Event('focus'))
  await advance(50)
  expect(disk.head()).toBe(head())
})

it.each(['issue', 'list'] as const)('honors an own edit merged with another actor on %s', async page => {
  const { edit, reads, history, groups } = await pendingReads(page)
  edit(viewer.id)
  edit()
  await advance(80)
  await advance(80)
  expect(reads(page === 'issue' ? history : groups)).toBe(2)
})

it('refreshes the cycle graph when only the start or end date changes', async () => {
  const { reads, graph, changeDates } = await openPage({ page: 'cycle', local: false, inbox: 'none' })
  const dates = () => document.querySelector('.cycle-panel-dates')?.textContent
  for (const [index, change] of [{ startsAt: '2026-08-02T00:00:00Z' }, { endsAt: '2026-08-15T00:00:00Z' }].entries()) {
    const before = dates()
    changeDates(change)
    await advance(1080)
    expect(dates()).not.toBe(before)
    await advance(250)
    expect(reads(graph)).toBe(index + 1)
  }
})

it('refreshes the cycle graph on estimate settings changes', async () => {
  const { reads, graph, estimation } = await openPage({ page: 'cycle', local: false, inbox: 'none' })
  for (const count of [1, 2]) {
    estimation(count === 1)
    // Allow the 80 ms drain and the metadata coalescer's 0–999 ms spread.
    await advance(1080)
    expect(reads('/api/issue-records/bootstrap')).toBe(count)
    await advance(250)
    expect(reads(graph)).toBe(count)
  }
})

it('refreshes the cycle graph on the next day', async () => {
  const { reads, graph, edit } = await openPage({ page: 'cycle', local: false, inbox: 'none' })
  vi.setSystemTime(Date.parse('2026-08-04T00:01:00Z'))
  edit()
  await advance(80)
  await advance(250)
  expect(reads(graph)).toBe(1)
})

it('marks truncated cycle progress in details and insights', async () => {
  await openPage({ page: 'cycle', local: false, inbox: 'none' }, { truncatedGraph: true })
  const message = 'Progress is limited to 10,000 issues'
  expect(document.querySelector('.flow-cycle-panel.details')).toHaveTextContent(message)
  fireEvent.click(screen.getByLabelText('Open cycle insights'))
  expect(document.querySelector('.flow-cycle-panel.insights')).toHaveTextContent(message)
})

it('hides the previous cycle graph after a failed reopen', async () => {
  const { probe, changeStatus, reads, graph } = await openPage({ page: 'cycle', local: false, inbox: 'none' })
  fireEvent.click(screen.getByLabelText('Close cycle details'))
  changeStatus()
  await advance(400)
  probe.failGraph = true
  fireEvent.click(screen.getByLabelText('Open cycle details'))
  await advance(300)
  expect(reads(graph)).toBe(1)
  expect(document.querySelector('[data-cycle-progress]')).toBeNull()
})

it.each([true, false])('checks visibility and refreshes history once on retained list resync (visible=%s)', async visible => {
  const { probe, send, reads, history, retainedView } = await openPage({ page: 'list', local: true, inbox: 'none' })
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(500)
  expect(retainedView()).toBe(true)
  expect(reads(history)).toBe(1)
  probe.visible = visible
  probe.visibilityChecks = 0
  send('workspace.resync_required', {})
  await advance(80)
  await advance(1200)
  expect(probe.visibilityChecks).toBe(1)
  expect(reads(history)).toBe(visible ? 2 : 1)
})

it.each(['same', 'another pending', 'outside'] as const)('only replaces pending list reads covered by deletion (%s)', async kind => {
  const { editSecond, send, reads, groups, probe } = await pendingReads('list')
  if (kind === 'another pending') {
    editSecond()
    await advance(80)
    await advance(120)
  }
  expect(reads(groups)).toBe(1)
  if (kind === 'outside') {
    const outside = makeIssue({ id: 'outside', team: { ...makeIssue().team, id: 'another-team' } })
    send('issue.deleted', { issue: outside, deleted: true }, outside.id)
  } else {
    probe.deletedId = 'issue-1'
    send('issue.deleted', { deleted: true }, probe.deletedId)
  }
  await advance(80)
  await advance(80)
  expect(reads(groups)).toBe(kind === 'outside' ? 1 : 2)
  await advance(1200)
  expect(reads(groups)).toBe(2)
  if (kind !== 'outside') expect(document.body.textContent).not.toContain('Task 1')
  if (kind === 'another pending') expect(document.body.textContent).toContain('Second edit confirmed')
})

it('checks visibility again for a comment folded into a pending resync', async () => {
  const { probe, send, reads, history, comments, retainedView } = await openPage({ page: 'list', local: true, inbox: 'none' })
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(500)
  expect(retainedView()).toBe(true)
  probe.visible = true
  probe.visibilityChecks = 0
  const applied: string[] = []
  const capture = (event: Event) => { applied.push((event as CustomEvent).detail.appliedEventId) }
  window.addEventListener(ISSUE_QUERY_INVALIDATED, capture)
  try {
    const resync = send('resync', {})
    await advance(40)
    expect(reads(history)).toBe(2)
    expect(resync).not.toHaveBeenCalled()
    comments.push({ id: 'reply', version: 1, body: 'New reply', createdAt: new Date().toISOString(), reactions: {}, user: teammate })
    const comment = send('comment.created', { commentId: 'reply' })
    await advance(4000)
    expect(resync).toHaveBeenCalledOnce()
    expect(comment).toHaveBeenCalledOnce()
    expect(applied).toEqual([undefined, 'comment.created40'])
    expect(document.body.textContent).toContain('New reply')
    expect(probe.visibilityChecks).toBe(2)
    expect(reads(history)).toBe(3)
  } finally {
    window.removeEventListener(ISSUE_QUERY_INVALIDATED, capture)
  }
})


it('refreshes the cycle graph on status confirmation', async () => {
  const { changeStatus, confirmStatus, reads, graph } = await openPage({ page: 'cycle', local: false, inbox: 'none' })
  changeStatus()
  await advance(500)
  await advance(250)
  expect(reads(graph)).toBe(1)
  confirmStatus()
  await advance(500)
  await advance(250)
  expect(reads(graph)).toBe(2)
})

it('offers retry after a failed comment refresh', async () => {
  let release!: () => void
  const { probe, send, history, reads } = await openPage({ page: 'issue', local: false, inbox: 'none' },
    { holdHistory: new Promise<void>(resolve => { release = resolve }) })
  expect(probe.historySignal?.aborted).toBe(false)
  probe.failHistory = true
  send('comment.created', { entity: makeIssue(), commentId: 'reply' })
  await advance(100)
  expect(reads(history)).toBe(1)
  release()
  await advance(100)
  expect(document.body.textContent).toContain('Could not load issue history')
  probe.failHistory = false
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(100)
  expect(reads(history)).toBe(2)
  expect(document.body.textContent).not.toContain('Could not load issue history')
})


async function startSelectionDelete(probe: Probe, page: 'assigned' | 'list' = 'list', local = false) {
  const error = vi.spyOn(toast, 'error').mockReturnValue(0)
  const confirm = vi.spyOn(dialogs, 'confirmAction').mockResolvedValue(true)
  probe.singles = []
  const view = await openPage({ page, local, inbox: 'none' }, probe)
  if (probe.preview) {
    fireEvent.click(document.querySelector('[data-issue-row-id="issue-1"]')!)
    await advance(500)
    expect(document.querySelector('.issue-view')).toBeVisible()
  }
  for (const n of [1, 2]) fireEvent.click(document.querySelector(`[data-issue-row-id="issue-${n}"] [role="checkbox"]`)!)
  const remove = async (context = false) => {
    if (context) fireEvent.contextMenu(document.querySelector('[data-issue-row-id="issue-1"]')!)
    else fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
    fireEvent.click(screen.getByText('Delete'))
    await advance(500)
  }
  return { ...view, confirm, error, remove }
}

it.each([['list', false], ['assigned', false], ['list', true]] as const)('selection deletion keeps the %s rows on conflict (retained=%s)', async (page, local) => {
  const post = vi.fn().mockResolvedValueOnce(Response.json({ code: 'VERSION_CONFLICT', staleIds: ['issue-1'] }, { status: 409 }))
    .mockResolvedValueOnce(new Response(null, { status: 204 }))
  const { remove, error, probe, confirm } = await startSelectionDelete({ remove: post }, page, local)
  await remove()
  expect(post).toHaveBeenCalledExactlyOnceWith({ issueIds: page === 'assigned' ? ['issue-2', 'issue-1'] : ['issue-1', 'issue-2'], expectedVersions: { 'issue-1': 1, 'issue-2': 1 } }, 'workspace', 'POST')
  expect(error.mock.calls.map(([title]) => title)).toEqual(['Issue changed in another session'])
  expect(screen.getByText('Updated first task')).toBeVisible()
  expect(screen.getByLabelText('2 selected issues')).toBeVisible()
  await remove()
  expect(post.mock.calls[1][0].expectedVersions).toEqual({ 'issue-1': 7, 'issue-2': 1 })
  expect(post).toHaveBeenCalledTimes(2)
  expect(confirm).toHaveBeenCalledTimes(2)
  expect(probe.singles).toEqual([])
  expect(screen.queryByLabelText('2 selected issues')).toBeNull()
  for (const id of [1, 2]) expect(document.querySelector(`[data-issue-row-id="issue-${id}"]`)).toBeNull()
  expect(document.querySelector('[data-issue-row-id="issue-3"]')).toBeVisible()
})

it.each([200, 404, 405, 413, 429, 'missing'] as const)('selection deletion handles %s as one failure', async kind => {
  const post = vi.fn(async () => {
    if (kind === 200) return Response.json({})
    if (kind === 'missing') {
      probe.deletedId = 'issue-1'
      return Response.json({ error: 'Issue not found' }, { status: 404 })
    }
    return new Response(null, { status: kind })
  })
  const probe: Probe = { remove: post }
  const { remove, error } = await startSelectionDelete(probe)
  await remove()
  expect(probe.singles).toEqual([])
  expect(post).toHaveBeenCalledOnce()
  expect(error.mock.calls.map(([title]) => title)).toEqual([kind === 413 ? expect.stringContaining('1,000') : 'Could not delete issues'])
  expect(screen.getByLabelText(kind === 'missing' ? '1 selected issue' : '2 selected issues')).toBeVisible()
  expect(document.querySelector('[data-issue-row-id="issue-2"]')).toHaveAttribute('data-selected', 'true')
})

it.each([false, true])('selection deletion reads a missing version once (failed=%s)', async failed => {
  const post = vi.fn().mockResolvedValue(new Response(null, { status: 204 }))
  const { remove, probe, reads, error } = await startSelectionDelete({ remove: post, missingVersion: true, versionReadStatus: failed ? 403 : undefined })
  await remove()
  expect(reads('/api/issue-records/issue-1')).toBe(1)
  expect(probe.singles).toEqual([])
  if (failed) {
    expect(post).not.toHaveBeenCalled()
    expect(error).toHaveBeenCalledExactlyOnceWith('Could not load issue')
    expect(screen.getByLabelText('2 selected issues')).toBeVisible()
  } else expect(post.mock.calls[0][0].expectedVersions).toEqual({ 'issue-1': 1, 'issue-2': 1 })
})

it('selection deletion already submitted stays in the original workspace', async () => {
  let finish!: (response: Response) => void
  const post = vi.fn(() => new Promise<Response>(resolve => { finish = resolve }))
  const { remove, workspace, confirm, probe } = await startSelectionDelete({ remove: post })
  const invalidated = vi.fn()
  window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidated)
  try {
    await remove()
    expect(post).toHaveBeenCalledExactlyOnceWith({ issueIds: ['issue-1', 'issue-2'], expectedVersions: { 'issue-1': 1, 'issue-2': 1 } }, 'workspace', 'POST')
    expect(confirm).toHaveBeenCalledOnce()
    expect(invalidated).not.toHaveBeenCalled()
    fireEvent.click(screen.getByText('Switch workspace'))
    await advance(1000)
    expect(workspace()).toBe('other')
    finish(new Response(null, { status: 204 }))
    await advance(500)
    expect(workspace()).toBe('other')
    expect(invalidated.mock.calls.map(([event]) => event.detail)).toEqual([expect.objectContaining({ workspaceKey: 'workspace', removedIssueIds: ['issue-1', 'issue-2'] })])
    expect(probe.singles).toEqual([])
  } finally { window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidated) }
})

it('closes an open preview on selection deletion without a realtime event', async () => {
  const post = vi.fn().mockResolvedValue(new Response(null, { status: 204 }))
  const { remove } = await startSelectionDelete({ remove: post, preview: true })
  await remove()
  expect(post).toHaveBeenCalledOnce()
  expect(document.querySelector('.issue-view')).toBeNull()
})

it('deletes only the clicked row from its context menu', async () => {
  const post = vi.fn().mockResolvedValue(new Response(null, { status: 204 }))
  const { remove, confirm, probe } = await startSelectionDelete({ remove: post })
  await remove(true)
  expect(confirm).toHaveBeenCalledOnce()
  expect(post).not.toHaveBeenCalled()
  expect(probe.singles).toEqual(['/api/issue-records/issue-1'])
})

it.each(['none', 'workspace', 'account'])('defers missing version reads until confirmation across a change of %s', async change => {
  const post = vi.fn().mockResolvedValue(new Response(null, { status: 204 }))
  const { remove, confirm, probe, reads, workspace } = await startSelectionDelete({ remove: post, missingVersion: true })
  let accept!: (yes: boolean) => void
  confirm.mockReturnValue(new Promise(resolve => { accept = resolve }))
  await remove()
  expect(confirm).toHaveBeenCalledOnce()
  expect.soft(reads('/api/issue-records/issue-1')).toBe(0)
  if (change !== 'none') {
    fireEvent.click(screen.getByText('Switch ' + change))
    await advance(500)
    if (change === 'account') {
      probe.switched = true
      fireEvent.click(screen.getByText('Sign in'))
      await advance(1000)
      expect(screen.queryByText('Sign in')).toBeNull()
    } else expect(workspace()).toBe('other')
  }
  accept(true)
  await advance(500)
  expect(probe.singles).toEqual([])
  if (change === 'none') {
    expect(reads('/api/issue-records/issue-1')).toBe(1)
    expect(post.mock.calls[0][0].expectedVersions).toEqual({ 'issue-1': 1, 'issue-2': 1 })
  } else {
    expect(reads('/api/issue-records/issue-1')).toBe(0)
    expect(post).not.toHaveBeenCalled()
  }
})

it.each(['lost', '500'])('reconciles rendered rows after an uncertain delete (%s)', async kind => {
  const post = vi.fn(async () => {
    probe.deletedId = 'issue-1'
    if (kind === 'lost') throw new TypeError('offline')
    return new Response(null, { status: 500 })
  })
  const probe: Probe = { remove: post }
  const { remove, error } = await startSelectionDelete(probe)
  await remove()
  expect(error).toHaveBeenCalledExactlyOnceWith('The server could not confirm this change. It may have been saved.')
  expect(post).toHaveBeenCalledOnce()
  expect(probe.refreshSignal).toBeDefined()
  expect(document.querySelector('[data-issue-row-id="issue-1"]')).toBeNull()
  expect(document.querySelector('[data-issue-row-id="issue-2"]')).toHaveAttribute('data-selected', 'true')
  expect(screen.getByLabelText('1 selected issue')).toBeVisible()
})

it('applies a successful deletion after more than 30 seconds', async () => {
  let finish!: (response: Response) => void
  const post = vi.fn(() => new Promise<Response>(resolve => { finish = resolve }))
  const { remove, probe, error } = await startSelectionDelete({ remove: post })
  await remove()
  await advance(31_000)
  expect(screen.getByLabelText('2 selected issues')).toBeVisible()
  finish(new Response(null, { status: 204 }))
  await advance(500)
  expect(post).toHaveBeenCalledOnce()
  expect(error).not.toHaveBeenCalled()
  expect(probe.refreshSignal).toBeUndefined()
  expect(screen.queryByLabelText('2 selected issues')).toBeNull()
  for (const id of [1, 2]) expect(document.querySelector(`[data-issue-row-id="issue-${id}"]`)).toBeNull()
})

it.each([204, 409])('omits a gone versionless issue and removes its rendered row (remaining request %i)', async status => {
  const post = vi.fn().mockResolvedValue(new Response(null, { status }))
  const { remove, reads, probe, error } = await startSelectionDelete({ remove: post, missingVersion: true, versionReadStatus: 404 })
  await remove()
  expect(reads('/api/issue-records/issue-1')).toBe(1)
  expect(reads('/api/issue-records/issue-2')).toBe(0)
  expect(post).toHaveBeenCalledExactlyOnceWith({ issueIds: ['issue-2'], expectedVersions: { 'issue-2': 1 } }, 'workspace', 'POST')
  expect(probe.singles).toEqual([])
  expect(document.querySelector('[data-issue-row-id="issue-1"]')).toBeNull()
  if (status === 409) {
    expect(error).toHaveBeenCalledExactlyOnceWith('Issue changed in another session')
    expect(screen.getByLabelText('1 selected issue')).toBeVisible()
    expect(document.querySelector('[data-issue-row-id="issue-2"]')).toHaveAttribute('data-selected', 'true')
  } else {
    expect(error).not.toHaveBeenCalled()
    expect(document.querySelector('[data-issue-row-id="issue-2"]')).toBeNull()
    expect(screen.queryByRole('toolbar', { name: /selected issues/ })).toBeNull()
  }
})

it('shows pending subscribers in the issue picker and queues the opposite choice', async () => {
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  const writes: IssueUpdateInput[] = []
  await openPage({ page: 'issue', local: false, inbox: 'none' }, {
    async edit(id, change) {
      writes.push(change)
      await gate
      return Response.json(makeIssue({ id, version: writes.length + 2, subscriberIds: change.addedSubscriberIds
        ? [viewer.id, 'peer', teammate.id] : [viewer.id, 'peer'] }))
    },
  })
  fireEvent.click(screen.getByRole('button', { name: 'Change subscribers' }))
  const option = () => screen.getByRole('option', { name: /Teammate/ })
  fireEvent.click(option())
  await advance(200)
  expect(option()).toHaveAttribute('aria-checked', 'true')
  fireEvent.click(option())
  expect(option()).toHaveAttribute('aria-checked', 'false')
  expect(writes).toEqual([{ addedSubscriberIds: [teammate.id] }])
  release()
  await advance(300)
  expect(writes).toEqual([{ addedSubscriberIds: [teammate.id] }, { removedSubscriberIds: [teammate.id] }])
  expect(option()).toHaveAttribute('aria-checked', 'false')
})

it('keeps a queued subscriber visible when a retried label times out', async () => {
  const writes: IssueUpdateInput[] = []
  let confirm!: () => void
  const gate = new Promise<void>(resolve => { confirm = resolve })
  await openPage({ page: 'issue', local: false, inbox: 'none' }, {
    setupLabels(_rows, data) { data.labels = [{ id: 'Alpha', name: 'Alpha', color: '#aaa' }] },
    async edit(id, change) {
      writes.push(change)
      if (writes.length === 1) return Response.json({ error: 'Unsupported field "addedLabelIds"' }, { status: 400 })
      if (change.addedLabelIds) return new Promise<Response>(() => {})
      await gate
      return Response.json(makeIssue({ id, version: 2, labels: [], subscriberIds: [viewer.id, teammate.id] }))
    },
  })
  fireEvent.click(screen.getByRole('button', { name: 'Add labels' }))
  fireEvent.click(screen.getByRole('option', { name: /Alpha/ }))
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  await advance(3100)
  fireEvent.click(screen.getByRole('button', { name: 'Change subscribers' }))
  const option = () => screen.getByRole('option', { name: /Teammate/ })
  fireEvent.click(option())
  const add = { addedLabelIds: ['Alpha'] }
  expect(writes).toEqual([add, add])
  expect(screen.getByLabelText('Selected labels')).toHaveTextContent('Alpha')
  expect(option()).toHaveAttribute('aria-checked', 'true')
  await advance(27000)
  expect(writes).toEqual([add, add, { addedSubscriberIds: [teammate.id] }])
  expect(screen.queryByLabelText('Selected labels')).not.toHaveTextContent('Alpha')
  expect(option()).toHaveAttribute('aria-checked', 'true')
  confirm()
  await advance(300)
  expect(option()).toHaveAttribute('aria-checked', 'true')
})

it.each(['timeout', 'truncated'])('checks the saved subscribers after an uncertain reply (%s)', async mode => {
  let row!: Issue
  const probe: Probe = {
    setupLabels(issues) { row = issues[0] },
    async edit(_id, change) {
      row.subscriberIds = [...row.subscriberIds, ...change.addedSubscriberIds!]
      row.version++
      return mode === 'timeout' ? new Promise<Response>(() => {}) : new Response('{')
    },
  }
  await openPage({ page: 'issue', local: false, inbox: 'none' }, probe)
  const error = vi.spyOn(toast, 'error')
  fireEvent.click(screen.getByRole('button', { name: 'Change subscribers' }))
  const option = () => screen.getByRole('option', { name: /Teammate/ })
  fireEvent.click(option())
  await advance(31_000)
  expect(error).toHaveBeenCalledWith('The server could not confirm this change. It may have been saved.')
  expect(probe.refreshSignal).toBeDefined()
  expect(option()).toHaveAttribute('aria-checked', 'true')
})

it('shows pending detail chips across menu close and reopen, then settles each choice', async () => {
  let release!: () => void
  const labelGate = new Promise<void>(resolve => { release = resolve })
  const labelWrites: unknown[] = []
  await openPage({ page: 'issue', local: false, inbox: 'none' }, { labelGate, labelWrites })
  const open = () => fireEvent.click(screen.getByRole('button', { name: 'Add labels' }))
  open()
  fireEvent.click(screen.getByRole('option', { name: /Alpha/ }))
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  await advance(300)
  expect(screen.queryByRole('option', { name: /Alpha/ })).toBeNull()
  expect(screen.getByLabelText('Selected labels')).toHaveTextContent('Alpha')
  open()
  fireEvent.click(screen.getByRole('option', { name: /Beta/ }))
  expect(screen.getByLabelText('Selected labels')).toHaveTextContent('AlphaBeta')
  release()
  await advance(300)
  expect(labelWrites).toEqual([{ addedLabelIds: ['Alpha'] }, { addedLabelIds: ['Beta'] }])
  expect(screen.getByLabelText('Selected labels')).toHaveTextContent('AlphaBeta')
})

const issueRow = (n = 1) => document.querySelector<HTMLElement>('[data-issue-row-id="issue-' + n + '"]')!
async function pickOption(name: string) {
  await advance(200)
  const option = [...document.querySelectorAll('[role=option]')].find(el => el.textContent?.includes(name))
  expect(option).toBeDefined()
  fireEvent.click(option!)
  await advance(200)
}

it('keeps a late issue edit out of a paged list after switching workspaces', async () => {
  const stores = vi.spyOn(workspaceStore, 'createWorkspaceStore')
  let release!: (response: Response) => void
  const edit = vi.fn(() => new Promise<Response>(resolve => { release = resolve }))
  const { workspace } = await openPage({ page: 'list', local: false, inbox: 'none' }, { edit })
  fireEvent.click(issueRow().querySelector('[data-property="status"]')!)
  await pickOption('Todo')
  expect(edit).toHaveBeenCalledOnce()
  fireEvent.click(screen.getByText('Switch workspace'))
  await advance(1000)
  expect(workspace()).toBe('other')
  release(Response.json(makeIssue({ id: 'issue-1', version: 2 })))
  await advance(1000)
  expect(stores.mock.lastCall?.[0]).toMatchObject({ workspace: { id: 'other-id' }, issueCollectionPaged: true, issues: [] })
})

async function labelList(mode: 'limited' | 'lost' | 'replay' | 'reload' | 'drag' | 'rollback' | 'close' | 'unsupported') {
  const board = mode === 'drag' || mode === 'reload'
  const durable = mode !== 'drag' && mode !== 'rollback'
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  const pending: OutboxEdit[] = [], writes: { id: string; input: IssueUpdateInput; key: string | null }[] = []
  const rows: Issue[] = []
  let data!: BootstrapData, offline = false
  const probe: Probe = {
    ...(durable && { pending, batches: [] }),
    setupLabels(issues, workspace) {
      data = workspace
      if (mode === 'replay') pending.push({ id: 'sent', issueId: issues[0].id, input: { addedLabelIds: ['Apricot'] },
        createdAt: Date.now() - 7200000, editor: 'previous', order: 1, bytes: 300, sent: true })
      if (mode === 'reload') pending.push({ id: 'retained', issueId: issues[0].id, input: { addedLabelIds: ['Berry'] },
        createdAt: Date.now() - 7200000, editor: 'previous', order: 1, bytes: 300 })
      rows.push(...issues)
      data.labels = ['Apricot', 'Berry', 'Cherry'].map((id, i) => ({
        id, name: id, color: '#aaa', resourceType: 'issue', scope: 'Workspace', groupId: board && i < 2 ? 'type' : undefined,
      }))
      data.labelGroups = [{ ...data.labelGroups[0], id: 'type', name: 'Type', resourceType: 'issue', multiSelect: false, scope: 'Workspace' }]
      rows.forEach((row, i) => {
        row.sortOrder = 10 * (i + 1)
        row.labels = board ? [[data.labels[0], data.labels[2]], [data.labels[1]], []][i] : [data.labels[durable ? 2 : 0]]
      })
    },
    async edit(id, input, key) {
      writes.push({ id, input, key })
      if ((!durable || mode === 'reload') && writes.length === 1) await gate
      if (offline) throw new TypeError('Failed to fetch')
      if (mode === 'limited' && writes.length === 1) return Response.json({}, { status: 429 })
      if (mode === 'lost' && writes.length === 1) throw new TypeError('Failed to fetch')
      if (['lost', 'replay', 'unsupported', 'limited'].includes(mode) && input.addedLabelIds) return Response.json({ error: 'Unsupported field "addedLabelIds"' }, { status: 400 })
      if (mode === 'rollback' && input.stateId) return Response.json({ error: 'Invalid' }, { status: 400 })
      const row = rows.find(item => item.id === id)!
      const ids = new Set(row.labels.map(item => item.id))
      for (const removed of input.removedLabelIds ?? []) ids.delete(removed)
      for (const added of input.addedLabelIds ?? []) {
        if (board && added === 'Berry') ids.delete('Apricot')
        ids.add(added)
      }
      row.labels = data.labels.filter(item => ids.has(item.id))
      if (input.stateId) row.state = data.states.find(state => state.id === input.stateId)!
      if (input.sortOrder !== undefined) row.sortOrder = input.sortOrder
      row.version++
      return Response.json(row)
    },
  }
  await openPage({ page: board ? 'board' : 'list', local: true, inbox: 'none' }, probe)
  return { probe, release, pending, writes, rows, data, setOffline: (value: boolean) => { offline = value } }
}

it.each(['drag', 'reload'] as const)('removes the preceding queued label on a second board drop into No label (%s)', async mode => {
  const { release, writes, rows } = await labelList(mode)
  const card = (n: number) => document.querySelector<HTMLElement>('[data-board-card][aria-label^="TST-' + n + ' "]')!
  const drag = async (n: number) => {
    const event = { dataTransfer: { setData() {} } }
    fireEvent.dragStart(card(1), event)
    fireEvent.dragOver(card(n), event)
    fireEvent.drop(card(n), event)
    if (card(1)) fireEvent.dragEnd(card(1), event)
    await advance(300)
  }
  if (mode === 'drag') await drag(2)
  else expect(writes[0].key).toBe('retained')
  await drag(3)
  release()
  await advance(6000)
  expect(writes.filter(w => w.input.removedLabelIds).map(w => w.input)).toEqual([{ removedLabelIds: ['Berry'] }])
  expect(rows[0].labels.map(l => l.id)).toEqual(['Cherry'])
  expect(card(1).closest('[data-board-column]')).toHaveAttribute('aria-label', expect.stringContaining('No label'))
})

it('keeps a confirmed label visible after a status rollback', async () => {
  const { release, rows, writes } = await labelList('rollback')
  fireEvent.click(issueRow().querySelector('[role="checkbox"]')!)
  fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
  await pickOption('Change or add labels')
  await pickOption('Berry')
  fireEvent.click(issueRow().querySelector('[data-property="status"]')!)
  await pickOption('Todo')
  release()
  await advance(8500)
  expect(writes.map(w => w.input.stateId)).toEqual([undefined, 'todo'])
  expect(rows[0].labels.map(l => l.id)).toEqual(['Apricot', 'Berry'])
  expect(issueRow().querySelector('[data-property="labels"]')).toHaveAttribute('aria-label', expect.stringContaining('Berry'))
  expect(issueRow().querySelector('[data-property="status"]')).toHaveAttribute('aria-label', expect.stringContaining(started.name))
})

async function toggleApricot() {
  fireEvent.click(issueRow().querySelector('[data-property="labels"]')!)
  await pickOption('Apricot')
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  await advance(400)
}

it('stores both offline label choices before tab close and replays in order', async () => {
  const { data, pending, rows, setOffline } = await labelList('close')
  setOffline(true)
  await toggleApricot()
  await toggleApricot()
  const staged = pending.map(edit => edit.input)
  cleanup()
  await advance(100)
  resetIssueMutationQueue()
  const tab = connectLocalOutbox({ viewerId: viewer.id, workspaceId: data.workspace.id, workspaceKey: data.workspace.urlKey }, () => {}, () => {}, () => {})
  try {
    setOffline(false)
    tab.owner(true)
    await advance(12000)
    expect(staged).toEqual([{ addedLabelIds: ['Apricot'] }, { removedLabelIds: ['Apricot'] }])
    expect(pending).toEqual([])
    expect(rows[0].labels.map(l => l.id)).toEqual(['Cherry'])
  } finally { tab.close() }
})

it.each(['lost', 'replay'] as const)('reads back an unsupported label choice after a lost reply (%s)', async mode => {
  const error = vi.spyOn(toast, 'error')
  const { writes, probe } = await labelList(mode)
  if (mode === 'lost') await toggleApricot()
  probe.refreshSignal = undefined
  await advance(14000)
  expect(writes.length).toBe(mode === 'lost' ? 5 : 4)
  expect(writes[0].key).toBeTruthy()
  expect(new Set(writes.map(w => w.key))).toEqual(new Set([mode === 'lost' ? writes[0].key : 'sent']))
  expect(error).toHaveBeenCalledExactlyOnceWith('The server could not confirm this change. It may have been saved.')
  expect(probe.refreshSignal).toBeDefined()
})

it.each(['unsupported', 'limited'] as const)('settles an unsupported durable choice and saves another issue status (%s)', async mode => {
  const { rows, pending, writes } = await labelList(mode)
  const error = vi.spyOn(toast, 'error')
  await toggleApricot()
  if (mode === 'limited') await advance(2000)
  fireEvent.click(issueRow(2).querySelector('[data-property="status"]')!)
  await pickOption('In progress')
  expect(rows[1].state.id).toBe(started.id)
  expect(pending.map(edit => edit.issueId)).toEqual([rows[0].id])
  await advance(12000)
  expect(pending).toEqual([])
  const attempts = writes.filter(w => w.id === rows[0].id)
  expect(attempts).toHaveLength(mode === 'limited' ? 5 : 4)
  expect(attempts[0].key).toBeTruthy()
  expect(new Set(attempts.map(w => w.key)).size).toBe(1)
  expect(error).toHaveBeenCalledOnce()
  expect(error).toHaveBeenCalledWith('Could not update selected issue labels')
  expect(issueRow().querySelector('[data-property="labels"]')).not.toHaveAttribute('aria-label', expect.stringContaining('Apricot'))
})

it.each(['before', 'after'])('keeps continued typing on blur %s the first title refusal', async order => {
  let refuse!: () => void
  const titleSave = vi.fn<NonNullable<Probe['titleSave']>>()
    .mockImplementationOnce(() => new Promise(resolve => { refuse = () => resolve(Response.json({}, { status: 422 })) }))
    .mockImplementation(async ({ title }) => Response.json(makeIssue({ title, version: 2 })))
  if (order === 'after') titleSave.mockResolvedValueOnce(Response.json({}, { status: 422 }))
  await openPage({ page: 'issue', local: false, inbox: 'none' }, { titleSave })
  const field = screen.getByLabelText('Issue title') as HTMLElement & { editor: import('@tiptap/react').Editor }
  act(() => { field.focus(); field.editor.commands.setContent('First') })
  await advance(700)
  expect(titleSave).toHaveBeenCalledOnce()
  act(() => { field.editor.commands.setContent('Second') })
  if (order === 'before') act(() => field.blur())
  refuse()
  await advance(50)
  if (order === 'after') act(() => field.blur())
  await advance(50)
  expect.soft(field).toHaveTextContent('Second')
  expect(screen.getByLabelText('Issue title')).toBe(field)
  fireEvent.click(screen.getByText('Save failed · Retry'))
  await advance(100)
  expect(titleSave.mock.calls.slice(1).map(([body]) => body.title)).toEqual(order === 'before' ? ['Second'] : ['Second', 'Second'])
  expect(field).toHaveTextContent('Second')
  expect(screen.getByText('Saved')).toBeVisible()
})

it.each(['list', 'assigned', 'board'] as const)('drops a live batch removal from the mounted %s', async page => {
  const { send, probe, counts } = await openPage({ page, local: false, inbox: 'none' })
  const selected = () => document.querySelector(page === 'board' ? '[data-board-card][aria-label="TST-2 Task 2"]' : '[data-issue-row-id="issue-2"]')!
  if (page === 'board') fireEvent.click(selected(), { shiftKey: true })
  else fireEvent.click(selected().querySelector('[role="checkbox"]')!)
  expect(selected()).toHaveAttribute('data-selected', 'true')
  probe.deletedId = 'issue-1'
  send('issue.batch_updated', { issueIds: ['issue-1'], removedIssueIds: ['issue-1'] })
  await advance(80)
  expect.soft(document.body.textContent?.includes('Task 1')).toBe(false)
  await advance(3000)
  expect(selected()).toHaveAttribute('data-selected', 'true')
  expect(Object.values(counts()).reduce((sum, n) => sum + n, 0)).toBe({ list: 6, assigned: 7, board: 5 }[page])
  expect(document.body.textContent).not.toContain('Task 1')
  expect(document.body.textContent).toContain('Task 2')
})

it('counts twenty foreign edits outside My issues', async () => {
  const { counts, edit } = await openPage({ page: 'unaffected', local: false, inbox: 'none' })
  for (let i = 0; i < 20; i++) {
    edit()
    await advance(80)
    await advance(120)
  }
  await advance(3500)
  expect(counts()).toEqual({ '/api/sync/changes?surface=local-store': 6, '/api/notifications?limit=1': 2 })
  expect(document.body.textContent).not.toContain('Task 1')
})
