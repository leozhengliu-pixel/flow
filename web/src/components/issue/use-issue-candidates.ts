import { useEffect, useMemo, useState } from 'react'
import { listIssueRecords } from '@/lib/api'
import type { BootstrapData, Issue } from '@/types/flow'

/**
 * Issues an issue picker can offer. The page's data only holds the issues it has loaded, so recent
 * workspace issues are fetched while the picker is open. Typed searches cover older records.
 */
export function useIssueCandidates(data: Pick<BootstrapData, 'issues'> & Partial<Pick<BootstrapData, 'workspace' | 'viewer'>>, open: boolean, query = '', teamIds?: string[]): Issue[] {
  const text = query.trim()
  const workspaceKey = data.workspace?.urlKey
  const teams = teamIds?.join(',') || undefined
  const scope = JSON.stringify([workspaceKey, data.viewer?.id, text, teams])
  const [fetched, setFetched] = useState<{ scope: string; issues: Issue[] }>()
  useEffect(() => {
    if (!open) return
    const controller = new AbortController()
    const timer = setTimeout(() => {
      void listIssueRecords({ q: text || undefined, teamId: teams, archived: 'false', sort: 'updatedAt', direction: 'desc', limit: text ? 50 : 250 }, controller.signal, workspaceKey)
        .then(page => { if (!controller.signal.aborted) setFetched({ scope, issues: page.items }) })
        .catch(() => undefined)
    }, text ? 150 : 0)
    return () => { clearTimeout(timer); controller.abort() }
  }, [workspaceKey, open, scope, teams, text])
  return useMemo(() => {
    const byId = new Map<string, Issue>()
    for (const item of fetched?.scope === scope ? fetched.issues : []) if (!item.archivedAt) byId.set(item.id, item)
    for (const item of data.issues) if (!item.archivedAt) byId.set(item.id, item)
    return [...byId.values()]
  }, [data.issues, fetched, scope])
}
