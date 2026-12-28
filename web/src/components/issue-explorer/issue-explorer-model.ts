import { sameJsonValue } from '@/lib/same-json-value'
import { configuredIssueBranch, issueWorkPrompt } from '@/lib/issue-work-actions'
import { issueIndex } from './issue-index'
import { abortableDelay, ApiError, currentReadSession } from '@/lib/api-client'
import { issueCacheSummary } from '@/lib/issue-detail-cache'
import { fetchIssueRecord } from '@/lib/api'
import { toast } from '@/lib/toast'
import { issuePath } from '@/lib/app-routes'
import type { BootstrapData, Issue, IssueUpdateInput } from '@/types/flow'
import type { MyIssuesBulkAction, MyIssuesBulkActionOption } from '@/components/my-issues/my-issues-bulk-action-bar'
import type { MyIssuesAppliedFilter } from '@/components/my-issues/my-issues-filter-bar'
import type { MyIssuesContextAction, MyIssuesContextOption, MyIssuesEditableProperty, MyIssuesGroupData, MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import type { MyIssuesFilterKey, MyIssuesFilterOption } from '@/components/my-issues/my-issues-surface'
import type { MyIssuesDisplayOptions, MyIssuesGrouping } from '@/components/my-issues/my-issues-surface'
import type { TeamIssuesRouteView } from '@/lib/app-routes'
import { defaultDateOperator, filterValues, isComparableDateValue, type AdvancedFilterGroup } from '@/components/my-issues/my-issues-filter-types'
import { compareDateFilter, localDay, DATE_FILTER_FIELDS, dateFilterMenu, parseDateFilterValue, releasedDateFilterCategory, withDateFilterCounts, type DateFilterOperator } from './issue-date-filter'
import { advancedFilterTree, conditionAsFilter, isAdvancedGroup } from './advanced-filter'
import { labelsForResource, labelTeamScopeIds, setGroupedLabelSelected, toggleGroupedLabelIds, REMOVE_ALL_LABELS } from '@/lib/labels'
import { teamStateChanges, teamWorkflowStates, workflowStatusOptions } from '@/lib/team-workflow'
import { resolvedTeamSettings, teamHierarchy } from '@/lib/team-hierarchy'
import { estimateOnTeamScale } from '@/lib/estimates'
import { estimateBulkOptions } from '@/components/issue/estimate-menu'
import { statusGroupIndex, type StatusGroupIndex } from '@/lib/status-groups'
import { milestoneIssueProgress } from '@/components/issue/milestone-progress'
import { buildIssueGroups, groupMoveUpdate, nestIssueRows } from './issue-grouping'
import { confirmAction } from '@/components/ui/action-dialog-service'
import { issueDeleteDescription } from '@/lib/issue-delete-confirmation'
import { AGENT_SESSION_STATE_FILTERS, agentSessionStatesFor, agentsAvailable, assigneeCandidates, assigneeUpdate, isAssignableAgent } from '@/lib/agent-members'
import { CUSTOMER_NUMBER_PREFIXES, isCustomerNumberComparison, matchesCustomerNumberValues, matchesCustomerValues } from './customer-filter'
import { countTriageSuggestions, emptyTriageCounts, matchesTriageIntelligence, triageIntelligenceFilterOptions } from './triage-intelligence-filter'

export const ISSUE_FILTER_LABELS: Partial<Record<MyIssuesFilterKey, string>> = {
  team: 'Team',
  ai:'AI filter',advanced:'Advanced filter',status:'Status',assignee:'Assignee',agent:'Agent',agentSession:'Agent Session',creator:'Creator',owner:'Owner',priority:'Priority',labels:'Labels',relations:'Relations',triageIntelligence:'Triage Intelligence',suggestedLabel:'Suggested label',dates:'Dates',projectMilestone:'Project milestone',project:'Project',projectProperties:'Project properties',initiative:'Initiative',cycle:'Cycle',addedToCycle:'Added to cycle',releases:'Releases',customers:'Customers',subscribers:'Subscribers',externalSource:'External source',autoClosed:'Auto-closed',content:'Content',links:'Links',template:'Template',
}

const PRIORITIES: MyIssuesContextOption[] = ['No priority', 'Urgent', 'High', 'Medium', 'Low'].map((label, id) => ({
  id: String(id), label, kind: 'priority', priority: id as 0 | 1 | 2 | 3 | 4,
}))

const DATA_INDEX_CACHE = new WeakMap<BootstrapData, ReturnType<typeof buildExplorerDataIndex>>()

// An issue reply supersedes only the entries present when the request started.
const beforeRequest = new WeakMap<object, object | undefined>()
export function noteIssueReply(issue: Issue, data: BootstrapData) {
  const { states, users, labels, projectsById, teams } = explorerDataIndex(data)
  beforeRequest.set(issue.team, teams.get(issue.team.id))
  beforeRequest.set(issue.state, states.get(issue.state.id))
  if (issue.project) beforeRequest.set(issue.project, projectsById.get(issue.project.id))
  for (const person of [issue.creator, issue.assignee, issue.delegate]) if (person) beforeRequest.set(person, users.get(person.id))
  for (const label of issue.labels ?? []) beforeRequest.set(label, labels.get(label.id))
}

// The same reply can supersede a different directory entry after a rename.
export function sameIssueReply(a: Issue, b: Issue) {
  const sameOrigin = (left?: object, right?: object) => left === right || Boolean(left && right && beforeRequest.get(left) === beforeRequest.get(right))
  return a.id === b.id && a.version === b.version && sameJsonValue(a, b)
    && sameOrigin(a.team, b.team) && sameOrigin(a.state, b.state) && sameOrigin(a.project, b.project)
    && sameOrigin(a.creator, b.creator) && sameOrigin(a.assignee, b.assignee) && sameOrigin(a.delegate, b.delegate)
    && !a.labels?.some((label, index) => !sameOrigin(label, b.labels[index]))
}

const displays = new WeakMap<Issue, Issue>()
function displayEntry<T extends { id: string; name: string; deleted?: boolean; color?: string; type?: string; groupId?: string; displayName?: string; avatarUrl?: string }>(item: T, directory: Map<string, T>) {
  const next = directory.get(item.id)
  return !next?.name || next.deleted || next === item || beforeRequest.get(item) === next || (next.name === item.name && next.color === item.color && next.type === item.type && next.groupId === item.groupId && next.displayName === item.displayName && next.avatarUrl === item.avatarUrl) ? item : next
}

// Overrides can outlive the directory that supplied the optimistic edit or reply.
export function displayRowOverrides(rows: Map<string, MyIssuesRowData>, labels: BootstrapData['labels'], states: BootstrapData['states']) {
  if (!rows.size) return rows
  const directory = new Map(labels?.map(label => [label.id, label]))
  const workflow = new Map(states.map(state => [state.id, state]))
  const result = new Map(rows)
  for (const [id, row] of rows) {
    const state = displayEntry(row.state, workflow)
    const renamed = row.labels?.some(label => displayEntry(label, directory) !== label)
    if (state !== row.state || renamed) {
      result.set(id, { ...row, state, labels: renamed ? row.labels?.map(label => displayEntry(label, directory)) : row.labels })
    }
  }
  return result
}

export function currentIssueDisplay(issue: Issue, data: BootstrapData): Issue {
  const { labels, users, states, teams } = explorerDataIndex(data)
  const team = displayEntry(issue.team, teams)
  const state = displayEntry(issue.state, states), creator = displayEntry(issue.creator, users)
  const assignee = issue.assignee && displayEntry(issue.assignee, users), delegate = issue.delegate && displayEntry(issue.delegate, users)
  const cached = displays.get(issue) ?? issue
  const sameLabels = (other: Issue) => !issue.labels?.some((item, i) => displayEntry(item, labels) !== other.labels[i])
  const matches = (other: Issue) => team === other.team && state === other.state && creator === other.creator && assignee === other.assignee && delegate === other.delegate && sameLabels(other)
  if (matches(cached)) return cached
  const current = cached !== issue && matches(issue) ? issue : { ...issue, team, state, creator, assignee, delegate, labels: sameLabels(issue) ? issue.labels : issue.labels.map(item => displayEntry(item, labels)) }
  displays.set(issue, current)
  return current
}
export function issueToExplorerRow(issue: Issue, workspaceSlug: string, issues: Issue[] = [], data?: BootstrapData): MyIssuesRowData {
  if (data) issue = currentIssueDisplay(issue, data)
  const issuesById = issueIndex(issues)
  const index = data ? explorerDataIndex(data) : undefined
  const fullProject = index?.projectsById.get(issue.project?.id ?? '')
  const issueReleases=index?.releasesByIssueId.get(issue.id)??[]
  const issuePullRequests=index?.reviewsByIssueId.get(issue.id)??[]
  const issueSla=index?.slaByIssueId.get(issue.id)
  const slaRule=issueSla ? index?.slaRulesById.get(issueSla.ruleId) : undefined
  const myActivityAt=issue.myActivityAt ?? (data?.viewer?.id ? data.activities?.[issue.id]?.filter(event=>event.actor.id===data.viewer.id).sort((a,b)=>Date.parse(b.createdAt)-Date.parse(a.createdAt))[0]?.createdAt : undefined)
  const statusIntervals = issueStatusIntervals(issue, data)
  return {
    id: issue.id,
    version: issue.version,
    teamId: issue.team.id,
    teamName: issue.team.name,
    identifier: issue.identifier,
    title: issue.title,
    description: issue.description,
    href: issuePath(workspaceSlug, issue),
    priority: clampPriority(issue.priority),
    state: issue.state,
    labels: issue.labels??[],
    project: fullProject?.name && issue.project && beforeRequest.get(issue.project) !== fullProject ? { id: fullProject.id, name: fullProject.name, icon: fullProject.icon, color: fullProject.color } : issue.project,
    assignee: issue.assignee ? { id: issue.assignee.id, name: issue.assignee.displayName, avatarUrl: issue.assignee.avatarUrl } : undefined,
    delegate: issue.delegate ? { id: issue.delegate.id, name: issue.delegate.displayName, avatarUrl: issue.delegate.avatarUrl } : undefined,
    creatorId: issue.creator.id,
    creatorName: issue.creator.displayName,
    creatorAvatarUrl: issue.creator.avatarUrl,
    isAssignedToViewer:issue.assignee?.id===data?.viewer.id,
    cycleId: issue.cycleId,
    cycleName: issue.cycleId ? cycleChipName(index?.cyclesById.get(issue.cycleId)) : undefined,
    addedToCycle:issue.addedToCycle,
    agentSessionId:issue.agentSessionId,
    agentSessionState:issue.agentSessionState,
    suggestedLabelIds:issue.suggestedLabelIds??[],
    suggestedAssigneeIds:issue.suggestedAssigneeIds??[],
    suggestedProjectIds:issue.suggestedProjectIds??[],
    suggestedTeamIds:issue.suggestedTeamIds??[],
    suggestedDuplicateIds:issue.suggestedDuplicateIds??[],
    suggestedRelatedIds:issue.suggestedRelatedIds??[],
    externalSource:issue.externalSource,
    autoClosed:issue.autoClosed,
    autoClosedAt:issue.autoClosedAt,
    triagedAt:issue.triagedAt,
    triage: Boolean(data?.teamSettings?.[issue.team.id]?.triageEnabled && issue.state.type === 'backlog' && !issue.triagedAt),
    templateId:issue.templateId,
    initiativeIds:fullProject?.initiatives??[],
    projectStatusId:fullProject?.status?.id,
    projectStatusType:fullProject?.status?.type,
    projectPriority:fullProject?.priority,
    projectLabelIds:fullProject?.labelIds??[],
    projectLeadId:fullProject?.lead?.id,
    projectMilestoneId: issue.projectMilestoneId,
    projectMilestoneNames:fullProject?.milestones?.map(milestone=>milestone.name)??[],
    milestoneName: fullProject?.milestones?.find(milestone => milestone.id === issue.projectMilestoneId)?.name,
    milestoneProgress: !data?.issueCollectionPaged && issue.projectMilestoneId && fullProject ? milestoneIssueProgress(data?.issues ?? issues, fullProject.id, issue.projectMilestoneId) : undefined,
    rawMilestoneDate: fullProject?.milestones?.find(milestone => milestone.id === issue.projectMilestoneId)?.targetDate,
    ...issueCustomerFields(issue.id, index),
    customerRevenueSettings: data?.workspaceSettings?.featureSettings,
    releaseIds:issueReleases.map(release=>release.id),releasePipelineIds:issueReleases.map(release=>release.pipelineId).filter((id):id is string=>Boolean(id)),releaseStages:issueReleases.map(release=>release.stage).filter((stage):stage is string=>Boolean(stage)),releaseStatuses:issueReleases.map(release=>release.status),hasReleasedRelease:issueReleases.some(release=>Boolean(release.releasedAt)),releasedDates:issueReleases.flatMap(release=>release.releasedAt?[release.releasedAt]:[]),
    releaseCount: issueReleases.length,
    releases: issueReleases.map(release => ({ id: release.id, name: release.name, status: release.status, pipelineName: index?.pipelinesById.get(release.pipelineId ?? '')?.name })),
    sla: issueSla ? { ...issueSla, ruleName: slaRule?.name } : undefined,
    subscriberIds: issue.subscriberIds??[],
    relationTypes: issue.relations?.map(relation => relation.type)??[],
    hasLinks: (issue.attachments?.length??0) > 0,
    linkCount: issue.attachments?.length ?? 0,
    pullRequestCount: issuePullRequests.length,
    pullRequestLifecycle: resolveExplorerPullRequestLifecycle(issuePullRequests),
    blockedByCount: (issue.relations ?? []).filter(relation => relation.type === 'blocked_by').length,
    blockingCount: (issue.relations ?? []).filter(relation => relation.type === 'blocks').length,
    blockedByIds: (issue.relations ?? []).filter(relation => relation.type === 'blocked_by').map(relation => relation.relatedIssueId),
    blockingIds: (issue.relations ?? []).filter(relation => relation.type === 'blocks').map(relation => relation.relatedIssueId),
    hasContent: Boolean(issue.title?.trim() || issue.description?.trim()),
    estimate: issue.estimate,
    dueDate: issue.dueDate,
    recurrence: issue.recurrence || undefined,
    createdAt: issue.createdAt,
    updatedAt: issue.updatedAt,
    completedAt: issue.completedAt,
    startedAt: issue.startedAt,
    statusChangedAt: issue.statusChangedAt,
    statusIntervals,
    timeInStatusMinutes: timeInStatusMinutes(statusIntervals),
    myActivityAt,
    canceledAt: issue.canceledAt,
    archivedAt: issue.archivedAt,
    parentId: issue.parentId,
    ...issueHierarchyFields(issue, issues, issuesById, data),
    sortOrder: issue.sortOrder,
  }
}


function resolveExplorerPullRequestLifecycle(
  reviews: Array<{ status: string; draft?: boolean }>,
): MyIssuesRowData['pullRequestLifecycle'] {
  if (!reviews.length) return undefined
  const statuses = reviews.map(review =>
    review.draft && review.status === 'open' ? 'draft' : review.status,
  ) as NonNullable<MyIssuesRowData['pullRequestLifecycle']>[]
  for (const status of ['merged', 'closed', 'approved', 'inReview', 'open', 'draft'] as const) {
    if (statuses.includes(status)) return status
  }
  return statuses[0]
}

/** Everything `issueToExplorerRow` reads from the bootstrap other than the issue collection itself. */
export function explorerRowDependencies(data: BootstrapData, perRow = false): unknown[] {
  return [data.workspace?.urlKey, data.viewer?.id, perRow ? undefined : data.projects, perRow ? undefined : data.cycles, data.releases, data.releasePipelines, data.reviews, data.issueSlas, data.slaRules, data.customers, data.customerRequests, data.workspaceSettings?.featureSettings, data.teamSettings, data.activities, data.issueCollectionPaged, perRow && !data.issueCollectionPaged ? data.issues : undefined]
}

/** An issue whose row can show, or be shown on, another issue's row (hierarchy, milestone progress). */
function issueRowIsRelated(issue: Issue | undefined, parentIds: ReadonlySet<string>) {
  return Boolean(issue && (issue.parentId || issue.subIssueIds?.length || issue.projectMilestoneId || parentIds.has(issue.id)))
}

/**
 * Incremental `issueToExplorerRow` for the whole collection. A realtime update replaces one issue
 * object in `data.issues`; rebuilding all rows (~40ms per update at 4,000 issues) for it was the
 * main cost of every realtime event. Rows of untouched issues are reused as long as the metadata
 * they read is unchanged and no changed issue is hierarchy/milestone related to them.
 */
export function createExplorerRowCache(project: (issue: Issue, hierarchy: Issue[], data: BootstrapData) => MyIssuesRowData =
  (issue, hierarchy, data) => issueToExplorerRow(issue, data.workspace.urlKey, hierarchy, data)) {
  type Entry = { source: Issue; display: Issue; row: MyIssuesRowData }
  let previous: { states: BootstrapData['states']; teams: BootstrapData['teams']; users: BootstrapData['users']; labels: BootstrapData['labels']; dependencies: unknown[]; byId: Map<string, Issue>; rows: Map<string, Entry> } | undefined
  return (visible: Issue[], data: BootstrapData, trackStatusTime = true): MyIssuesRowData[] => {
    const dependencies = explorerRowDependencies(data)
    const byId = issueIndex(data.issues)
    const changedProjects = new Set<string>(), changedCycles = new Set<string>()
    let reusable = Boolean(previous) && dependencies.every((value, index) => {
      const old = previous!.dependencies[index]
      if (value === old) return true
      // Localize identifiable directory edits. A replacement snapshot still invalidates the collection.
      const changed = value === data.projects ? changedProjects : value === data.cycles ? changedCycles : undefined
      if (!changed || !Array.isArray(old) || !Array.isArray(value) || old.length !== value.length) return false
      const byId = new Map(old.map(item => [item.id, item]))
      for (const item of value) if (item !== byId.get(item.id)) changed.add(item.id)
      return changed.size > 0 && value.every(item => byId.has(item.id))
    })
    const parentIds = new Set<string>()
    for (const collection of data.issueCollectionPaged ? [data.issues, visible] : [data.issues]) for (const issue of collection) {
      if (issue.parentId) parentIds.add(issue.parentId)
      for (const id of issue.subIssueIds ?? []) parentIds.add(id)
    }
    if (reusable) {
      const changed = (old?: Issue, next?: Issue) => old !== next && (issueRowIsRelated(old, parentIds) || issueRowIsRelated(next, parentIds))
      for (const [id, old] of previous!.byId) if (changed(old, byId.get(id))) { reusable = false; break }
      if (reusable) for (const [id, next] of byId) if (changed(previous!.byId.get(id), next)) { reusable = false; break }
      if (reusable && data.issueCollectionPaged) for (const issue of visible) if (changed(previous!.rows.get(issue.id)?.source, issue)) { reusable = false; break }
      if (reusable && data.issueCollectionPaged) for (const [id, old] of previous!.rows) if (issueRowIsRelated(old.source, parentIds) && !issueIndex(visible).has(id)) { reusable = false; break }
    }
    // A relative may only be loaded in a page. Prefer a newer detail when both contain it.
    const hierarchy = data.issueCollectionPaged && parentIds.size
      ? [...data.issues, ...visible.filter(issue => (byId.get(issue.id)?.version ?? -1) < issue.version || !byId.has(issue.id))] : data.issues
    const rows = new Map<string, Entry>()
    const result = visible.map(issue => {
      const cached = reusable && !changedProjects.has(issue.project?.id ?? '') && !changedCycles.has(issue.cycleId ?? '') ? previous!.rows.get(issue.id) : undefined
      const sameStates = previous?.states === data.states
      const display = cached?.source === issue && sameStates && previous!.teams === data.teams && previous!.labels === data.labels && previous!.users === data.users ? cached.display : currentIssueDisplay(issue, data)
      const row = cached && cached.display === display && (!trackStatusTime || currentStatusTime(cached.row)) && (sameStates || currentWorkflow(cached.row, issue, hierarchy, data)) ? cached.row : project(issue, hierarchy, data)
      rows.set(issue.id, { source: issue, display, row })
      return row
    })
    // Rows are cached for the visible subset only; a filter change just rebuilds the rows it newly shows.
    previous = { states: data.states, teams: data.teams, users: data.users, labels: data.labels, dependencies, byId, rows }
    return result
  }
}

export function explorerDataIndex(data: BootstrapData) {
  return DATA_INDEX_CACHE.get(data) ?? DATA_INDEX_CACHE.set(data, buildExplorerDataIndex(data)).get(data)!
}

function buildExplorerDataIndex(data: BootstrapData) {
  const releasesByIssueId = new Map<string, BootstrapData['releases']>()
  for (const release of data.releases ?? []) for (const issueId of release.issueIds ?? []) pushToArrayMap(releasesByIssueId, issueId, release)
  const reviewsByIssueId = new Map<string, BootstrapData['reviews']>()
  for (const review of data.reviews ?? []) for (const issueId of review.issueIds ?? []) pushToArrayMap(reviewsByIssueId, issueId, review)
  return {
    teams: new Map(data.teams?.filter(item => !item.archivedAt).map(item => [item.id, item])),
    labels: new Map(data.labels?.map(item => [item.id, item])), users: new Map(data.users?.map(item => [item.id, item])), states: new Map(data.states?.map(item => [item.id, item])),
    projectsById: new Map(data.projects.map(project => [project.id, project])),
    cyclesById: new Map(data.cycles.map(cycle => [cycle.id, cycle])),
    releasesByIssueId,
    pipelinesById: new Map((data.releasePipelines ?? []).map(pipeline => [pipeline.id, pipeline])),
    reviewsByIssueId,
    slaByIssueId: new Map((data.issueSlas ?? []).filter(sla => sla.status !== 'removed').map(sla => [sla.issueId, sla])),
    slaRulesById: new Map((data.slaRules ?? []).map(rule => [rule.id, rule])),
    ...indexIssueCustomers(data),
  }
}

function indexIssueCustomers(data: BootstrapData) {
  const customersById = new Map((data.customers ?? []).map(customer => [customer.id, customer]))
  const customersByIssueId = new Map<string, NonNullable<BootstrapData['customers']>>()
  const unknownCustomerIssueIds = new Set<string>()
  const importantCustomersByIssueId = new Map<string, Set<string>>()
  for (const request of data.customerRequests ?? []) {
    if (!request.issueId || request.archivedAt) continue
    const customer = customersById.get(request.customerId)
    if (!customer) { unknownCustomerIssueIds.add(request.issueId); continue }
    const current = customersByIssueId.get(request.issueId) ?? []
    if (!current.some(item => item.id === customer.id)) current.push(customer)
    customersByIssueId.set(request.issueId, current)
    if (request.priority) {
      const important = importantCustomersByIssueId.get(request.issueId) ?? new Set<string>()
      important.add(customer.id)
      importantCustomersByIssueId.set(request.issueId, important)
    }
  }
  return { customersByIssueId, unknownCustomerIssueIds, importantCustomersByIssueId }
}

function issueCustomerFields(issueId: string, index?: ReturnType<typeof buildExplorerDataIndex>) {
  const customers = index?.customersByIssueId.get(issueId) ?? []
  const hasUnknownCustomer = index?.unknownCustomerIssueIds.has(issueId) ?? false
  return {
    customers: customers.map(customer => ({ id: customer.id, name: customer.name, logoUrl: customer.logoUrl, annualRevenue: customer.annualRevenue })),
    importantCustomerIds: [...(index?.importantCustomersByIssueId.get(issueId) ?? [])],
    customerCount: customers.length + (hasUnknownCustomer ? 1 : 0),
    customerIds: customers.map(customer => customer.id),
    customerNames: customers.map(customer => customer.name),
    hasUnknownCustomer,
    customerOwnerIds: customers.map(customer => customer.ownerId ?? ''),
    customerStatuses: customers.map(customer => customer.status).filter(Boolean),
    customerTiers: customers.map(customer => customer.tier ?? '').filter(Boolean),
    customerRevenues: customers.map(customer => customer.annualRevenue ?? 0),
    customerSizes: customers.map(customer => customer.size ?? 0),
  }
}

function pushToArrayMap<T>(values: Map<string, T[]>, key: string, value: T) {
  const current = values.get(key) ?? []
  current.push(value)
  values.set(key, current)
}

export function currentWorkflow(row: MyIssuesRowData, issue: Issue, hierarchy: Issue[], data: BootstrapData) {
  if (data.activities?.[issue.id]?.length && JSON.stringify(issueStatusIntervals(issue, data)) !== JSON.stringify(row.statusIntervals)) return false
  return !row.subIssues?.some(child => {
    const source = issueIndex(hierarchy).get(child.id)
    return !source || currentIssueDisplay(source, data).state !== child.state
  })
}

export function currentStatusTime(row: MyIssuesRowData) {
  return row.timeInStatusMinutes === timeInStatusMinutes(row.statusIntervals ?? [])
}

export function formatTimeInStatus(minutes: number) {
  if (minutes < 60) return `${Math.max(0, minutes)}m`
  const hours = minutes / 60
  if (hours < 24) return `${Math.round(hours * 10) / 10}h`
  const days = hours / 24
  return `${Math.round(days * 10) / 10}d`
}
export function timeInStatusMinutes(intervals: NonNullable<MyIssuesRowData['statusIntervals']>, now = Date.now()) {
  const current = intervals.at(-1)
  if (!current?.enteredAt || current.exitedAt) return undefined
  const elapsed = Math.floor((now - Date.parse(current.enteredAt)) / 60000)
  return Number.isFinite(elapsed) && elapsed >= 0 ? elapsed : undefined
}

function issueStatusIntervals(issue: Issue, data?: BootstrapData): NonNullable<MyIssuesRowData['statusIntervals']> {
  const events = (data?.activities?.[issue.id]??[]).filter(event=>event.metadata?.stateId||event.metadata?.state).sort((a,b)=>Date.parse(a.createdAt)-Date.parse(b.createdAt))
  const stateId = (id?:string,name?:string) => id || data?.states.find(state=>state.name===name)?.id || ''
  const stateType = (id:string) => data?.states.find(state=>state.id===id)?.type
  if (!events.length) return [{stateId:issue.state.id,stateType:issue.state.type,enteredAt:issue.statusChangedAt??issue.startedAt??issue.createdAt}]
  const intervals:NonNullable<MyIssuesRowData['statusIntervals']>=[]
  const first=events[0],previous=stateId(first.metadata.stateBeforeId,first.metadata.stateBefore)
  if(previous)intervals.push({stateId:previous,stateType:stateType(previous),enteredAt:issue.createdAt,exitedAt:first.createdAt})
  for(let index=0;index<events.length;index++){
    const event=events[index],id=stateId(event.metadata.stateId,event.metadata.state)
    if(id)intervals.push({stateId:id,stateType:stateType(id),enteredAt:event.createdAt,exitedAt:events[index+1]?.createdAt})
  }
  const last=intervals.at(-1)
  if(!last||last.stateId!==issue.state.id)intervals.push({stateId:issue.state.id,stateType:issue.state.type,enteredAt:issue.statusChangedAt??events.at(-1)?.createdAt??issue.createdAt})
  return intervals
}

export function issueHierarchyFields(issue: Issue, issues: Issue[], byId = issueIndex(issues), data?: BootstrapData): Pick<MyIssuesRowData,'parent'|'ancestors'|'subIssueProgress'|'subIssues'> {
  const ancestors: NonNullable<MyIssuesRowData['ancestors']> = []
  const seen = new Set<string>([issue.id])
  let parentId = issue.parentId
  while (parentId && !seen.has(parentId)) {
    const parent = byId.get(parentId)
    if (!parent) break
    seen.add(parentId)
    ancestors.push({id:parent.id,identifier:parent.identifier,title:parent.title})
    parentId = parent.parentId
  }
  const children = (issue.subIssueIds ?? []).map(id => byId.get(id)).filter((item): item is Issue => !!item && !item.archivedAt)
    .map(child => data ? currentIssueDisplay(child, data) : child)
  return {
    parent: ancestors[0],
    ancestors,
    subIssueProgress: children.length ? {completed:children.filter(child=>child.state.type==='completed'||child.state.type==='canceled').length,total:children.length} : undefined,
    subIssues:children.map(child=>({id:child.id,identifier:child.identifier,title:child.title,priority:clampPriority(child.priority),state:child.state,labels:child.labels,project:child.project,assignee:child.assignee?{id:child.assignee.id,name:child.assignee.displayName,avatarUrl:child.assignee.avatarUrl}:undefined,createdAt:child.createdAt,updatedAt:child.updatedAt,parentId:child.parentId})),
  }
}

export function explorerOptionStates(data: BootstrapData, issues: Issue[]) {
  const issueTeamIds = [...new Set(issues.map(issue => issue.team.id))]
  // One team's issues offer its effective workflow; issues of several teams can be in any of their statuses.
  const teamStates = issueTeamIds.length === 1 ? teamWorkflowStates(data, issueTeamIds[0]) : []
  return teamStates.length ? teamStates : data.states
}

// Each directory or issue snapshot shares one result per requested field.
export function once<T>(build: () => T) {
  let value: T
  return () => value ??= build()
}
function menuChoices<T>(build: { [K in keyof T]: () => T[K] }) {
  const options = {} as T
  for (const key in build) Object.defineProperty(options, key, { enumerable: true, get: once(build[key]) })
  return options
}

export function explorerStatusOptions(scopedStates: BootstrapData['states']) {
  return [...scopedStates].sort((a, b) => (a.position??0) - (b.position??0)).map(state => ({ id: state.id, teamId: state.teamId, label: state.name, color: state.color, kind: 'status' as const, stateType: state.type }))
}

export function explorerPickerOptions({ users, viewerRole, workspaceSettings, projects, cycles, labels, labelGroups }: BootstrapData, status: ReturnType<typeof explorerStatusOptions>) {
  const options = menuChoices({
    status: () => status, priority: () => PRIORITIES,
    assignee: () => assigneeContextOptions(users.filter(user => user.active), { allowAgents: agentsAvailable({ viewerRole, workspaceSettings }) }),
    dueDate: () => explorerDueDateOptions().map(option => ({ ...option, kind: 'dueDate' as const })),
    labels: () => {
      const issueLabels = labelsForResource(labels, 'issue', labelGroups)
      const labelGroupNames = new Map(labelGroups.filter(group => group.resourceType === 'issue').map(group => [group.id, group.name]))
      const labelGroupColors = new Map(labelGroups.filter(group => group.resourceType === 'issue').map(group => [group.id, group.color]))
      return issueLabels.map(label => ({ id: label.id, label: label.name, color: label.color, description: label.description, issueCount: label.issueCount, scope: label.scope, resourceType: label.resourceType, groupId: label.groupId, groupLabel: label.groupId ? labelGroupNames.get(label.groupId) : undefined, groupColor: label.groupId ? labelGroupColors.get(label.groupId) : undefined, kind: 'labels' as const }))
    },
    project: () => [{ id: '', label: 'No project', kind: 'project' as const }, ...projects.map(project => ({ id: project.id, label: project.name, color: project.color, kind: 'project' as const }))],
    cycle: () => [{ id: '', label: 'No cycle', kind: 'cycle' as const }, ...cycles.map(cycle => ({ id: cycle.id, teamId: cycle.teamId, label: cycle.name, kind: 'cycle' as const }))],
  })
  // Keep availability separate from the enumerable lists of choices.
  return Object.defineProperty(options, 'hasCycles', { get: () => cycles.some(cycle => cycle.id) })
}

function countExplorerIssues(data: BootstrapData, issues: Issue[]) {
  const projectsById = new Map(data.projects.map(project => [project.id, project]))
  const statusCounts = new Map<string, number>(), priorityCounts = new Map<string, number>(), estimateCounts = new Map<string, number>(), teamCounts = new Map<string, number>(), assigneeCounts = new Map<string, number>(), creatorCounts = new Map<string, number>(), agentCounts = new Map<string, number>(), labelCounts = new Map<string, number>(), projectCounts = new Map<string, number>(), initiativeCounts = new Map<string, number>(), cycleCounts = new Map<string, number>(), addedToCycleCounts = new Map<string, number>(), subscriberCounts = new Map<string, number>(), externalSourceCounts = new Map<string, number>(), templateCounts = new Map<string, number>(), suggestedLabelCounts = new Map<string, number>()
  const agentSessionStateCounts = new Map<string, number>(), triageCounts = emptyTriageCounts()
  let noEstimate = 0, noAssignee = 0, noAgent = 0, anyAgent = 0, noProject = 0, noInitiative = 0, noCycle = 0, noSubscribers = 0, noExternalSource = 0, autoClosed = 0, notAutoClosed = 0, noTemplate = 0, noSuggestedLabel = 0, withLinks = 0
  for (const issue of issues) {
    incrementCount(statusCounts, issue.state.id)
    incrementCount(priorityCounts, String(issue.priority))
    if (issue.estimate === undefined || issue.estimate === null || issue.estimate < 0) noEstimate += 1
    else incrementCount(estimateCounts, String(issue.estimate))
    incrementCount(teamCounts, issue.team.id)
    if (issue.assignee) incrementCount(assigneeCounts, issue.assignee.id); else noAssignee += 1
    incrementCount(creatorCounts, issue.creator.id)
    if (issue.delegate) { incrementCount(agentCounts, issue.delegate.id); anyAgent += 1 } else noAgent += 1
    if (issue.agentSessionId && issue.agentSessionState) incrementCount(agentSessionStateCounts, issue.agentSessionState)
    countTriageSuggestions(triageCounts, issue)
    for (const label of issue.labels ?? []) incrementCount(labelCounts, label.id)
    const project = projectsById.get(issue.project?.id ?? '')
    if (issue.project) incrementCount(projectCounts, issue.project.id); else noProject += 1
    if (project?.initiatives?.length) for (const initiativeId of project.initiatives) incrementCount(initiativeCounts, initiativeId); else noInitiative += 1
    if (issue.cycleId) incrementCount(cycleCounts, issue.cycleId); else noCycle += 1
    if (issue.addedToCycle) incrementCount(addedToCycleCounts, issue.addedToCycle)
    if (issue.subscriberIds?.length) for (const subscriberId of issue.subscriberIds) incrementCount(subscriberCounts, subscriberId); else noSubscribers += 1
    if (issue.externalSource) incrementCount(externalSourceCounts, issue.externalSource); else noExternalSource += 1
    if (issue.autoClosed) autoClosed += 1; else notAutoClosed += 1
    if (issue.templateId) incrementCount(templateCounts, issue.templateId); else noTemplate += 1
    if (issue.suggestedLabelIds?.length) for (const labelId of issue.suggestedLabelIds) incrementCount(suggestedLabelCounts, labelId); else noSuggestedLabel += 1
    if (issue.attachments?.length) withLinks += 1
  }
  return { statusCounts, priorityCounts, estimateCounts, teamCounts, assigneeCounts, creatorCounts, agentCounts, labelCounts, projectCounts, initiativeCounts, cycleCounts, addedToCycleCounts, subscriberCounts, externalSourceCounts, templateCounts, suggestedLabelCounts, agentSessionStateCounts, triageCounts, noEstimate, noAssignee, noAgent, anyAgent, noProject, noInitiative, noCycle, noSubscribers, noExternalSource, autoClosed, notAutoClosed, noTemplate, noSuggestedLabel, withLinks }
}

export function explorerPropertyOptions(data: BootstrapData, issues = data.issues, picker = explorerPickerOptions(data, explorerStatusOptions(explorerOptionStates(data, issues)))) {
  const counts = once(() => countExplorerIssues(data, issues))
  const issueLabels = once(() => labelsForResource(data.labels, 'issue', data.labelGroups))
  const labels = once(() => picker.labels.map(option => ({ ...option, count: counts().labelCounts.get(option.id) ?? 0 })))
  return menuChoices({
    status: () => picker.status.map(option => ({ ...option, count: counts().statusCounts.get(option.id) ?? 0 })),
    statusFilter: () => statusFilterOptions(data, explorerOptionStates(data, issues), counts().statusCounts),
    priority: () => picker.priority.map(option => ({ ...option, count: counts().priorityCounts.get(option.id) ?? 0 })),
    team: () => teamHierarchy(data.teams, data.teamSettings, data.teamParents).rows(data.teams).map(({ team, depth }) => ({ id: team.id, label: team.name, teamIcon: team.icon, color: team.color, kind: 'team' as const, count: counts().teamCounts.get(team.id) ?? 0, indent: depth || undefined })),
    estimate: () => [{ id: '', label: 'No estimate', count: counts().noEstimate }, ...[...counts().estimateCounts.keys()].sort((a, b) => Number(a) - Number(b)).map(id => ({ id, label: id, count: counts().estimateCounts.get(id) ?? 0 }))],
    // The Assignee filter lists people only; delegated agents are filtered under "Agent".
    assigneeFilter: () => [{ id: '', label: 'No assignee', count: counts().noAssignee, kind: 'assignee' as const }, ...data.users.filter(user => user.active && !user.app).map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl, count: counts().assigneeCounts.get(user.id) ?? 0, kind: 'assignee' as const }))],
    assignee: () => picker.assignee,
    creator: () => data.users.filter(user => user.active).map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl, count: counts().creatorCounts.get(user.id) ?? 0, kind: 'creator' as const })),
    // Every agent that can take work, plus agents still delegated on loaded issues.
    agent: () => [{ id: '', label: 'No agent', count: counts().noAgent }, { id: '*', label: 'Any agent', count: counts().anyAgent }, ...data.users.filter(user => user.app && (isAssignableAgent(user) || counts().agentCounts.has(user.id))).map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl, count: counts().agentCounts.get(user.id) ?? 0, kind: 'assignee', agent: true }))],
    // The reference app offers exactly the four session states (no "No/Any agent session" rows).
    agentSession: () => AGENT_SESSION_STATE_FILTERS.map(option=>({id:option.id,label:option.label,count:option.states.reduce((sum,state)=>sum+(counts().agentSessionStateCounts.get(state)??0),0)})),
    triageIntelligence: () => triageIntelligenceFilterOptions(data, issueLabels(), counts().triageCounts),
    dueDate: () => picker.dueDate,
    dates: () => withDateFilterCounts(dateFilterMenu({ releasedDate: (data.releasePipelines?.length ?? 0) > 0 }), issues),
    labels,
    labelsFilter: () => [{ id: '', label: 'No labels', kind: 'labels' as const }, ...labels()],
    project: () => picker.project.map(option => ({ ...option, count: option.id ? counts().projectCounts.get(option.id) ?? 0 : counts().noProject })),
    projectMilestone: () => projectMilestoneFilterOptions(data, issues),
    projectProperties: () => projectPropertyFilterOptions(data,issues),
    initiative: () => [{id:'',label:'No initiative',count:counts().noInitiative},...data.initiatives.map(initiative=>({id:initiative.id,label:initiative.name,count:counts().initiativeCounts.get(initiative.id) ?? 0}))],
    cycle: () => picker.cycle.map(option => ({ ...option, count: option.id ? counts().cycleCounts.get(option.id) ?? 0 : counts().noCycle })),
    addedToCycle: () => [{id:'planned',label:'Planned',count:counts().addedToCycleCounts.get('planned') ?? 0},{id:'during',label:'During cycle',count:counts().addedToCycleCounts.get('during') ?? 0},{id:'after',label:'After cycle',count:counts().addedToCycleCounts.get('after') ?? 0}],
    releases: () => releaseFilterCategories(data,issues),
    customers: () => data.workspaceSettings?.featureFlags?.['customer-requests'] === false ? [] : customerFilterOptions(data),
    subscribers: () => [{ id: '', label: 'No subscribers', count: counts().noSubscribers, kind: 'subscribers' as const }, ...data.users.filter(user => user.active).map(user => ({ id: user.id, label: user.displayName, avatarUrl: user.avatarUrl, count: counts().subscriberCounts.get(user.id) ?? 0, kind: 'subscribers' as const }))],
    externalSource: () => [{id:'',label:'No external source',count:counts().noExternalSource},...[...counts().externalSourceCounts].map(([source,count])=>({id:source,label:source,count}))],
    autoClosed: () => [{id:'true',label:'Auto-closed',count:counts().autoClosed},{id:'false',label:'Not auto-closed',count:counts().notAutoClosed}],
    template: () => [{id:'',label:'No template',count:counts().noTemplate},...data.issueTemplates.map(template=>({id:template.id,label:template.name,count:counts().templateCounts.get(template.id) ?? 0}))],
    suggestedLabel: () => [{id:'',label:'No suggested label',count:counts().noSuggestedLabel},...issueLabels().map(label=>({id:label.id,label:label.name,color:label.color,count:counts().suggestedLabelCounts.get(label.id) ?? 0}))],
    relations: () => relationFilterOptions(issues),
    links: () => [{ id: 'has-links', label: 'Has links', count: counts().withLinks, kind: 'links' as const }, { id: 'no-links', label: 'No links', count: issues.length - counts().withLinks, kind: 'links' as const }],
    content: () => [{ id: 'content-prompt', label: 'Filter by content…' }],
  })
}

