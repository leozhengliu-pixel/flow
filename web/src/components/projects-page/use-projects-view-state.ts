import { useEffect, useMemo, useState } from 'react'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import type { IssueLabel, LabelGroup, ProjectStatus } from '@/types/flow'
import { defaultSubLabelGroupId, labelGroupOptions } from '@/components/issue-explorer/issue-grouping'
import type { ProjectDataGroup, ProjectPageItem, ProjectProperty, ProjectsDataViewProps, ProjectSortColumn } from './projects-data-view'
import { DEFAULT_PROJECTS_DISPLAY, filterProjectsByLeadTeam, type ProjectsDisplaySettings } from './projects-display-model'
import { ClientStorage } from '@/lib/client-storage'
import { isTimelineZoom, normalizeTimelineZoom, type TimelineZoom } from './project-timeline-model'
import {
  relevanceInputFromPageItem,
  sortProjectsByRelevance,
  type ProjectRelevanceViewer,
} from './projects-relevance'

export type ProjectsViewState = {
  display: ProjectsDisplaySettings
  selectedIds: string[]
  sort: { column: ProjectSortColumn, direction: 'asc' | 'desc' }
}

type ProjectsViewStateOptions = {
  initial?: Partial<ProjectsViewState>
  projectStatuses?: ProjectStatus[]
  storageKey?: string
  workspaceDefault?: ProjectsDisplaySettings
  /** Viewer context for LS-0500 Relevance ordering. */
  relevanceViewer?: ProjectRelevanceViewer
  /** The team whose projects page this is; enables "Only show lead team projects". */
  leadTeamId?: string
  /** Names for multi-valued groupings: project labels and their groups, teams and initiatives. */
  groupingContext?: ProjectGroupingContext
}

/** What the label, label group, team, lead team and initiative groupings name their groups from. */
export type ProjectGroupingContext = {
  labels?: ReadonlyMap<string, Pick<IssueLabel, 'id' | 'name' | 'color' | 'groupId' | 'scope'>>
  labelGroups?: readonly LabelGroup[]
  teams?: ReadonlyMap<string, { id: string; name: string }>
  initiatives?: ReadonlyMap<string, string>
}

const PRIORITY_GROUPS = [
  { id: 'priority-urgent', name: 'Urgent', color: '#e56a68' },
  { id: 'priority-high', name: 'High', color: '#c8c8cb' },
  { id: 'priority-medium', name: 'Medium', color: '#a7a7ac' },
  { id: 'priority-low', name: 'Low', color: '#6b6b70' },
  { id: 'priority-none', name: 'No priority', color: '#6b6b70' },
]

const HEALTH_GROUPS = [
  { id: 'health-on-track', name: 'On track', color: '#4d9b5d' },
  { id: 'health-at-risk', name: 'At risk', color: '#d3a036' },
  { id: 'health-off-track', name: 'Off track', color: '#d8605f' },
  { id: 'health-no-update', name: 'No update', color: '#57575c' },
]

const BOARD_STATUS_TYPE_ORDER = ['backlog', 'planned', 'started', 'paused', 'completed', 'canceled']
const LIST_STATUS_TYPE_ORDER = ['started', 'planned', 'backlog', 'paused', 'completed', 'canceled']
const CLOSED_STATUS_TYPES = new Set(['completed', 'canceled'])

export function projectStatusesForLayout(projectStatuses: ProjectStatus[], layout: ProjectsDisplaySettings['layout']) {
  const typeOrder = layout === 'board' ? BOARD_STATUS_TYPE_ORDER : LIST_STATUS_TYPE_ORDER
  return projectStatuses.map((status, index) => ({ status, index })).sort((left, right) => {
    const leftType = typeOrder.indexOf(left.status.type)
    const rightType = typeOrder.indexOf(right.status.type)
    if (leftType !== rightType) return (leftType < 0 ? Number.MAX_SAFE_INTEGER : leftType) - (rightType < 0 ? Number.MAX_SAFE_INTEGER : rightType)
    const leftPosition = Number.isFinite(left.status.position) ? left.status.position! : left.index
    const rightPosition = Number.isFinite(right.status.position) ? right.status.position! : right.index
    const position = leftPosition - rightPosition
    if (!position) return left.index - right.index
    return layout !== 'board' && !CLOSED_STATUS_TYPES.has(left.status.type) ? -position : position
  }).map(entry => entry.status)
}

