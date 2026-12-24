import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead } from '@/lib/read-retry'
import { useEffect, useState } from 'react'
import { listIssueRecordGroups, type IssueQueryInput } from '@/lib/api'
import { teamUsesEstimates } from '@/lib/estimates'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import type { BootstrapData } from '@/types/flow'
import { pagedStatusGroups } from './paged-issue-groups'

type Context = Pick<BootstrapData, 'states' | 'teams' | 'teamSettings'> & Partial<Pick<BootstrapData, 'workspace' | 'viewer' | 'sync'>>

/**
 * Estimate point totals of a paged list's groups, keyed by group value: one groups request with
 * `aggregate: 'estimatePoints'`, which the server counts from complete buckets with each issue's team estimate
 * settings, so the totals do not depend on how many rows have loaded. A group without issues of a team that uses
 * estimates has no total, and without any such team there is no request. Statuses several team workflows share add
 * up into their merged group.
 */
export function useBoardEstimateTotals(query: IssueQueryInput | undefined, groups: { value: string }[], data: Context, revision: number) {
  const estimating = data.teams.some(team => teamUsesEstimates(resolvedTeamSettings(data.teamSettings ?? {}, team.id)))
  const [result, setResult] = useState<{ key?: string; values?: Record<string, number> }>({})
  const [generation, readController] = useIssueReadGeneration(data.workspace?.urlKey ?? '')
  const workspaceKey = data.workspace?.urlKey
  const key = query && groups.length && estimating ? JSON.stringify({ viewer: data.viewer?.id, workspace: data.workspace?.id, workspaceKey, epoch: data.sync?.authzEpoch, query, groups: groups.map(group => group.value), data: { states: data.states, teams: data.teams, teamSettings: data.teamSettings }, generation }) : undefined
  useEffect(() => {
    if (!key) return
    const abort = readController()
    const { query, data } = JSON.parse(key) as { query: IssueQueryInput; data: Context }
    void retryRead(abort.signal, () => listIssueRecordGroups({ ...query, aggregate: 'estimatePoints' }, abort.signal, workspaceKey)).then(response => {
      if (abort.signal.aborted) return
      const buckets = response.groups.flatMap(group => group.estimatePoints === undefined ? [] : [{ value: group.value, count: group.estimatePoints }])
      const merged = (query.groupBy ?? 'status') === 'status' ? pagedStatusGroups(buckets, data) : buckets
      setResult({ key, values: Object.fromEntries(merged.map(group => [group.value, group.count])) })
    }).catch(() => { if (!abort.signal.aborted) setResult({ key }) })
    return () => abort.abort()
  }, [readController, key, revision, workspaceKey])
  return result.key === key ? result.values : undefined
}
