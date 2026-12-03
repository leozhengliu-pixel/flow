import { useEffect, useMemo, useState } from 'react'
import { listIssueRecords } from '@/lib/api'
import type { Issue } from '@/types/flow'

const SEARCH_DELAY_MS = 150
const SEARCH_LIMIT = 50

/**
 * Issues for a picker: the ones already loaded plus a server search for `query`, since paged workspace data
 * only holds the issues on screen.
 */
export function useIssueSearch(query: string, loaded: Issue[], enabled = true, workspaceKey?: string) {
  const [remote, setRemote] = useState<{ key: string; issues: Issue[] }>()
  const text = query.trim()
  const key = JSON.stringify([workspaceKey, text])
  useEffect(() => {
    if (!enabled) return
    const controller = new AbortController()
    const timer = setTimeout(() => {
      void listIssueRecords({ q: text || undefined, limit: SEARCH_LIMIT, sort: 'updatedAt', direction: 'desc' }, controller.signal, workspaceKey)
        .then(page => { if (!controller.signal.aborted) setRemote({ key, issues: page.items ?? [] }) })
        .catch(() => undefined)
    }, SEARCH_DELAY_MS)
    return () => {
      clearTimeout(timer)
      controller.abort()
    }
  }, [text, enabled, key, workspaceKey])
  return useMemo(() => {
    const seen = new Set(loaded.map(issue => issue.id))
    return [...loaded, ...(enabled && remote?.key === key ? remote.issues.filter(issue => !seen.has(issue.id)) : [])]
  }, [loaded, remote, key, enabled])
}
