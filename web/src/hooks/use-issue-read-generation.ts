import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useLatestRef } from './use-latest-ref'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { LoaderResultCache } from '@/lib/loader-result-cache'
import { spreadReconnectRead } from '@/lib/read-retry'
import { registerSessionCacheClearer } from '@/lib/session-cache-registry'

let sequence = 0
const generations = new LoaderResultCache<number>(Infinity, 64)
const listeners = new Set<(workspace?: string) => void>()
registerSessionCacheClearer((_, workspace) => {
  generations.expire(workspace)
  for (const reset of listeners) reset(workspace)
})

// Access resets invalidate the displayed result independently of ordinary refreshes.
// Scope keys include this counter alongside the viewer, workspace, epoch and query.
export function useIssueReadGeneration(workspaceKey: string, listenForForce = true, onReconnect?: () => void) {
  const reconnect = useLatestRef(onReconnect)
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
      if (detail.reconnect && reconnect.current) return reconnect.current()
      if (listenForForce) reset(workspaceKey)
    }
    listeners.add(reset)
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    return () => {
      listeners.delete(reset)
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    }
  }, [workspaceKey, listenForForce, reconnect])
  // Paged reads share the cache lifetime across mounts. Other reads also reset on local force events.
  const shared = useMemo(() => {
    if (listenForForce) return generation
    if (!generations.has(workspaceKey)) generations.set(workspaceKey, ++sequence)
    return generations.get(workspaceKey)!
  }, [generation, listenForForce, workspaceKey])
  return [shared, controller] as const
}