/**
 * The Status filter's options: one per status group (`statusGroupIndex`: the same name and type across team
 * workflows), so a team and its sub-teams offer one "Done". The option is the group's status in the list's own
 * workflow (else its representative); `aliases` lists every status of the group, which the filter matches and
 * which resolves a saved filter that stored another of them.
 */
function statusFilterOptions(data: BootstrapData, scopedStates: BootstrapData['states'], counts: Map<string, number>): MyIssuesFilterOption[] {
  const groups = statusGroupIndex(data)
  const scoped = new Set(scopedStates.map(state => state.id))
  const options = new Map<string, MyIssuesFilterOption>()
  for (const state of [...scopedStates].sort((a, b) => (a.position??0) - (b.position??0))) {
    const members = groups.memberIds(state.id)
    const id = members.find(member => scoped.has(member)) ?? state.id
    if (options.has(id)) continue
    const shown = id === state.id ? state : scopedStates.find(item => item.id === id) ?? state
    options.set(id, { id, label: shown.name, color: shown.color, count: members.reduce((sum, member) => sum + (counts.get(member) ?? 0), 0), kind: 'status', stateType: shown.type, ...(members.length > 1 ? { aliases: members } : {}) })
  }
  return [...options.values()]
}

function incrementCount(counts: Map<string, number>, key: string, amount = 1) {
  counts.set(key, (counts.get(key) ?? 0) + amount)
}