function statusForProject(project: ProjectPageItem, projectStatuses: ProjectStatus[]) {
  return projectStatuses.find(status => status.id === project.statusId)
    ?? projectStatuses.find(status => status.name === project.status && (!project.statusType || status.type === project.statusType))
}

export function useProjectsViewState(projects: ProjectPageItem[], { initial, projectStatuses = [], storageKey = 'workspace:all', workspaceDefault, relevanceViewer, leadTeamId, groupingContext }: ProjectsViewStateOptions = {}) {
  const personalKey = `flow:projects:view:${storageKey}`
  const workspaceDefaultKey = `flow:projects:view-default:${storageKey}`
  const [state, setState] = useState<ProjectsViewState>(() => createInitialState(initial, personalKey, workspaceDefaultKey, workspaceDefault))
  const [storedDefault, setStoredDefault] = useState(() => readStoredDisplay(workspaceDefaultKey))
  const displayDefault = useMemo(() => workspaceDefault ?? storedDefault ?? defaultDisplay(), [storedDefault, workspaceDefault])
  // Until the viewer changes the display (or has a saved personal one) the page shows the shared default and keeps
  // following it: a page painted from a cached workspace snapshot shows the default the server confirms, and the
  // snapshot's copy is never stored as the viewer's own choice.
  const [followsDefault, setFollowsDefault] = useState(() => !readStoredDisplay(personalKey) && !initial?.display)
  useResetOnChange([JSON.stringify(displayDefault)], () => {
    if (followsDefault) setState(current => ({ ...current, display: cloneDisplay(displayDefault), sort: sortForOrdering(displayDefault, current.sort) }))
  })

  useEffect(() => {
    if (!followsDefault) writeStoredDisplay(personalKey, state.display)
  }, [followsDefault, personalKey, state.display])

  const statuses = useMemo(() => projectStatusesForLayout(projectStatuses, state.display.layout), [projectStatuses, state.display.layout])
  const displayedProjects = useMemo(() => filterProjectsByLeadTeam(projects, state.display, leadTeamId), [leadTeamId, projects, state.display])
  const grouped = useMemo(() => groupProjectsForView(displayedProjects, state, statuses, relevanceViewer, groupingContext), [displayedProjects, groupingContext, relevanceViewer, state, statuses])

  const dataViewProps: Pick<ProjectsDataViewProps, 'groups' | 'layout' | 'grouping' | 'manualOrdering' | 'selectedIds' | 'sort' | 'visibleProperties' | 'onSelectionChange' | 'onSort' | 'timelineZoom' | 'onTimelineZoomChange'> = {
    groups: grouped,
    layout: state.display.layout,
    grouping: state.display.grouping,
    manualOrdering: state.display.ordering === 'Manual',
    onSelectionChange: selectedIds => setState(current => ({ ...current, selectedIds })),
    onSort: (column, direction) => { setFollowsDefault(false); setState(current => ({ ...current, display: { ...current.display, ordering: orderingByColumn[column], orderingDirection: direction }, sort: { column, direction } })) },
    selectedIds: state.selectedIds,
    sort: state.sort,
    visibleProperties: state.display.properties,
    timelineZoom: normalizeTimelineZoom(state.display.timelineZoom),
    onTimelineZoomChange: (timelineZoom: TimelineZoom) => { setFollowsDefault(false); setState(current => ({ ...current, display: { ...current.display, timelineZoom } })) },
  }

  return {
    state,
    groups: grouped,
    /** The display default "Reset" returns to. */
    displayDefault,
    dataViewProps,
    visibleColumns: new Set(state.display.properties),
    setDisplay: (display: ProjectsDisplaySettings) => { setFollowsDefault(false); setState(current => ({ ...current, display: cloneDisplay(display), sort: sortForOrdering(display, current.sort) })) },
    setSelectedIds: (selectedIds: string[]) => setState(current => ({ ...current, selectedIds })),
    resetDisplay: () => setState(current => ({ ...current, display: cloneDisplay(displayDefault), sort: sortForOrdering(displayDefault, { column: 'name', direction: 'asc' }) })),
    setDisplayDefault: () => {
      writeStoredDisplay(workspaceDefaultKey, state.display)
      setStoredDefault(cloneDisplay(state.display))
    },
    updateProject: (project: ProjectPageItem, property: ProjectProperty, value: string) => updateProject(project, property, value, statuses),
  }
}

