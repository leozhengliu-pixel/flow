import type { BootstrapData } from '@/types/flow'
import type { IssueQueryInput } from '@/lib/api'
import type { MyIssuesRowData } from '@/components/my-issues/my-issues-list'
import { statusGroupIndex } from '@/lib/status-groups'
import { focusGroupDescriptor, groupDescriptors, milestoneDescriptor, sortGroups, type IssueGroupingContext } from './issue-grouping'
import type { MyIssuesGrouping } from '@/components/my-issues/my-issues-surface'

type StatusGroupContext = Pick<BootstrapData, 'states' | 'teams'> & Partial<Pick<BootstrapData, 'teamSettings' | 'labels'>>

/**
 * The query of one group's pages. A status group that several team workflows share (`statusGroupFor`) pages all of
 * its statuses at once, always in the same order, so its cursors stay valid between pages.
 */
export function pagedGroupQuery(query: IssueQueryInput, value: string, data: StatusGroupContext): IssueQueryInput {
  if ((query.groupBy ?? 'status') !== 'status' || !data.states.length) return { ...query, groupValue: value }
  const members = statusGroupIndex(data).memberIds(value)
  return members.length > 1 ? { ...query, groupValue: undefined, groupValues: members } : { ...query, groupValue: value }
}

/** The same group constraint as a row query, for aggregations grouped by a different property. */
export function pagedGroupFilter(query: IssueQueryInput, value: string, data: StatusGroupContext): Record<string, unknown> {
  const field = query.groupBy ?? 'status'
  if (field === 'none') return { and: [] }
  if (field === 'cases') {
    const cases = query.groupCases ?? []
    const index = cases.findIndex(item => item.value === value)
    return { and: [...(index < 0 ? cases : cases.slice(0, index)).map(item => ({ not: item.filter })), ...(index < 0 ? [] : [cases[index].filter])] }
  }
  if (field === 'labels' || field === 'labelGroup') {
    // Multi-membership: a label's group is every issue with that label; "No label" has none of the grouping's labels.
    if (value) return { field: 'labels', operator: 'in', values: [value] }
    if (field === 'labels') return { field: 'labels', operator: 'isEmpty', values: [] }
    const members = (data.labels ?? []).filter(label => label.groupId === query.labelGroupId).map(label => label.id)
    return members.length ? { not: { field: 'labels', operator: 'in', values: members } } : { and: [] }
  }
  const values = field === 'status' ? statusGroupIndex(data).memberIds(value) : [value]
  return { field: field === 'label' ? 'firstLabel' : field === 'milestone' ? 'projectMilestoneId' : field === 'customer' ? 'customers' : field, operator: value ? 'in' : 'isEmpty', values }
}

/** The server's per-status groups merged into the list's status groups (same name and type), in workflow order. */
export function pagedStatusGroups<T extends { value: string; count: number }>(groups: readonly T[], data: StatusGroupContext): T[] {
  const merged = new Map<string, { group: T; rank: number }>()
  for (const group of groups) {
    const state = data.states.find(item => item.id === group.value)
    const [descriptor] = groupDescriptors({ state: state ?? { id: group.value, name: group.value, type: '' } } as unknown as MyIssuesRowData, 'status', { data: data as IssueGroupingContext['data'] })
    const current = merged.get(descriptor.id)
    if (current) current.group = { ...current.group, count: current.group.count + group.count }
    else merged.set(descriptor.id, { group: { ...group, value: descriptor.id }, rank: Number(descriptor.rank) })
  }
  return [...merged.values()].sort((a, b) => a.rank - b.rank).map(item => item.group)
}

const GROUP_PREFIXES: Record<string, string> = {
  statusType: 'statustype', priority: 'priority', assignee: 'assignee', project: 'project', milestone: 'milestone',
  cycle: 'cycle', team: 'team', customer: 'customer', label: 'label', labels: 'label', labelGroup: 'labelgroup',
}

export function pagedGroupId(field: string | undefined, value: string) {
  const prefix = GROUP_PREFIXES[field ?? '']
  if (prefix) return `${prefix}-${value || 'none'}`
  return field === 'none' ? 'all-issues' : value
}

export function pagedGroupValue(field: string | undefined, id: string) {
  if (field === 'none' && id === 'all-issues') return 'all'
  const prefix = GROUP_PREFIXES[field ?? '']
  if (!prefix || !id.startsWith(`${prefix}-`)) return id
  const value = id.slice(prefix.length + 1)
  return value === 'none' ? '' : value
}

/** SQL aggregates carry IDs, so use the client grouping ranks once metadata is available. */
export function sortPagedGroups<T extends { value: string; count: number }>(groups: readonly T[], field: string | undefined, data: BootstrapData, order?: 'asc' | 'desc', board = false) {
  if (field === 'creator') return order === 'desc' ? [...groups].reverse() : [...groups]
  const grouping = field === 'labels' ? 'label' : (field ?? 'status') as MyIssuesGrouping
  if (grouping === 'milestone') {
    const wanted = new Set(groups.map(group => group.value))
    const ranks = new Map<string, ReturnType<typeof milestoneDescriptor>>()
    // Match the first containing project, then the first project with that ID.
    const seen = new Set<string>()
    for (const project of data.projects) {
      if (!wanted.size) break
      project.milestones?.forEach((item, i) => {
        if (wanted.delete(item.id) && !seen.has(project.id)) ranks.set(item.id, milestoneDescriptor(project.id, item, i))
      })
      seen.add(project.id)
    }
    const missing = milestoneDescriptor()
    return sortGroups(groups.map(group => ({ group, descriptor: ranks.get(group.value) ?? missing })), order).map(item => item.group)
  }
  const context = { data, noneFirst: board, labelGroupId: undefined }
  const descriptors = groups.map(group => {
    const id = group.value
    const state = data.states.find(item => item.id === id)
    const project = data.projects.find(item => item.id === id)
    const person = data.users.find(item => item.id === id)
    const label = data.labels.find(item => item.id === id)
    const row = {
      state: state ?? { id, name: id, type: grouping === 'statusType' ? id : '' },
      priority: Number(id), assignee: id ? { id, name: person?.displayName || id } : undefined,
      project, projectMilestoneId: id, cycleId: id, teamId: id,
      teamName: data.teams.find(item => item.id === id)?.name,
      labels: id ? [label ?? { id, name: id, color: '' }] : [],
      customerIds: id ? [id] : [], customerNames: [data.customers?.find(item => item.id === id)?.name ?? ''],
    } as MyIssuesRowData
    const descriptor = field === 'cases' ? focusGroupDescriptor(id, data)
      : grouping === 'label' && id && !label ? { id, label: id, rank: `zz${id}` }
      : grouping === 'labelGroup' && id ? { id, label: label?.name ?? id, rank: `0${(label?.name || id).toLocaleLowerCase()}` }
      : grouping === 'customer' && id === '__unknown__' ? { id, label: '', rank: '0\uffff' }
      : groupDescriptors(row, grouping, context)[0] ?? { id, label: id, rank: id }
    return { group, descriptor }
  })
  return sortGroups(descriptors, order ?? (board ? 'asc' : undefined)).map(item => item.group)
}