/**
 * Options for the assignee pickers (list/board cells, context menu, bulk bar): "No assignee", the people,
 * then the agents that accept delegation, all in one list. Choosing an agent delegates (`assigneeUpdate`).
 */
export function assigneeContextOptions(users: BootstrapData['users'], { teamId, allowAgents = true }: { teamId?: string; allowAgents?: boolean } = {}): MyIssuesContextOption[] {
  return [{ id: '', label: 'No assignee', kind: 'assignee' }, ...assigneeCandidates(users, teamId, { agents: allowAgents }).map(user => ({ id: user.id, label: user.displayName, handle: user.username || user.name, avatarUrl: user.avatarUrl, kind: 'assignee' as const, ...(user.app ? { agent: true } : {}) }))]
}

export type ExplorerPropertyOptions = ReturnType<typeof explorerPropertyOptions>

export function explorerFilterOptions(field: MyIssuesFilterKey, source: ExplorerPropertyOptions | (() => ExplorerPropertyOptions)): MyIssuesFilterOption[] | undefined {
  const options = typeof source === 'function' ? source() : source
  if (field === 'ai') return [{id:'assigned-to-me',label:'assigned to me'},{id:'completed-last-month',label:'completed in the last month'},{id:'due-next-two-weeks',label:'due in the next 2 weeks'}]
  if (field === 'labels') return options.labelsFilter
  if (field === 'assignee') return options.assigneeFilter
  if (field === 'status') return options.statusFilter
  if (field==='team'||field==='estimate'||field==='agent'||field==='agentSession'||field==='creator'||field==='priority'||field==='relations'||field==='triageIntelligence'||field==='suggestedLabel'||field==='dates'||field==='projectMilestone'||field==='project'||field==='projectProperties'||field==='initiative'||field==='cycle'||field==='addedToCycle'||field==='releases'||field==='customers'||field==='subscribers'||field==='externalSource'||field==='autoClosed'||field==='content'||field==='links'||field==='template') return options[field]
}