function createInitialState(initial: Partial<ProjectsViewState> | undefined, personalKey: string, workspaceDefaultKey: string, workspaceDefault: ProjectsDisplaySettings | undefined): ProjectsViewState {
  const display = readStoredDisplay(personalKey) ?? workspaceDefault ?? readStoredDisplay(workspaceDefaultKey) ?? { ...defaultDisplay(), ...initial?.display }
  return {
    display: cloneDisplay(display),
    selectedIds: initial?.selectedIds ?? [],
    sort: initial?.sort ?? sortForOrdering(display, { column: 'name', direction: 'asc' }),
  }
}

function defaultDisplay(): ProjectsDisplaySettings { return cloneDisplay(DEFAULT_PROJECTS_DISPLAY) }

function cloneDisplay(display: ProjectsDisplaySettings): ProjectsDisplaySettings { return { ...display, properties: [...display.properties] } }

function readStoredDisplay(key: string): ProjectsDisplaySettings | null {
  const value = ClientStorage.get<Partial<ProjectsDisplaySettings> & { properties?: unknown }>(key, {
    storageMechanism: 'local',
    logError: false,
  })
  if (!value || typeof value !== 'object' || !Array.isArray(value.properties)) return null
  const { timelineZoom, ...rest } = value
  return {
    ...defaultDisplay(),
    ...rest,
    ...(isTimelineZoom(timelineZoom) ? { timelineZoom } : {}),
    properties: value.properties.filter((item: unknown): item is string => typeof item === 'string'),
  }
}

function writeStoredDisplay(key: string, display: ProjectsDisplaySettings) {
  ClientStorage.set(key, cloneDisplay(display), 'local')
}

export function groupProjectsForView(projects: ProjectPageItem[], state: ProjectsViewState, projectStatuses: ProjectStatus[] = [], relevanceViewer?: ProjectRelevanceViewer, context: ProjectGroupingContext = {}): ProjectDataGroup[] {
  const visible = projects.filter(project => includeProject(project, state.display.showClosed, projectStatuses))
  const display = state.display
  const choices = labelGroupOptions({ teams: [...(context.teams?.values() ?? [])], labelGroups: context.labelGroups }, 'project')
  const primaryGroupId = display.labelGroupId ?? choices[0]?.id
  const board = display.layout === 'board'
  const primary = makeGroups(visible, display.grouping, display.showEmptyGroups, projectStatuses, { ...context, labelGroupId: primaryGroupId, noneFirst: board }, display.groupOrder === 'desc')
  if (display.groupOrder === 'desc') primary.reverse()
  const subLabelGroupId = display.subLabelGroupId ?? defaultSubLabelGroupId({ grouping: display.grouping === 'Label group' ? 'labelGroup' : display.grouping, labelGroupId: primaryGroupId }, choices)
  // Two label-group levels are allowed when they bucket by different groups.
  const sameLevel = display.subGrouping === display.grouping && !(display.grouping === 'Label group' && subLabelGroupId !== primaryGroupId)
  const shouldSubgroup = display.grouping !== 'No grouping' && display.subGrouping !== 'No grouping' && !sameLevel
  const includeEmptyRows = board ? Boolean(display.showEmptyRows) : display.showEmptyGroups

  return primary.map(group => {
    // Sort dated rows once, within their final bucket, so descending ties reverse only once.
    const orderedProjects = shouldSubgroup && isDateOrdering(display.ordering) ? group.projects
      : orderProjects(group.projects, display.ordering, display.orderingDirection, projectStatuses, relevanceViewer)
    if (!shouldSubgroup) return { ...group, projects: orderedProjects }
    return {
      ...group,
      projects: [],
      subgroups: makeGroups(orderedProjects, display.subGrouping, includeEmptyRows, projectStatuses, { ...context, labelGroupId: subLabelGroupId }).map(subgroup => ({
        ...subgroup,
        // Under a real label, the sub-level's empty bucket is "No other label" (the reference); under "No label" it stays "No label".
        ...(inLabelGroup(group) && LABEL_LEVELS.has(display.subGrouping) && subgroup.name === 'No label' ? { name: 'No other label' } : {}),
        projects: orderProjects(subgroup.projects, state.display.ordering, state.display.orderingDirection, projectStatuses, relevanceViewer),
      })),
    }
  })
}

const LABEL_LEVELS = new Set(['Label', 'Label group'])
/** A group bucketed by one of the project's labels (not the empty "No label" bucket). */
const inLabelGroup = (group: { id: string; name: string }) => /^label(group)?-(?!none$)/.test(group.id)

