import type { BootstrapData, IssueUpdateInput, LabelGroup, LabelResourceType, ProjectMilestone } from '@/types/flow'
import type { MyIssuesGroupData, MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import type { MyIssuesDisplayOptions, MyIssuesGrouping, MyIssuesOrdering } from '@/components/my-issues/my-issues-surface'
import { teamEquivalentState, workflowStateName } from '@/lib/team-workflow'
import { statusGroupIndex } from '@/lib/status-groups'

/**
 * Single grouping / ordering engine for every issue surface (the reference app `ViewPreferences` + list grouping).
 * Surfaces pass rows and display options; they never build groups themselves.
 */

export const PRIORITY_LABELS = ['No priority', 'Urgent', 'High', 'Medium', 'Low'] as const
/** The reference app order: Urgent → Low, then No priority. */
const PRIORITY_RANK = [4, 0, 1, 2, 3]
const STATE_TYPE_RANK: Record<string, number> = { triage: 0, backlog: 1, unstarted: 2, started: 3, completed: 4, canceled: 5 }
/** The reference's default status group order (a view with no stored group order): In Progress, Todo, Backlog, Triage, Done, Canceled. */
const DEFAULT_STATE_TYPE_RANK: Record<string, number> = { started: 0, unstarted: 1, backlog: 2, triage: 3, completed: 4, canceled: 5 }
const COMPLETED_TYPES = new Set(['completed', 'canceled'])
const DAY = 86_400_000

type IssueGroupName = Pick<MyIssuesGroupData, 'label' | 'state' | 'translatableLabel'>

export function issueGroupLabel(group: IssueGroupName, t: (source: string) => string) {
  if (group.translatableLabel) return t(group.label)
  return group.state ? workflowStateName(group.state, t) : group.label
}

export interface IssueGroupingContext {
  /** Workspace data when available; grouping degrades to row-only information without it. */
  data?: Pick<BootstrapData, 'states' | 'cycles' | 'projects' | 'users' | 'teams' | 'releases'> & Partial<Pick<BootstrapData, 'customers' | 'labels' | 'labelGroups' | 'teamSettings' | 'issueSlasUnavailable'>>
  /** The label group the `labelGroup` grouping buckets by. */
  labelGroupId?: string
  /** "No label" leads instead of trailing (board columns). */
  noneFirst?: boolean
  /** Teams whose labels an empty "Label" grouping lists besides the workspace labels; every team when unset. */
  labelTeamIds?: readonly string[]
  /** States a status grouping should always show (for empty groups / board columns). */
  states?: MyIssuesRowData['state'][]
  /** Manual order override (drag-and-drop) keyed by issue id. */
  manualOrder?: string[]
  now?: number
}

export type GroupDescriptor = Omit<MyIssuesGroupData, 'issues'> & { rank: number | string }

export const GROUPING_LABELS: Record<MyIssuesGrouping, string> = {
  none: 'No grouping', focus: 'Focus', status: 'Status', statusType: 'Status type', assignee: 'Assignee', agent: 'Agent', project: 'Project',
  milestone: 'Milestone', priority: 'Priority', cycle: 'Cycle', label: 'Label', team: 'Team', customer: 'Customer',
  parent: 'Parent issue', sla: 'SLA status', release: 'Release', releaseDate: 'Release date', labelGroup: 'Label group', activityDate: 'Activity date',
}

export const ORDERING_LABELS: Record<MyIssuesOrdering, string> = {
  importance: 'Manual', title: 'Title', status: 'Status', assignee: 'Assignee', priority: 'Priority', estimate: 'Estimate',
  created: 'Created', updated: 'Updated', myActivity: 'My activity date', dueDate: 'Due date', linkCount: 'Link count',
  customerCount: 'Customer count', customerRevenue: 'Customer revenue', customerImportantCount: 'Important count', timeInStatus: 'Time in status',
}

/** The direction each ordering uses when the view has not chosen one (the reference app defaults). */
export function defaultOrderDirection(ordering: MyIssuesOrdering): 'asc' | 'desc' {
  return ordering === 'created' || ordering === 'updated' || ordering === 'myActivity' || ordering === 'estimate' || ordering === 'linkCount' || ordering === 'customerCount' || ordering === 'customerRevenue' || ordering === 'customerImportantCount' || ordering === 'timeInStatus' ? 'desc' : 'asc'
}

export function isCompleted(row: Pick<MyIssuesRowData, 'state'>) { return COMPLETED_TYPES.has(row.state.type) }

export function milestoneDescriptor(projectId?: string, milestone?: ProjectMilestone, index = 0): GroupDescriptor {
  if (!milestone) return { id: 'milestone-none', translatableLabel: true, label: 'No milestone', rank: 'z', createContext: { projectMilestoneId: '' } }
  return { id: `milestone-${milestone.id}`, label: milestone.name, rank: `${milestone.targetDate ?? '9999'}${String(index).padStart(4, '0')}`, createContext: { projectId, projectMilestoneId: milestone.id } }
}

/** Every group an issue belongs to. Label, customer and release groupings are multi-membership. */
export function groupDescriptors(row: MyIssuesRowData, grouping: MyIssuesGrouping, context: IssueGroupingContext = {}): GroupDescriptor[] {
  const data = context.data
  switch (grouping) {
    case 'none': return [{ id: 'all-issues', translatableLabel: true, label: 'All issues', rank: 0 }]
    case 'status': return [statusDescriptor(row.state, context)]
    case 'statusType': return [statusTypeDescriptor(row.state.type)]
    case 'focus': return [focusDescriptor(row, context)]
    case 'priority': return [{ id: `priority-${row.priority}`, label: PRIORITY_LABELS[row.priority], translatableLabel: true, rank: PRIORITY_RANK[row.priority], createContext: { priority: row.priority } }]
    case 'assignee': return [row.assignee
      ? { id: `assignee-${row.assignee.id}`, label: row.assignee.name, rank: `0${row.assignee.name.toLocaleLowerCase()}`, createContext: { assigneeId: row.assignee.id } }
      : { id: 'assignee-none', translatableLabel: true, label: 'No assignee', rank: '1', createContext: { assigneeId: '' } }]
    case 'agent': return [row.delegate
      ? { id: `agent-${row.delegate.id}`, label: row.delegate.name, rank: `0${row.delegate.name.toLocaleLowerCase()}` }
      : { id: 'agent-none', translatableLabel: true, label: 'No agent', rank: '1' }]
    case 'project': return [row.project
      ? { id: `project-${row.project.id}`, label: row.project.name, rank: `0${row.project.name.toLocaleLowerCase()}`, createContext: { projectId: row.project.id } }
      : { id: 'project-none', translatableLabel: true, label: 'No project', rank: '1', createContext: { projectId: '' } }]
    case 'milestone': {
      const project = row.project ? data?.projects.find(item => item.id === row.project!.id) : undefined
      const milestones = project?.milestones ?? []
      const index = milestones.findIndex(item => item.id === row.projectMilestoneId)
      return [milestoneDescriptor(row.project?.id, milestones[index], index)]
    }
    case 'cycle': {
      const cycle = row.cycleId ? data?.cycles.find(item => item.id === row.cycleId) : undefined
      if (!row.cycleId) return [{ id: 'cycle-none', translatableLabel: true, label: 'No cycle', rank: 'z', createContext: { cycleId: '' } }]
      return [{ id: `cycle-${row.cycleId}`, label: cycle?.name ?? row.cycleName ?? 'Cycle', translatableLabel: cycle?.name == null && row.cycleName == null, rank: cycle?.startsAt ?? row.cycleName ?? '', createContext: { cycleId: row.cycleId } }]
    }
    case 'label': {
      if (!row.labels?.length) return [noLabelDescriptor('label-none', context)]
      return row.labels.map(label => labelDescriptor(label, context))
    }
    case 'team': return [{ id: `team-${row.teamId ?? 'none'}`, label: row.teamName ?? 'No team', translatableLabel: row.teamName == null, rank: (row.teamName ?? '~').toLocaleLowerCase(), createContext: row.teamId ? { teamId: row.teamId } : undefined }]
    case 'customer': {
      const ids = row.customerIds ?? []
      if (!ids.length) return [{ id: 'customer-none', translatableLabel: true, label: 'No customer', rank: '1' }]
      return ids.map((id, index) => { const name = row.customerNames?.[index] ?? 'Customer'; return { id: `customer-${id}`, label: name, rank: `0${name.toLocaleLowerCase()}` } })
    }
    case 'parent': {
      const root = row.ancestors?.[0] ?? row.parent
      if (!root) return [{ id: 'parent-none', translatableLabel: true, label: 'No parent issue', rank: '1' }]
      return [{ id: `parent-${root.id}`, label: `${root.identifier} ${root.title}`, rank: `0${root.identifier}` }]
    }
    case 'sla': return [{ ...slaDescriptor(row, context.now ?? Date.now()), translatableLabel: true }]
    case 'release': {
      const ids = row.releaseIds ?? []
      if (!ids.length) return [{ id: 'release-none', translatableLabel: true, label: 'No release', rank: 'z' }]
      return ids.map(id => { const release = data?.releases?.find(item => item.id === id); return { id: `release-${id}`, label: release?.name ?? 'Release', rank: release?.releasedAt ?? release?.targetDate ?? release?.name ?? id } })
    }
    case 'releaseDate': {
      const released = (row.releaseIds ?? []).map(id => data?.releases?.find(item => item.id === id)?.releasedAt).filter((value): value is string => Boolean(value)).sort()
      return [releaseDayDescriptor(released[0], context.now ?? Date.now())]
    }
    case 'labelGroup': {
      const groupId = context.labelGroupId
      const members = groupId ? (row.labels ?? []).filter(label => labelGroupIdOf(label, data) === groupId) : []
      if (!members.length) return [noLabelDescriptor('labelgroup-none', context)]
      return members.map(label => labelGroupMemberDescriptor(label, data))
    }
    case 'activityDate': return [activityDescriptor(row.myActivityAt ?? row.updatedAt, context.now ?? Date.now())]
  }
}

/** The reference app "Release date": issues bucketed by the day they first shipped, newest first. */
function releaseDayDescriptor(value: string | undefined, now: number): GroupDescriptor {
  if (!value) return { id: 'releasedate-none', translatableLabel: true, label: 'Not released', rank: Number.MAX_SAFE_INTEGER }
  const day = new Date(value); day.setHours(0, 0, 0, 0)
  const today = new Date(now); today.setHours(0, 0, 0, 0)
  const offset = Math.round((today.getTime() - day.getTime()) / DAY)
  const key = `${day.getFullYear()}-${String(day.getMonth() + 1).padStart(2, '0')}-${String(day.getDate()).padStart(2, '0')}`
  const label = offset === 0 ? 'Today' : offset === 1 ? 'Yesterday' : day.toLocaleDateString(undefined, { month: 'short', day: 'numeric', ...(day.getFullYear() === today.getFullYear() ? {} : { year: 'numeric' }) })
  return { id: `releasedate-${key}`, label, translatableLabel: true, rank: -day.getTime() }
}

type GroupingLabel = { id: string; name: string; color?: string; groupId?: string; scope?: string }
type GroupingData = IssueGroupingContext['data']

const STATUS_TYPE_LABELS: Record<string, string> = { triage: 'Triage', backlog: 'Backlog', unstarted: 'Unstarted', started: 'Started', completed: 'Completed', canceled: 'Canceled' }

/** The design reference "Status type": one group per workflow state type, started first (its default status order). */
function statusTypeDescriptor(type: string): GroupDescriptor {
  return { id: `statustype-${type}`, label: STATUS_TYPE_LABELS[type] ?? type, stateType: type as GroupDescriptor['stateType'], rank: DEFAULT_STATE_TYPE_RANK[type] ?? 9, translatableLabel: true }
}

function noLabelDescriptor(id: string, context: IssueGroupingContext): GroupDescriptor {
  // Lists end with "No label"; board columns start with it.
  return { id, label: 'No label', rank: context.noneFirst ? '' : '1', translatableLabel: true, createContext: { labelIds: [] } }
}

function labelGroupIdOf(label: GroupingLabel, data?: GroupingData) {
  return label.groupId ?? data?.labels?.find(item => item.id === label.id)?.groupId
}

function isTeamScoped(item: { scope?: string }) {
  return Boolean(item.scope) && item.scope!.toLowerCase() !== 'workspace'
}

/**
 * A "Label" group. Labels in a label group are headed "Group › Label". Order: team labels, then workspace labels;
 * within each, labels outside a group (by name) before grouped labels (by group name, then label name).
 */
function labelDescriptor(label: GroupingLabel, context: IssueGroupingContext): GroupDescriptor {
  const data = context.data
  const full = data?.labels?.find(item => item.id === label.id) ?? label
  const groupId = full.groupId ?? label.groupId
  const group = groupId ? data?.labelGroups?.find(item => item.id === groupId) : undefined
  const rank = `0${isTeamScoped(full) ? 0 : 1}${group ? 1 : 0}${(group?.name ?? '').toLocaleLowerCase()}\u0001${full.name.toLocaleLowerCase()}`
  return { id: `label-${label.id}`, label: full.name, labelPrefix: group?.name, color: full.color ?? label.color, rank, createContext: { labelIds: [label.id] } }
}

function labelGroupMemberDescriptor(label: GroupingLabel, data?: GroupingData): GroupDescriptor {
  const full = data?.labels?.find(item => item.id === label.id) ?? label
  return { id: `labelgroup-${label.id}`, label: full.name, color: full.color ?? label.color, rank: `0${full.name.toLocaleLowerCase()}`, createContext: { labelIds: [label.id] } }
}

export interface LabelGroupOption { id: string; name: string; /** The heading the option sits under: "Workspace" or the owning team's name. */ heading: string; translatableHeading?: boolean }

/**
 * The label groups a "Label group" grouping offers, as the design reference lists them: workspace groups first, then
 * each team's groups under the team's name (teams in workspace order); names sort alphabetically within a heading.
 * `teamIds` limits the team groups (a team view offers its own and its sub-teams' groups); every team when unset.
 */
export function labelGroupOptions(data: { teams?: readonly { id: string; name: string }[]; labelGroups?: readonly LabelGroup[] }, resourceType: LabelResourceType = 'issue', teamIds?: readonly string[]): LabelGroupOption[] {
  const groups = (data.labelGroups ?? []).filter(group => (group.resourceType ?? 'issue') === resourceType && !group.archivedAt)
  const byName = (left: { name: string }, right: { name: string }) => left.name.localeCompare(right.name, undefined, { sensitivity: 'base' })
  const workspace = groups.filter(group => !isTeamScoped(group)).sort(byName).map(group => ({ id: group.id, name: group.name, heading: 'Workspace', translatableHeading: true }))
  const teams = (data.teams ?? []).filter(team => !teamIds || teamIds.includes(team.id)).flatMap(team => groups.filter(group => group.scope === team.id).sort(byName).map(group => ({ id: group.id, name: group.name, heading: team.name })))
  return [...workspace, ...teams]
}

/**
 * Display options after choosing a label group for the grouping or sub-grouping: picking the group the other level
 * uses swaps the two, so both levels never bucket by the same group (the design reference behaviour).
 */
export function chooseLabelGroup<T extends { grouping: string; subGrouping: string; labelGroupId?: string; subLabelGroupId?: string }>(display: T, level: 'grouping' | 'subGrouping', groupId: string, options: readonly { id: string }[]): T {
  const primary = display.labelGroupId ?? options[0]?.id
  const secondary = display.subLabelGroupId ?? defaultSubLabelGroupId(display, options)
  const both = display.grouping === 'labelGroup' && display.subGrouping === 'labelGroup'
  if (level === 'grouping') return { ...display, labelGroupId: groupId, ...(both && groupId === secondary ? { subLabelGroupId: primary } : {}) }
  return { ...display, subLabelGroupId: groupId, ...(both && groupId === primary ? { labelGroupId: secondary } : {}) }
}

/** The sub-grouping's label group when none is stored: the first group the primary grouping does not use. */
export function defaultSubLabelGroupId(display: { grouping: string; labelGroupId?: string }, options: readonly { id: string }[]) {
  const primary = display.grouping === 'labelGroup' ? display.labelGroupId ?? options[0]?.id : undefined
  return (options.find(option => option.id !== primary) ?? options[0])?.id
}

/** Every label an empty "Label" grouping lists: active issue labels of the workspace and of `teamIds` (every team when unset). */
function groupingLabels(data: GroupingData, teamIds?: readonly string[]) {
  const archivedGroups = new Set((data?.labelGroups ?? []).filter(group => group.archivedAt).map(group => group.id))
  return (data?.labels ?? []).filter(label => (label.resourceType ?? 'issue') === 'issue' && !label.archivedAt && !(label.groupId && archivedGroups.has(label.groupId)) && (!isTeamScoped(label) || !teamIds || teamIds.includes(label.scope!)))
}

/**
 * The status group a status shows in. Statuses of several team workflows with the same name and type are one
 * group (`statusGroupIndex`, as in insights); the group's id is the status standing for it — the first member in
 * the list's own statuses (a team board keeps its own IDs), else the group's representative — which also names
 * and colours it. Without workspace data every status is its own group.
 */
export function statusGroupFor(state: MyIssuesRowData['state'], context: IssueGroupingContext): MyIssuesRowData['state'] {
  const data = context.data
  if (!data?.states.length || !data.teams) return state
  const groups = statusGroupIndex(data)
  const members = groups.memberIds(state.id)
  if (members.length < 2) return state
  const scoped = context.states && members.find(id => context.states!.some(item => item.id === id))
  const id = scoped ?? groups.representativeId(state.id)
  return id === state.id ? state : data.states.find(item => item.id === id) ?? state
}

function statusDescriptor(state: MyIssuesRowData['state'], context: IssueGroupingContext): GroupDescriptor {
  const shown = statusGroupFor(state, context)
  const pool = context.states ?? context.data?.states ?? []
  const members = context.data?.teams && context.data.states.length ? statusGroupIndex(context.data).memberIds(state.id) : [state.id]
  const indexes = members.map(id => pool.findIndex(item => item.id === id)).filter(index => index >= 0)
  const order = indexes.length ? Math.min(...indexes) : -1
  return { id: shown.id, label: shown.name, stateType: shown.type, state: shown, rank: (STATE_TYPE_RANK[shown.type] ?? 9) * 1000 + (order < 0 ? 999 : order), createContext: { stateId: shown.id } }
}

// Only a session that still needs the viewer belongs under "Agents waiting for input": a finished,
// stopped or merged session is ordinary issue history, not work waiting on an answer.
const FINISHED_AGENT_SESSIONS = ['complete', 'canceled', 'merged', 'stale']

/**
 * The reference app "Focus" buckets (IssueListGroupRow): agents waiting, urgent, SLA risk, current cycle,
 * blocking, other active, backlog, triage, completed, canceled.
 */
export function focusDescriptor(row: MyIssuesRowData, context: IssueGroupingContext = {}): GroupDescriptor {
  const now = context.now ?? Date.now()
  const type = row.state.type
  const bucket = (id: string) => focusGroupDescriptor(id, context.data)
  if (type === 'completed') return bucket('focus-completed')
  if (type === 'canceled') return bucket('focus-canceled')
  if (isTriage(row)) return bucket('focus-triage')
  const agentNeedsAnswer = !FINISHED_AGENT_SESSIONS.includes(row.agentSessionState ?? '')
  if (row.delegate && row.agentSessionId && agentNeedsAnswer && type !== 'backlog') return bucket('focus-agents')
  if (row.priority === 1) return bucket('focus-urgent')
  const sla = slaDescriptor(row, now)
  if (sla.id !== 'sla-none' && sla.id !== 'sla-met') return bucket(`focus-${sla.id}`)
  const cycle = row.cycleId ? context.data?.cycles.find(item => item.id === row.cycleId) : undefined
  if (cycle && cycle.status === 'current' && type !== 'backlog') return bucket(`focus-cycle-${cycle.id}`)
  if ((row.blockingCount ?? 0) > 0) return bucket('focus-blocking')
  if (type === 'backlog') return bucket('focus-backlog')
  return bucket('focus-active')
}

const FOCUS_GROUPS: Record<string, Omit<GroupDescriptor, 'id'>> = {
  'focus-agents': { label: 'Agents waiting for input', rank: 0 },
  'focus-urgent': { label: 'Urgent issues', rank: 10, createContext: { priority: 1 } },
  'focus-sla-breached': { label: 'SLA breached', rank: 20 },
  'focus-sla-high': { label: 'High risk', rank: 21 },
  'focus-sla-medium': { label: 'Medium risk', rank: 22 },
  'focus-sla-low': { label: 'Low risk', rank: 23 },
  'focus-blocking': { label: 'Blocking issues', rank: 40 },
  'focus-active': { label: 'Other active', stateType: 'started', rank: 50 },
  'focus-backlog': { label: 'Backlog', stateType: 'backlog', rank: 70 },
  'focus-triage': { label: 'Triage', rank: 80 },
  'focus-completed': { label: 'Completed', stateType: 'completed', rank: 90 },
  'focus-canceled': { label: 'Canceled', stateType: 'canceled', rank: 91 },
}

/** A Focus bucket's group (label, order, what "+" creates) from its id, for in-memory and server-paged lists alike. */
export function focusGroupDescriptor(id: string, data?: Pick<BootstrapData, 'cycles'>): GroupDescriptor {
  const fixed = FOCUS_GROUPS[id]
  if (fixed) return { id, ...fixed, translatableLabel: true }
  if (id.startsWith('focus-cycle-')) {
    const cycleId = id.slice(12)
    return { id, label: data?.cycles.find(item => item.id === cycleId)?.name ?? 'Current cycle', rank: 30, createContext: { cycleId } }
  }
  return { id, label: 'Other active', stateType: 'started', rank: 50, translatableLabel: true }
}

export type FocusCaseData = Pick<BootstrapData, 'cycles'> & Partial<Pick<BootstrapData, 'teamSettings' | 'issueSlas'>>
type QueryNode = Record<string, unknown>

/**
 * The Focus buckets as ordered server query cases (`groupBy: 'cases'`): a row is in the first bucket whose case
 * it matches, the same order `focusDescriptor` checks, so a paged list groups and counts like the in-memory one.
 * SLA risk is time-based and comes from the workspace SLAs, so those buckets list their issues.
 */
export function focusGroupCases(data: FocusCaseData, now = Date.now()): { value: string; filter: QueryNode }[] {
  const type = (types: string[]): QueryNode => ({ field: 'statusType', operator: 'in', values: types })
  const notBacklog: QueryNode = { not: type(['backlog']) }
  const triageTeams = Object.entries(data.teamSettings ?? {}).filter(([, settings]) => settings?.triageEnabled).map(([id]) => id).sort()
  const slaIssues = new Map<string, string[]>()
  const slas = new Map((data.issueSlas ?? []).filter(sla => sla.status !== 'removed').map(sla => [sla.issueId, sla]))
  for (const [issueId, sla] of slas) {
    const risk = slaDescriptor({ sla } as MyIssuesRowData, now).id
    if (risk !== 'sla-none' && risk !== 'sla-met') slaIssues.set(risk, [...slaIssues.get(risk) ?? [], issueId])
  }
  const cases: { value: string; filter: QueryNode }[] = [
    { value: 'focus-completed', filter: type(['completed']) },
    { value: 'focus-canceled', filter: type(['canceled']) },
  ]
  if (triageTeams.length) cases.push({ value: 'focus-triage', filter: { and: [{ field: 'team', operator: 'in', values: triageTeams }, type(['backlog']), { field: 'triagedAt', operator: 'isEmpty' }] } })
  cases.push(
    { value: 'focus-agents', filter: { and: [{ field: 'delegateId', operator: 'isNotEmpty' }, { field: 'agentSessionId', operator: 'isNotEmpty' }, { not: { field: 'agentSessionState', operator: 'in', values: FINISHED_AGENT_SESSIONS } }, notBacklog] } },
    { value: 'focus-urgent', filter: { field: 'priority', operator: 'in', values: ['1'] } },
  )
  for (const risk of ['sla-breached', 'sla-high', 'sla-medium', 'sla-low']) {
    const ids = slaIssues.get(risk)
    if (!ids?.length) continue
    // The server takes at most 1000 values per condition.
    const chunks = Array.from({ length: Math.ceil(ids.length / 1000) }, (_, index): QueryNode => ({ field: 'id', operator: 'in', values: ids.sort().slice(index * 1000, index * 1000 + 1000) }))
    cases.push({ value: `focus-${risk}`, filter: chunks.length === 1 ? chunks[0] : { or: chunks } })
  }
  for (const cycle of data.cycles.filter(item => item.status === 'current').sort((a, b) => a.id.localeCompare(b.id))) {
    cases.push({ value: `focus-cycle-${cycle.id}`, filter: { and: [{ field: 'cycle', operator: 'in', values: [cycle.id] }, notBacklog] } })
  }
  cases.push(
    { value: 'focus-blocking', filter: { field: 'relation:blocks', operator: 'isNotEmpty' } },
    { value: 'focus-backlog', filter: type(['backlog']) },
    { value: 'focus-active', filter: { and: [] } },
  )
  return cases
}

/** Triage: backlog issues that were never accepted (Flow has no dedicated triage state type). */
export function isTriage(row: Pick<MyIssuesRowData, 'state' | 'triagedAt' | 'triage'>) {
  return row.triage ?? ((row.state.type as string) === 'triage')
}

export function showDrillMatches(display: MyIssuesDisplayOptions, rows: MyIssuesRowData[]): MyIssuesDisplayOptions {
  return {
    ...display, completedWindow: 'all', showSubIssues: true, hiddenGroupIds: [],
    showArchived: rows.some(row => row.archivedAt) ? true : display.showArchived,
    showTriageIssues: rows.some(isTriage) ? true : display.showTriageIssues,
  }
}

function slaDescriptor(row: MyIssuesRowData, now: number): GroupDescriptor {
  const sla = row.sla
  if (!sla || sla.status === 'removed') return { id: 'sla-none', label: 'No SLA', rank: 9 }
  if (sla.status === 'completed') return { id: 'sla-met', label: 'SLA met', rank: 8 }
  if (sla.status === 'breached' || sla.breachedAt) return { id: 'sla-breached', label: 'SLA breached', rank: 0 }
  const remaining = sla.status === 'paused' ? sla.remainingMinutes : (Date.parse(sla.dueAt) - now) / 60_000
  if (remaining <= 60 * 24) return { id: 'sla-high', label: 'High risk', rank: 1 }
  if (remaining <= 60 * 24 * 3) return { id: 'sla-medium', label: 'Medium risk', rank: 2 }
  return { id: 'sla-low', label: 'Low risk', rank: 3 }
}

function activityDescriptor(value: string, now: number): GroupDescriptor {
  const date = new Date(value)
  const start = new Date(now); start.setHours(0, 0, 0, 0)
  const day = new Date(date); day.setHours(0, 0, 0, 0)
  const offset = Math.round((start.getTime() - day.getTime()) / DAY)
  if (offset <= 0) return { id: 'activity-today', label: 'Today', rank: 0, translatableLabel: true }
  if (offset === 1) return { id: 'activity-yesterday', label: 'Yesterday', rank: 1, translatableLabel: true }
  if (offset < 30) {
    const key = `${day.getFullYear()}-${String(day.getMonth() + 1).padStart(2, '0')}-${String(day.getDate()).padStart(2, '0')}`
    return { id: `activity-day-${key}`, label: `${offset} days ago`, rank: offset, translatableLabel: true }
  }
  return { id: 'activity-older', label: 'Older', rank: 30, translatableLabel: true }
}

/** Issue comparator honoring the reference app ordering fields and direction. "No priority" always sorts last. */
export function issueComparator(ordering: MyIssuesOrdering, direction: 'asc' | 'desc' = defaultOrderDirection(ordering), options: { manualOrder?: string[]; completedByRecency?: boolean; states?: MyIssuesRowData['state'][] } = {}) {
  const manual = new Map((options.manualOrder ?? []).map((id, index) => [id, index]))
  const stateOrder = new Map((options.states ?? []).map((state, index) => [state.id, index]))
  const sign = direction === 'desc' ? -1 : 1
  const value = (row: MyIssuesRowData): number | string | undefined => {
    switch (ordering) {
      case 'importance': return manual.has(row.id) ? manual.get(row.id)! - 1e12 : row.sortOrder ?? 0
      case 'title': return row.title.toLocaleLowerCase()
      case 'status': return (STATE_TYPE_RANK[row.state.type] ?? 9) * 1000 + (stateOrder.get(row.state.id) ?? 999)
      case 'assignee': return row.assignee?.name.toLocaleLowerCase()
      case 'priority': return row.priority === 0 ? undefined : row.priority
      case 'estimate': return row.estimate
      case 'created': return Date.parse(row.createdAt)
      case 'updated': return Date.parse(row.updatedAt)
      case 'myActivity': return row.myActivityAt ? Date.parse(row.myActivityAt) : undefined
      case 'dueDate': return row.dueDate ? Date.parse(row.dueDate) : undefined
      case 'linkCount': return row.linkCount ?? 0
      case 'customerCount': return row.customerCount ?? row.customerIds?.length ?? 0
      case 'customerImportantCount': return row.importantCustomerIds?.length ?? 0
      case 'customerRevenue': return (row.customerRevenues ?? []).reduce((sum, item) => sum + item, 0)
      case 'timeInStatus': return row.timeInStatusMinutes
    }
  }
  return (left: MyIssuesRowData, right: MyIssuesRowData) => {
    if (options.completedByRecency && isCompleted(left) && isCompleted(right)) return completedTime(right) - completedTime(left)
    const a = value(left), b = value(right)
    // Missing values (no priority, no due date, unassigned…) sort last in either direction.
    if (a === undefined || b === undefined) {
      if (a !== b) return a === undefined ? 1 : -1
    } else if (a !== b) return (typeof a === 'string' && typeof b === 'string' ? a.localeCompare(b) : Number(a) - Number(b)) * sign
    return (left.sortOrder ?? 0) - (right.sortOrder ?? 0) || left.identifier.localeCompare(right.identifier, undefined, { numeric: true })
  }
}

function completedTime(row: MyIssuesRowData) { return Date.parse(row.completedAt ?? row.canceledAt ?? row.updatedAt) }

/** The reference app `showCompletedIssues` windows. `currentCycle` keeps issues completed inside the team's current cycle. */
export function withinCompletedWindow(row: MyIssuesRowData, window: MyIssuesDisplayOptions['completedWindow'], context: IssueGroupingContext = {}) {
  if (!isCompleted(row) || window === 'all') return true
  if (window === 'none') return false
  const completed = completedTime(row)
  if (window === 'currentCycle') {
    const cycle = context.data?.cycles.find(item => item.status === 'current' && (!row.teamId || item.teamId === row.teamId))
    return cycle ? completed >= Date.parse(cycle.startsAt) : completed >= (context.now ?? Date.now()) - 14 * DAY
  }
  const days = window === 'pastDay' ? 1 : window === 'pastWeek' ? 7 : 30
  return completed >= (context.now ?? Date.now()) - days * DAY
}

export interface IssueGroupingOptions extends IssueGroupingContext {
  /** Surfaces that already applied view membership (for example Active / Backlog tabs) can skip the completed window. */
  skipCompletedWindow?: boolean
}

/**
 * Filter by display toggles, sort, nest, then group (with optional sub-grouping).
 * Sub-groups are emitted as flat groups carrying `parentGroupId` / `parentLabel` so both the list and
 * board swimlanes can render them.
 */
export function buildIssueGroups(rows: MyIssuesRowData[], display: MyIssuesDisplayOptions, options: IssueGroupingOptions = {}): MyIssuesGroupData[] {
  if (options.data?.issueSlasUnavailable) {
    const available = (key: MyIssuesGrouping) => key === 'sla' || key === 'focus' ? 'none' : key
    display = { ...display, grouping: available(display.grouping), subGrouping: available(display.subGrouping) }
  }
  let projected = rows.filter(row =>
    (display.showSubIssues || !row.parentId)
    && (display.showArchived || !row.archivedAt)
    && (display.showTriageIssues !== false || !isTriage(row))
    && (options.skipCompletedWindow || withinCompletedWindow(row, display.completedWindow, options)))
  projected = [...projected].sort(issueComparator(display.ordering, display.orderDirection, { manualOrder: options.manualOrder, completedByRecency: display.orderCompletedByRecency, states: options.states ?? options.data?.states }))
  // A board lists every sub-issue as its own card (with its parent crumb); only lists nest them under a matching parent.
  const nested = display.nestedSubIssues && display.layout !== 'board' ? nestIssueRows(projected) : undefined
  if (nested) projected = nested.rows
  const rootOf = (row: MyIssuesRowData) => nested?.roots.get(row.id) ?? row
  const grouping = display.grouping
  const groupChoices = options.data ? labelGroupOptions(options.data) : []
  const primaryGroupId = display.labelGroupId ?? options.labelGroupId ?? groupChoices[0]?.id
  const board = display.layout === 'board'
  const subOptions: IssueGroupingOptions = { ...options, labelGroupId: display.subLabelGroupId ?? defaultSubLabelGroupId({ grouping, labelGroupId: primaryGroupId }, groupChoices), noneFirst: false }
  options = { ...options, labelGroupId: primaryGroupId, noneFirst: board }
  const primary = collect(projected, row => groupDescriptors(rootOf(row), grouping, options))
  const includeEmptyGroups = display.showEmptyGroups || board
  addEmptyLabelGroups(primary, grouping, options, includeEmptyGroups)
  if (includeEmptyGroups && grouping === 'statusType') for (const type of new Set((options.states ?? options.data?.states ?? []).map(state => state.type))) {
    const descriptor = statusTypeDescriptor(type)
    if (!primary.has(descriptor.id) && (display.completedWindow !== 'none' || !COMPLETED_TYPES.has(type))) primary.set(descriptor.id, { descriptor, issues: [] })
  }
  if (includeEmptyGroups && grouping === 'status') {
    for (const state of options.states ?? options.data?.states ?? []) {
      const descriptor = statusDescriptor(state, options)
      if (!primary.has(descriptor.id) && withinCompletedWindow({ state } as MyIssuesRowData, display.completedWindow === 'none' ? 'none' : 'all')) primary.set(descriptor.id, { descriptor, issues: [] })
    }
  }
  if (includeEmptyGroups && grouping === 'priority') for (const priority of [1, 2, 3, 4, 0] as const) {
    const [descriptor] = groupDescriptors({ priority } as MyIssuesRowData, 'priority')
    if (!primary.has(descriptor.id)) primary.set(descriptor.id, { descriptor, issues: [] })
  }
  // Board columns follow the workflow (Backlog, Todo, In Progress, …); the list default puts the started statuses first.
  const ordered = sortGroups([...primary.values()], display.groupOrder ?? (display.layout === 'board' ? 'asc' : undefined))
  // Two label-group levels are allowed when they bucket by different groups.
  const sameLevel = display.subGrouping === grouping && !(grouping === 'labelGroup' && subOptions.labelGroupId !== primaryGroupId)
  const subGrouping = display.subGrouping && display.subGrouping !== 'none' && !sameLevel && grouping !== 'none' ? display.subGrouping : undefined
  // Lists show empty sub-groups with "Show empty groups"; boards with "Show empty rows".
  const includeEmptyRows = board ? Boolean(display.showEmptyRows) : display.showEmptyGroups
  if (!subGrouping) return ordered.map(({ descriptor, issues }) => toGroup(descriptor, issues))
  const columns = ordered.map(({ descriptor, issues }) => {
    const collected = collect(issues, row => groupDescriptors(rootOf(row), subGrouping, subOptions))
    addEmptyLabelGroups(collected, subGrouping, subOptions, includeEmptyRows)
    return { descriptor, children: sortGroups([...collected.values()], 'asc') }
  })
  // Board rows run in the sub-grouping's order whichever column first holds them.
  const laneRows = new Map<string, { descriptor: GroupDescriptor }>()
  for (const { children } of columns) for (const child of children) if (!laneRows.has(child.descriptor.id)) laneRows.set(child.descriptor.id, child)
  const lanes = sortGroups([...laneRows.values()], 'asc')
  const rowOrder = new Map(lanes.map((row, index) => [row.descriptor.id, index]))
  return columns.flatMap(({ descriptor, children }) => {
    const { rank: _rank, ...parentGroup } = descriptor
    // A board is one grid: every column has a cell in every row, empty ones included.
    const cells = board ? lanes.map(lane => children.find(child => child.descriptor.id === lane.descriptor.id) ?? { descriptor: lane.descriptor, issues: [] }) : children
    return cells.map(child => ({ ...toGroup(child.descriptor, child.issues), id: `${descriptor.id}::${child.descriptor.id}`, parentGroupId: descriptor.id, parentLabel: descriptor.label, parentGroup, createContext: mergeCreateContext(descriptor.createContext, child.descriptor.createContext), rowOrder: rowOrder.get(child.descriptor.id) }))
  })
}

/** Label ids from both levels: "+" under "Bug › Flow parity A" creates an issue with both labels. */
function mergeCreateContext(parent: GroupDescriptor['createContext'], child: GroupDescriptor['createContext']) {
  const merged = { ...parent, ...child }
  if (parent?.labelIds && child?.labelIds) merged.labelIds = [...new Set([...parent.labelIds, ...child.labelIds])]
  return merged
}

function addEmptyLabelGroups(groups: Map<string, { descriptor: GroupDescriptor; issues: MyIssuesRowData[] }>, grouping: MyIssuesGrouping, options: IssueGroupingContext, include: boolean) {
  if (!include) return
  const labels = grouping === 'label' ? groupingLabels(options.data, options.labelTeamIds)
    : grouping === 'labelGroup' && options.labelGroupId ? groupingLabels(options.data).filter(label => label.groupId === options.labelGroupId) : []
  for (const label of labels) {
    const descriptor = grouping === 'label' ? labelDescriptor(label, options) : labelGroupMemberDescriptor(label, options.data)
    if (!groups.has(descriptor.id)) groups.set(descriptor.id, { descriptor, issues: [] })
  }
}

function collect(rows: MyIssuesRowData[], descriptorsFor: (row: MyIssuesRowData) => GroupDescriptor[]) {
  const groups = new Map<string, { descriptor: GroupDescriptor; issues: MyIssuesRowData[] }>()
  for (const row of rows) for (const descriptor of descriptorsFor(row)) {
    const current = groups.get(descriptor.id) ?? { descriptor, issues: [] }
    current.issues.push(row)
    groups.set(descriptor.id, current)
  }
  return groups
}

export function sortGroups<T extends { descriptor: GroupDescriptor }>(groups: T[], order: 'asc' | 'desc' | undefined) {
  // No stored order: status groups follow the reference default (state type, then workflow position within it).
  const rankOf = (descriptor: GroupDescriptor) => order === undefined && descriptor.stateType && typeof descriptor.rank === 'number' ? (DEFAULT_STATE_TYPE_RANK[descriptor.stateType] ?? 9) * 1000 + descriptor.rank % 1000 : descriptor.rank
  const sorted = [...groups].sort((left, right) => {
    const a = rankOf(left.descriptor), b = rankOf(right.descriptor)
    return typeof a === 'number' && typeof b === 'number' ? a - b : String(a).localeCompare(String(b))
  })
  return order === 'desc' ? sorted.reverse() : sorted
}

function toGroup(descriptor: GroupDescriptor, issues: MyIssuesRowData[]): MyIssuesGroupData {
  const { rank: _rank, ...group } = descriptor
  return { ...group, issues }
}

/** Parent-before-children projection used by nested sub-issues. */
export function nestIssueRows<T extends { id: string; parentId?: string }>(rows: readonly T[]) {
  const byId = new Map(rows.map(row => [row.id, row]))
  const children = new Map<string, T[]>()
  for (const row of rows) {
    if (!row.parentId || !byId.has(row.parentId)) continue
    const siblings = children.get(row.parentId) ?? []
    siblings.push(row)
    children.set(row.parentId, siblings)
  }
  const ordered: T[] = []
  const roots = new Map<string, T>()
  const seen = new Set<string>()
  const visit = (row: T, root: T) => {
    if (seen.has(row.id)) return
    seen.add(row.id)
    ordered.push(row)
    roots.set(row.id, root)
    for (const child of children.get(row.id) ?? []) visit(child, root)
  }
  for (const row of rows) if (!row.parentId || !byId.has(row.parentId)) visit(row, row)
  for (const row of rows) visit(row, roots.get(row.id) ?? row)
  return { rows: ordered, roots }
}

export const EMPTY_LINES: readonly boolean[] = []

/** Nesting guides of a parent-before-children list: one entry per level, true where that level's row is its parent's last child. */
export function nestedLinesByIssue<T extends { id: string; parentId?: string }>(issues: readonly T[]) {
  const byId = new Map(issues.map(item => [item.id, item])), children = new Map<string, T[]>()
  for (const item of issues) { if (!item.parentId || !byId.has(item.parentId)) continue; const siblings = children.get(item.parentId) ?? []; siblings.push(item); children.set(item.parentId, siblings) }
  const result = new Map<string, readonly boolean[]>()
  for (const issue of issues) { const path: T[] = []; let child = issue; while (child.parentId) { const parent = byId.get(child.parentId); if (!parent) break; path.unshift(child); child = parent } result.set(issue.id, path.length ? path.map(item => children.get(item.parentId!)?.at(-1)?.id === item.id) : EMPTY_LINES) }
  return result
}

function addLabel(row: MyIssuesRowData, id: string) {
  return row.labels?.some(label => label.id === id) ? undefined : { addedLabelIds: [id] }
}

/**
 * The issue update implied by dropping a card into a group (board DnD, drag between list groups).
 * Returns undefined when the target group does not map to an editable property (the move is order-only).
 */
export function groupMoveUpdate(row: MyIssuesRowData, grouping: MyIssuesGrouping, targetGroupId: string, context: IssueGroupingContext = {}): IssueUpdateInput | undefined {
  const id = targetGroupId.includes('::') ? targetGroupId.split('::')[0] : targetGroupId
  switch (grouping) {
    case 'status': {
      if (!context.data) return { stateId: id }
      const target = context.states?.find(state => state.id === id) ?? context.data.states.find(state => state.id === id)
      if (!target) return undefined
      // A column of another team's workflow, or a status several workflows share, moves the issue to its own
      // team's equivalent status.
      const next = row.teamId && context.data.states.length ? teamEquivalentState(context.data, row.teamId, target) : target
      return next ? { stateId: next.id } : undefined
    }
    case 'priority': return id.startsWith('priority-') ? { priority: Number(id.slice(9)) } : undefined
    case 'assignee': return id.startsWith('assignee-') ? { assigneeId: id === 'assignee-none' ? '' : id.slice(9) } : undefined
    case 'agent': return id.startsWith('agent-') ? { delegateId: id === 'agent-none' ? '' : id.slice(6) } : undefined
    case 'project': return id.startsWith('project-') ? { projectId: id === 'project-none' ? '' : id.slice(8) } : undefined
    case 'milestone': return id.startsWith('milestone-') ? { projectMilestoneId: id === 'milestone-none' ? '' : id.slice(10) } : undefined
    case 'cycle': return id.startsWith('cycle-') ? { cycleId: id === 'cycle-none' ? '' : id.slice(6) } : undefined
    // Moving an issue to another team changes its identifier; never do that from a drag.
    case 'team': return undefined
    case 'label':
      if (!id.startsWith('label-')) return undefined
      if (id === 'label-none') return { clearLabels: true }
      return addLabel(row, id.slice(6))
    case 'labelGroup': {
      if (!id.startsWith('labelgroup-')) return undefined
      if (id !== 'labelgroup-none') return addLabel(row, id.slice(11))
      const groupId = context.labelGroupId ?? (context.data && labelGroupOptions(context.data)[0]?.id)
      const removedLabelIds = row.labels?.filter(label => groupId && labelGroupIdOf(label, context.data) === groupId).map(label => label.id)
      return removedLabelIds?.length ? { removedLabelIds } : undefined
    }
    default: return undefined
  }
}

/** Groupings the server-backed issue list can group by (`issueGroupAttribute` in the API). */
export const PAGED_GROUPINGS: MyIssuesGrouping[] = ['none', 'focus', 'status', 'statusType', 'assignee', 'project', 'milestone', 'priority', 'cycle', 'label', 'labelGroup', 'team', 'customer']
/** Orderings the server-backed issue list can sort by. */
export const PAGED_ORDERINGS: MyIssuesOrdering[] = ['importance', 'title', 'priority', 'created', 'updated', 'customerCount', 'customerRevenue', 'customerImportantCount']

/** These displays need the shared client grouping/sorting engine over the selected query. */
export function needsScopedIssueDisplay(display: MyIssuesDisplayOptions) {
  return !PAGED_GROUPINGS.includes(display.grouping) || !PAGED_ORDERINGS.includes(display.ordering)
    || (display.subGrouping !== 'none' && display.grouping !== 'none')
    || display.completedWindow === 'currentCycle' || display.orderCompletedByRecency
}

/**
 * Sort, direction, groupBy and display-derived conditions for `PagedIssueList` queries. Focus groups by the
 * ordered Focus cases (`focusGroupCases`) when the workspace data is given, else by status. "Label" groups by every
 * label an issue has (the server's multi-membership `labels` grouping); "Label group" by the chosen group's labels,
 * `defaultLabelGroupId` (the first offered group) when the display has none.
 */
export function pagedDisplayQuery(display: MyIssuesDisplayOptions, now = Date.now(), triageTeamIds: string[] = [], focusData?: FocusCaseData, defaultLabelGroupId?: string) {
  const sort = ({ importance: 'sortOrder', title: 'title', priority: 'priority', created: 'createdAt', updated: 'updatedAt', customerCount: 'customerCount', customerRevenue: 'customerRevenue', customerImportantCount: 'customerImportantCount' } as const)[display.ordering as 'importance' | 'title' | 'priority' | 'created' | 'updated' | 'customerCount' | 'customerRevenue' | 'customerImportantCount'] ?? 'sortOrder'
  const direction = display.orderDirection ?? defaultOrderDirection(display.ordering)
  const conditions: Record<string, unknown>[] = []
  if (!display.showSubIssues) conditions.push({ field: 'parent', operator: 'isEmpty' })
  const open = { field: 'statusType', operator: 'notIn', values: ['completed', 'canceled'] }
  if (display.completedWindow === 'none') conditions.push(open)
  else if (display.completedWindow !== 'all' && display.completedWindow !== 'currentCycle') {
    const days = display.completedWindow === 'pastDay' ? 1 : display.completedWindow === 'pastWeek' ? 7 : 30
    const since = new Date(now - days * DAY).toISOString()
    conditions.push({ or: [open, { field: 'completedAt', operator: 'after', values: [since] }, { field: 'canceledAt', operator: 'after', values: [since] }] })
  }
  // Hide untriaged backlog issues of triage-enabled teams, like the local isTriage() check.
  if (display.showTriageIssues === false && triageTeamIds.length) conditions.push({ not: { and: [{ field: 'team', operator: 'in', values: triageTeamIds }, { field: 'statusType', operator: 'in', values: ['backlog'] }, { field: 'triagedAt', operator: 'isEmpty' }] } })
  const focus = display.grouping === 'focus' && focusData ? focusGroupCases(focusData, now) : undefined
  const grouping = focus ? 'cases' : display.grouping === 'focus' ? 'status' : PAGED_GROUPINGS.includes(display.grouping) ? display.grouping : 'status'
  const groupBy = grouping === 'label' ? 'labels' : grouping
  const labelGroupId = grouping === 'labelGroup' ? display.labelGroupId ?? defaultLabelGroupId ?? '' : undefined
  return { sort, direction, groupBy, ...(focus ? { groupCases: focus } : {}), ...(labelGroupId === undefined ? {} : { labelGroupId }), archived: display.showArchived ? 'all' as const : 'false' as const, conditions }
}

/**
 * What a paged Focus query depends on (its cases), as a string, so a memoised query is rebuilt only when the
 * buckets change; empty when the list is not a paged Focus list.
 */
export function focusCasesKey(display: Pick<MyIssuesDisplayOptions, 'grouping'>, data: FocusCaseData & Pick<BootstrapData, 'issueCollectionPaged'>, now = Date.now()) {
  return display.grouping === 'focus' && data.issueCollectionPaged ? JSON.stringify(focusGroupCases(data, now)) : ''
}

export type IssueGroupSummary = IssueGroupName & { id: string; count: number }

/** Top-level groups (sub-groups roll up to their parent) for the display menu's group list. */
export function groupSummaries(groups: MyIssuesGroupData[]) {
  const summary = new Map<string, IssueGroupSummary>()
  for (const group of groups) {
    const id = group.parentGroupId ?? group.id
    const { state, translatableLabel } = group.parentGroup ?? group
    const current = summary.get(id) ?? { id, label: group.parentLabel ?? group.label, state, translatableLabel, count: 0 }
    current.count += group.totalCount ?? group.issues.length
    summary.set(id, current)
  }
  return [...summary.values()]
}