/** Bulk action choices; with the selection's teams, the status choices are the ones their workflows can use. */
export function explorerBulkOptions(action: MyIssuesBulkAction, options: ExplorerPropertyOptions, selection?: { data: BootstrapData; teamIds: (string | undefined)[] }): MyIssuesBulkActionOption[] | undefined {
  if (action === 'status') return selection ? workflowStatusOptions(selection.data, selection.teamIds, options.status) : options.status
  if (action === 'priority') return options.priority
  if (action === 'estimate') return selection ? explorerEstimateBulkOptions(selection.data, selection.teamIds) : undefined
  if (action === 'assign') return options.assignee
  if (action === 'project') return options.project
  if (action === 'labels') {
    // Team labels of other teams are not offered (the selection's teams and their parents' labels are).
    if (!selection) return options.labels
    const scopes = new Set(selection.teamIds.flatMap(teamId => teamId ? labelTeamScopeIds(teamId, selection.data.teams, selection.data.teamSettings) : []))
    return options.labels.filter(label => !label.scope || label.scope === 'Workspace' || scopes.has(label.scope))
  }
  if (action === 'dueDate') return explorerDueDateOptions()
  if (action === 'subscribers') return options.assignee.filter(option => option.id && !('agent' in option && option.agent))
}

/** "Set estimate…" rows for the selection's teams: their scale, or undefined when none of them uses estimates. */
export function explorerEstimateBulkOptions(data: BootstrapData, teamIds: (string | undefined)[]): MyIssuesBulkActionOption[] | undefined {
  const ids = [...new Set(teamIds.filter((id): id is string => Boolean(id)))]
  return estimateBulkOptions(ids.map(id => resolvedTeamSettings(data.teamSettings, id)))
}

