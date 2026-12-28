import { createContext, useContext, useMemo, useState } from 'react'
import { useIssueRecordGroups } from '@/hooks/use-issue-record-groups'
import type { BootstrapData, Issue } from '@/types/flow'

export const CycleProgressContext = createContext<{
  data: BootstrapData
  teamId: string
  progress: (cycleId: string) => number | undefined
} | undefined>(undefined)

// Full issue patches can arrive without a query invalidation. Compare against the
// selected summary too, so loading its body does not look like a newly added issue.
export function usePreviewCycleProgress(data: BootstrapData, issue: Issue) {
  const { issues, cycles } = data
  const teamId = issue.team.id
  const enabled = Boolean(data.issueCollectionPaged && data.cycleSettings?.[teamId]?.enabled &&
    cycles.some(cycle => cycle.teamId === teamId && (cycle.status !== 'completed' || cycle.id === issue.cycleId)))
  const [before, setBefore] = useState({ issues, issue, revision: 0 })
  let { revision } = before
  if (enabled && before.issues !== issues && before.issue.team.id === teamId) {
    const prior = new Map(before.issues.map(item => [item.id, item]))
    const changed = issues.some(item => {
      const old = prior.get(item.id) ?? (item.id === before.issue.id ? before.issue : undefined)
      prior.delete(item.id)
      return !old || (old.team.id === teamId || item.team.id === teamId) &&
        (old.team.id !== item.team.id || old.cycleId !== item.cycleId || old.archivedAt !== item.archivedAt || old.state.type !== item.state.type)
    })
    if (changed || [...prior.values()].some(item => item.team.id === teamId && item.cycleId)) revision++
  }
  if (before.issues !== issues || before.issue !== issue) setBefore({ issues, issue, revision })
  const cycleKey = useMemo(() => enabled && JSON.stringify(cycles.filter(cycle => cycle.teamId === teamId)), [cycles, enabled, teamId])
  const progress = useCycleIssueProgress(data, teamId, issues, enabled, issue.id, `${revision}:${cycleKey}`)
  return enabled ? { data, teamId, progress } : undefined
}

export function useCycleIssueProgress(data: BootstrapData | undefined, teamId: string, issues: Issue[], enabled = true, selection?: string, refreshKey?: string) {
  const shared = useContext(CycleProgressContext)
  const progress = shared && shared.data === data && shared.teamId === teamId ? shared.progress : undefined
  const scope = { teamId, groupBy: 'cycle', archived: 'false' as const }
  const totals = useIssueRecordGroups(data, enabled && !progress ? scope : undefined, selection, refreshKey)
  const closed = useIssueRecordGroups(data, enabled && !progress ? { ...scope, filter: { field: 'statusType', values: ['completed', 'canceled'] } } : undefined, selection, refreshKey)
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
