import { PRIORITY_LABELS } from '@/components/issue-explorer/issue-grouping'
import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { IssueQueryInput, IssueRecordGroup } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'
import type { MyIssuesDetailsSummary } from './my-issues-details-pane'

export function useIssueViewSummary(data: BootstrapData, query?: IssueQueryInput): MyIssuesDetailsSummary | undefined {
  const scope = query && { ...query, groupCases: undefined, labelGroupId: undefined, nested: false }
  const labels = useIssueRecordGroups(data, scope && { ...scope, groupBy: 'labels' })
  const priority = useIssueRecordGroups(data, scope && { ...scope, groupBy: 'priority' })
  const projects = useIssueRecordGroups(data, scope && { ...scope, groupBy: 'project' })
  const teams = useIssueRecordGroups(data, scope && { ...scope, groupBy: 'team' })
  if (!labels || !priority || !projects || !teams) return undefined
  return {
    labels: namedGroups(labels, data.labels),
    priority: ordered(priority.map(group => ({ id: group.value, label: PRIORITY_LABELS[Number(group.value)], count: group.count }))),
    projects: namedGroups(projects, data.projects),
    teams: namedGroups(teams, data.teams),
  }
}

function namedGroups(groups: IssueRecordGroup[], options: { id: string; name: string; color?: string }[]) {
  const byId = new Map(options.map(option => [option.id, option]))
  return ordered(groups.flatMap(group => {
    const item = byId.get(group.value)
    return item ? [{ id: item.id, label: item.name, color: item.color, count: group.count }] : []
  }))
}

function ordered<T extends { count: number; label: string }>(items: T[]) {
  return items.sort((a, b) => b.count - a.count || a.label.localeCompare(b.label))
}