/**
 * Estimate updates for a bulk "Set estimate…": each issue gets the value on its
 * own team's scale (the nearest one when the scale lacks it); issues of teams
 * that do not use estimates are left alone.
 */
export function teamEstimateChanges(data: BootstrapData, issues: { id: string; teamId?: string }[], value: number): { ids: string[]; estimate: number }[] {
  const changes = new Map<number, string[]>()
  for (const issue of issues) {
    const estimate = issue.teamId ? estimateOnTeamScale(value, resolvedTeamSettings(data.teamSettings, issue.teamId)) : undefined
    if (estimate === undefined) continue
    changes.set(estimate, [...(changes.get(estimate) ?? []), issue.id])
  }
  return [...changes].map(([estimate, ids]) => ({ ids, estimate }))
}

export async function readBulkIssues<T>(ids: string[], workspace: string, session: AbortSignal, pick: (issue: Issue) => T, cached?: (id: string) => Issue | undefined, onGone?: (id: string) => T) {
  const timer = new AbortController(), signal = AbortSignal.any([session, timer.signal])
  const deadline = abortableDelay(30_000, signal).then(() => { throw new Error('Issue read timed out') })
  const load = async () => {
    const results: T[] = []
    for (let i = 0; i < ids.length; i += 6) {
      signal.throwIfAborted()
      results.push(...await Promise.all(ids.slice(i, i + 6).map(async id => {
        try { return pick(cached?.(id) ?? await fetchIssueRecord(id, signal, workspace)) }
        catch (error) { if (onGone && error instanceof ApiError && error.status === 404) return onGone(id); throw error }
      })))
    }
    return results
  }
  return Promise.race([load(), deadline]).finally(() => timer.abort())
}

export const deleteLimitMessage = 'Selection too large. Delete up to 1,000 issues at a time, including sub-issues.'
const confirming = new WeakSet<AbortSignal>()
/** Issues whose deletion is still on its way; other issues may be deleted meanwhile. */
const deleting = new Set<string>()
type DeleteIssues = (ids: string[], versions: Record<string, number>) => Promise<void | null>
export async function deleteIssueSelection(rows: { id: string; version?: number; identifier?: string }[], remove: DeleteIssues, confirm?: () => Promise<boolean>) {
  const session = currentReadSession(), versions = new Map(rows.map(row => [row.id, row.version ?? 0]))
  if (!versions.size || confirming.has(session) || [...versions.keys()].some(id => deleting.has(id))) return null
  if (versions.size > 1000) { toast.error(deleteLimitMessage); return null }
  confirming.add(session)
  let accepted: boolean
  try {
    accepted = await (confirm ? confirm() : confirmAction(versions.size === 1 ? `Delete ${rows[0].identifier ?? 'issue'}?` : `Delete ${versions.size} issues?`, { description: issueDeleteDescription(), confirmLabel: 'Delete' }))
  } finally { confirming.delete(session) }
  if (!accepted || session.aborted) return null
  const ids = [...versions.keys()]
  ids.forEach(id => deleting.add(id))
  try { return await remove(ids, Object.fromEntries(versions)) } finally { ids.forEach(id => deleting.delete(id)) }
}
export async function executeExplorerBulkAction({ action, ids, value, deleteRows, selectLabel, subscribersLoaded, data, issuesById, onUpdateIssue, onUpdateIssues, onDeleteIssues }: {
  action: MyIssuesBulkAction
  selectLabel?: boolean
  subscribersLoaded?: boolean
  ids: string[]
  value?: string
  data: BootstrapData
  issuesById: Map<string, Issue>
  onUpdateIssue: (id: string, input: IssueUpdateInput, record?: Issue) => Promise<Issue>
  onUpdateIssues: (ids: string[], input: IssueUpdateInput) => Promise<Issue[]>
  deleteRows?: MyIssuesRowData[]
  onDeleteIssues?: DeleteIssues
}): Promise<Issue[] | void | null> {
  // A single issue can appear in several visible label groups.
  ids = [...new Set(ids)]
  if (action === 'archive') return onUpdateIssues(ids, { archived: true })
  if (action === 'delete') return onDeleteIssues ? deleteIssueSelection(deleteRows ?? ids.map(id => issuesById.get(id) ?? { id }), onDeleteIssues) : null
  if (action.startsWith('copy')) return copyIssues(action, ids, issuesById, data)
  if (action === 'labels' && value === REMOVE_ALL_LABELS) return onUpdateIssues(ids, { labelIds: [] })
  if (action === 'labels' && value != null) {
    const selected = selectLabel ?? !ids.every(id => issuesById.get(id)?.labels.some(label => label.id === value))
    return Promise.all(ids.map(id => { const issue = issuesById.get(id)!; return onUpdateIssue(id, { labelIds: setGroupedLabelSelected(issue.labels.map(label => label.id), value, data.labels, selected) }) }))
  }
  if (action === 'subscribers' && value != null) {
    const cached = (id: string) => { const row = issuesById.get(id); return subscribersLoaded || !row?.isSummary && !row?.needsDetailRefresh ? row : undefined }
    const session = currentReadSession()
    let rows: Issue[]
    try {
      rows = ids.every(cached) ? ids.map(id => issuesById.get(id)!) : await readBulkIssues(ids, data.workspace.urlKey, session, issueCacheSummary, cached)
      session.throwIfAborted()
    } catch { if (!session.aborted) toast.error('Could not load issue'); return null }
    return Promise.all(rows.map(issue => {
      const subscriberIds = issue.subscriberIds.includes(value) ? issue.subscriberIds : [...issue.subscriberIds, value]
      return data.issueCollectionPaged || issue.isSummary ? onUpdateIssue(issue.id, { subscriberIds, expectedVersion: issue.version }, issue) : onUpdateIssue(issue.id, { subscriberIds })
    }))
  }
  if (action === 'removeSubscribers') return Promise.all(ids.map(id => onUpdateIssue(id, { subscriberIds: [] })))
  if (action === 'unassignMe') return onUpdateIssues(ids, { assigneeId: '' })
  if (action === 'estimate' && value != null && value !== '') {
    const changes = teamEstimateChanges(data, ids.map(id => ({ id, teamId: issuesById.get(id)?.team.id })), Number(value))
    return (await Promise.all(changes.map(change => onUpdateIssues(change.ids, { estimate: change.estimate })))).flat()
  }
  // Issues of several teams each get their team's equivalent status.
  if (action === 'status' && value) {
    const changes = teamStateChanges(data, ids.map(id => ({ id, teamId: issuesById.get(id)?.team.id })), value)
    return (await Promise.all(changes.map(change => onUpdateIssues(change.ids, { stateId: change.stateId })))).flat()
  }
  const update = explorerUpdateForAction(action, value)
  if (update) return onUpdateIssues(ids, update)
}

