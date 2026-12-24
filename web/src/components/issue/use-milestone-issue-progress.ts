import { useMemo } from 'react'
import { useIssueRecordGroupBatch, useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { BootstrapData } from '@/types/flow'
import { indexMilestoneIssueProgress, milestoneTotalProgress } from './milestone-progress'

export function useMilestoneIssueProgress(data: Parameters<typeof useIssueRecordGroups>[0], issues: BootstrapData['issues'], projectIds: string[], windowRefresh?: Parameters<typeof useIssueRecordGroupBatch>[2]) {
  const query = projectIds.length ? { groupBy: 'milestone', projectId: projectIds } : undefined
  const closed = { ...query, filter: { field: 'statusType', values: ['completed', 'canceled'] } }
  const [totals, paired] = useIssueRecordGroupBatch(data, query && (windowRefresh ? [query, closed] : [query]), windowRefresh) ?? []
  const separate = useIssueRecordGroups(data, query && !windowRefresh ? closed : undefined)
  const completed = windowRefresh ? paired : separate
  return useMemo(() => {
    if (!data?.issueCollectionPaged) return indexMilestoneIssueProgress(issues)
    const done = new Map(completed?.map(group => [group.value, group.count]))
    const progress = new Map(totals?.map(group => [group.value, milestoneTotalProgress({ total: group.count, completed: done.get(group.value) ?? 0 })]))
    return (_projectId: string, milestoneId: string) => progress.get(milestoneId) ?? 0
  }, [data?.issueCollectionPaged, issues, totals, completed])
}
