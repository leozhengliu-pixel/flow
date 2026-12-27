import { createContext, useContext } from 'react'
import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

export const CycleProgressContext = createContext<{
  data: BootstrapData
  teamId: string
  progress: (cycleId: string) => number | undefined
} | undefined>(undefined)

export function useCycleIssueProgress(data: BootstrapData | undefined, teamId: string, issues: Issue[], enabled = true, selection?: string) {
  const shared = useContext(CycleProgressContext)
  const progress = shared && shared.data === data && shared.teamId === teamId ? shared.progress : undefined
  const scope = { teamId, groupBy: 'cycle', archived: 'false' as const }
  const totals = useIssueRecordGroups(data, enabled && !progress ? scope : undefined, selection)
  const closed = useIssueRecordGroups(data, enabled && !progress ? { ...scope, filter: { field: 'statusType', values: ['completed', 'canceled'] } } : undefined, selection)
  if (progress) return progress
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
