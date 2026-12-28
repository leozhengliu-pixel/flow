import { useEffect, useRef, useState, type Dispatch, type RefObject, type SetStateAction } from 'react'
import { useLocation } from 'react-router-dom'
import { issueIndex } from '@/components/issue-explorer/issue-index'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { useI18n } from '@/i18n/i18n'
import { fetchIssueHistory, fetchVisibleIssueIds, type IssueHistoryPage } from '@/lib/api'
import { ApiError } from '@/lib/api-client'
import { accessReadWindow } from '@/lib/inbox-unread'
import { discardLocalIssueHistory, loadLocalIssueHistory, localSliceScope, type IssueVisit } from '@/lib/local-store-slices'
import { syncClientFor, syncScopeMatches } from '@/lib/sync-client'
import type { BootstrapData, Comment, Issue } from '@/types/flow'
import { useStableCallback } from './use-latest-ref'

// A post can finish before an older history response, or still be awaiting its server ID.
export function historyComments(before: Comment[] = [], current: Comment[] = [], page: Comment[] = [], viewerId: string) {
  if (!current.length) return page
  const known = new Set([...before, ...page].map(comment => comment.id))
  const posted = current.filter(comment => comment.user.id === viewerId &&
    (comment.id.startsWith('optimistic-') || !known.has(comment.id)))
  return posted.length ? [...page, ...posted] : page
}

// Retained pages live on disk. Keep only pending posts and the activity inputs of resident rows.
function pendingComments(data: BootstrapData) {
  const pending: BootstrapData['comments'] = {}
  for (const [id, comments] of Object.entries(data.comments)) {
    const posts = comments.filter(comment => comment.id.startsWith('optimistic-'))
    if (posts.length) pending[id] = posts
  }
  return pending
}

function listActivities(data: BootstrapData) {
  const kept: BootstrapData['activities'] = {}
  const rows = issueIndex(data.issues)
  for (const [id, events] of Object.entries(data.activities)) {
    if (!rows.has(id)) continue
    const latest = events.filter(event => event.actor.id === data.viewer.id).sort((a, b) => Date.parse(b.createdAt) - Date.parse(a.createdAt))[0]
    const inputs = events.filter(event => event === latest || event.metadata?.stateId || event.metadata?.state)
    if (inputs.length) kept[id] = inputs
  }
  return kept
}

// One workspace can have record writes in flight for several issues, but only one open timeline.
export class IssueHistoryRequests {
  reader?: { id: string; signal?: AbortSignal; lost?: () => void; refresh: () => void; finish: (success: boolean) => void }
  private latest = new Map<string, { stale: boolean }>()
  readonly setData: Dispatch<SetStateAction<BootstrapData | null>>
  constructor(setData: IssueHistoryRequests['setData']) { this.setData = setData }

  attach(reader: NonNullable<IssueHistoryRequests['reader']>) {
    this.reader = reader
    return () => { if (this.reader === reader) this.reader = undefined }
  }

  readonly posts = new Map<string, Set<Promise<Comment>>>()

  // Only the create response identifies the saved comment. Identical posts can have distinct IDs.
  async waitForPosts(id: string, data: BootstrapData, page: IssueHistoryPage) {
    const pending = this.posts.get(id)
    if (pending && page.comments?.some(comment => comment.user.id === data.viewer.id &&
      !data.comments[id]?.some(known => known.id === comment.id))) await Promise.allSettled(pending)
  }

  private writes = new Map<string, { count: number; refresh: boolean }>()

  // Only reads that overlap changes to existing comments need a replacement.
  beginCommentWrite(id: string) {
    const writes = this.writes.get(id) ?? { count: 0, refresh: false }
    this.writes.set(id, writes)
    writes.count++
    if (this.latest.has(id)) {
      writes.refresh = true
      this.invalidate(id)
    }
    return () => {
      if (--writes.count) return
      this.writes.delete(id)
      if (writes.refresh && this.reader?.id === id) this.reader.refresh()
    }
  }

  invalidate(id: string) {
    const previous = this.latest.get(id)
    if (previous) previous.stale = true
    this.latest.delete(id)
  }

