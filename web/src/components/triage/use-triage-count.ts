import { onlyRemoteIssues } from '@/store/apply-realtime-patch'
import { useIssueReadGeneration } from '@/hooks/use-issue-read-generation'
import { retryRead } from '@/lib/read-retry'
import { useEffect, useMemo, useRef, useState } from 'react'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError, listIssueRecordGroups } from '@/lib/api'
import type { BootstrapData, Team } from '@/types/flow'
import { isIssueInTriage, isSnoozed, TRIAGE_CHANGED_EVENT as CHANGED, triageIssueFilter } from './triage-model'

const emptyCounts: ReadonlyMap<string, number> = new Map()

export function triageSummary(issues: BootstrapData['issues'], teamSettings: BootstrapData['teamSettings'], teamKey: string, paged: boolean) {
  const local = new Map<string, number>()
  let expired = false, wake = Infinity
  const now = Date.now()
  const candidates: string[] = []
  const enabled = new Set(teamKey.split(','))
  if (teamKey) for (const issue of issues) {
    const teamId = issue.team.id
    if (!enabled.has(teamId)) {
      // A moved issue may have left an enabled team before we loaded it.
      if (paged && issue.previousIdentifiers?.length) candidates.push(`${issue.id}:${issue.identifier}`)
      continue
    }
    // A first-seen update can leave triage even if the old row was off-screen.
    if (paged) candidates.push(`${teamId}:${issue.id}:${issue.state.type}:${issue.triagedAt ?? ''}:${issue.snoozedUntil ?? ''}:${issue.archivedAt ?? ''}`)
    if (issue.archivedAt || !isIssueInTriage(issue, teamSettings)) continue
    if (isSnoozed(issue, now)) {
      wake = Math.min(wake, Date.parse(issue.snoozedUntil!))
      if (!paged) candidates.push(`${teamId}:${issue.snoozedUntil}`)
    } else if (!paged) {
      expired ||= Boolean(issue.snoozedUntil)
      local.set(teamId, (local.get(teamId) ?? 0) + 1)
    }
  }
  return { local, expired, wake, signature: candidates.sort().join('|') }
}

/** Count all sidebar badges together. One request per team can fill the browser's connection pool. */
export function useTriageCounts(data: BootstrapData, teams: readonly Pick<Team, 'id'>[]): ReadonlyMap<string, number> {
  const { issues, states, teamSettings, issueCollectionRevision } = data
  const workspaceKey = data.workspace.urlKey
  const paged = Boolean(data.issueCollectionPaged)
  const teamKey = useMemo(() => teams.filter(team => teamSettings?.[team.id]?.triageEnabled).map(team => team.id).sort().join(','), [teams, teamSettings])
  const [refreshId, setRefreshId] = useState(0)
  const { local, signature, wake, tick } = useMemo(() => ({
    ...triageSummary(issues, teamSettings, teamKey, paged), tick: refreshId,
  }), [issues, teamSettings, teamKey, paged, refreshId])
  useEffect(() => {
    if (!Number.isFinite(wake)) return
    const timer = setTimeout(() => setRefreshId(value => value + 1), Math.min(wake - Date.now(), 2_147_483_647))
    return () => clearTimeout(timer)
  }, [wake, tick])
  const backlogStates = useMemo(() => paged ? states.filter(state => state.type === 'backlog').map(state => state.id).sort().join(',') : '', [paged, states])
  const [remote, setRemote] = useState<{ scope: string; teamKey: string; counts: ReadonlyMap<string, number> }>()
  const [generation, readController] = useIssueReadGeneration(teamKey && paged ? workspaceKey : '')
  if (remote && (!teamKey || !paged)) setRemote(undefined)
  const scope = JSON.stringify([generation, workspaceKey, data.workspace.id, data.viewer.id, data.sync?.authzEpoch, teamKey, backlogStates])
  useEffect(() => {
    if (!teamKey || !paged) return
    const refresh = () => setRefreshId(value => value + 1)
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail?.workspaceKey !== workspaceKey || detail.force || detail.labelIds) return
      refresh()
    }
    window.addEventListener(CHANGED, refresh)
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      window.removeEventListener(CHANGED, refresh)
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    }
  }, [paged, teamKey, workspaceKey])
  const previous = useRef(issues)
  const request = useRef<(key: string, remote: boolean) => void>(undefined)
  useEffect(() => {
    if (!teamKey || !paged) return
    let active: AbortController | undefined, timer: ReturnType<typeof setTimeout> | undefined
    let last: string | undefined, pending = false, earliest = 0, nextRemote = 0
    const run = async () => {
      clearTimeout(timer)
      if (!pending || active || document.visibilityState === 'hidden') return
      const delay = earliest - Date.now()
      if (delay > 0) { timer = setTimeout(run, delay); return }
      pending = false
      const controller = active = readController()
      // A large roster can exceed proxy URL limits. The unrestricted grouping is still viewer-scoped.
      const teamId = teamKey.length <= 2000 ? teamKey : undefined
      const count = (excludeSnoozed: boolean) => listIssueRecordGroups({ teamId, groupBy: 'team', archived: 'false', filter: triageIssueFilter({ excludeSnoozed }) }, controller.signal, workspaceKey)
      try {
        const result = await retryRead(controller.signal, () => count(true).catch(error => {
          if (controller.signal.aborted || !(error instanceof ApiError) || error.status !== 400) throw error
          return count(false)
        }))
        if (!controller.signal.aborted) setRemote({ scope, teamKey, counts: new Map(result.groups.map(group => [group.value, group.count])) })
      } catch { if (!controller.signal.aborted) setRemote(undefined) }
      if (active === controller) { active = undefined; void run() }
    }
    request.current = (key, remote) => {
      if (last === key) return
      last = key
      if (remote && pending) return
      if (!remote) { active?.abort(); active = undefined }
      earliest = Math.max(remote ? nextRemote : 0, Date.now() + 150)
      nextRemote = remote ? earliest + 3000 : 0
      pending = true
      void run()
    }
    document.addEventListener('visibilitychange', run)
    return () => {
      document.removeEventListener('visibilitychange', run)
      clearTimeout(timer); active?.abort()
      request.current = active = undefined
    }
  }, [readController, workspaceKey, scope, paged, teamKey, issueCollectionRevision, tick])
  useEffect(() => {
    request.current?.(signature, onlyRemoteIssues(previous.current, issues))
    previous.current = issues
  }, [issues, signature, scope, paged, issueCollectionRevision, tick])
  if (!paged) return local
  return remote?.scope === scope && remote.teamKey === teamKey ? remote.counts : emptyCounts
}