function includeProject(project: ProjectPageItem, window: ProjectsDisplaySettings['showClosed'], projectStatuses: ProjectStatus[]) {
  const closed = CLOSED_STATUS_TYPES.has(statusForProject(project, projectStatuses)?.type ?? project.statusType ?? '')
  if (!closed || window === 'All') return true
  if (window === 'None') return false
  const days = ({ 'Past week': 7, 'Past month': 31, 'Past 3 months': 92, 'Past 6 months': 183 } as const)[window as 'Past week' | 'Past month' | 'Past 3 months' | 'Past 6 months'] ?? 0
  const updatedAt = Date.parse(project.updatedAt ?? '')
  return Number.isFinite(updatedAt) && updatedAt >= Date.now() - days * 24 * 60 * 60 * 1000
}

type GroupingScope = ProjectGroupingContext & { labelGroupId?: string; noneFirst?: boolean }
type GroupDescriptor = Omit<ProjectDataGroup, 'projects'>

function makeGroups(projects: ProjectPageItem[], grouping: string, includeEmpty: boolean, projectStatuses: ProjectStatus[], scope: GroupingScope = {}, descending = false): ProjectDataGroup[] {
  if (grouping === 'No grouping') return [{ id: 'all-projects', name: 'All projects', projects }]
  const buckets = new Map<string, ProjectDataGroup>()
  projects.forEach(project => {
    // Labels, label groups (multi-select), teams, initiatives and customers put a project in every group it has.
    for (const descriptor of descriptorsFor(project, grouping, projectStatuses, scope)) {
      const group = buckets.get(descriptor.id) ?? { ...descriptor, projects: [] }
      group.projects.push(project)
      buckets.set(descriptor.id, group)
    }
  })
  const defaults = includeEmpty ? emptyGroupsFor(projects, grouping, projectStatuses, scope) : []
  defaults.forEach(group => { if (!buckets.has(group.id)) buckets.set(group.id, group) })
  return [...buckets.values()].sort((left, right) => {
    if (grouping === 'Start date' || grouping === 'Target date') return compareDates(left.rank, right.rank, descending)
    return groupOrder(left, right, grouping, projectStatuses)
  })
}

const STATUS_TYPE_NAMES: Record<string, string> = { backlog: 'Backlog', planned: 'Planned', started: 'Started', paused: 'Paused', completed: 'Completed', canceled: 'Canceled' }
const NO_VALUE_COLOR = '#6b6b70'

function noLabel(id: string, scope: GroupingScope): GroupDescriptor {
  // Lists end with "No label"; board columns start with it.
  return { id, name: 'No label', color: NO_VALUE_COLOR, rank: scope.noneFirst ? '' : '1', bare: true }
}

/** A project label's group: "Group › Label", ordered like issue labels (labels outside a group first, then by group name). */
function labelDescriptor(labelId: string, scope: GroupingScope, prefix: string): GroupDescriptor | undefined {
  const label = scope.labels?.get(labelId)
  if (!label) return undefined
  const group = label.groupId ? scope.labelGroups?.find(item => item.id === label.groupId) : undefined
  const teamScoped = Boolean(label.scope) && label.scope!.toLowerCase() !== 'workspace'
  return { id: `${prefix}-${label.id}`, name: label.name, color: label.color, labelColor: label.color, labelPrefix: group?.name, rank: `0${teamScoped ? 0 : 1}${group ? 1 : 0}${(group?.name ?? '').toLocaleLowerCase()}\u0001${label.name.toLocaleLowerCase()}` }
}