export function explorerUpdateForAction(action: MyIssuesBulkAction | MyIssuesContextAction, value?: string): IssueUpdateInput | undefined {
  if (value == null) return
  if (action === 'status') return { stateId: value }
  if (action === 'priority') return { priority: Number(value) }
  if (action === 'assign' || action === 'assignee') return assigneeUpdate(value)
  if (action === 'project') return { projectId: value }
  if (action === 'dueDate') return { dueDate: value }
}

export function explorerUpdateForProperty(property: MyIssuesEditableProperty, value: string | string[]): IssueUpdateInput | undefined {
  if (property === 'labels' && Array.isArray(value)) return { labelIds: value }
  if (Array.isArray(value)) return
  if (property === 'status') return { stateId: value }
  if (property === 'priority') return { priority: Number(value) }
  if (property === 'assignee') return assigneeUpdate(value)
  if (property === 'project') return { projectId: value }
  if (property === 'dueDate') return { dueDate: value }
  if (property === 'cycle') return { cycleId: value }
}

/** Build the persisted property change when a card is moved between board groups. */
export function explorerBoardGroupUpdate(row: MyIssuesRowData, grouping: MyIssuesGrouping, targetGroupId: string, data: BootstrapData, labelGroupId?: string): IssueUpdateInput {
  const groupId = targetGroupId.split('::')[0]
  if (grouping === 'label' && groupId.startsWith('label-') && groupId !== 'label-none') {
    const labelId = groupId.slice('label-'.length)
    const current = (row.labels ?? []).map(label => label.id)
    return current.includes(labelId) ? {} : { labelIds: toggleGroupedLabelIds(current, labelId, data.labels) }
  }
  return groupMoveUpdate(row, grouping, groupId, { data, labelGroupId }) ?? {}
}

export function optimisticExplorerRow(row: MyIssuesRowData, input: IssueUpdateInput, data: BootstrapData): MyIssuesRowData {
  return {
    ...row,
    state: input.stateId === undefined ? row.state : data.states.find(state => state.id === input.stateId) ?? row.state,
    priority: input.priority === undefined ? row.priority : clampPriority(input.priority),
    assignee: input.assigneeId === undefined ? row.assignee : input.assigneeId ? (() => { const user = data.users.find(item => item.id === input.assigneeId); return user ? { id: user.id, name: user.displayName, avatarUrl: user.avatarUrl } : row.assignee })() : undefined,
    delegate: input.delegateId === undefined ? row.delegate : input.delegateId ? (() => { const user = data.users.find(item => item.id === input.delegateId); return user ? { id: user.id, name: user.displayName, avatarUrl: user.avatarUrl } : row.delegate })() : undefined,
    project: input.projectId === undefined ? row.project : input.projectId ? data.projects.find(project => project.id === input.projectId) : undefined,
    dueDate: input.dueDate === undefined ? row.dueDate : input.dueDate || undefined,
    cycleId: input.cycleId === undefined ? row.cycleId : input.cycleId || undefined,
    cycleName: input.cycleId === undefined ? row.cycleName : cycleChipName(data.cycles.find(cycle => cycle.id === input.cycleId)),
    labels: input.labelIds === undefined ? row.labels : input.labelIds.map(id => data.labels.find(label => label.id === id)).filter((label): label is NonNullable<typeof label> => Boolean(label)),
    updatedAt: new Date().toISOString(),
    sortOrder: input.sortOrder === undefined ? row.sortOrder : input.sortOrder,
  }
}

export function replaceExplorerRow(groups: MyIssuesGroupData[], row: MyIssuesRowData) {
  return groups.map(group => ({ ...group, issues: group.issues.map(issue => issue.id === row.id ? row : issue) }))
}

export function applyExplorerFilters(issues: Issue[], filters: MyIssuesAppliedFilter[], data?: BootstrapData) {
  const workspaceSlug = data?.workspace.urlKey ?? ''
  const allIssues = data?.issues ?? issues
  const statusGroups = data?.states.length ? statusGroupIndex(data) : undefined
  return issues.filter(issue => filters.every(filter => matchesExplorerFilter(issueToExplorerRow(issue, workspaceSlug, allIssues, data), filter, Date.now(), statusGroups)))
}

/**
 * Whether a row matches a filter. With the workspace's status groups a Status value matches every status of its
 * group (the same name and type in another team's workflow), as the Status filter offers them.
 */
export function matchesExplorerFilter(issue: MyIssuesRowData, filter: MyIssuesAppliedFilter, now = Date.now(), statusGroups?: StatusGroupIndex): boolean {
  if (filter.field === 'advanced') return matchesAdvancedGroup(issue, advancedFilterTree(filter), now, statusGroups)
  const values = filterValues(filter).map(value => value.value)
  // "include all of" / "exclude if all": every value must match on its own.
  if (filter.operator === 'includesAll' || filter.operator === 'excludesAll') {
    const all = values.length > 0 && values.every(value => matchesExplorerFilter(issue, { ...filter, operator: 'is', value, values: [{ value, valueLabel: value }] }, now, statusGroups))
    return filter.operator === 'includesAll' ? all : !all
  }
  const comparison = filter.operator === 'before' || filter.operator === 'after' || filter.operator === 'on' || filter.operator === 'within' ? filter.operator : undefined
  let matched = true
  if (filter.field === 'priority') matched = values.includes(String(issue.priority))
  else if (filter.field === 'team') matched = values.includes(issue.teamId ?? '')
  else if (filter.field === 'estimate') matched = values.includes(issue.estimate == null || issue.estimate < 0 ? '' : String(issue.estimate))
  else if (filter.field === 'status') matched = values.includes(issue.state.id) || values.includes(issue.state.type) || Boolean(statusGroups && values.some(value => statusGroups.memberIds(value).includes(issue.state.id)))
  // Older saved filters may hold an agent under Assignee: it matches the issues delegated to it (agents are never assignees).
  else if (filter.field === 'assignee') matched = values.includes(issue.assignee?.id ?? '') || Boolean(issue.delegate && values.includes(issue.delegate.id))
  else if (filter.field === 'agent') matched = values.includes('*') ? Boolean(issue.delegate) : values.includes(issue.delegate?.id ?? '')
  else if (filter.field === 'agentSession') matched = matchesAgentSessionFilter(issue, values)
  else if (filter.field === 'triageIntelligence') matched = values.some(value => matchesTriageIntelligence(issue, value))
  else if (filter.field === 'creator') matched = values.includes(issue.creatorId ?? '')
  else if (filter.field === 'labels') matched = (values.includes('') && !issue.labels?.length) || Boolean(issue.labels?.some(label => values.includes(label.id)))
  else if (filter.field === 'suggestedLabel') matched = values.includes('') ? !issue.suggestedLabelIds?.length : Boolean(issue.suggestedLabelIds?.some(id => values.includes(id)))
  else if (filter.field === 'project') matched = values.includes(issue.project?.id ?? '')
  else if (filter.field === 'projectMilestone') matched = values.includes(issue.projectMilestoneId ?? '')
  else if (filter.field === 'projectProperties') matched = matchesProjectProperties(issue, values)
  else if (filter.field === 'initiative') matched = values.includes('') ? !issue.initiativeIds?.length : Boolean(issue.initiativeIds?.some(id => values.includes(id)))
  else if (filter.field === 'cycle') matched = values.includes(issue.cycleId ?? '')
  else if (filter.field === 'addedToCycle') matched = values.includes(issue.addedToCycle ?? '')
  else if (filter.field === 'releases') matched = matchesReleaseFilter(issue, values, comparison, now)
  else if (filter.field === 'customers') {
    // Number filters compare with the chip's operator (Customer count ≥ 3).
    if (isCustomerNumberComparison(filter.operator)) return matchesCustomerNumberValues(issue, values, filter.operator)
    matched = matchesCustomerValues(issue, values)
  }
  else if (filter.field === 'dates') matched = values.some(value => matchesDateFilter(issue, value, comparison, now))
  else if (filter.field === 'subscribers') matched = values.includes('') ? !issue.subscriberIds?.length : Boolean(issue.subscriberIds?.some(id => values.includes(id)))
  else if (filter.field === 'relations') matched = values.includes('') ? !issue.relationTypes?.length : Boolean(issue.relationTypes?.some(type => values.includes(type)))
  else if (filter.field === 'links') matched = values.includes(issue.hasLinks ? 'has-links' : 'no-links')
  else if (filter.field === 'content') matched = values.some(value => value.startsWith('query:') && `${issue.title} ${issue.description ?? ''}`.toLocaleLowerCase().includes(value.slice(6).toLocaleLowerCase()))
  else if (filter.field === 'externalSource') matched = values.includes(issue.externalSource ?? '')
  else if (filter.field === 'autoClosed') matched = values.includes(String(Boolean(issue.autoClosed)))
  else if (filter.field === 'template') matched = values.includes(issue.templateId ?? '')
  else if (filter.field === 'ai') matched = matchesAIFilter(issue, values, now)
  return filter.operator === 'isNot' ? !matched : matched
}

/** AND / OR over the tree; empty groups and value-less conditions do not constrain. */
export function matchesAdvancedGroup(issue: MyIssuesRowData, group: AdvancedFilterGroup, now = Date.now(), statusGroups?: StatusGroupIndex): boolean {
  const results = group.items.flatMap(item => isAdvancedGroup(item)
    ? (item.items.length ? [matchesAdvancedGroup(issue, item, now, statusGroups)] : [])
    : (item.values.length ? [matchesExplorerFilter(issue, conditionAsFilter(item), now, statusGroups)] : []))
  if (!results.length) return true
  return group.conjunction === 'or' ? results.some(Boolean) : results.every(Boolean)
}