  begin(id: string) {
    this.invalidate(id)
    const writes = this.writes.get(id)
    if (writes) writes.refresh = true
    const request = { stale: Boolean(writes), done: () => { if (!request.stale) this.latest.delete(id) } }
    if (!writes) this.latest.set(id, request)
    return request
  }
}

export function useIssueHistory({ requests, data, issue, enabled, accessPending, checkpoint, visit, preview, access, onAccessLost }: {
  requests: IssueHistoryRequests
  data: BootstrapData | null
  issue?: Issue | null
  enabled: boolean
  accessPending?: boolean
  checkpoint?: boolean
  preview?: boolean
  visit?: RefObject<IssueVisit | undefined>
  access?: RefObject<AbortController | undefined>
  onAccessLost?: () => void
}) {
  const { setData } = requests
  const location = useLocation()
  const { t } = useI18n()
  const id = issue?.id, workspace = data?.workspace.urlKey, workspaceId = data?.workspace.id, viewerId = data?.viewer.id
  const client = syncClientFor(data)
  const version = id && client?.get({ kind: 'issue', id })?.version
  const retained = Boolean(id && localSliceScope(data))
  const navigationKey = retained ? `${viewerId}:${workspaceId}:${id}` : ''
  const historyLocation = retained ? location : undefined
  const [verified, setVerifiedHistory] = useState<{ location: typeof location; key: string }>()
  const historyUnverified = retained && (verified?.location !== location || verified.key !== navigationKey)
  const loaded = Boolean(id && Object.hasOwn(data?.issueHistoryCursors ?? {}, id))
  // Preview rows can stay summaries in the list cache even after the detail read.
  const needed = retained ? historyUnverified || !loaded :
    !loaded && (!issue?.isSummary || preview) && (data?.issueCollectionPaged || checkpoint)
  const [state, setIssueHistoryState] = useState<{ key: string; loading: boolean; error: boolean }>()
  const initial = useRef<AbortController | undefined>(undefined)
  const active = useRef<AbortController | undefined>(undefined)
  const key = `${workspace}:${id}`
  const read = useStableCallback(async (first: boolean, verify = false) => {
    if (!enabled || !id || !workspace || !viewerId || !data) return
    const request = first ? initial : active
    request.current?.abort()
    const controller = request.current = new AbortController()
    const local = access?.current ? AbortSignal.any([controller.signal, access.current.signal]) : controller.signal
    const signal = client?.requestSignal(local) ?? local
    const refresh = requests.begin(id)
    const currentRead = () => !signal.aborted && !refresh.stale
    const scope = localSliceScope(data)
    const warm = first && scope ? visit?.current?.takeHistory(id, scope, client) : undefined
    if ((first && !warm) || state?.error) setIssueHistoryState({ key, loading: true, error: false })
    try {
      if (verify) {
        const visible = await fetchVisibleIssueIds(workspace, [id], signal)
        if (!signal.aborted && !visible.ids.includes(id)) { onAccessLost?.(); return }
        if (!currentRead()) return
      }
      const page: IssueHistoryPage = await (warm ?? (scope
        ? loadLocalIssueHistory(id, scope, signal, undefined, !first)
        : fetchIssueHistory(id, signal, undefined, workspace)))
      if (currentRead()) await requests.waitForPosts(id, data, page)
      if (!currentRead()) return
      request.current = undefined
      if (first && scope) performance.mark('flow:local-store:detail-history-ready')
      const replace = first && scope
      setData(current => current && current.workspace.id === workspaceId && current.workspace.urlKey === workspace &&
        current.viewer.id === viewerId && syncScopeMatches(current, client) ? {
        ...current,
        comments: { ...(replace ? pendingComments(current) : current.comments), [id]: historyComments(data.comments[id], current.comments[id], page.comments, viewerId) },
        activities: { ...(replace ? listActivities(current) : current.activities), [id]: page.activities },
        issueHistoryCursors: { ...(replace ? {} : current.issueHistoryCursors), [id]: { commentsCursor: page.commentsCursor, activitiesCursor: page.activitiesCursor } },
      } : current)
      if (scope) setVerifiedHistory({ location, key: navigationKey })
      setIssueHistoryState({ key, loading: false, error: false })
    } catch (error) {
      // A newer page supersedes content, but a refusal applies to the entire visit.
      if (!signal.aborted && onAccessLost && error instanceof ApiError && [403, 404].includes(error.status)) return onAccessLost()
      if (!currentRead()) return
      setIssueHistoryState({ key, loading: false, error: true })
    } finally { refresh.done() }
  })
  useEffect(() => {
    if (!enabled || accessPending || !id || !needed) return
    void read(true)
    const controller = initial.current
    return () => controller?.abort()
  }, [enabled, accessPending, id, workspace, workspaceId, viewerId, historyLocation, needed, version, client, read])

  // The workspace stays subscribed while the preview is closed or waiting for selection to settle.
  const expire = useStableCallback((changed?: string, owner = requests) => {
    if (owner !== requests) return
    const reader = requests.reader?.id
    const ids = (changed ? [changed] : Object.keys(data?.issueHistoryCursors ?? {})).filter(id => id !== reader)
    if (!ids.length) return
    for (const id of ids) {
      requests.invalidate(id)
      discardLocalIssueHistory(id, localSliceScope(data))
    }
    setData(current => {
      if (!current || !ids.some(id => Object.hasOwn(current.issueHistoryCursors ?? {}, id))) return current
      const issueHistoryCursors = { ...current.issueHistoryCursors }
      for (const id of ids) delete issueHistoryCursors[id]
      return { ...current, issueHistoryCursors }
    })
  })
  useEffect(() => {
    if (preview || !workspace) return
    const changed = (event: Event) => expire((event as CustomEvent<string>).detail)
    const forced = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail.workspaceKey === workspace && detail.force) expire()
    }
    window.addEventListener('flow-issue-history-changed', changed)
    window.addEventListener(ISSUE_QUERY_INVALIDATED, forced)
    return () => {
      window.removeEventListener('flow-issue-history-changed', changed)
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, forced)
    }
  }, [expire, preview, workspace])

  useEffect(() => {
    if (!id || !enabled) return
    const detach = requests.attach({ id, signal: access?.current?.signal, lost: onAccessLost, refresh: () => void read(false), finish(success) {
      if (success && historyLocation) setVerifiedHistory({ location: historyLocation, key: navigationKey })
      setIssueHistoryState({ key, loading: false, error: !success })
    } })
    let lastForce: string | undefined
    const edits = accessReadWindow(910)
    const listener = (event: Event) => {
      if ((event as CustomEvent<string>).detail !== id || 'historyInvalidated' in event) return
      if ('foreignEdit' in event && event.foreignEdit) edits.changed(() => void read(false))
      else { edits.cancel(); void read(false) }
    }
    const invalidate = (event: Event) => {
      const detail = (event as CustomEvent<IssueQueryInvalidation>).detail
      if (detail.workspaceKey !== workspace || (!detail.force && detail.issueId !== id)) return
      const eventId = detail.appliedEventId ?? detail.eventId
      if (eventId && eventId === lastForce) return
      lastForce = eventId
      edits.cancel(); active.current?.abort(); initial.current?.abort()
      if (detail.force) void read(false, true)
    }
    window.addEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
    window.addEventListener('flow-issue-history-changed', listener)
    return () => {
      detach()
      if (active.current || edits.pending()) expire(id, requests)
      edits.cancel(); active.current?.abort(); active.current = undefined
      window.removeEventListener(ISSUE_QUERY_INVALIDATED, invalidate)
      window.removeEventListener('flow-issue-history-changed', listener)
    }
  }, [enabled, id, historyLocation, workspace, workspaceId, viewerId, client, expire, read, requests, key, navigationKey, access, onAccessLost])

  const error = state?.key === key && state.error
  const props = {
    historyUnverified,
    historyLoading: !error && Boolean(historyUnverified || needed || state?.key === key && state.loading),
    historyError: error ? t('Could not load issue history') : undefined,
    onRetryHistory: () => void read(false),
  }
  return { props, historyUnverified }
}