function descriptorsFor(project: ProjectPageItem, grouping: string, projectStatuses: ProjectStatus[], scope: GroupingScope): GroupDescriptor[] {
  if (grouping === 'Label') {
    const groups = (project.labelIds ?? []).map(id => labelDescriptor(id, scope, 'label')).filter((group): group is GroupDescriptor => Boolean(group))
    return groups.length ? groups : [noLabel('label-none', scope)]
  }
  if (grouping === 'Label group') {
    // The design reference keeps the group's name before each label here too ("Stage › Alpha").
    const groups = (project.labelIds ?? []).filter(id => scope.labelGroupId && scope.labels?.get(id)?.groupId === scope.labelGroupId).map(id => labelDescriptor(id, scope, 'labelgroup')).filter((group): group is GroupDescriptor => Boolean(group))
    return groups.length ? groups : [noLabel('labelgroup-none', scope)]
  }
  if (grouping === 'Status type') {
    const type = statusForProject(project, projectStatuses)?.type ?? project.statusType ?? 'backlog'
    const status = projectStatuses.find(item => item.type === type)
    return [{ id: `statustype-${type}`, name: STATUS_TYPE_NAMES[type] ?? type, color: status?.color ?? project.statusColor ?? NO_VALUE_COLOR }]
  }
  if (grouping === 'Customer') {
    const customers = project.customers ?? []
    return customers.length ? customers.map(customer => ({ id: `customer-${customer.id}`, name: customer.name, color: '#8e8e94' })) : [{ id: 'customer-none', name: 'No customer', color: NO_VALUE_COLOR }]
  }
  if (grouping === 'Lead team') {
    const team = project.leadTeamId ? scope.teams?.get(project.leadTeamId) : undefined
    return [team ? { id: `leadteam-${team.id}`, name: team.name, color: '#8e8e94' } : { id: 'leadteam-none', name: 'No lead team', color: NO_VALUE_COLOR }]
  }
  if (grouping === 'Team' && scope.teams && project.teamIds?.length) {
    return project.teamIds.map(id => scope.teams!.get(id)).filter((team): team is { id: string; name: string } => Boolean(team)).map(team => ({ id: `team-${team.id}`, name: team.name, color: '#8e8e94' }))
  }
  if (grouping === 'Initiative') {
    const ids = project.initiativeIds ?? []
    return ids.length ? ids.map(id => ({ id: `initiative-${id}`, name: scope.initiatives?.get(id) ?? 'Initiative', color: '#8e8e94' })) : [{ id: 'initiative-none', name: 'No initiative', color: NO_VALUE_COLOR }]
  }
  return [descriptorFor(project, grouping, projectStatuses)]
}

function descriptorFor(project: ProjectPageItem, grouping: string, projectStatuses: ProjectStatus[]): Omit<ProjectDataGroup, 'projects'> {
  if (grouping === 'Status') {
    const status = statusForProject(project, projectStatuses)
    return { id: `status-${status?.id ?? project.statusId ?? project.status}`, name: status?.name ?? project.status, color: status?.color ?? project.statusColor ?? '#77777c' }
  }
  if (grouping === 'Priority') {
    const name = priorityName(project.priority)
    return { id: `priority-${project.priority}`, name, color: PRIORITY_GROUPS.find(group => group.name === name)?.color }
  }
  if (grouping === 'Health') {
    const name = healthName(project.health)
    return { id: `health-${project.health}`, name, color: HEALTH_GROUPS.find(group => group.name === name)?.color }
  }
  if (grouping === 'Lead') return project.lead ? { id: `lead-${project.lead.id}`, name: project.lead.name, color: '#8e8e94' } : { id: 'lead-none', name: 'No lead', color: '#6b6b70' }
  if (grouping === 'Member') return project.lead ? { id: `member-${project.lead.id}`, name: project.lead.name, color: '#8e8e94' } : { id: 'member-none', name: 'No members', color: '#6b6b70' }
  if (grouping === 'Start date') return { id: `start-${project.startDate ?? 'none'}`, name: project.startDate ?? 'No start date', rank: project.rawStartDate?.slice(0, 7), color: '#8e8e94' }
  if (grouping === 'Target date') return { id: `target-${project.targetDate ?? 'none'}`, name: project.targetDate ?? 'No target date', rank: project.rawTargetDate?.slice(0, 7), color: '#8e8e94' }
  if (grouping === 'Team') return project.team ? { id: `team-${project.team.id}`, name: project.team.name, color: '#8e8e94' } : { id: 'team-none', name: 'No team', color: '#6b6b70' }
  return { id: 'all-projects', name: 'All projects' }
}

