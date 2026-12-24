import { useCallback, useEffect, useRef, useState } from 'react'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { spreadReconnectRead } from '@/lib/read-retry'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'

const listeners = new Set<(workspace?: string) => void>()
registerSessionCacheClearer((_, workspace) => {
  for (const reset of listeners) reset(workspace)
})

// Access resets invalidate the displayed result independently of ordinary refreshes.
// Scope keys include this counter alongside the viewer, workspace, epoch and query.
export function useIssueReadGeneration(workspaceKey: string, listenForForce = true) {
  const reconnectUntil = useRef(0)
  const controller = useCallback(() => {
    const attempt = new AbortController()
    if (reconnectUntil.current) {
      spreadReconnectRead(attempt.signal, reconnectUntil.current)
      reconnectUntil.current = 0
    }
    return attempt
  }, [])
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
      reconnectUntil.current = detail.reconnect ? Date.now() + 2000 : 0
      if (listenForForce) reset(workspaceKey)
    }
    listeners.add(reset)
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      listeners.delete(reset)
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    }
  }, [workspaceKey, listenForForce])
  return [generation, controller] as const
}