function matchesProjectProperties(issue: MyIssuesRowData, values: string[]) {
  return values.some(value => value.startsWith('project-status:') ? issue.projectStatusId === value.slice(15) : value.startsWith('project-status-type:') ? issue.projectStatusType === value.slice(20) : value.startsWith('project-priority:') ? String(issue.projectPriority) === value.slice(17) : value.startsWith('project-label:') ? issue.projectLabelIds?.includes(value.slice(14)) : value === 'project-lead:' ? !issue.projectLeadId : value.startsWith('project-lead:') ? issue.projectLeadId === value.slice(13) : value.startsWith('project-milestone-name-contains:') ? issue.projectMilestoneNames?.some(name => name.toLocaleLowerCase().includes(value.slice(32).toLocaleLowerCase())) : false)
}
function matchesReleaseFilter(issue: MyIssuesRowData, values: string[], comparison?: DateFilterOperator, now = Date.now()) {
  return values.some(value => value === 'no-releases' ? !issue.releaseIds?.length : value === 'released-any' ? Boolean(issue.hasReleasedRelease) : value === 'no-released-date' ? !issue.releasedDates?.length : value.startsWith('released:') ? matchesDateFilter(issue, value, comparison, now) : value.startsWith('release:') ? issue.releaseIds?.includes(value.slice(8)) : value.startsWith('release-pipeline:') ? issue.releasePipelineIds?.includes(value.slice(17)) : value.startsWith('release-stage:') ? issue.releaseStages?.includes(value.slice(14)) : value.startsWith('release-stage-type:') ? issue.releaseStatuses?.includes(value.slice(19)) : false)
}
function matchesDateFilter(issue: MyIssuesRowData, value: string, comparison?: DateFilterOperator, now = Date.now()) {
  const parsed = parseDateFilterValue(value)
  if (parsed && isComparableDateValue(value)) return compareDateFilter(parsed.kind === 'released' ? issue.releasedDates : issue[DATE_FILTER_FIELDS[parsed.kind] as Exclude<(typeof DATE_FILTER_FIELDS)[keyof typeof DATE_FILTER_FIELDS], 'releasedAt'>], parsed, comparison ?? defaultDateOperator(value), now)
  const age = (input: string | undefined, days: number) => Boolean(input && Date.parse(input) >= now - days * 86_400_000)
  if (value === 'created-past-day' || value === 'created-past-week' || value === 'created-past-month') return age(issue.createdAt, value.endsWith('day') ? 1 : value.endsWith('week') ? 7 : 30)
  if (value === 'updated-past-day' || value === 'updated-past-week' || value === 'updated-past-month') return age(issue.updatedAt, value.endsWith('day') ? 1 : value.endsWith('week') ? 7 : 30)
  if (value === 'started-any') return Boolean(issue.startedAt)
  if (value === 'completed-any') return Boolean(issue.completedAt)
  if (value === 'no-completed-date') return !issue.completedAt
  if (value === 'no-released-date') return !issue.releasedDates?.length
  if (value === 'auto-closed-any') return Boolean(issue.autoClosed)
  if (value === 'triaged-any') return Boolean(issue.triagedAt)
  if (value === 'status-over-week') return Boolean(issue.statusChangedAt && Date.parse(issue.statusChangedAt) < now - 7 * 86_400_000)
  if (value === 'has-due-date') return Boolean(issue.dueDate)
  if (value === 'no-due-date') return !issue.dueDate
  if (!issue.dueDate) return false
  const due = issue.dueDate.slice(0, 10), today = localDay(now)
  if (value === 'overdue') return due < today
  if (value === 'today') return due === today
  if (value === 'next-week') return due >= today && due <= localDay(now, 7)
  return false
}
function matchesAIFilter(issue: MyIssuesRowData, values: string[], now: number) {
  return values.some(value => value === 'assigned-to-me' ? Boolean(issue.isAssignedToViewer) : value === 'completed-last-month' ? Boolean(issue.completedAt && Date.parse(issue.completedAt) >= now - 30 * 86_400_000) : value === 'due-next-two-weeks' ? Boolean(issue.dueDate && issue.dueDate.slice(0, 10) <= localDay(now, 14)) : value.startsWith('query:') ? `${issue.title} ${issue.description ?? ''}`.toLocaleLowerCase().includes(value.slice(6).toLocaleLowerCase()) : false)
}
export function buildExplorerIssueGroups(issues: MyIssuesRowData[], display: MyIssuesDisplayOptions, data: BootstrapData, view: TeamIssuesRouteView = 'all', manualOrder: string[] = []): MyIssuesGroupData[] {
  // Active / Backlog tabs already exclude closed issues; the completed window only applies to "All".
  const scoped = view === 'all' ? issues : issues.filter(issue => issue.state.type !== 'completed' && issue.state.type !== 'canceled')
  const states = data.states.filter(state => stateVisibleInView(state.type, view, display.completedWindow))
  return buildIssueGroups(scoped, display, { data, manualOrder, states, skipCompletedWindow: view !== 'all' })
}

export const nestedIssueProjection = nestIssueRows

function stateVisibleInView(type: string, view: TeamIssuesRouteView, completedWindow: MyIssuesDisplayOptions['completedWindow']) {
  if (view === 'active') return type === 'unstarted' || type === 'started'
  if (view === 'backlog') return type === 'backlog'
  return completedWindow !== 'none' || (type !== 'completed' && type !== 'canceled')
}

export function explorerDueDateOptions(): MyIssuesBulkActionOption[] {
  const now = Date.now()
  return [{ id: '', label: 'No due date' }, { id: localDay(now), label: 'Today' }, { id: localDay(now, 1), label: 'Tomorrow' }, { id: localDay(now, 7), label: 'In one week' }]
}

function releaseFilterCategories(data:BootstrapData,issues:Issue[]):MyIssuesFilterOption[]{const issueIds=new Set(issues.map(issue=>issue.id)),releaseCounts=new Map<string,number>(),pipelineIssues=new Map<string,Set<string>>(),stageIssues=new Map<string,Set<string>>(),statusIssues=new Map<string,Set<string>>(),releasedIssueIds=new Set<string>();for(const release of data.releases){for(const issueId of release.issueIds){if(!issueIds.has(issueId))continue;incrementCount(releaseCounts,release.id);releasedIssueIds.add(issueId);addToSetMap(pipelineIssues,release.pipelineId,issueId);addToSetMap(stageIssues,release.stage,issueId);addToSetMap(statusIssues,release.status,issueId)}}return[
  {id:'release',label:'Release',children:data.releases.map(release=>({id:`release:${release.id}`,label:release.name,count:releaseCounts.get(release.id)??0}))},
  {id:'release-pipeline',label:'Release pipeline',children:data.releasePipelines.map(pipeline=>({id:`release-pipeline:${pipeline.id}`,label:pipeline.name,count:pipelineIssues.get(pipeline.id)?.size??0}))},
  {id:'release-stage',label:'Release stage',children:uniqueStrings(data.releases.map(release=>release.stage)).map(stage=>({id:`release-stage:${stage}`,label:stage,count:stageIssues.get(stage)?.size??0}))},
  {id:'release-stage-type',label:'Release stage type',children:['planned','inProgress','released','canceled'].map(status=>({id:`release-stage-type:${status}`,label:status,count:statusIssues.get(status)?.size??0}))},
  releasedDateFilterCategory(),
  {id:'no-releases',label:'No releases',count:issues.length-releasedIssueIds.size},
]}


function projectMilestoneFilterOptions(data: BootstrapData, issues: Issue[]): MyIssuesFilterOption[] {
  const counts = new Map<string, number>()
  let noMilestone = 0
  for (const issue of issues) {
    if (issue.projectMilestoneId) incrementCount(counts, issue.projectMilestoneId)
    else noMilestone += 1
  }
  const projectIds = new Set(issues.map(issue => issue.project?.id).filter((id): id is string => Boolean(id)))
  const milestones = data.projects
    .filter(project => !projectIds.size || projectIds.has(project.id))
    .flatMap(project => project.milestones ?? [])
  const seen = new Set<string>()
  const options: MyIssuesFilterOption[] = [{ id: '', label: 'No milestone', count: noMilestone, kind: 'projectMilestone' }]
  for (const milestone of milestones) {
    if (seen.has(milestone.id)) continue
    seen.add(milestone.id)
    options.push({ id: milestone.id, label: milestone.name, count: counts.get(milestone.id) ?? 0, kind: 'projectMilestone' })
  }
  return options
}
/**
 * The reference app's Customers filter sub-menu: Customer name, Customer count, Important customer count,
 * Customer owner, Customer status, Customer tier, Customer revenue, Customer size. Every block hides
 * its match count; the four number blocks open a number input.
 */
