import { act, cleanup, fireEvent, render, renderHook, screen, within } from '@testing-library/react'
import type { Editor } from '@tiptap/react'
import { Fragment, type ReactNode } from 'react'
import { Link, MemoryRouter, useLocation, useNavigate } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import App from './App'
import * as api from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import * as panels from '@/components/issue-explorer/saved-view-panels'
import * as surface from '@/components/my-issues/my-issues-surface'
import * as lists from '@/components/my-issues/my-issues-list'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import * as historyReader from '@/hooks/use-issue-history'
import * as dialogs from '@/components/ui/action-dialog-service'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { linkRemoteIssues } from '@/store/apply-realtime-patch'
import { CycleTimelineCard } from '@/components/cycles/cycle-timeline'
import { cycleStats } from '@/components/cycles/cycle-model'
import { useCycleGraph } from '@/components/cycles/use-cycle-graph'
import * as activity from '@/components/activity/paged-activity-timeline'
import { ActivityTimeline } from '@/components/activity/activity-timeline'
import { I18nProvider } from '@/i18n/i18n'
import { cyclePath, issuePath, myIssuesPath, teamIssuesPath, teamTriagePath } from '@/lib/app-routes'
import { INBOX_STATE_CAPABILITY, inboxUnread } from '@/lib/inbox-unread'
import { DESKTOP_LAYOUT_QUERY } from '@/lib/layout-breakpoints'
import * as store from '@/lib/local-store-db'
import type { LocalStoreAuthority } from '@/lib/local-store-model'
import type { LocalSlice } from '@/lib/local-store-slice-model'
import * as resume from '@/lib/local-store-resume'
import type { OutboxEdit, OutboxOutcome } from '@/lib/local-store-outbox-model'
import type { IssueUpdateInput } from '@/types/flow'
import { connectLocalOutbox, queueDurableIssueEdit } from '@/lib/local-store-outbox'
import { keepTitleRecovery, readTitleRecovery, titleRecoveryKey } from '@/lib/issue-title-recovery'
import { resetIssueMutationQueue } from '@/lib/issue-mutation-queue'
import { toast } from '@/lib/toast'
import { stubEditorEnvironment } from '@/test/mention-host-harness'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { CycleDetailPage, DetailPane, IssueExplorerPage, MyIssuesPage, WorkspaceSecondaryPage } from '@/lib/route-pages'
import * as realtime from '@/lib/shared-realtime'
import { backlog, completed, label, makeBootstrap, makeIssue, project, started, teammate, viewer } from '@/test/fixtures'
import * as workspaceStore from '@/store/workspace-store'
import type { ActivityEvent, BootstrapData, Comment, Issue, WorkflowState } from '@/types/flow'