function emptyGroupsFor(projects: ProjectPageItem[], grouping: string, projectStatuses: ProjectStatus[], scope: GroupingScope = {}): ProjectDataGroup[] {
  if (grouping === 'Label' || grouping === 'Label group') {
    const ids = [...(scope.labels?.values() ?? [])].filter(label => grouping === 'Label' || (scope.labelGroupId && label.groupId === scope.labelGroupId)).map(label => label.id)
    return ids.map(id => labelDescriptor(id, scope, grouping === 'Label' ? 'label' : 'labelgroup')).filter((group): group is GroupDescriptor => Boolean(group)).map(group => ({ ...group, projects: [] }))
  }
  if (grouping === 'Status type') return [...new Set(projectStatuses.map(status => status.type))].map(type => ({ id: `statustype-${type}`, name: STATUS_TYPE_NAMES[type] ?? type, color: projectStatuses.find(status => status.type === type)?.color, projects: [] }))
  if (grouping === 'Status') return projectStatuses.map(status => ({ id: `status-${status.id}`, name: status.name, color: status.color, projects: [] }))
  if (grouping === 'Priority') return PRIORITY_GROUPS.map(group => ({ ...group, projects: [] }))
  if (grouping === 'Health') return HEALTH_GROUPS.map(group => ({ ...group, projects: [] }))
  if (grouping === 'Lead') return [{ id: 'lead-none', name: 'No lead', color: '#6b6b70', projects: [] }, ...projects.filter(project => project.lead).map(project => ({ id: `lead-${project.lead!.id}`, name: project.lead!.name, color: '#8e8e94', projects: [] }))]
  if (grouping === 'Member') return [{ id: 'member-none', name: 'No members', color: '#6b6b70', projects: [] }, ...projects.filter(project => project.lead).map(project => ({ id: `member-${project.lead!.id}`, name: project.lead!.name, color: '#8e8e94', projects: [] }))]
  if (grouping === 'Team') return [{ id: 'team-none', name: 'No team', color: '#6b6b70', projects: [] }, ...projects.filter(project => project.team).map(project => ({ id: `team-${project.team!.id}`, name: project.team!.name, color: '#8e8e94', projects: [] }))]
  return []
}

function groupOrder(left: ProjectDataGroup, right: ProjectDataGroup, grouping: string, projectStatuses: ProjectStatus[]) {
  if (left.rank !== undefined || right.rank !== undefined) return (left.rank ?? '').localeCompare(right.rank ?? '')
  if (grouping === 'Status type') return BOARD_STATUS_TYPE_ORDER.indexOf(left.id.slice(11)) - BOARD_STATUS_TYPE_ORDER.indexOf(right.id.slice(11))
  const order = grouping === 'Status' ? projectStatuses.map(status => `status-${status.id}`) : grouping === 'Priority' ? PRIORITY_GROUPS.map(group => group.name) : grouping === 'Health' ? HEALTH_GROUPS.map(group => group.name) : []
  const leftIndex = order.indexOf(grouping === 'Status' ? left.id : left.name)
  const rightIndex = order.indexOf(grouping === 'Status' ? right.id : right.name)
  if (leftIndex >= 0 || rightIndex >= 0) return (leftIndex < 0 ? Number.MAX_SAFE_INTEGER : leftIndex) - (rightIndex < 0 ? Number.MAX_SAFE_INTEGER : rightIndex)
  return left.name.localeCompare(right.name)
}

function orderProjects(projects: ProjectPageItem[], ordering: string, direction: 'asc' | 'desc', projectStatuses: ProjectStatus[], relevanceViewer?: ProjectRelevanceViewer) {
  if (ordering === 'Relevance') {
    const ranked = sortProjectsByRelevance(
      projects.map(project => relevanceInputFromPageItem(project)),
      relevanceViewer,
    )
    const byId = new Map(projects.map(project => [project.id, project]))
    return ranked.map(item => byId.get(item.id)!).filter(Boolean)
  }
  const descending = direction === 'desc'
  const result = [...projects].sort((left, right) => {
    if (isDateOrdering(ordering)) return compareDates(orderDate(left, ordering), orderDate(right, ordering), descending, ordering === 'Health updated')
    return compare(left, right, ordering, projectStatuses)
  })
  return descending ? result.reverse() : result
}

function isDateOrdering(ordering: string) {
  return ordering === 'Start date' || ordering === 'Target date' || ordering === 'Health updated'
}

export function compareTeamWindowDates(a: ProjectPageItem, b: ProjectPageItem, { ordering, orderingDirection }: ProjectsDisplaySettings) {
  if (!isDateOrdering(ordering)) return 0
  const desc = orderingDirection === 'desc'
  return compareDates(orderDate(a, ordering), orderDate(b, ordering), desc, ordering === 'Health updated') * (desc ? -1 : 1)
}

