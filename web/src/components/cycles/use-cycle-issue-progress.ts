import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

export function useCycleIssueProgress(data: BootstrapData | undefined, teamId: string, issues: Issue[], enabled = true) {
  const scope = { teamId, groupBy: 'cycle', archived: 'false' as const }
  const totals = useIssueRecordGroups(data, enabled ? scope : undefined)
  const closed = useIssueRecordGroups(data, enabled ? { ...scope, filter: { field: 'statusType', values: ['completed', 'canceled'] } } : undefined)
  const percent = (complete: number, total: number) => total ? Math.round(complete / total * 100) : 0
  return (cycleId: string) => {
    if (data?.issueCollectionPaged) {
      if (!totals || !closed) return undefined
      return percent(closed.find(group => group.value === cycleId)?.count ?? 0, totals.find(group => group.value === cycleId)?.count ?? 0)
    }
    const scoped = issues.filter(issue => issue.cycleId === cycleId && !issue.archivedAt)
    return percent(scoped.filter(issue => issue.state.type === 'completed' || issue.state.type === 'canceled').length, scoped.length)
  }
}
