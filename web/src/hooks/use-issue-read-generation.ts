import { useEffect, useState } from 'react'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'

const listeners = new Set<(workspace?: string) => void>()
registerSessionCacheClearer((_, workspace) => {
  for (const reset of listeners) reset(workspace)
})

// Access resets invalidate the displayed result independently of ordinary refreshes.
// Scope keys include this counter alongside the viewer, workspace, epoch and query.
export function useIssueReadGeneration(workspaceKey: string, listenForForce = true) {
  const [generation, setGeneration] = useState(0)
  useEffect(() => {
    if (!workspaceKey) return
    let lastEvent: string | undefined
    const reset = (workspace?: string) => {
      if (!workspace || workspace === workspaceKey) setGeneration(value => value + 1)
    }
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (!detail?.force || detail.workspaceKey !== workspaceKey || detail.eventId && lastEvent === detail.eventId) return
      lastEvent = detail.eventId
      reset(workspaceKey)
    }
    listeners.add(reset)
    if (listenForForce) window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      listeners.delete(reset)
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    }
  }, [workspaceKey, listenForForce])
  return generation
}