export function customerFilterOptions(data: Pick<BootstrapData, 'viewer' | 'users'> & Partial<Pick<BootstrapData, 'customers' | 'customerStatuses' | 'customerTiers' | 'workspaceSettings'>>): MyIssuesFilterOption[] {
  const statusCatalog = data.customerStatuses?.length
    ? [...data.customerStatuses].filter(status => !status.archivedAt).sort((a, b) => (a.position ?? 0) - (b.position ?? 0))
    : uniqueStrings((data.customers ?? []).map(customer => customer.status)).map(status => ({ id: status, name: status, color: undefined as string | undefined }))
  const tierCatalog = data.customerTiers?.length
    ? [...data.customerTiers].filter(tier => !tier.archivedAt).sort((a, b) => (a.position ?? 0) - (b.position ?? 0))
    : uniqueStrings((data.customers ?? []).map(customer => customer.tier)).map(tier => ({ id: tier, name: tier, color: undefined as string | undefined }))
  const settings = data.workspaceSettings?.featureSettings
  const revenue = { currency: /^[A-Z]{3}$/.test(settings?.customerRevenueCurrency ?? '') ? settings!.customerRevenueCurrency : 'USD', monthly: settings?.customerRevenueFormat === 'monthly' }
  const customers = [...(data.customers ?? [])].sort((a, b) => a.name.localeCompare(b.name))
  const hidden = { hideCount: true } as const
  return [
    { id: 'customer-name', label: 'Customer name', kind: 'customerNameCategory', children: [
      { id: 'customer:', label: 'Unknown customer', kind: 'customerName', filterLabel: 'Customer name', ...hidden },
      ...customers.map(customer => ({ id: `customer:${customer.id}`, label: customer.name, kind: 'customerName' as const, filterLabel: 'Customer name', avatarUrl: customer.logoUrl, ...hidden })),
    ]},
    { id: 'customer-count', label: 'Customer count', kind: 'customerCountCategory', numberInput: { prefix: CUSTOMER_NUMBER_PREFIXES.count, placeholder: 'Enter customer count…' } },
    { id: 'customer-important-count', label: 'Important customer count', kind: 'customerImportantCountCategory', numberInput: { prefix: CUSTOMER_NUMBER_PREFIXES.importantCount, placeholder: 'Enter important customer count…' } },
    { id: 'customer-owner', label: 'Customer owner', kind: 'customerOwnerCategory', children: [
      { id: 'customer-owner:', label: 'No owner', kind: 'customerOwner', filterLabel: 'Customer owner', ...hidden },
      { id: `customer-owner:${data.viewer.id}`, label: 'Current user', kind: 'customerOwner', filterLabel: 'Customer owner', avatarUrl: data.viewer.avatarUrl, ...hidden },
      ...data.users.filter(user => user.active && user.id !== data.viewer.id && !user.app).map(user => ({ id: `customer-owner:${user.id}`, label: user.displayName, kind: 'customerOwner' as const, filterLabel: 'Customer owner', avatarUrl: user.avatarUrl, ...hidden })),
    ]},
    { id: 'customer-status', label: 'Customer status', kind: 'customerStatusCategory', children: statusCatalog.map(status => ({ id: `customer-status:${status.id}`, label: status.name, color: status.color, kind: 'customerStatus' as const, filterLabel: 'Customer status', ...hidden })) },
    { id: 'customer-tier', label: 'Customer tier', kind: 'customerTierCategory', children: tierCatalog.map(tier => ({ id: `customer-tier:${tier.id}`, label: tier.name, kind: 'customerTier' as const, filterLabel: 'Customer tier', ...hidden })) },
    { id: 'customer-revenue', label: 'Customer revenue', kind: 'customerRevenueCategory', numberInput: { prefix: CUSTOMER_NUMBER_PREFIXES.revenue, placeholder: 'Enter customer revenue…', revenue } },
    { id: 'customer-size', label: 'Customer size', kind: 'customerSizeCategory', numberInput: { prefix: CUSTOMER_NUMBER_PREFIXES.size, placeholder: 'Enter customer size…' } },
  ]
}
function uniqueStrings(values:(string|undefined)[]){return [...new Set(values.filter((value):value is string=>Boolean(value)))]}
function relationFilterOptions(issues:Issue[]):MyIssuesFilterOption[]{const count=(predicate:(issue:Issue)=>boolean)=>issues.filter(predicate).length;return[
  {id:'parent_of',label:'Parent issues',count:count(issue=>issue.relations.some(relation=>relation.type==='parent_of'))},
  {id:'sub_issue_of',label:'Sub-issues',count:count(issue=>Boolean(issue.parentId))},
  {id:'blocked_by',label:'Blocked issues',count:count(issue=>issue.relations.some(relation=>relation.type==='blocked_by'))},
  {id:'blocks',label:'Blocking issues',count:count(issue=>issue.relations.some(relation=>relation.type==='blocks'))},
  {id:'recurring',label:'Recurring issues',children:[{id:'recurring-any',label:'Any recurring issue'},{id:'recurring-none',label:'Not recurring'}]},
  {id:'has-relations',label:'Issues with relations',count:count(issue=>issue.relations.length>0)},
  {id:'duplicate',label:'Duplicates',count:count(issue=>issue.relations.some(relation=>relation.type==='duplicate'))},
]}
function projectPropertyFilterOptions(data:BootstrapData,issues:Issue[]):MyIssuesFilterOption[]{const projects=data.projects,projectsById=new Map(projects.map(project=>[project.id,project])),statusCounts=new Map<string,number>(),statusTypeCounts=new Map<string,number>(),priorityCounts=new Map<string,number>(),labelCounts=new Map<string,number>(),leadCounts=new Map<string,number>();let noLead=0;for(const issue of issues){const project=projectsById.get(issue.project?.id??'');if(!project)continue;incrementCount(statusCounts,project.status.id);incrementCount(statusTypeCounts,project.status.type);incrementCount(priorityCounts,String(project.priority));for(const labelId of project.labelIds??[])incrementCount(labelCounts,labelId);if(project.lead)incrementCount(leadCounts,project.lead.id);else noLead+=1}return[
  {id:'project-status',label:'Project status',kind:'projectStatusCategory',children:data.projectStatuses.map(status=>({id:`project-status:${status.id}`,label:status.name,color:status.color,projectType:status.type,kind:'projectStatus',filterLabel:'Project status',count:statusCounts.get(status.id)??0}))},
  {id:'project-status-type',label:'Project status type',kind:'projectStatusTypeCategory',children:uniqueStrings(projects.map(project=>project.status.type)).map(type=>({id:`project-status-type:${type}`,label:projectStatusTypeLabel(type),projectType:type,kind:'projectStatusType',filterLabel:'Project status type',count:statusTypeCounts.get(type)??0}))},
  {id:'project-priority',label:'Project priority',kind:'projectPriorityCategory',children:['0','1','2','3','4'].map(value=>{const priority=Number(value) as 0|1|2|3|4;return{id:`project-priority:${value}`,label:['No priority','Urgent','High','Medium','Low'][priority],priority,kind:'projectPriority',filterLabel:'Project priority',count:priorityCounts.get(value)??0}})},
  {id:'project-labels',label:'Project labels',kind:'projectLabels',children:labelsForResource(data.labels,'project',data.labelGroups).map(label=>({id:`project-label:${label.id}`,label:label.name,color:label.color,kind:'projectLabels',filterLabel:'Project labels',count:labelCounts.get(label.id)??0}))},
  {id:'project-lead',label:'Project lead',kind:'projectLeadCategory',children:[{id:'project-lead:',label:'No lead',kind:'projectLead',filterLabel:'Project lead',count:noLead},{id:`project-lead:${data.viewer.id}`,label:'Current user',kind:'projectLead',filterLabel:'Project lead',avatarUrl:data.viewer.avatarUrl,count:leadCounts.get(data.viewer.id)??0},...data.users.filter(user=>user.active&&user.id!==data.viewer.id).map(user=>({id:`project-lead:${user.id}`,label:user.displayName,kind:'projectLead',filterLabel:'Project lead',avatarUrl:user.avatarUrl,count:leadCounts.get(user.id)??0}))]},
  {id:'project-milestone',label:'Project milestone name',kind:'projectMilestoneCategory',children:[{id:'project-milestone-name-contains',label:'Milestone name contains…',kind:'textCondition',filterLabel:'Project milestone name',operatorLabel:'contains',negativeOperatorLabel:'does not contain',textConditionPrefix:'project-milestone-name-contains:'}]},
]}
function addToSetMap(values:Map<string,Set<string>>,key:string|undefined,value:string){if(!key)return;const current=values.get(key)??new Set<string>();current.add(value);values.set(key,current)}
function projectStatusTypeLabel(type:string){return({backlog:'Backlog',planned:'Planned',started:'In Progress',completed:'Completed',canceled:'Canceled'} as Record<string,string>)[type]??type}

export function stateIdForExplorerGroup(group: MyIssuesGroupData, data: BootstrapData) {
  if (group.state?.id && data.states.some(state => state.id === group.state?.id)) return group.state.id
  if (group.id === 'other-active') return data.states.find(state => state.type === 'started')?.id
  if (group.stateType === 'backlog' || group.label === 'Backlog' || group.label === '待规划') return data.states.find(state => state.type === 'backlog' || state.id === 'state_backlog')?.id
  return data.states.find(state => state.id === group.id)?.id ?? data.states.find(state => state.name === group.label)?.id
}

export function withoutMapKey(map: Map<string, string>, key: string) { const next = new Map(map); next.delete(key); return next }
export function withMapKey(map: Map<string, string>, key: string, value: string) { const next = new Map(map); next.set(key, value); return next }

async function copyIssues(action: MyIssuesBulkAction, ids: string[], issuesById: Map<string, Issue>, data: BootstrapData) {
  const workspaceSlug = data.workspace.urlKey
  const rows = ids.map(id => issuesById.get(id))
  const complete = (issue?: Issue): issue is Issue => !!issue && !issue.isSummary && !issue.needsDetailRefresh
  const text = (issues: Issue[]) => issues.map(issue => {
    const url = `${location.origin}/${workspaceSlug}/issue/${issue.identifier}`
    if (action === 'copyId') return issue.identifier
    if (action === 'copyUrl') return url
    if (action === 'copyTitle') return issue.title
    if (action === 'copyTitleLink') return `[${issue.title}](${url})`
    if (action === 'copyDescriptionMarkdown') return issue.description
    if (action === 'copyBranch') return configuredIssueBranch(issue, data)
    if (action === 'copyPrompt') return issueWorkPrompt(issue, data, url)
    return `# ${issue.identifier}: ${issue.title}\n\n${issue.description}\n\n${url}`
  }).join('\n\n')
  const needsBody = action === 'copyDescriptionMarkdown' || action === 'copyContentMarkdown' || action === 'copyPrompt'
  if (!needsBody || rows.every(complete)) return navigator.clipboard.writeText(text(rows.filter(issue => issue !== undefined)))

  const session = currentReadSession()
  let readFailed = false
  const load = async () => {
    try {
      const parts = await readBulkIssues(ids, workspaceSlug, session, issue => text([issue]), id => complete(issuesById.get(id)) ? issuesById.get(id) : undefined)
      session.throwIfAborted()
      return parts.join('\n\n')
    } catch (error) {
      readFailed = true
      if (!session.aborted) toast.error('Could not load issue')
      throw error
    }
  }
  try {
    if (typeof ClipboardItem === 'undefined' || !navigator.clipboard?.write)
      return await load().then(value => session.aborted ? undefined : navigator.clipboard.writeText(value))
    const blob = load().then(value => { session.throwIfAborted(); return new Blob([value], { type: 'text/plain' }) })
    void blob.catch(() => {}) // A refused write may never consume the item.
    await navigator.clipboard.write([new ClipboardItem({ 'text/plain': blob })])
  } catch (error) { if (!readFailed) throw error; return null }
}

export function clampPriority(value: number): 0 | 1 | 2 | 3 | 4 { return Math.max(0, Math.min(4, value)) as 0 | 1 | 2 | 3 | 4 }

/**
 * Agent Session filter: `state:<id>` is the reference app's Active, Error, Dismissed or Merged (legacy saved state values map
 * onto them). "" (none) and "*" (any) are no longer offered but still match for saved views.
 */
export function matchesAgentSessionFilter(issue: Pick<MyIssuesRowData, 'agentSessionId' | 'agentSessionState'>, values: string[]) {
  return values.some(value => value === '*' ? Boolean(issue.agentSessionId)
    : value === '' ? !issue.agentSessionId
      : value.startsWith('state:') ? Boolean(issue.agentSessionId && issue.agentSessionState && agentSessionStatesFor(value).includes(issue.agentSessionState as never))
        : issue.agentSessionId === value)
}

/** An unnamed cycle shows its number on the row chip. */
export function cycleChipName(cycle?: { name?: string; number?: number }) {
  return cycle?.name || (cycle?.number === undefined ? undefined : String(cycle.number))
}