vi.mock('@/lib/route-pages', async original => ({
  ...await original<typeof import('@/lib/route-pages')>(),
  CommandMenu: ({ onCreateRelation }: React.ComponentProps<typeof import('@/lib/route-pages').CommandMenu>) =>
    <button onClick={() => void onCreateRelation?.('issue-1', 'related', 'issue-2')}>Link issues</button>,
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

// Resolve the shared route imports during module loading, before any test installs its clock.
await Promise.all([DetailPane, MyIssuesPage, IssueExplorerPage, CycleDetailPage, WorkspaceSecondaryPage].map(page => page.preload()))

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
    readSlice: async (_kind: string, key: string) => ({ meta, slice: slice?.key === key ? slice : undefined }),
    removeSlice: async (_kind: string, key: string) => { if (slice?.key === key) slice = undefined },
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
  titleSave?: (body: { title: string; expectedVersion?: number }) => Promise<Response>
  recordLabels?: Issue['labels']
  editReply?: (issue: Issue, body: unknown) => Issue
  truncatedGraph?: boolean
  remove?: (body: unknown, workspace: string | null, method?: string) => Promise<Response>
  labelGate?: Promise<void>
  labelWrites?: unknown[]
  missingVersion?: boolean
  switched?: boolean
  versionReadStatus?: number
  readback?: (ids: string[]) => Promise<Response>
  refreshSignal?: AbortSignal | null
  triage?: boolean
  triageReply?: () => Response
  preview?: boolean | 'split'
  initialComments?: Comment[]
  initialActivities?: ActivityEvent[]
  older?: Comment
  create?: (key: string, body: string) => Promise<Response>
  post?: Promise<Comment>
  historyStatus?: number
  recordReply?: Promise<Response>
  historyReply?: Promise<Response>
  suggestionReply?: (latest: Comment) => Promise<Response>
  many?: boolean
  previewCycles?: boolean
  holdClosed?: Promise<number>
  singles?: string[]
  batchReply?: Promise<Response>
  batches?: Batch[]; deletedId?: string; visibilityChecks?: number; holdHistory?: Promise<void>; historySignal?: AbortSignal | null; visible?: boolean; failVisibility?: boolean; failGraph?: boolean }
function RouterBack() {
  const navigate = useNavigate()
  const location = useLocation()
  return <button data-testid="router-back" onClick={() => void navigate(-1)}>{location.pathname}</button>
}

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
  if (probe.many) rest.push(...Array.from({ length: 8 }, (_, i) => row(i + 4)))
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
  if (probe.triage) {
    data.teamSettings[issue.team.id] = { triageEnabled: true } as BootstrapData['teamSettings'][string]
    data.states.push(backlog)
    issue = { ...issue, state: backlog, triagedAt: undefined }
  }
  if (probe.previewCycles) data.cycleSettings[cycle.teamId] = { enabled: true } as BootstrapData['cycleSettings'][string]
  probe.setupLabels?.([issue, ...rest], data)
  const workspaceKey = data.workspace.urlKey
  const other = { ...data.workspace, id: 'other-id', urlKey: 'other' }
  const team = issue.team.key
  const route = cycleBoard ? cyclePath(workspaceKey, team, cycle) : mine ? myIssuesPath(workspaceKey)
    : list ? teamIssuesPath(workspaceKey, team, 'active') : issuePath(workspaceKey, issue)
  localStorage.setItem(`${workspaceKey}:cycle-view:${cycle.teamId}:display`, '{"layout":"board"}')
  if (probe.preview) localStorage.setItem(`${workspaceKey}:issue-explorer:team:${cycle.teamId}:details`, 'true')
  if (probe.preview === 'split') localStorage.setItem(`${workspaceKey}:issue-explorer:team:${cycle.teamId}:active:display`,
    '{"layout":"split","grouping":"none","nestedSubIssues":false}')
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
  const comments: Comment[] = probe.initialComments ?? []
  const activities: ActivityEvent[] = probe.initialActivities ?? []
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
    if (path === record && probe.recordReply) return probe.recordReply
    if (path === record && probe.versionReadStatus) {
      if (probe.versionReadStatus === 404) probe.deletedId = issue.id
      return Response.json({}, { status: probe.versionReadStatus })
    }
    if (path === records + '/' + issue.identifier || path === record) return probe.visible === false ? Response.json({}, { status: 404 }) : Response.json(probe.recordLabels ? { ...issue, labels: probe.recordLabels } : issue)
    if (path === records + '/visibility') probe.visibilityChecks = (probe.visibilityChecks ?? 0) + 1
    if (path === records + '/visibility' && probe.failVisibility) return Response.json({}, { status: 500 })
    if (path === records + '/visibility') return Response.json({ ids: probe.previewCycles ? JSON.parse(String(init.body)).ids : probe.visible ? [issue.id] : [] })
    if (path === record + '/comments' && probe.create) return probe.create(new Headers(init.headers).get('Idempotency-Key') ?? '', JSON.parse(String(init.body)).body)
    if (path === record + '/comments' && probe.post) return Response.json(await probe.post)
    if (probe.preview) {
      const next = rest.find(row => path === records + '/' + row.id || path === records + '/' + row.id + '/history')
      if (next) return Response.json(path.endsWith('/history') ? { comments: [], activities: [] } : next)
    }
    if (path === history) {
      if (probe.historyStatus) return Response.json({}, { status: probe.historyStatus })
      if (params.get('commentsCursor') === 'more' && probe.older) return Response.json({ comments: [probe.older], activities })
      probe.historySignal = init.signal
      if (probe.historyReply) return probe.historyReply
      if (probe.holdHistory) await probe.holdHistory
      return Response.json({ comments, activities, commentsCursor: probe.older && 'more' })
    }
    if (path === graph && probe.failGraph) return Response.json({}, { status: 404 })
    if (path === actions) return probe.suggestionReply?.(comments.at(-1)!) ?? Response.json([])
    if (url === badge) return Response.json({ unreadCount })
    if (path === '/api/notifications/state') return Response.json({ revision: '0', unreadCount: 0, invalidated: false })
    if (path === graph) return Response.json({ cycleId: cycle.id, truncated: probe.truncatedGraph, summary: { scope: 3, completed: 0, started: issue.state.id === started.id ? 2 : 1 },
      days: [], breakdown: { assignees: [], labels: [], projects: [] } })
    if (path === records + '/batch' && probe.batches) {
      const body: Batch = JSON.parse(String(init.body))
      if (probe.batchReply) { probe.batches.push(body); return probe.batchReply }
      if (!probe.batches.length) issue = { ...issue, priority: 4, priorityLabel: 'Low', version: 2 }
      probe.batches.push(body)
      const selected = [issue, ...rest].filter(row => body.issueIds.includes(row.id))
      const current = selected.filter(row => body.expectedVersions && body.expectedVersions[row.id] !== row.version)
      if (current.length) return Response.json({ code: 'VERSION_CONFLICT', error: 'Conflict', current, staleIds: current.map(row => row.id) }, { status: 409 })
      for (const row of selected) Object.assign(row, body.update, { priorityLabel: 'Medium', version: row.version + 1 })
      return Response.json(selected)
    }
    if (path === records && probe.triageReply) return probe.triageReply()
    if (path === records || path === groups) {
      // No sub-issues. A positive hierarchy probe switches My issues to a tree.
      if (params.get('filter')?.includes('hasSubIssues')) return Response.json({ groups: [] })
      if (path === records && JSON.parse(params.get('filter') ?? 'null')?.field === 'id') {
        probe.refreshSignal = init.signal
        if (probe.readback) return probe.readback(JSON.parse(params.get('filter')!).values)
      }
      const rows = [issue, ...rest].filter(item => !removed.has(item.id) && item.id !== probe.deletedId && (!mine || item.assignee?.id === viewer.id))
      if (probe.many) return Response.json(path === groups
        ? { groups: [{ value: 'all', count: rows.length }] }
        : { items: rows.map(item => ({ ...item, isSummary: true })), hasMore: false })
      if (probe.recordLabels && rows[0]) rows[0] = { ...rows[0], isSummary: true }
      if (probe.missingVersion && rows[0]?.id === issue.id) rows[0] = { ...rows[0], version: 0 }
      const by = params.get('groupBy')
      if (path === groups && by === 'cycle') {
        const count = params.has('filter') && probe.holdClosed ? await probe.holdClosed
          : rows.filter(row => row.cycleId === cycle.id && (!params.has('filter') || row.state.type === 'completed')).length
        return Response.json({ groups: [{ value: cycle.id, count }] })
      }
      const group = (item: Issue) => by === 'cases' ? item.priority === 1 ? 'focus-urgent' : 'focus-active'
        : by === 'priority' ? String(item.priority) : by === 'none' ? 'all' : item.state.id
      const result = new Map<string, Issue[]>()
      for (const item of rows) result.set(group(item), [...result.get(group(item)) ?? [], item])
      if (path === groups) return Response.json({ groups: Array.from(result, ([value, items]) => ({ value, count: items.length })) })
      return Response.json({ items: params.has('groupValue') ? result.get(params.get('groupValue')!) ?? [] : rows, hasMore: false })
    }
    return Response.json([])
  })
  await act(async () => {
    render(<MemoryRouter initialEntries={[...(probe.triageReply ? [myIssuesPath(workspaceKey)] : []), probe.triage ? { pathname: route, state: { returnTo: teamTriagePath(workspaceKey, team) } } : route]}>
      <RouterBack/>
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
  expect(document.body.textContent).toContain(probe.triageReply ? 'Triage' : page === 'unaffected' ? 'Task 2' : issue.title)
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
  const opening = counts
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
  return { opening, counts: () => counts, data, confirmStatus, comments, retainedView: () => stream.localStore?.issueView, connected: (value: boolean) => act(() => stream.onStatus(value)), probe, estimation, changeDates, send, measure, shared, refresh, graph, actions, detail, journal, retainedList, disk,
    unread: () => unreadCount, cursor: () => stream.cursor?.(), head: () => String(seq),
    workspace: () => stream.workspaceKey, edit, editSecond, changeStatus: () => edit(teammate.id, todo), revoke, after,
    unshare: () => send('issue.unshared', {}), reads: (path: string) => counts[path] ?? 0, groups: groups + '?groupBy=status', history }
}

const cycleGroups = '/api/issue-records/groups?groupBy=cycle'
async function openPreview(n: number) {
  fireEvent.click(document.querySelector(`[data-issue-row-id="issue-${n}"]`)!)
  await advance(500)
  expect(document.querySelector('.issue-view')).toHaveTextContent(`TST-${n}`)
}

it('shares cycle reads across keyed issue previews', async () => {
  const { reads } = await openPage({ page: 'list', local: false, inbox: 'none' }, { preview: true, previewCycles: true })
  await openPreview(1)
  await openPreview(2)
  expect(reads(cycleGroups)).toBe(2)
})

it('updates late cycle counts without redrawing the preview activity', async () => {
  const timeline = vi.spyOn(activity, 'PagedActivityTimeline')
  let finish!: (count: number) => void
  const holdClosed = new Promise<number>(resolve => { finish = resolve })
  await openPage({ page: 'list', local: false, inbox: 'none' }, { preview: true, previewCycles: true, holdClosed })
  await openPreview(2)
  expect(timeline).toHaveBeenCalled()
  timeline.mockClear()
  await act(async () => finish(1))
  const ring = document.querySelector('.issue-view .cycle-picker .cycle-progress-icon__value')!
  expect(parseFloat(ring.getAttribute('stroke-dashoffset')!)).toBeCloseTo(26.95, 2)
  expect(timeline).not.toHaveBeenCalled()
})

it('updates the first preview cycle menu after a teammate completes another issue', async () => {
  const { edit, reads, changeDates, revoke } = await openPage({ page: 'list', local: false, inbox: 'none' }, { preview: true, previewCycles: true })
  await openPreview(2)
  const ring = '.cycle-progress-icon__value'
  const offset = (selector: string) => parseFloat(document.querySelector(selector + ' ' + ring)!.getAttribute('stroke-dashoffset')!)
  expect(offset('.issue-view .cycle-picker')).toBeCloseTo(39.91, 2)
  edit(teammate.id, completed)
  await advance(1500)
  expect(offset('.issue-view .cycle-picker')).toBeCloseTo(26.95, 2)
  changeDates({ endsAt: '2026-08-15T00:00:00Z' })
  await advance(2000)
  expect(reads(cycleGroups)).toBe(6)
  revoke()
  await advance(500)
  expect(reads(cycleGroups)).toBe(8)
  fireEvent.click(screen.getAllByLabelText('Change cycle. Current cycle is Sprint')[0])
  await advance(100)
  expect(offset('[role="option"]')).toBeCloseTo(26.95, 2)
})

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
  expect(await measure('burst')).toEqual({ ...shared(10), ...((assigned || byPriority) && refresh(2)) })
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

it('keeps the cycle detail deadline while hidden in StrictMode', async () => {
  vi.useFakeTimers()
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  const read = vi.fn(async () => Response.json({ version: 1 }))
  vi.stubGlobal('fetch', read)
  const view = renderHook(() => useCycleGraph('one', 'initial'), { reactStrictMode: true })
  await advance(250)
  expect(read).toHaveBeenCalledOnce()
  expect(view.result.current.graph).toMatchObject({ version: 1 })
})

it('combines live timeline graphs, catches up on return and keeps local deadlines', async () => {
  vi.useFakeTimers()
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  let issues = [makeIssue()]
  let version = 0
  const read = vi.fn(async () => Response.json({ version }))
  vi.stubGlobal('fetch', read)
  const view = renderHook(({ rows, key }) => useCycleGraph('one', key, rows), { initialProps: { rows: issues, key: '0' } })
  const edit = (remote = true) => {
    const next = [{ ...issues[0], version: ++version }]
    if (remote) linkRemoteIssues(issues, next)
    issues = next
    view.rerender({ rows: issues, key: String(version) })
  }
  await advance(250)
  read.mockClear()
  for (let i = 0; i < 20; i++) {
    edit()
    await advance(500)
    if (i === 7) expect(read.mock.calls.length).toBeGreaterThan(1)
  }
  await advance(2500)
  expect(read.mock.calls.length).toBeLessThanOrEqual(6)
  expect(view.result.current.graph).toMatchObject({ version: 20 })
  read.mockClear()
  visibility.mockReturnValue('hidden')
  edit()
  await advance(3500)
  expect(read).not.toHaveBeenCalled()
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(250)
  expect(view.result.current.graph).toMatchObject({ version: 21 })
  edit()
  edit(false)
  await advance(250)
  expect(view.result.current.graph).toMatchObject({ version: 23 })
  await advance(3000)
  expect(read).toHaveBeenCalledTimes(2)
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

it.each(['list', 'board'] as const)('groups remote summaries and opens the updated %s menu before the trailing read', async page => {
  const { send, groups, reads } = await openPage({ page, local: false, inbox: 'none' })
  for (let i = 0; i < 3; i++) {
    const issue = makeIssue({ id: 'remote-' + i, isSummary: true, version: 2 })
    send('issue.updated', { issue }, issue.id)
    await advance(80)
    await advance(120)
  }
  expect.soft(reads(groups)).toBe(1)
  const issue = makeIssue({ id: 'issue-1', identifier: 'TST-1', title: 'New title', priority: 4, sortOrder: 99, isSummary: true, version: 2 })
  send('issue.updated', { issue })
  await advance(80)
  const row = document.querySelector(page === 'list' ? '[data-issue-row-id="issue-1"]' : '[data-board-card][aria-label="TST-1 New title"]')!
  expect(row).toHaveTextContent('New title')
  fireEvent.contextMenu(row)
  expect(screen.getByText('Delete')).toBeVisible()
  expect(reads(groups)).toBe(1)
})

it.each(['list', 'board'] as const)('uses the latest %s row on the first menu action during repeated remote edits', async page => {
  const { send, groups, reads } = await openPage({ page, local: false, inbox: 'none' })
  const copy = vi.fn().mockResolvedValue(undefined)
  Object.defineProperty(navigator, 'clipboard', { value: { writeText: copy }, configurable: true })
  for (const version of [2, 3]) {
    const entity = makeIssue({ version, identifier: 'TST-' + version, title: 'Changed ' + version, priority: version + 1, sortOrder: version })
    send('issue.updated', { entity })
    await advance(80)
    await advance(920)
  }
  expect(reads(groups)).toBe(1)
  const row = document.querySelector(page === 'list' ? '[data-issue-row-id="issue-1"]' : '[data-board-card][aria-label="TST-3 Changed 3"]')!
  expect(row).toHaveTextContent('Changed 3')
  fireEvent.contextMenu(row)
  fireEvent.keyDown(screen.getByText('Copy').closest('[role=menuitem]')!, { key: 'ArrowRight' })
  fireEvent.click(screen.getByText('Copy title'))
  await advance(0)
  expect(copy).toHaveBeenCalledExactlyOnceWith('Changed 3')
})

it('bounds foreign list reads, refreshes after the last edit and cancels on access loss or leave', async () => {
  const { edit, reads, groups, revoke } = await openPage({ page: 'list', local: false, inbox: 'none' })
  const wave = () => reads(groups)
  for (let i = 0; i < 10; i++) {
    edit()
    await advance(80)
    await advance(80)
    expect(wave()).toBe(1)
    await advance(40)
  }
  await advance(1159)
  expect(wave()).toBe(1)
  await advance(1)
  expect(wave()).toBe(2)
  edit()
  await advance(80)
  edit(viewer.id)
  await advance(80)
  await advance(80)
  expect(wave()).toBe(3)
  await advance(5000)
  const burst = async () => {
    for (let i = 0; i < 2; i++) {
      edit()
      await advance(80)
      await advance(120)
    }
  }
  await burst()
  expect(wave()).toBe(4)
  revoke()
  await advance(0)
  expect(wave()).toBe(5)
  await advance(5000)
  expect(wave()).toBe(5)
  await burst()
  cleanup()
  await advance(5000)
  expect(wave()).toBe(6)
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
  expect(document.querySelector('.issue-view')).toBeNull()
  fireEvent.click(screen.getByText('Return to page'))
  await advance(500)
  expect(document.querySelector('.issue-view')).toBeInTheDocument()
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
  await advance(5000)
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
  await advance(5000)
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

it.each([400, 404])('offers retry only for a recoverable comment refresh failure (%s)', async status => {
  let release!: () => void
  const { probe, send, history, reads } = await openPage({ page: 'issue', local: false, inbox: 'none' },
    { holdHistory: new Promise<void>(resolve => { release = resolve }) })
  expect(probe.historySignal?.aborted).toBe(false)
  probe.historyStatus = status
  send('comment.created', { entity: makeIssue(), commentId: 'reply' })
  await advance(100)
  expect(reads(history)).toBe(1)
  release()
  await advance(100)
  if (status === 404) {
    expect(document.querySelector('.issue-view')).toBeNull()
    expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
    expect(reads(history)).toBe(1)
    return
  }
  expect(document.body.textContent).toContain('Could not load issue history')
  probe.historyStatus = undefined
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(100)
  expect(reads(history)).toBe(2)
  expect(document.body.textContent).not.toContain('Could not load issue history')
})

const firstComment = { id: 'existing', version: 1, body: 'Before opening the issue', createdAt: '2026-08-02T18:00:00Z', reactions: {}, user: teammate }

function pending<T>() {
  let resolve!: (value: T) => void
  let reject!: (error: unknown) => void
  const promise = new Promise<T>((done, fail) => { resolve = done; reject = fail })
  return { promise, resolve, reject }
}

function observeWorkspace() {
  const hook = vi.spyOn(historyReader, 'useIssueHistory')
  return () => hook.mock.calls.at(-1)![0].data!
}

const previewList = { page: 'list', local: false, inbox: 'none' } as const

it('keeps a refused preview closed when a summary finishes in the same update', async () => {
  const current = observeWorkspace()
  await openPage(previewList, { preview: true, recordLabels: [label] })
  const record = pending<Issue>()
  let refuse!: (error: ApiError) => void
  vi.spyOn(api, 'fetchIssueRecord').mockReturnValue(record.promise)
  vi.spyOn(api, 'fetchIssueHistory').mockReturnValue(new Promise((_, reject) => { refuse = reject }))
  await openPreview(1)
  await act(async () => {
    refuse(new ApiError('Forbidden', 403))
    record.resolve(makeIssue())
  })
  await advance(200)
  expect(document.querySelector('.issue-view')).toBeNull()
  expect(current().issues.map(row => row.id)).not.toContain('issue-1')
})

it.each(['record', 'older'])('clears preview history on a refused %s read', async source => {
  const current = observeWorkspace()
  const record = pending<Response>()
  const { probe } = await openPage(previewList, { preview: true, initialComments: [firstComment], older: firstComment,
    recordLabels: [label], recordReply: record.promise })
  await openPreview(1)
  expect(current().comments['issue-1']).toHaveLength(1)
  if (source === 'record') record.resolve(Response.json({}, { status: 404 }))
  else {
    probe.historyStatus = 403
    fireEvent.click(screen.getByText('Older activity'))
  }
  await advance(200)
  expect(document.querySelector('.issue-view')).toBeNull()
  for (const map of [current().comments, current().activities, current().issueHistoryCursors]) expect(map ?? {}).not.toHaveProperty('issue-1')
})

it('honors a preview refusal while a newer live read is running', async () => {
  const head = pending<Response>()
  const { probe, send, reads, history } = await openPage(previewList, { preview: true, historyReply: head.promise })
  await openPreview(1)
  const initial = probe.historySignal
  probe.historyReply = pending<Response>().promise
  send('comment.created', { entity: makeIssue() })
  await advance(100)
  expect(reads(history)).toBe(2)
  expect(initial?.aborted).toBe(false)
  head.resolve(Response.json({}, { status: 403 }))
  await advance(100)
  expect(Boolean(document.querySelector('.issue-view'))).toBe(false)
  expect(probe.historySignal?.aborted).toBe(true)
})

it.each(['closed', 'opening', 'force', 'retained'])('refreshes missed preview history on return (%s)', async stage => {
  const { send, comments, reads, history, revoke } = await openPage({ ...previewList, local: stage === 'retained' }, { preview: true, visible: true })
  await openPreview(1)
  fireEvent.click(screen.getByLabelText('Close issue preview'))
  const open = () => fireEvent.click(document.querySelector('[data-issue-row-id="issue-1"]')!)
  if (stage === 'opening' || stage === 'force') open()
  comments.push(firstComment)
  if (stage === 'force') revoke()
  else send('comment.created', { entity: makeIssue(), commentId: firstComment.id })
  await advance(80)
  expect(reads(history)).toBe(1)
  if (stage === 'closed' || stage === 'retained') open()
  await advance(300)
  expect(reads(history)).toBe(2)
  expect(document.querySelector('.issue-view')).toHaveTextContent(firstComment.body)
})

it('closes a preview on a refused record during a relation command', async () => {
  const { probe } = await openPage(previewList, { preview: true })
  await openPreview(1)
  probe.recordReply = Promise.resolve(Response.json({}, { status: 403 }))
  probe.historyReply = pending<Response>().promise
  fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
  fireEvent.click(screen.getByText('Link issues'))
  await advance(200)
  expect(Boolean(document.querySelector('.issue-view'))).toBe(false)
  expect(probe.historySignal?.aborted).toBe(true)
})

it('keeps newer preview history when a relation command finishes reading records', async () => {
  const current = observeWorkspace()
  const { probe, send, comments, reads, history } = await openPage(previewList, { preview: true, initialComments: [firstComment] })
  await openPreview(1)
  const record = pending<Response>()
  probe.recordReply = record.promise
  fireEvent.keyDown(document.body, { key: 'k', metaKey: true })
  fireEvent.click(screen.getByText('Link issues'))
  await advance(200)
  expect(reads(history)).toBe(2)
  comments[0] = { ...firstComment, version: 2, body: 'Edited by teammate' }
  send('comment.updated', { entity: makeIssue(), commentId: firstComment.id })
  await advance(200)
  expect(document.querySelector('.issue-view')).toHaveTextContent(comments[0].body)
  record.resolve(Response.json(makeIssue({ title: 'Linked task', version: 3 })))
  await advance(200)
  expect(current().issues.find(row => row.id === 'issue-1')?.title).toBe('Linked task')
  expect(document.querySelector('.issue-view')).toHaveTextContent(comments[0].body)
})

const myPost = { ...firstComment, id: 'saved', user: viewer, body: 'Posted today' }
function submitPost() {
  const box = screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
  act(() => { box.editor.commands.insertContent(myPost.body) })
  fireEvent.click(within(box.closest<HTMLElement>('.composer')!).getByRole('button', { name: 'Submit comment' }))
}

it('keeps list activity and a pending post when another retained preview loads', async () => {
  const current = observeWorkspace()
  const post = pending<Comment>()
  const activity = { id: 'first', type: 'issue.created', createdAt: firstComment.createdAt, actor: viewer, metadata: {} }
  await openPage({ ...previewList, local: true }, { preview: true, post: post.promise, initialActivities: [activity] })
  await openPreview(1)
  submitPost()
  await advance(50)
  expect(current().comments['issue-1'][0].body).toBe(myPost.body)
  await openPreview(2)
  expect(current().issueHistoryCursors).toHaveProperty('issue-2')
  post.resolve(myPost)
  await advance(100)
  expect.soft(current().activities['issue-1']).toEqual([activity])
  expect(current().comments['issue-1']).toEqual([myPost])
})

it.each(['issue', 'list'] as const)('shows a pending comment once before its server ID arrives on the %s', async page => {
  const post = pending<Comment>()
  const { comments, send, reads, history } = await openPage({ ...previewList, page }, { preview: page === 'list', post: post.promise })
  if (page === 'list') await openPreview(1)
  submitPost()
  await advance(50)
  comments.push(myPost, { ...myPost, id: 'other-tab' })
  send('comment.created', { entity: makeIssue(), commentId: myPost.id })
  await advance(200)
  expect(reads(history)).toBe(page === 'list' ? 2 : 1)
  expect.soft(document.querySelectorAll('.comment-card').length).toBe(1)
  post.resolve(myPost)
  await advance(200)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(2)
  for (const id of ['saved', 'other-tab']) expect(document.querySelector('[data-activity-anchor="comment-' + id + '"]')).toHaveTextContent(myPost.body)
})

it('shows existing comments on a first visit to a paged split list', async () => {
  await openPage({ page: 'list', local: false, inbox: 'none' },
    { preview: 'split', recordLabels: [label], initialComments: [firstComment],
      initialActivities: [{ id: 'first', type: 'issue.created', createdAt: firstComment.createdAt, actor: viewer, metadata: {} }] })
  const pane = document.querySelector('.issue-view')
  expect(pane).toHaveTextContent('Task 1')
  expect(pane).toHaveTextContent(firstComment.body)
  expect(pane?.querySelector('#activity-first')).toHaveTextContent('created')
})

it('reads only the last record and history after ten fast split selections and cancels the first read', async () => {
  let release!: () => void
  const { probe, counts, opening, history } = await openPage({ page: 'list', local: false, inbox: 'none' },
    { preview: 'split', many: true, initialComments: [firstComment], holdHistory: new Promise<void>(resolve => { release = resolve }) })
  expect(probe.historySignal?.aborted).toBe(false)
  expect(document.querySelector('.issue-view [role=status].issue-history-state')).toHaveTextContent('Loading activity...')
  expect(opening[history]).toBe(1)
  for (let i = 2; i <= 11; i++) {
    fireEvent.keyDown(document.body, { key: 'ArrowDown' })
    await advance(35)
    expect(document.querySelector('.issue-view')).toHaveTextContent('TST-' + i)
  }
  expect(probe.historySignal?.aborted).toBe(true)
  release()
  await advance(300)
  expect(document.querySelector('.issue-view')).not.toHaveTextContent(firstComment.body)
  expect(Object.fromEntries(Object.entries(counts()).filter(([url]) => /issue-records\/issue-/.test(url)))).toEqual({
    '/api/issue-records/issue-11': 1, '/api/issue-records/issue-11/history': 1,
  })
})

it('retries split history, receives live comments and reactions and opens older activity', async () => {
  const { probe, comments, send, reads, history } = await openPage({ page: 'list', local: false, inbox: 'none' },
    { preview: 'split', historyStatus: 400, initialComments: [firstComment], older: { ...firstComment, id: 'old', body: 'Older discussion' } })
  expect(document.querySelector('.issue-view')).toHaveTextContent('Could not load issue history')
  probe.historyStatus = undefined
  fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
  await advance(200)
  expect(document.querySelector('.issue-view')).toHaveTextContent(firstComment.body)
  comments.push({ ...firstComment, id: 'second', body: 'Incoming message' })
  send('comment.created', { entity: makeIssue(), commentId: 'second' })
  await advance(200)
  expect(document.querySelector('.issue-view')).toHaveTextContent('Incoming message')
  comments[1] = { ...comments[1], reactions: { '👍': [teammate.id] } }
  send('comment.reaction_toggled', { entity: makeIssue(), commentId: 'second' })
  await advance(200)
  expect(document.querySelector('.comment-card .reaction-pills')).toHaveTextContent('👍1')
  expect(reads(history)).toBe(3)
  fireEvent.click(screen.getByText('Older activity'))
  await advance(200)
  expect(document.querySelector('.issue-view')).toHaveTextContent('Older discussion')
})

it.each(['forced', 'manual'])('keeps the correct Back destination after a %s issue exit', async mode => {
  const { probe, send } = await openPage(previewList)
  const back = screen.getByTestId('router-back')
  fireEvent.click(screen.getByText('Local list'))
  await advance(500)
  const list = back.textContent
  expect(list).toContain('my-issues')
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(500)
  const issue = back.textContent
  expect(issue).toContain('/issue/TST-1')
  if (mode === 'forced') {
    probe.historyStatus = 403
    send('comment.updated', { entity: makeIssue(), commentId: firstComment.id })
  } else fireEvent.keyDown(document.body, { key: 'Escape' })
  await advance(1500)
  expect(back.textContent).not.toBe(issue)
  probe.historyStatus = undefined
  fireEvent.click(back)
  await advance(500)
  expect(back.textContent).toBe(mode === 'forced' ? list : issue)
})

it.each([403, 404])('closes the preview when its history returns %s', async historyStatus => {
  await openPage({ page: 'list', local: false, inbox: 'none' }, { preview: true, historyStatus })
  const path = screen.getByTestId('router-back').textContent
  fireEvent.click(document.querySelector('[data-issue-row-id="issue-1"]')!)
  expect(document.querySelector('.issue-view')).toBeVisible()
  await advance(500)
  expect(document.querySelector('.issue-view')).toBeNull()
  expect(screen.getByTestId('router-back').textContent).toBe(path)
})

it('closes the preview when access changes on an older history page', async () => {
  const { probe } = await openPage({ page: 'list', local: false, inbox: 'none' },
    { preview: true, older: firstComment })
  fireEvent.click(document.querySelector('[data-issue-row-id="issue-1"]')!)
  await advance(500)
  probe.historyStatus = 403
  fireEvent.click(screen.getByText('Older activity'))
  await advance(500)
  expect(document.querySelector('.issue-view')).toBeNull()
})

it.each(['workspace', 'account'])('cancels split history on %s change', async change => {
  let release!: () => void
  const { probe, workspace } = await openPage({ page: 'list', local: false, inbox: 'none' },
    { preview: 'split', initialComments: [firstComment], holdHistory: new Promise<void>(resolve => { release = resolve }) })
  expect(probe.historySignal?.aborted).toBe(false)
  fireEvent.click(screen.getByText('Switch ' + change))
  await advance(1500)
  if (change === 'account') {
    probe.switched = true
    fireEvent.click(screen.getByText('Sign in'))
    await advance(1000)
    expect(screen.queryByText('Sign in')).toBeNull()
  } else expect(workspace()).toBe('other')
  expect(probe.historySignal?.aborted).toBe(true)
  release()
  await advance(500)
  expect(document.body).not.toHaveTextContent(firstComment.body)
})

it.each([true, false])('keeps a split comment across a late history response (post confirmed=%s)', async confirmed => {
  let release!: () => void, save!: (comment: Comment) => void
  await openPage({ page: 'list', local: false, inbox: 'none' }, {
    preview: 'split', initialComments: [firstComment], holdHistory: new Promise<void>(resolve => { release = resolve }),
    post: new Promise<Comment>(resolve => { save = resolve }),
  })
  const saved = { ...firstComment, id: 'mine', user: viewer, body: 'My new comment' }
  const box = screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
  act(() => { box.editor.commands.insertContent(saved.body) })
  fireEvent.click(screen.getByRole('button', { name: 'Submit comment' }))
  if (confirmed) save(saved)
  await advance(50)
  expect(document.querySelector('.comment-card')).toHaveTextContent(saved.body)
  release()
  await advance(200)
  expect(document.querySelector('.issue-view')).toHaveTextContent(firstComment.body)
  expect(document.querySelector('.issue-view')).toHaveTextContent(saved.body)
  if (!confirmed) save(saved)
  await advance(200)
  expect(document.querySelector('[data-activity-anchor="comment-mine"]')).toHaveTextContent(saved.body)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(2)
})

it('verifies retained preview history before redisplay and refreshes on live comments', async () => {
  const { comments, send, reads, history } = await openPage({ page: 'list', local: true, inbox: 'none' },
    { preview: true, initialComments: [firstComment] })
  const open = () => fireEvent.click(document.querySelector('[data-issue-row-id="issue-1"]')!)
  open()
  await advance(500)
  expect(document.querySelector('.issue-view')).toHaveTextContent(firstComment.body)
  expect(reads(history)).toBe(1)
  fireEvent.click(screen.getByLabelText('Close issue preview'))
  open()
  expect(document.querySelector('.issue-view')).not.toHaveTextContent(firstComment.body)
  await advance(500)
  expect(document.querySelector('.issue-view')).toHaveTextContent(firstComment.body)
  expect(reads(history)).toBe(1)
  comments.push({ ...firstComment, id: 'later', body: 'After reopening' })
  send('comment.created', { entity: makeIssue(), commentId: 'later' })
  await advance(500)
  expect(document.querySelector('.issue-view')).toHaveTextContent('After reopening')
  expect(reads(history)).toBe(2)
})

it('opens the full issue with one record and one history read', async () => {
  const { opening, history } = await openPage({ page: 'issue', local: false, inbox: 'none' })
  expect(opening[history]).toBe(1)
  expect(opening['/api/issue-records/TST-1']).toBe(1)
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

it.each(['absent', 'refused'])('Back leaves Triage after replacing an initially %s issue', async reason => {
  const second = makeIssue({ id: 'issue-2', identifier: 'TST-2', state: backlog, triagedAt: undefined })
  const { data } = await openPage({ page: 'issue', local: false, inbox: 'none' }, {
    triage: true, triageReply: () => reason === 'absent' ? Response.json({ items: [second] }) : Response.json({}, { status: 403 }),
  })
  const back = screen.getByTestId('router-back')
  expect(back).toHaveTextContent(teamTriagePath(data.workspace.urlKey, second.team.key))
  fireEvent.click(back)
  await advance(500)
  expect(back).toHaveTextContent(myIssuesPath(data.workspace.urlKey))
})

it.each(['detail', 'peek', 'triage'])('sends rapid label choices in order from %s while the first save waits', async view => {
  const gate = pending<void>()
  const labelWrites: unknown[] = []
  const peek = view === 'peek'
  await openPage({ ...previewList, page: peek ? 'list' : 'issue' }, {
    preview: peek, triage: view === 'triage', labelGate: gate.promise, labelWrites,
  })
  if (peek) await openPreview(1)
  if (view === 'triage') expect(document.querySelector('.flow-triage-issue-panel')).toBeInTheDocument()
  fireEvent.click(screen.getByRole('button', { name: view === 'triage' ? 'Change labels' : 'Add labels' }))
  const alpha = () => screen.getByRole('option', { name: /Alpha/ })
  for (const checked of ['true', 'false', 'true']) {
    fireEvent.click(alpha())
    expect(alpha()).toHaveAttribute('aria-checked', checked)
  }
  await advance(100)
  expect(labelWrites).toEqual([{ addedLabelIds: ['Alpha'] }])
  gate.resolve()
  await advance(500)
  expect(labelWrites).toEqual([{ addedLabelIds: ['Alpha'] }, { removedLabelIds: ['Alpha'] }, { addedLabelIds: ['Alpha'] }])
  expect(alpha()).toHaveAttribute('aria-checked', 'true')
  if (view === 'triage') expect(screen.getByLabelText('Change labels')).toHaveTextContent('1')
  else expect(screen.getByLabelText('Selected labels')).toHaveTextContent('Alpha')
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

it('reuses a confirmed Assigned drill row on another issue update and removes the label', async () => {
  const panel = vi.spyOn(panels, 'SavedViewInsightsPanel').mockImplementation(() => <></>)
  const toolbar = vi.spyOn(surface, 'MyIssuesSurface')
  const list = vi.spyOn(lists, 'MyIssuesList')
  const stores = vi.spyOn(workspaceStore, 'createWorkspaceStore')
  const labelWrites: unknown[] = []
  let first!: Issue
  const { send, data } = await openPage({ ...previewList, page: 'assigned' }, {
    labelGate: Promise.resolve(), labelWrites,
    setupLabels(issues, workspace) {
      first = issues[0]
      first.labels = [workspace.labels[1]]
    },
  })
  act(() => toolbar.mock.lastCall![0].onInsightsOpenChange!(true))
  const drill = { ...issueToExplorerRow(first, data.workspace.urlKey), viewMatch: true, myActivityAt: first.createdAt }
  act(() => panel.mock.lastCall![0].onDrillChange!([drill]))
  const row = () => list.mock.lastCall![0].groups.flatMap(group => group.issues).find(item => item.id === first.id)!
  fireEvent.click(issueRow().querySelector('[data-property="labels"]')!)
  await pickOption('Alpha')
  const confirmed = row()
  expect(confirmed).toMatchObject({ version: 2, myActivityAt: first.createdAt, viewMatch: true })
  const issue = makeIssue({ id: 'issue-8', identifier: 'TST-8', isSummary: true, version: 2 })
  send('issue.updated', { issue }, issue.id)
  await advance(80)
  expect(stores.mock.lastCall![0]?.issues.some(item => item.id === issue.id)).toBe(true)
  expect(row()).toBe(confirmed)
  await pickOption('Alpha')
  expect(labelWrites).toEqual([{ addedLabelIds: ['Alpha'] }, { removedLabelIds: ['Alpha'] }])
})

it('retries the newer team label after an older timeout read finishes', async () => {
  const read = pending<Response>(), batches: Batch[] = []
  const rows: Issue[] = []
  const { probe, data } = await openPage(previewList, {
    batches, batchReply: pending<Response>().promise, readback: () => read.promise,
    setupLabels(issues, workspace) {
      rows.push(...issues.slice(0, 2))
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
    },
  })
  for (const n of [1, 2]) fireEvent.click(issueRow(n).querySelector('[role="checkbox"]')!)
  const choose = async (name: string) => {
    fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
    await pickOption('Change or add labels')
    await pickOption(name)
  }
  await choose('Alpha')
  for (const row of rows) { row.labels = [data.labels[0]]; row.version++ }
  await advance(31_000)
  expect(probe.refreshSignal).toBeDefined()
  probe.batchReply = Promise.resolve(Response.json({}, { status: 403 }))
  await choose('Beta')
  expect(batches).toHaveLength(2)
  read.resolve(Response.json({ items: rows, hasMore: false }))
  await advance(1000)
  for (const n of [1, 2]) expect(issueRow(n)).toHaveAttribute('data-selected', 'true')
  probe.batchReply = Promise.resolve(Response.json(rows.map(row => ({ ...row, version: 3, labels: data.labels }))))
  await choose('Beta')
  expect(batches[2]).toEqual({ issueIds: rows.map(row => row.id), update: { addedLabelIds: ['Beta'] } })
})

async function checkingAlpha(bulk = false, preview = false) {
  const write = pending<Response>(), read = pending<Response>(), next = pending<Response>()
  const readback = vi.fn<NonNullable<Probe['readback']>>(() => read.promise)
  const edit = vi.fn().mockReturnValueOnce(write.promise).mockReturnValueOnce(next.promise)
  const rows: Issue[] = [], batches: Batch[] = []
  const { send, data, probe } = await openPage(previewList, {
    preview, edit, readback, batches, batchReply: write.promise, setupLabels(issues, workspace) {
      rows.push(...issues.slice(0, 2))
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      for (const row of rows) row.labels = [workspace.labels[1]]
    },
  })
  const chip = () => issueRow().querySelector('[data-property="labels"]')!
  const select = () => {
    for (const n of [1, 2]) fireEvent.click(issueRow(n).querySelector('[role="checkbox"]')!)
  }
  const choose = async (many: boolean) => {
    if (many) {
      fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
      await pickOption('Change or add labels')
    } else fireEvent.click(chip())
    await pickOption('Alpha')
    if (!many) fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  }
  if (bulk) select()
  await choose(bulk)
  send('issue.shared', {}, 'issue-3')
  await advance(2000)
  const saved = rows.slice(0, bulk ? 2 : 1).map(row => ({ ...row, version: 2, labels: data.labels }))
  write.resolve(Response.json(bulk ? saved : saved[0]))
  probe.batchReply = next.promise
  await advance(100)
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Alpha'))
  expect(readback).toHaveBeenCalledExactlyOnceWith(saved.map(row => row.id))
  return { edit, read, next, saved, batches, choose, select, chip, readback, rows, probe, send, data }
}

it('shows the directory name on a retained label after the retries finish', async () => {
  const { data, send, chip, read, readback } = await checkingAlpha()
  const fresh = { ...data.labels[0], name: 'Fresh' }
  data.labels = [fresh, data.labels[1]]
  send('label.updated', { label: fresh }, fresh.id)
  await advance(1000)
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Fresh'))
  readback.mockRejectedValue(new TypeError('Failed to fetch'))
  read.reject(new TypeError('Failed to fetch'))
  await advance(11_000)
  expect(readback).toHaveBeenCalledTimes(3)
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Fresh'))
  fireEvent.click(chip())
  expect(screen.getByRole('option', { name: /Fresh/ })).toHaveAttribute('aria-checked', 'true')
})

it.each([200, 403])('keeps a newly confirmed preview through an older negative check (%i)', async status => {
  const { read, next, rows, choose, readback, edit, send, probe } = await checkingAlpha(false, true)
  await choose(false)
  expect(edit.mock.lastCall?.[1]).toEqual({ removedLabelIds: ['Alpha'] })
  Object.assign(rows[0], { version: 3, title: 'Fresh' })
  next.resolve(Response.json(rows[0]))
  await advance(1000)
  await openPreview(1)
  expect(titleField()).toHaveTextContent('Fresh')
  read.resolve(Response.json(status === 403 ? {} : { items: [], hasMore: false }, { status }))
  await advance(11_000)
  expect(readback).toHaveBeenCalledOnce()
  expect(screen.queryByLabelText('Issue title')).toHaveTextContent('Fresh')
  probe.deletedId = rows[0].id
  send('issue.deleted', { deleted: true }, rows[0].id)
  await advance(1000)
  expect(screen.queryByLabelText('Issue title')).toBeNull()
})

it.each(['single', 'mixed', 'checked'])('sends the visible %s label choice during a recheck', async mode => {
  const { edit, read, next, saved, batches, choose, select, chip, rows, data } = await checkingAlpha(mode === 'checked')
  if (mode === 'mixed') select()
  await choose(mode !== 'single')
  const adding = mode === 'mixed'
  const update = adding ? { addedLabelIds: ['Alpha'] } : { removedLabelIds: ['Alpha'] }
  if (mode === 'single') expect(edit.mock.calls.map(([, input]) => input)).toEqual([{ addedLabelIds: ['Alpha'] }, update])
  else {
    expect(batches).toHaveLength(adding ? 1 : 2)
    expect(batches.at(-1)).toEqual({ issueIds: rows.map(row => row.id), update })
  }
  const changed = rows.map(row => ({ ...row, version: 3, labels: adding ? data.labels : row.labels }))
  next.resolve(Response.json(mode === 'single' ? changed[0] : changed))
  await advance(500)
  expect(chip().getAttribute('aria-label')?.includes('Alpha')).toBe(adding)
  read.resolve(Response.json({ items: saved, hasMore: false }))
  await advance(1000)
  expect(chip().getAttribute('aria-label')?.includes('Alpha')).toBe(adding)
  edit.mockResolvedValueOnce(Response.json({ ...changed[0], version: 4, labels: adding ? rows[0].labels : data.labels }))
  await choose(false)
  expect(edit.mock.lastCall?.[1]).toEqual(adding ? { removedLabelIds: ['Alpha'] } : { addedLabelIds: ['Alpha'] })
})

it.each(['older', 'busy', 'offline', 'stalled', 'retry refused', 'retry empty', 'retry success', 'removed'])('keeps confirmed labels through a bounded %s recheck', async mode => {
  const { read, next, saved, readback, rows, probe, send, edit, chip, choose } = await checkingAlpha()
  const older = () => Response.json({ items: [rows[0]], hasMore: false })
  const busy = () => Response.json({}, { status: 503, headers: { 'Retry-After': '2' } })
  const gone = ['retry refused', 'retry empty', 'removed'].includes(mode)
  if (gone) probe.deletedId = rows[0].id
  readback.mockImplementation(async () => {
    if (mode === 'retry refused') return Response.json({}, { status: 403 })
    if (mode === 'retry empty') return Response.json({ items: [], hasMore: false })
    if (mode === 'retry success') return Response.json({ items: saved, hasMore: false })
    return mode === 'older' ? older() : busy()
  })
  if (mode === 'offline') read.reject(new TypeError('Failed to fetch'))
  else if (mode !== 'stalled') read.resolve(mode === 'older' ? older() : busy())
  await advance(400)
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Alpha'))
  if (mode === 'removed') send('issue.deleted', { issueIds: [rows[0].id], deleted: true })
  if (mode === 'offline') act(() => window.dispatchEvent(new Event('online')))
  await advance(9700)
  if (mode === 'stalled') expect(probe.refreshSignal?.aborted).toBe(true)
  expect(readback).toHaveBeenCalledTimes(mode === 'stalled' || mode === 'removed' ? 1 : mode.startsWith('retry') ? 2 : 3)
  if (gone) {
    expect(issueRow()).toBeNull()
    fireEvent.click(issueRow(2).querySelector('[role="checkbox"]')!)
    expect(issueRow(2)).toHaveAttribute('data-selected', 'true')
    return
  }
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Alpha'))
  await choose(false)
  expect(edit.mock.lastCall?.[1]).toEqual({ removedLabelIds: ['Alpha'] })
  next.resolve(Response.json({ ...rows[0], version: 3 }))
  read.resolve(older())
  await advance(1000)
  expect(chip().getAttribute('aria-label')).not.toContain('Alpha')
})

it.each(['visible', 'missing', 'refused', 'superseded', 'duplicate'])('checks a page-only label after an unrelated share (%s)', async outcome => {
  const stores = vi.spyOn(workspaceStore, 'createWorkspaceStore')
  const held = () => stores.mock.lastCall?.[0]?.issues.find(row => row.id === 'issue-1')
  const write = pending<Response>(), read = pending<Response>()
  const readback = vi.fn(() => read.promise)
  const edit = vi.fn().mockReturnValueOnce(write.promise)
  let first!: Issue
  const { send, data, probe, head } = await openPage(previewList, {
    edit, readback, setupLabels(issues, workspace) {
      first = issues[0]
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      first.labels = [workspace.labels[1]]
    },
  })
  const chip = (n = 1) => issueRow(n).querySelector('[data-property="labels"]')!
  fireEvent.click(chip())
  await pickOption('Alpha')
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  send('issue.shared', {}, 'issue-3')
  await advance(2000)
  expect(held()).toBeUndefined()
  const saved = { ...first, version: 2, labels: data.labels }
  write.resolve(Response.json(saved))
  await advance(500)
  expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Alpha'))
  expect(readback).toHaveBeenCalledExactlyOnceWith(['issue-1'])
  fireEvent.click(chip())
  expect(screen.getByRole('option', { name: /Alpha/ })).toHaveAttribute('aria-checked', 'true')
  expect(edit).toHaveBeenCalledOnce()
  if (outcome === 'superseded') {
    probe.deletedId = first.id
    send('issue.unshared', {})
    await advance(2000)
  }
  if (outcome === 'duplicate') {
    const event = { workspaceKey: data.workspace.urlKey, force: true, eventId: 'issue.shared' + head() }
    act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: event })))
  }
  // Subsequent page reads reflect the same visibility as the ID read.
  if (outcome === 'missing' || outcome === 'refused') probe.deletedId = first.id
  read.resolve(outcome === 'refused' ? Response.json({}, { status: 403 })
    : Response.json({ items: outcome === 'missing' ? [] : [{ ...saved, version: 3 }], hasMore: false }))
  await advance(1000)
  if (outcome === 'visible' || outcome === 'duplicate') {
    expect(held()?.version).toBe(3)
    expect(chip()).toHaveAttribute('aria-label', expect.stringContaining('Alpha'))
    edit.mockResolvedValueOnce(Response.json({ ...first, version: 4 }))
    await pickOption('Alpha')
    expect(edit.mock.calls.map(([, input]) => input)).toEqual([{ addedLabelIds: ['Alpha'] }, { removedLabelIds: ['Alpha'] }])
  } else {
    expect(held()).toBeUndefined()
    expect(issueRow()).toBeNull()
    fireEvent.click(issueRow(2).querySelector('[role="checkbox"]')!)
    expect(issueRow(2)).toHaveAttribute('data-selected', 'true')
  }
  expect(readback).toHaveBeenCalledOnce()
})

it.each(['preview', 'deleted', 'child', 'recheck', 'timeout', 'conflict'])('reads a restored record after removal during a late %s reply', async kind => {
  const stores = vi.spyOn(workspaceStore, 'createWorkspaceStore')
  const write = pending<Response>(), read = pending<Response>()
  const edit = vi.fn().mockReturnValueOnce(write.promise)
  const readback = vi.fn(() => read.promise)
  let first!: Issue
  const { send, probe, data, reads, history } = await openPage(previewList, {
    preview: true, edit, readback, batches: [], batchReply: write.promise,
    setupLabels(rows, workspace) {
      first = rows[0]
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      first.labels = [workspace.labels[1]]
    },
  })
  const field = () => screen.getByLabelText('Issue title') as HTMLElement & { editor: Editor }
  if (kind === 'preview') {
    await openPreview(1)
    act(() => { field().focus(); field().editor.commands.setContent('Updated') })
    await advance(700)
  } else if (kind === 'conflict') {
    for (const n of [1, 2]) fireEvent.click(issueRow(n).querySelector('[role="checkbox"]')!)
    fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
    await pickOption('Change priority')
    await pickOption('Medium')
  } else {
    fireEvent.click(issueRow().querySelector('[data-property="labels"]')!)
    await pickOption('Alpha')
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  }
  expect(kind === 'conflict' ? probe.batches : edit.mock.calls).toHaveLength(1)
  if (kind === 'child') first.parentId = 'issue-2'
  const saved = { ...first, title: 'Updated', version: 2, labels: data.labels }
  if (kind === 'recheck') {
    send('issue.shared', {}, 'issue-3')
    await advance(2000)
    write.resolve(Response.json(saved))
    await advance(500)
  }
  if (kind === 'timeout') await advance(31_000)
  if (kind === 'timeout' || kind === 'recheck') expect(readback).toHaveBeenCalledOnce()
  probe.deletedId = first.id
  if (kind === 'preview' || kind === 'conflict') send('issue.batch_updated', { issueIds: [first.id], removedIssueIds: [first.id] })
  else send('issue.deleted', { issueIds: [first.id], deleted: true }, kind === 'child' ? 'issue-2' : first.id)
  await advance(1000)
  expect(issueRow()).toBeNull()
  write.resolve(kind === 'conflict' ? Response.json({ code: 'VERSION_CONFLICT', current: [saved] }, { status: 409 }) : Response.json(saved))
  read.resolve(Response.json({ items: [saved], hasMore: false }))
  await advance(1000)
  expect(stores.mock.lastCall?.[0]?.issues.find(row => row.id === first.id)?.id).toBeUndefined()
  const previous = reads(history)
  probe.deletedId = undefined
  Object.assign(first, { version: 4, title: 'Restored' })
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(1000)
  expect(reads('/api/issue-records/TST-1')).toBe(1)
  expect(reads(history)).toBeGreaterThan(previous)
  expect(field()).toHaveTextContent('Restored')
  edit.mockResolvedValueOnce(Response.json({ ...first, version: 5, title: 'Final' }))
  act(() => { field().focus(); field().editor.commands.setContent('Final') })
  act(() => field().blur())
  await advance(1000)
  expect(edit.mock.lastCall?.[1]).toMatchObject({ expectedVersion: 4, title: 'Final' })
})

it.each(['timeout', 'held', 'page'])('waits for the record title after an unnamed access change (%s)', async mode => {
  const write = pending<Response>(), check = pending<Response>(), detail = pending<Issue>()
  const readback = vi.fn(() => check.promise)
  let first!: Issue
  const { probe, send, data } = await openPage(previewList, {
    edit: () => write.promise, readback, setupLabels(rows, workspace) {
      first = rows[0]
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      first.labels = [workspace.labels[1]]
      if (mode === 'held') workspace.issues = [first]
    },
  })
  fireEvent.click(issueRow().querySelector('[data-property="labels"]')!)
  await pickOption('Alpha')
  fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  if (mode === 'timeout') {
    await advance(31_000)
    expect(readback).toHaveBeenCalledOnce()
  }
  probe.deletedId = first.id
  data.issues = []
  send('issue.permissions_updated', {}, '')
  await advance(2000)
  expect(issueRow()).toBeNull()
  if (mode === 'held') expect(probe.visibilityChecks).toBeGreaterThan(0)
  const saved = { ...first, version: 2, labels: data.labels }
  if (mode !== 'timeout') write.resolve(Response.json(saved))
  await advance(1)
  check.resolve(Response.json({ items: [{ ...saved, isSummary: true }], hasMore: false }))
  await advance(1000)
  const record = vi.spyOn(api, 'fetchIssueRecord').mockReturnValue(detail.promise)
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(500)
  expect(screen.queryByLabelText('Issue title')).toBeNull()
  expect.soft(document.title).toBe('Issue · Workspace')
  expect.soft(readback).toHaveBeenCalledTimes(mode === 'held' ? 0 : 1)
  expect(record).toHaveBeenCalledOnce()
  if (mode === 'timeout') detail.reject(new ApiError('Missing', 404))
  else detail.resolve({ ...saved, version: 4, title: 'Welcome back' })
  await advance(1000)
  if (mode !== 'timeout') expect(titleField()).toHaveTextContent('Welcome back')
  expect(record).toHaveBeenCalledOnce()
})

it.each(['chip', 'status', 'title', 'bulk', 'detail'])('keeps revoked rows out of a late %s reply and opens the next issue', async kind => {
  const stores = vi.spyOn(workspaceStore, 'createWorkspaceStore')
  const held = (id: string) => stores.mock.lastCall?.[0]?.issues.find(row => row.id === id)
  const gate = pending<Response>()
  const edit = vi.fn(() => gate.promise)
  const batches: Batch[] = []
  const rows: Issue[] = []
  const bulk = kind === 'bulk'
  const { probe, unshare, data } = await openPage(previewList, {
    preview: true, edit, batches, batchReply: gate.promise,
    setupLabels(issues, workspace) {
      rows.push(...issues)
      workspace.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      issues[0].labels = [workspace.labels[1]]
      workspace.issues = issues.slice(0, 2)
    },
  })
  if (bulk) {
    for (const n of [1, 2]) fireEvent.click(issueRow(n).querySelector('[role="checkbox"]')!)
    fireEvent.click(document.querySelector('[data-my-issues-bulk-bar] [aria-label="Open command menu"]')!)
    await pickOption('Change priority')
    await pickOption('Medium')
  } else if (kind === 'status' || kind === 'chip') {
    fireEvent.click(issueRow().querySelector(kind === 'status' ? '[data-property="status"]' : '[data-property="labels"]')!)
    await pickOption(kind === 'status' ? 'Todo' : 'Alpha')
    fireEvent.keyDown(document.activeElement!, { key: 'Escape' })
  } else {
    await openPreview(1)
    if (kind === 'title') {
      const field = screen.getByLabelText('Issue title') as HTMLElement & { editor: Editor }
      act(() => { field.focus(); field.editor.commands.setContent('Edited') })
      await advance(700)
    } else {
      fireEvent.click(screen.getByRole('button', { name: 'Add labels' }))
      await pickOption('Alpha')
    }
  }
  expect(bulk ? batches : edit.mock.calls).toHaveLength(1)
  const removed = rows[bulk ? 1 : 0].id
  expect(held(removed)).toBeDefined()
  probe.deletedId = removed
  probe.visible = bulk
  data.issues = []
  unshare()
  await advance(2000)
  expect(probe.visibilityChecks).toBeGreaterThan(0)
  expect(held(removed)).toBeUndefined()
  const replies = rows.slice(0, 2).map(row => ({ ...row, version: 2, title: 'Edited', labels: data.labels, priority: 3 }))
  gate.resolve(Response.json(bulk ? replies : replies[0]))
  await advance(1000)
  expect(held(removed)?.id).toBeUndefined()
  if (bulk) expect(held(rows[0].id)?.version).toBe(2)
  await openPreview(bulk ? 1 : 2)
  expect(held(removed)?.id).toBeUndefined()
})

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

it('retries a refused Cycle board label from the same picker', async () => {
  let row!: Issue
  const edit = vi.fn().mockResolvedValueOnce(Response.json({}, { status: 403 }))
  await openPage({ ...previewList, page: 'cycle' }, {
    edit, setupLabels(issues, data) {
      row = issues[0]
      data.labels = ['Alpha', 'Beta'].map(id => ({ ...label, id, name: id, groupId: undefined }))
      row.labels = data.labels
    },
  })
  const error = vi.spyOn(toast, 'error')
  fireEvent.click(document.querySelector('[data-board-card] [data-property="labels"]')!)
  await pickOption('Alpha')
  expect(error).toHaveBeenCalledExactlyOnceWith('Could not update selected issue labels')
  edit.mockResolvedValueOnce(Response.json({ ...row, labels: row.labels.slice(1), version: 2 }))
  await pickOption('Alpha')
  expect(edit.mock.calls.map(([, input]) => input)).toEqual(Array(2).fill({ removedLabelIds: ['Alpha'] }))
  expect(screen.getByRole('option', { name: /Alpha/ })).toHaveAttribute('aria-checked', 'false')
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

const firstTitleKey = titleRecoveryKey(viewer.id, 'workspace-1', 'issue-1')
const titleField = () => screen.getByLabelText('Issue title') as HTMLElement & { editor: Editor }
const typeTitle = (title: string) => act(() => { titleField().focus(); titleField().editor.commands.setContent(title) })

it('shows a teammate rename on blur of an untouched preview title without saving', async () => {
  stubEditorEnvironment()
  const titleSave = vi.fn(async () => Response.json({}, { status: 409 }))
  let first!: Issue
  const { send } = await openPage(previewList, { preview: true, titleSave, setupLabels(rows) { first = rows[0] } })
  await openPreview(1)
  const field = titleField()
  act(() => field.focus())
  Object.assign(first, { title: 'Renamed', version: 2 })
  send('issue.updated', { entity: first }, first.id)
  await advance(1000)
  expect(field).toHaveFocus()
  expect(field).toHaveTextContent('Task 1')
  act(() => field.blur())
  await advance(1000)
  expect(field).toHaveTextContent('Renamed')
  expect(titleSave).not.toHaveBeenCalled()
})

it.each([false, true])('refreshes the group once after trash restore (saving=%s)', async saving => {
  const reply = pending<Response>()
  const titleSave = vi.fn(() => reply.promise)
  let first!: Issue
  const { send, probe, groups, reads } = await openPage(previewList, {
    preview: true, titleSave, setupLabels(rows) { first = rows[0] },
  })
  if (saving) {
    await openPreview(1)
    typeTitle('One')
    await advance(700)
    expect(titleSave).toHaveBeenCalledOnce()
  }
  probe.deletedId = first.id
  send('issue.deleted', { deleted: true }, first.id)
  await advance(2000)
  expect(issueRow()).toBeNull()
  const before = reads(groups)
  probe.deletedId = undefined
  Object.assign(first, { title: 'Restored', version: 4 })
  send('trash.restored', {}, 'trash-entry')
  await advance(1)
  reply.resolve(Response.json({ ...first, title: 'One', version: 2 }))
  await advance(123_000)
  expect(reads(groups) - before).toBe(1)
  expect(issueRow()).toHaveTextContent('Restored')
  expect(reads('/api/issue-records/trash-entry')).toBe(0)
})

it.each(['deleted', 'batch', 'summary'])('keeps a paused title local on removal (%s)', async mode => {
  const titleSave = vi.fn(async () => Response.json({}, { status: 404 }))
  let first!: Issue
  const { send, probe, reads } = await openPage(previewList, {
    preview: true, titleSave, recordLabels: mode === 'summary' ? [] : undefined,
    setupLabels(rows) { first = rows[0] },
  })
  await openPreview(1)
  typeTitle('New title')
  await advance(100)
  probe.deletedId = first.id
  if (mode === 'batch') send('issue.batch_updated', { issueIds: [first.id], removedIssueIds: [first.id] })
  else send('issue.deleted', { deleted: true }, first.id)
  await advance(1000)
  expect(screen.queryByLabelText('Issue title')).toBeNull()
  expect.soft(titleSave).not.toHaveBeenCalled()
  const history = pending<void>()
  probe.holdHistory = history.promise
  Object.assign(first, { version: 4, title: 'Restored' })
  fireEvent.click(screen.getByText('Open first issue'))
  await advance(1000)
  expect.soft(reads('/api/issue-records/TST-1')).toBe(1)
  expect.soft(titleField()).toHaveTextContent('Restored')
  history.resolve()
  await advance(1000)
  expect(readTitleRecovery(firstTitleKey)).toBe('New title')
  expect(titleSave).not.toHaveBeenCalled()
})

it.each(['Other tab', 'One', 'Earlier'])('clears only the recovery covered by a title save (%s)', async current => {
  const reply = pending<Response>()
  const titleSave = vi.fn(() => reply.promise)
  let first!: Issue
  await openPage(previewList, { preview: true, titleSave, setupLabels(rows) { first = rows[0] } })
  keepTitleRecovery(firstTitleKey, 'Earlier')
  await openPreview(1)
  typeTitle('One')
  await openPreview(2)
  expect(titleSave).toHaveBeenCalledOnce()
  act(() => keepTitleRecovery(firstTitleKey, current))
  reply.resolve(Response.json({ ...first, title: 'One', version: 2 }))
  await advance(1000)
  await openPreview(1)
  expect(titleField()).toHaveTextContent('One')
  expect(readTitleRecovery(firstTitleKey)).toBe(current === 'Other tab' ? current : undefined)
  if (current === 'Other tab') expect(document.querySelector('a[download="issue-title.txt"]')?.getAttribute('href')).toContain('Other%20tab')
  expect(titleSave).toHaveBeenCalledOnce()
})

it.each([409, 500])('keeps a queued title after an earlier recovery clears (%i)', async status => {
  keepTitleRecovery(firstTitleKey, 'Earlier')
  const one = pending<Response>(), third = pending<Response>()
  const titleSave = vi.fn<NonNullable<Probe['titleSave']>>().mockReturnValueOnce(one.promise).mockReturnValueOnce(third.promise)
  let first!: Issue
  await openPage(previewList, { preview: true, titleSave, setupLabels(rows) { first = rows[0] } })
  await openPreview(1)
  typeTitle('One')
  await advance(700)
  await openPreview(2)
  await openPreview(1)
  typeTitle('Third')
  act(() => titleField().blur())
  await advance(1)
  one.resolve(Response.json({ ...first, version: 2, title: 'One' }))
  await advance(1)
  expect(titleSave.mock.calls.map(([body]) => [body.title, body.expectedVersion])).toEqual([['One', 1], ['Third', 2]])
  if (status === 500) await openPreview(2)
  third.resolve(Response.json(status === 409 ? { code: 'VERSION_CONFLICT', current: { ...first, title: 'Other', version: 3 } } : {}, { status }))
  await advance(1000)
  if (status === 500) await openPreview(1)
  else expect(titleField()).toHaveTextContent('Other')
  expect(readTitleRecovery(firstTitleKey)).toBe('Third')
  expect(document.querySelector('a[download="issue-title.txt"]')?.getAttribute('href')).toContain('Third')
  expect(titleSave).toHaveBeenCalledTimes(2)
})

it.each(['Third', 'Two', 'draft'])('keeps the newest preview title through an earlier queue (%s)', async newest => {
  const reply = pending<Response>()
  let first!: Issue
  const titleSave = vi.fn<NonNullable<Probe['titleSave']>>().mockReturnValueOnce(reply.promise)
    .mockImplementation(async ({ title, expectedVersion }) => Response.json({ ...first, title, version: Number(expectedVersion) + 1 }))
  await openPage(previewList, { preview: true, titleSave, setupLabels(rows) { first = rows[0] } })
  const field = () => screen.getByLabelText('Issue title') as HTMLElement & { editor: Editor }
  const type = (title: string) => act(() => { field().focus(); field().editor.commands.setContent(title) })
  await openPreview(1)
  type('One')
  await advance(700)
  type('Two')
  await openPreview(2)
  await openPreview(1)
  type(newest)
  if (newest !== 'draft') act(() => field().blur())
  reply.resolve(Response.json({ ...first, version: 2, title: 'One' }))
  await advance(1200)
  expect(titleSave.mock.calls.map(([body]) => body.title)).toEqual(['One', newest])
  expect(field()).toHaveTextContent(newest)
  expect(screen.queryByText('Download local changes')).toBeNull()
  type('Final')
  act(() => field().blur())
  await advance(1000)
  expect(titleSave.mock.lastCall?.[0]).toMatchObject({ title: 'Final', expectedVersion: 3 })
})

it.each([403, 500, 409])('recovers a refused title after switching previews (%i) and saves the next edit', async status => {
  const reply = pending<Response>()
  const titleSave = vi.fn<NonNullable<Probe['titleSave']>>()
    .mockReturnValueOnce(reply.promise)
    .mockImplementation(async ({ title }) => Response.json(makeIssue({ title, version: 2 })))
  await openPage(previewList, { preview: true, titleSave })
  const field = () => screen.getByLabelText('Issue title') as HTMLElement & { editor: Editor }
  await openPreview(1)
  act(() => { field().focus(); field().editor.commands.setContent('Unsent review') })
  await openPreview(2)
  expect(titleSave).toHaveBeenCalledOnce()
  reply.resolve(Response.json({}, { status }))
  await advance(1000)
  expect(field()).toHaveTextContent('Task 2')
  expect(screen.queryByText('Download local changes')).toBeNull()
  await openPreview(1)
  const recovery = () => document.querySelector('a[download="issue-title.txt"]')
  expect(recovery()?.getAttribute('href')).toContain(encodeURIComponent('Unsent review'))
  act(() => { field().focus(); field().editor.commands.insertContentAt(1, 'X') })
  act(() => field().blur())
  await advance(1000)
  expect(titleSave.mock.calls.map(([body]) => body.title)).toEqual(['Unsent review', 'XTask 1'])
  expect(recovery()).toBeNull()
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
  const { counts, edit, reads } = await openPage({ page: 'unaffected', local: false, inbox: 'none' })
  const badge = '/api/notifications?limit=1'
  for (let i = 0; i < 20; i++) {
    edit()
    await advance(80)
    await advance(120)
  }
  // The burst ends before the five-second deadline, which falls before two seconds of quiet.
  expect(reads(badge)).toBe(0)
  await advance(1100)
  expect(reads(badge)).toBe(1)
  await advance(2400)
  expect(counts()).toEqual({ '/api/sync/changes?surface=local-store': 6, [badge]: 1 })
  expect(document.body.textContent).not.toContain('Task 1')
})

it('applies drafts and access changes while the hidden Inbox badge is waiting', async () => {
  const { edit, reads, send } = await openPage({ page: 'list', local: false, inbox: 'none' })
  const badge = '/api/notifications?limit=1'
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
  edit()
  await advance(3000)
  expect(reads(badge)).toBe(0)
  send('draft.created', { entity: { id: 'draft-1', userId: viewer.id, type: 'issue', title: 'Note', body: '' } }, 'draft-1', viewer.id)
  await advance(100)
  expect(screen.getByRole('link', { name: /^Drafts/ })).toHaveTextContent('1')
  expect(reads(badge)).toBe(0)
  const access = send('issue.permissions_updated', { issueIds: ['issue-1'] })
  await advance(100)
  expect(access).toHaveBeenCalledOnce()
  expect(reads(badge)).toBe(1)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(3000)
  expect(reads(badge)).toBe(1)
})

it('combines indirect Inbox counts and catches up once when the tab returns', async () => {
  const { edit, reads, send } = await openPage({ page: 'list', local: false, inbox: 'none' })
  const badge = '/api/notifications?limit=1'
  const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
  for (let i = 0; i < 20; i++) {
    edit()
    await advance(500)
  }
  await advance(3000)
  expect(reads(badge)).toBe(2)
  visibility.mockReturnValue('hidden')
  for (let i = 0; i < 5; i++) {
    edit()
    await advance(1000)
  }
  await advance(3000)
  expect(reads(badge)).toBe(2)
  visibility.mockReturnValue('visible')
  document.dispatchEvent(new Event('visibilitychange'))
  await advance(100)
  expect(reads(badge)).toBe(3)
  edit()
  await advance(100)
  send('notification.created', { entity: { id: 'notice', recipientId: viewer.id } }, 'notice')
  await advance(400)
  expect(reads(badge)).toBe(4)
  await advance(5000)
  expect(reads(badge)).toBe(4)
})

it('keeps the cycle date deadline after an unrelated live issue edit', async () => {
  vi.useFakeTimers()
  const read = vi.fn(async () => Response.json({ cycleId: 'one', days: [], summary: { scope: 1, started: 1, completed: 0 } }))
  vi.stubGlobal('fetch', read)
  const createdAt = '2026-08-01T00:00:00Z'
  const card = (issues: Issue[], endsAt = '2026-08-14T00:00:00Z') => {
    const cycle = { id: 'one', name: 'Sprint', teamId: 'team-1', number: 1, status: 'current' as const, description: '',
      startsAt: createdAt, endsAt, capacity: 5, resources: [], favorite: false, createdAt, updatedAt: createdAt }
    return <I18nProvider><CycleTimelineCard cycle={cycle} issues={issues} stats={cycleStats(cycle, issues)} onOpen={vi.fn()}/></I18nProvider>
  }
  const initial = [makeIssue({ cycleId: 'one' })]
  const view = render(card(initial))
  await advance(250)
  const changed = [{ ...initial[0], updatedAt: '2026-08-03T12:00:00Z' }]
  linkRemoteIssues(initial, changed)
  view.rerender(card(changed))
  await advance(50)
  expect(read).toHaveBeenCalledTimes(2)
  const other = [...changed, makeIssue({ id: 'other', cycleId: 'two' })]
  linkRemoteIssues(changed, other)
  view.rerender(card(other))
  view.rerender(card(other, '2026-08-15T00:00:00Z'))
  await advance(250)
  expect(read).toHaveBeenCalledTimes(3)
  await advance(3000)
  expect(read).toHaveBeenCalledTimes(3)
})

const historyPages = ['list', 'issue'] as const
async function openDiscussion(page: typeof historyPages[number], initial: Comment, options: Probe = {}) {
  const opened = await openPage({ ...previewList, page }, { preview: page === 'list', ...options })
  opened.comments.push(initial)
  if (page === 'list') await openPreview(1)
  else {
    opened.send('comment.created', { entity: makeIssue(), commentId: initial.id })
    await advance(300)
  }
  expect(document.querySelector('.comment-card')).toHaveTextContent(initial.body)
  return opened
}

it('shares suggestion reads across twenty live comments with 500 ms replies', async () => {
  const { comments, send, reads, history, actions } = await openDiscussion('issue', firstComment, {
    suggestionReply: async comment => {
      await new Promise(resolve => setTimeout(resolve, 500))
      return Response.json([{ id: comment.id, issueId: 'issue-1', commentId: comment.id, targetUserId: viewer.id,
        status: 'pending', action: 'priority', arguments: { priority: 1 }, createdAt: comment.createdAt }])
    },
  })
  await advance(500)
  expect(screen.getByText('Set priority to Urgent')).toBeVisible()
  const initial = reads(actions), before = reads(history)
  for (let n = 1; n <= 20; n++) {
    if (n > 1) await advance(420)
    const comment = { ...firstComment, id: String(n), body: `Incoming ${n}`, createdAt: new Date().toISOString() }
    comments.push(comment)
    send('comment.created', { entity: makeIssue(), commentId: comment.id })
    await advance(80)
    expect(document.getElementById('comment-' + n)).toHaveTextContent(comment.body)
  }
  const last = document.getElementById('comment-20')!
  for (let elapsed = 0; elapsed < 3000 && !last.querySelector('.comment-suggested-actions'); elapsed += 100) await advance(100)
  expect(within(last).getByText('Set priority to Urgent')).toBeVisible()
  const count = reads(actions)
  await advance(7500)
  expect(reads(history) - before).toBe(20)
  expect(reads(actions)).toBe(count)
  expect(count - initial).toBeLessThanOrEqual(6)
})

it.each(historyPages.flatMap(page => ['edit', 'reaction', 'resolve', 'delete'].map(action => ({ page, action }))))(
  'keeps a saved $action across an earlier history read on the $page', async ({ page, action }) => {
    const timeline = vi.spyOn(activity, 'PagedActivityTimeline')
    const { probe, send, reads, history, comments } = await openDiscussion(page, myPost)
    const held = pending<Response>()
    probe.historyReply = held.promise
    const before = reads(history)
    send('comment.created', { entity: makeIssue(), commentId: firstComment.id })
    await advance(200)
    expect(reads(history)).toBe(before + 1)
    probe.historyReply = undefined
    const edited = { ...myPost, version: 2, body: 'Updated today' }
    const reacted = { ...myPost, reactions: { '👍': [viewer.id] } }
    const resolved = { ...myPost, version: 2, resolved: true }
    vi.spyOn(api, 'updateComment').mockResolvedValue(edited)
    vi.spyOn(api, 'toggleCommentReaction').mockResolvedValue(reacted)
    vi.spyOn(api, 'resolveComment').mockResolvedValue(resolved)
    vi.spyOn(api, 'deleteComment').mockResolvedValue(undefined)
    const props = () => timeline.mock.calls.at(-1)![0]
    const state = () => props().comments.find(comment => comment.id === myPost.id)
    const expected = action === 'delete' ? undefined : action === 'edit' ? edited : action === 'reaction' ? reacted : resolved
    comments.splice(0, 1, ...(expected ? [expected] : []), firstComment)
    await act(async () => {
      if (action === 'delete') await props().onDelete(myPost.id)
      if (action === 'edit') await props().onEdit(myPost.id, edited.body)
      if (action === 'reaction') await props().onReaction(myPost.id, '👍')
      if (action === 'resolve') await props().onResolve!(myPost.id, true)
    })
    expect(state()).toEqual(expected)
    held.resolve(Response.json({ comments: [myPost, firstComment], activities: [] }))
    await advance(1500)
    expect(document.body).toHaveTextContent(firstComment.body)
    expect(state()).toEqual(expected)
    expect(reads(history)).toBe(before + 2)
  },
)

it('refreshes once after both comment writes settle when a live read finishes first', async () => {
  const timeline = vi.spyOn(activity, 'PagedActivityTimeline')
  const { send, reads, history, comments } = await openDiscussion('issue', myPost)
  const edit = pending<Comment>(), reaction = pending<Comment>()
  vi.spyOn(api, 'updateComment').mockReturnValue(edit.promise)
  vi.spyOn(api, 'toggleCommentReaction').mockReturnValue(reaction.promise)
  const props = () => timeline.mock.calls.at(-1)![0]
  const before = reads(history)
  act(() => { void props().onEdit(myPost.id, 'Saved'); void props().onReaction(myPost.id, '👍') })
  send('comment.created', { entity: makeIssue(), commentId: firstComment.id })
  await advance(300)
  expect(reads(history)).toBe(before + 1)
  expect(props().comments[0].body).toBe('Saved')
  const edited = { ...myPost, body: 'Saved', version: 2 }
  await act(async () => edit.resolve(edited))
  expect(reads(history)).toBe(before + 1)
  const reacted = { ...edited, reactions: { '👍': [viewer.id] } }
  comments.splice(0, 1, reacted, firstComment)
  await act(async () => reaction.resolve(reacted))
  await advance(300)
  expect(reads(history)).toBe(before + 2)
  expect(props().comments).toEqual(comments)
})

it.each(historyPages.flatMap(page => ['Retry', 'Submit comment'].map(button => [page, button] as const)))('keeps the creation key after lost acknowledgements on the %s with %s', async (page, button) => {
  stubEditorEnvironment()
  const stored = new Map<string, Comment>()
  let offline = true
  const create = vi.fn(async (key: string) => {
    if (!key) throw new Error('Missing creation key')
    if (!stored.has(key)) stored.set(key, { ...myPost, id: 'saved-' + stored.size })
    if (offline) throw new TypeError('Failed to fetch')
    return Response.json(stored.get(key))
  })
  const { comments, send } = await openPage({ ...previewList, page }, { preview: page === 'list', create })
  if (page === 'list') await openPreview(1)
  submitPost()
  await advance(50)
  comments.push(...stored.values())
  send('comment.created', { entity: makeIssue(), commentId: comments[0].id }, 'issue-1', viewer.id)
  await advance(2000)
  expect(create).toHaveBeenCalledTimes(3)
  expect(stored.size).toBe(1)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(1)
  offline = false
  const failed = screen.getByText('Retry').closest<HTMLElement>('.composer')!
  fireEvent.click(within(failed).getByRole('button', { name: button }))
  await advance(500)
  expect(create).toHaveBeenCalledTimes(4)
  expect.soft(stored.size).toBe(1)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(1)
  submitPost()
  await advance(500)
  expect(stored.size).toBe(2)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(2)
})

it.each(['restored', 'new draft'])('keeps the right text and key on Retry after typing into a %s', async stage => {
  stubEditorEnvironment()
  const first = pending<Response>()
  const create = vi.fn(async (_key: string, body: string) => Response.json({ ...myPost, body }))
    .mockReturnValueOnce(first.promise)
  await openPage({ ...previewList, page: 'issue' }, { create })
  submitPost()
  await advance(50)
  const box = screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
  const type = () => act(() => { box.editor.commands.setContent('Changed') })
  if (stage === 'new draft') type()
  first.resolve(Response.json({}, { status: 400 }))
  await advance(100)
  if (stage === 'restored') type()
  fireEvent.click(screen.getByText('Retry'))
  await advance(500)
  const [[original], [retry, body]] = create.mock.calls
  expect(body).toBe(stage === 'restored' ? 'Changed' : myPost.body)
  expect(box.textContent).toBe(stage === 'restored' ? '' : 'Changed')
  expect(retry === original).toBe(stage === 'new draft')
})

it.each(historyPages)('posts once without another history read on the %s', async page => {
  const create = vi.fn(async () => Response.json(myPost))
  const { reads, history, counts, actions } = await openPage({ ...previewList, page }, { preview: page === 'list', create })
  if (page === 'list') await openPreview(1)
  const before = reads(history)
  const snapshot = { ...counts() }
  submitPost()
  await advance(1500)
  expect(counts()).toEqual({ ...snapshot, [actions]: 2 })
  expect(create).toHaveBeenCalledOnce()
  expect(reads(history)).toBe(before)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(1)
})

it.each(['issue', 'triage'].flatMap(view => ['refresh', 'older'].map(source => ({ view, source }))))(
  'clears the $view discussion after a refused $source history read', async ({ view, source }) => {
    const current = observeWorkspace()
    const { probe, send } = await openDiscussion('issue', firstComment, { triage: view === 'triage', older: myPost })
    if (view === 'triage') expect(document.querySelector('.flow-triage-issue-panel')).toBeInTheDocument()
    expect(current().comments['issue-1']).toHaveLength(1)
    probe.historyStatus = source === 'refresh' ? 403 : 404
    if (source === 'older') fireEvent.click(screen.getByText('Older activity'))
    else send('comment.updated', { entity: makeIssue(), commentId: firstComment.id })
    await advance(1500)
    expect(document.querySelector('.comment-card')).toBeNull()
    for (const map of [current().comments, current().activities, current().issueHistoryCursors]) expect(map ?? {}).not.toHaveProperty('issue-1')
  },
)

it.each(historyPages)('returns to live comments from older activity on the %s', async page => {
  const older = { ...firstComment, id: 'old', body: 'Older note' }
  const { comments, send, history, reads, actions } = await openDiscussion(page, firstComment, { older })
  const editor = screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
  act(() => { editor.editor.commands.insertContent('Still typing') })
  fireEvent.click(screen.getByText('Older activity'))
  await advance(200)
  expect(document.querySelector('.comment-card')).toHaveTextContent(older.body)
  fireEvent.click(screen.getByText('Newer activity'))
  await advance(200)
  expect(document.querySelector('.comment-card')).toHaveTextContent(firstComment.body)
  const before = reads(history), beforeActions = reads(actions)
  comments.push(myPost)
  send('comment.created', { entity: makeIssue(), commentId: myPost.id }, 'issue-1', viewer.id)
  await advance(1500)
  expect(reads(history)).toBe(before + 1)
  expect(document.querySelectorAll('.comment-card')).toHaveLength(2)
  expect(reads(actions)).toBe(beforeActions + 1)
  expect(screen.getByRole('textbox', { name: 'Leave a comment…' })).toHaveTextContent('Still typing')
})

async function openCommentEdit(id: string) {
  const menu = within(document.getElementById('comment-' + id)!).getByLabelText('Comment options')
  fireEvent.keyDown(menu, { key: 'Enter' })
  await advance(50)
  fireEvent.click(screen.getByText('Edit comment'))
  await advance(50)
  return screen.getByLabelText('Edit comment…') as HTMLElement & { editor: Editor }
}

it.each(historyPages)('keeps an older reply open for editing across reconnect on the %s', async page => {
  stubEditorEnvironment()
  const older = { ...firstComment, id: 'old', body: 'Older note' }
  const reply = { ...myPost, parentId: older.id, body: 'New reply' }
  const create = vi.fn(async () => Response.json(reply))
  const save = vi.spyOn(api, 'updateComment').mockResolvedValue({ ...reply, body: 'Edited reply', version: 2 })
  const { comments, send, reads, history } = await openDiscussion(page, firstComment, { older, visible: true, create })
  fireEvent.click(screen.getByText('Older activity'))
  await advance(200)
  fireEvent.click(screen.getByRole('button', { name: 'Reply' }))
  await advance(100)
  const field = screen.getByLabelText('Leave a reply…') as HTMLElement & { editor: Editor }
  act(() => { field.editor.commands.setContent(reply.body) })
  fireEvent.click(within(field.closest<HTMLElement>('.composer')!).getByLabelText('Submit comment'))
  await advance(400)
  expect(document.getElementById('comment-' + reply.id)).toHaveTextContent(reply.body)
  comments.push(reply)
  const editing = await openCommentEdit(reply.id)
  act(() => { editing.editor.commands.setContent('Edited reply') })
  send('workspace.resync_required', {})
  await advance(2000)
  expect(reads(history + '?commentsCursor=more&activitiesCursor=-')).toBe(2)
  expect(document.getElementById('comment-' + older.id)).toHaveTextContent(older.body)
  expect(editing).toBeInTheDocument()
  expect(editing).toHaveTextContent('Edited reply')
  fireEvent.click(within(editing.closest<HTMLElement>('.composer')!).getByLabelText('Submit comment'))
  await advance(100)
  expect(save).toHaveBeenCalledWith('issue-1', reply.id, 'Edited reply', expect.anything(), 1)
  expect(create).toHaveBeenCalledTimes(1)
  expect(editing).not.toBeInTheDocument()
  expect(document.getElementById('comment-' + reply.id)).toHaveTextContent('Edited reply')
})

it.each(['comment', 'reply', 'reopened'])('keeps later edits to a %s editor and saves against the confirmed version', async mode => {
  stubEditorEnvironment()
  const post = mode === 'reply' ? { ...myPost, parentId: firstComment.id } : myPost
  const first = pending<Comment>()
  const save = vi.spyOn(api, 'updateComment').mockReturnValueOnce(first.promise)
    .mockResolvedValue({ ...post, body: 'Later typing', version: 3 })
  const opened = await openDiscussion('issue', firstComment)
  opened.comments.push(post)
  opened.send('comment.created', { entity: makeIssue(), commentId: post.id })
  await advance(300)
  let field = await openCommentEdit(post.id)
  const send = () => fireEvent.click(within(field.closest<HTMLElement>('.composer')!).getByLabelText('Submit comment'))
  act(() => { field.editor.commands.setContent('First edit') })
  send()
  expect(save).toHaveBeenCalledWith('issue-1', post.id, 'First edit', expect.anything(), 1)
  if (mode === 'reopened') {
    fireEvent.click(within(field.closest<HTMLElement>('.composer')!).getByText('Cancel'))
    field = await openCommentEdit(post.id)
  }
  act(() => { field.editor.commands.setContent('Later typing') })
  expect(field).toHaveTextContent('Later typing')
  first.resolve({ ...post, body: 'First edit', version: 2 })
  await advance(100)
  expect(field).toBeInTheDocument()
  expect(field).toHaveTextContent('Later typing')
  send()
  await advance(100)
  expect(save).toHaveBeenLastCalledWith('issue-1', post.id, 'Later typing', expect.anything(), 2)
  expect(field).not.toBeInTheDocument()
})

it.each(['unchanged', 'changed'])('reopens a failed preview comment with the correct key for %s text', async mode => {
  stubEditorEnvironment()
  const stored = new Map<string, Comment>()
  let offline = true
  const create = vi.fn(async (key: string, body: string) => {
    if (!stored.has(key)) stored.set(key, { ...myPost, id: 'saved-' + stored.size, body })
    if (offline) throw new TypeError('Failed to fetch')
    return Response.json(stored.get(key))
  })
  await openPage(previewList, { preview: true, create })
  await openPreview(1)
  submitPost()
  await advance(2000)
  expect(screen.getByText('Retry')).toBeVisible()
  expect(create).toHaveBeenCalledTimes(3)
  expect(stored.size).toBe(1)
  const field = () => screen.getByLabelText('Leave a comment…') as HTMLElement & { editor: Editor }
  await openPreview(2)
  expect(field().textContent).toBe('')
  await openPreview(1)
  expect(field().textContent).toBe(myPost.body)
  offline = false
  if (mode === 'changed') act(() => { field().editor.commands.setContent('Changed') })
  fireEvent.click(within(field().closest<HTMLElement>('.composer')!).getByLabelText('Submit comment'))
  await advance(500)
  expect(create).toHaveBeenCalledTimes(4)
  expect(create.mock.calls[3][1]).toBe(mode === 'changed' ? 'Changed' : myPost.body)
  expect(stored.size).toBe(mode === 'changed' ? 2 : 1)
  expect(create.mock.calls[3][0] === create.mock.calls[0][0]).toBe(mode === 'unchanged')
  submitPost()
  await advance(500)
  expect(create.mock.calls[4][0]).not.toBe(create.mock.calls[0][0])
})

it.each(['title', 'caret'])('preserves the current %s when a delayed comment fails', async target => {
  stubEditorEnvironment()
  const first = pending<Response>()
  const create = vi.fn(() => first.promise)
  await openPage({ ...previewList, page: 'issue' }, { create })
  submitPost()
  await advance(50)
  expect(create).toHaveBeenCalledTimes(1)
  const title = screen.getByLabelText('Issue title')
  const box = screen.getByLabelText('Leave a comment…') as HTMLElement & { editor: Editor }
  act(() => {
    if (target === 'title') title.focus()
    else {
      box.focus()
      box.editor.commands.setContent('Next comment')
      box.editor.commands.setTextSelection(3)
    }
  })
  const focused = target === 'title' ? title : box
  expect(focused).toHaveFocus()
  first.resolve(Response.json({}, { status: 400 }))
  await advance(100)
  expect(screen.getByText('Retry')).toBeVisible()
  expect(box.textContent).toBe(target === 'title' ? myPost.body : 'Next comment')
  expect(focused).toHaveFocus()
  if (target === 'caret') expect(box.editor.state.selection.from).toBe(3)
})

it.each(historyPages)('refreshes the open older activity after verified reconnect on the %s', async page => {
  const older = { ...firstComment, id: 'old', body: 'Older note' }
  const { probe, send, history, reads } = await openDiscussion(page, firstComment, { older, visible: true })
  fireEvent.click(screen.getByText('Older activity'))
  await advance(200)
  expect(document.querySelector('.comment-card')).toHaveTextContent(older.body)
  const editor = screen.getByRole('textbox', { name: 'Leave a comment…' }) as HTMLElement & { editor: Editor }
  act(() => { editor.focus(); editor.editor.commands.insertContent('Still typing') })
  const scroll = editor.closest('.issue-scroll')!
  scroll.scrollTop = 137
  const cursor = history + '?commentsCursor=more&activitiesCursor=-'
  expect(reads(cursor)).toBe(1)
  probe.older = { ...older, body: 'Updated older note', version: older.version + 1 }
  let release!: () => void
  probe.holdHistory = new Promise(resolve => { release = resolve })
  send('workspace.resync_required', {})
  await advance(200)
  expect(reads(cursor)).toBe(1)
  release()
  await advance(1700)
  expect(document.querySelector('.comment-card')).toHaveTextContent('Updated older note')
  expect(reads(cursor)).toBe(2)
  expect(editor).toHaveTextContent('Still typing')
  expect(editor).toHaveFocus()
  expect(scroll.scrollTop).toBe(137)
  fireEvent.click(screen.getByText('Newer activity'))
  await advance(300)
  expect(document.querySelector('.comment-card')).toHaveTextContent(firstComment.body)
  expect(screen.queryByText('Newer activity')).toBeNull()
})

it.each(historyPages)('does not refresh older activity after access is lost on the %s', async page => {
  const older = { ...firstComment, id: 'old', body: 'Older note' }
  const { probe, send, history, reads } = await openDiscussion(page, firstComment, { older, visible: true })
  fireEvent.click(screen.getByText('Older activity'))
  await advance(200)
  expect(document.querySelector('.comment-card')).toHaveTextContent(older.body)
  probe.visible = false
  send('workspace.resync_required', {})
  await advance(1900)
  expect(reads(history + '?commentsCursor=more&activitiesCursor=-')).toBe(1)
  expect(document.querySelector('.comment-card')).toBeNull()
})

it.each(['list', 'assigned'] as const)('ends the %s priority edit during its record read', async page => {
  const record = pending<Response>(), second = pending<Response>()
  let first!: Issue
  const edit = vi.fn(async () => Response.json({ ...first, version: 2, priority: 1 }))
  const { probe, reads } = await openPage({ ...previewList, page }, {
    edit, setupLabels(issues) { first = issues[0] },
  })
  probe.recordReply = record.promise
  fireEvent.click(issueRow().querySelector('[data-property="priority"]')!)
  await pickOption('Urgent')
  expect(reads('/api/issue-records/issue-1')).toBe(1)
  fireEvent.click(issueRow().querySelector('[data-property="priority"]')!)
  await pickOption('Medium')
  expect(edit).not.toHaveBeenCalled()
  probe.recordReply = second.promise
  record.resolve(Response.json(first))
  await advance(500)
  expect(edit).toHaveBeenCalledOnce()
  expect(reads('/api/issue-records/issue-1')).toBe(2)
  fireEvent.click(screen.getByText('Switch account'))
  await advance(1500)
  probe.switched = true
  fireEvent.click(screen.getByText('Sign in'))
  await advance(1000)
  expect(screen.queryByText('Sign in')).toBeNull()
  second.resolve(Response.json({ ...first, version: 2, priority: 1 }))
  await advance(500)
  expect(edit).toHaveBeenCalledOnce()
})
