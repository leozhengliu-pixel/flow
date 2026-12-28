import { useEffect, useMemo, useRef, useState } from 'react'

import { useLatestRef } from '@/hooks/use-latest-ref'
import { liveReads } from '@/lib/live-reads'
import { onlyRemoteIssues } from '@/store/apply-realtime-patch'
import type { Issue } from '@/types/flow'
import { getCycleGraph, type CycleGraphData } from '@/lib/api'

/**
 * Loads the server-built cycle graph. `refreshKey` changes whenever the cycle's
 * issues change so the history is refetched; the previous graph stays visible
 * while a refresh is in flight.
 */
export function useCycleGraph(cycleId: string | undefined, refreshKey = '', issues?: Issue[], settingsKey = '') {
  const [state, setState] = useState<{ cycleId?: string; graph?: CycleGraphData; error?: boolean }>({})
  if (!cycleId && state.cycleId) setState({})
  const deadline = useRef(0)
  const latest = useLatestRef(issues)
  const previous = useRef(issues)
  const reads = useMemo(() => liveReads(async signal => {
    if (!cycleId) return
    try {
      const graph = await getCycleGraph(cycleId)
      if (!signal.aborted) setState({ cycleId, graph })
    } catch {
      if (!signal.aborted) setState(current => current.cycleId === cycleId ? { ...current, error: true } : { cycleId, error: true })
    }
  }), [cycleId])
  useEffect(() => () => { deadline.current = 0; previous.current = undefined; reads.cancel() }, [reads, settingsKey])
  useEffect(() => {
    if (!cycleId) return
    const remote = previous.current && latest.current && onlyRemoteIssues(previous.current, latest.current)
    previous.current = latest.current
    if (remote && !deadline.current) { reads.refresh(true); return }
    reads.cancel()
    deadline.current ||= Date.now() + (refreshKey ? 250 : 0)
    const timer = window.setTimeout(() => {
      deadline.current = 0
      reads.refresh(false)
    }, Math.max(0, deadline.current - Date.now()))
    return () => window.clearTimeout(timer)
  }, [cycleId, refreshKey, latest, reads])
  const current = state.cycleId === cycleId ? state : {}
  return { graph: current.graph, error: Boolean(current.error), loading: !current.graph && !current.error }
}