function orderDate(project: ProjectPageItem, ordering: string) {
  // The picker stores the first day of a start period and the last day of a target period.
  if (ordering === 'Start date') return project.rawStartDate
  if (ordering === 'Target date') return project.rawTargetDate
  return project.healthUpdatedAt
}

function compareDates(left: string | undefined, right: string | undefined, descending: boolean, instant = false) {
  // The caller reverses the stable sort for descending order, including ties.
  if (!left || !right) return (Number(!left) - Number(!right)) * (descending ? -1 : 1)
  if (instant) {
    // Date.parse accounts for UTC offsets but truncates fractions to milliseconds.
    const millis = Date.parse(left) - Date.parse(right)
    if (millis) return millis
    const nanos = (time: string) => Number((time.match(/\.(\d+)/)?.[1] ?? '').padEnd(9, '0'))
    return nanos(left) - nanos(right)
  }
  return left < right ? -1 : left > right ? 1 : 0
}

function compare(left: ProjectPageItem, right: ProjectPageItem, ordering: string, projectStatuses: ProjectStatus[]) {
  const leftValue = sortValue(left, ordering, projectStatuses)
  const rightValue = sortValue(right, ordering, projectStatuses)
  return typeof leftValue === 'number' && typeof rightValue === 'number' ? leftValue - rightValue : String(leftValue).localeCompare(String(rightValue))
}

function sortValue(project: ProjectPageItem, ordering: string, projectStatuses: ProjectStatus[]): string | number {
  if (ordering === 'Manual') return project.position ?? 0
  if (ordering === 'Priority') return ({ urgent: 0, high: 1, medium: 2, low: 3, none: 4 })[project.priority]
  if (ordering === 'Health') return ({ 'on-track': 0, 'at-risk': 1, 'off-track': 2, 'no-update': 3 })[project.health]
  if (ordering === 'Created') return project.createdAt ?? ''
  if (ordering === 'Updated') return project.updatedAt ?? ''
  // The reference app's customer orderings: most customers / revenue / important customers first (descending by default).
  if (ordering === 'Customer count') return -(project.customerCount ?? 0)
  if (ordering === 'Customer revenue') return -(project.customerRevenues ?? []).reduce((sum, value) => sum + value, 0)
  if (ordering === 'Important count') return -(project.importantCustomerIds?.length ?? 0)
  if (ordering === 'Status') {
    const status = statusForProject(project, projectStatuses)
    const index = status ? projectStatuses.findIndex(candidate => candidate.id === status.id) : -1
    return index < 0 ? Number.MAX_SAFE_INTEGER : index
  }
  return project.name
}

const orderingByColumn: Record<ProjectSortColumn, string> = {
  name: 'Name', health: 'Health', healthUpdated: 'Health updated', priority: 'Priority',
  startDate: 'Start date', targetDate: 'Target date', status: 'Status',
}

function sortForOrdering(display: ProjectsDisplaySettings, previous: ProjectsViewState['sort']): ProjectsViewState['sort'] {
  const column = (Object.keys(orderingByColumn) as ProjectSortColumn[]).find(key => orderingByColumn[key] === display.ordering)
  return column ? { column, direction: display.orderingDirection } : previous
}

function priorityName(priority: ProjectPageItem['priority']) { return ({ urgent: 'Urgent', high: 'High', medium: 'Medium', low: 'Low', none: 'No priority' } as const)[priority] }
function healthName(health: ProjectPageItem['health']) { return ({ 'on-track': 'On track', 'at-risk': 'At risk', 'off-track': 'Off track', 'no-update': 'No update' } as const)[health] }

function updateProject(project: ProjectPageItem, property: ProjectProperty, value: string, projectStatuses: ProjectStatus[]): ProjectPageItem {
  if (property === 'health') return { ...project, health: value as ProjectPageItem['health'] }
  if (property === 'priority') return { ...project, priority: value as ProjectPageItem['priority'] }
  if (property === 'targetDate') return { ...project, targetDate: value || undefined }
  if (property === 'startDate') return { ...project, startDate: value || undefined }
  if (property === 'members') return { ...project, memberIds: value ? value.split(',') : [] }
  if (property === 'labels') return { ...project, labelIds: value ? value.split(',') : [] }
  if (property === 'status') {
    const status = projectStatuses.find(candidate => candidate.name === value || candidate.id === value)
    return { ...project, status: status?.name ?? value, statusId: status?.id, statusType: status?.type, statusColor: status?.color }
  }
  return { ...project, lead: value ? { id: value, name: value } : undefined }
}
