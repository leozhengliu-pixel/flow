import { useEffect, useRef } from 'react'
import { teamIssuesPath, workspaceRootPath, type AppRoute } from '@/lib/app-routes'
import { fetchIssueRecord } from '@/lib/api'
import { parsePrefilledIssueParams, resolvePrefilledIssue } from '@/lib/prefilled-issue-url'
import type { MyIssuesCreateContext } from '@/components/my-issues/my-issues-list'
import type { BootstrapData } from '@/types/flow'

/**
 * Handles `/:workspace/new?…` and `/:workspace/team/:KEY/new?…`: opens the
 * create-issue composer prefilled from the query, then replaces the URL with the
 * team's issues (or the workspace home) so a refresh never reopens it.
 */
export function usePrefilledIssueRoute({ route, data, location, navigateTo, openCreateIssue }: {
  route: AppRoute
  data: BootstrapData | null
  location: { key: string; search: string }
  navigateTo: (to: string, options?: { replace?: boolean }) => void
  openCreateIssue: (context?: MyIssuesCreateContext) => void
}) {
  const handled = useRef('')
  useEffect(() => {
    if (route.kind !== 'new-issue' || !data || data.workspace.urlKey !== route.workspaceSlug) return
    if (handled.current === location.key) return
    const controller = new AbortController()
    const params = parsePrefilledIssueParams(location.search)
    const options = { pathTeamKey: route.teamKey }
    const workspaceKey = data.workspace.urlKey
    const context = resolvePrefilledIssue(params, data, options)
    const open = (prefill: MyIssuesCreateContext) => {
      if (controller.signal.aborted) return
      handled.current = location.key
      const team = route.teamKey ? data.teams.find(item => item.key.toLowerCase() === route.teamKey!.toLowerCase()) : undefined
      openCreateIssue(prefill)
      navigateTo(team ? teamIssuesPath(workspaceKey, team.key, 'active') : workspaceRootPath(workspaceKey), { replace: true })
    }
    if (data.issueCollectionPaged && params.parent && !context.parentId) {
      void fetchIssueRecord(params.parent.trim(), controller.signal, workspaceKey)
        .then(parent => open(resolvePrefilledIssue({ ...params, parent: parent.id }, { ...data, issues: [parent] }, options)), () => open(context))
    } else open(context)
    return () => controller.abort()
  }, [data, location.key, location.search, navigateTo, openCreateIssue, route])
}
