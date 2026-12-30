import { useEffect, useRef, useState } from 'react'
import { liveReads } from '@/lib/live-reads'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { realtimeClientId, updatePresence } from '@/lib/api'
import { DOCUMENT_ACCESS_CHANGED_EVENT } from '@/lib/document-access-api'
import { AGENT_TASK_ACTIVITY_EVENT } from '@/lib/application-agents'
// coding sessions (track G)
import { dispatchCodingSessionRealtimeEvent, notifyCodingSessionChanged } from '@/components/coding-sessions/coding-session-events'
import { INBOX_ACTIVITY_EVENT, inboxAccessChanged, inboxRealtimeRelevant, inboxUnread, usesServerInboxCount } from '@/lib/inbox-unread'
import { saveRealtimeCursor } from '@/lib/realtime-cache'
import { canApplyRealtimePatch, removedIssueIds } from '@/store/apply-realtime-patch'
import { RealtimeEventQueue } from '@/lib/realtime-event-queue'
import { connectSharedRealtime, type RealtimeAcknowledge, type RealtimeMessage } from '@/lib/shared-realtime'
import { APPLIED_CURSOR_SCHEMA } from '@/lib/realtime-cache-limits'
import { compareSyncVersions, syncClientFor } from '@/lib/sync-client'
import { QUERY_WINDOW_STREAM_SCHEMA, queryWindowStreamSurface, SYNC_V2_STREAM_SCHEMA } from '@/lib/sync-wire'
import { retainOpenIssueDetail } from '@/lib/issue-detail-cache'
import { clearNavigationCache } from '@/lib/navigation-cache'
import { connectLocalOutbox, type LocalOutboxView } from '@/lib/local-store-outbox'
import { localStoreOwnerName } from '@/lib/local-store-notice'
import type { ApiError } from '@/lib/api-client'
import type { BootstrapData, Presence, RealtimeEvent } from '@/types/flow'
import { announceProjectProgress, expireProjectProgress } from '@/components/project-detail/use-project-progress-history'
import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'

/** Events whose apply drops a paged list's rows and reloads it: they may revoke rows the viewer could see. */
const forcedInvalidation = /^(resync$|workspace\.resync_required$|issue\.(permissions_updated|permission_updated|permission_deleted|shared|unshared)$|issue_permission\.|team_member\.|workspace_member\.|membership\.)/

export function useWorkspaceRealtime({ workspaceKey, snapshot, viewerId, issueId, route, remoteRoute = false, syncV2 = false, syncCursor, baselineCursor, committedCursor, resourceWindow = false, localWorkspaceId, localBaseline, onStoreOwner, onReplayError, onPendingEdits, onJournalActivity, onRemoteSync }: {
  workspaceKey?: string
  /** Tabs share one stream only with other tabs of the same user. */
  viewerId?: string
  issueId?: string
  route: string
  remoteRoute?: boolean
  snapshot?: BootstrapData | null
  syncV2?: boolean
  syncCursor?: string
  /** An authorized snapshot's domain-event cursor. It differs from the record-journal cursor. */
  baselineCursor?: string
  committedCursor?: () => string | undefined
  resourceWindow?: boolean
  localWorkspaceId?: string
  localBaseline?: string
  onStoreOwner?: (viewerId: string, workspaceKey: string, owned: boolean) => void
  onReplayError?: (error: ApiError, issueId: string) => void
  onPendingEdits?: (view?: LocalOutboxView) => void
  onJournalActivity?: (viewerId: string | undefined, workspaceKey: string, verify?: boolean, cursor?: string, edit?: boolean) => void
  /** A successful resync can return the cursor covered by this tab's reload. */
  onRemoteSync: (event: RealtimeEvent) => Promise<void | string>
}) {
  const presenceVersion = useRef(0)
  const [presence, publishPresence] = useState<Presence[]>([])
  const roster = useRef(presence)
  function setPresence(rows: Presence[]) {
    if (!rows.length && !roster.current.length) return
    roster.current = rows
    publishPresence(rows)
  }
  const [connected, setConnected] = useState(false)
  const syncRef = useLatestRef(onRemoteSync)
  const journalRef = useLatestRef(onJournalActivity)
  const detailRef = useLatestRef(issueId)
  const ownerRef = useLatestRef(onStoreOwner)
  const errorRef = useLatestRef(onReplayError)
  const pendingRef = useLatestRef(onPendingEdits)
  // Advancing the list snapshot must not release the ownership lock.
  const legacyBaseline = localWorkspaceId ? undefined : baselineCursor
  const issueView = !syncV2 && !resourceWindow && baselineCursor !== undefined
  const baselineRef = useLatestRef(baselineCursor)
  const listBaseline = useRef<{ viewerId: string; workspaceKey: string; workspaceId: string; cursor: string }>(undefined)
  const paged = useLatestRef(snapshot?.issueCollectionPaged)
  const committedRef = useLatestRef(issueView ? committedCursor : undefined)
  const workspaceId = snapshot?.workspace.id ?? localWorkspaceId
  const surface = syncV2 ? queryWindowStreamSurface(snapshot?.sync?.surface) : undefined
  const authzEpoch = surface && snapshot?.sync?.authzEpoch
  const windowClient = surface ? syncClientFor(snapshot) : undefined
  const cursorSchema = surface ? QUERY_WINDOW_STREAM_SCHEMA : syncV2 ? SYNC_V2_STREAM_SCHEMA : APPLIED_CURSOR_SCHEMA
  useEffect(() => retainOpenIssueDetail(issueId), [issueId, workspaceKey, viewerId])

  const inboxWorkspace = workspaceKey ?? snapshot?.workspace.urlKey
  const inboxViewer = viewerId ?? snapshot?.viewer?.id
  const inboxEpoch = snapshot?.sync?.authzEpoch
  const capabilities = JSON.stringify(snapshot?.sync?.capabilities ?? [])
  // The open list keeps its baseline even if the retained storage hint disappears.
  const localIssues = issueView && (localBaseline !== undefined || localWorkspaceId !== undefined)
  const inboxBaseline = localIssues ? JSON.stringify([localBaseline, baselineCursor]) : undefined
  const hasSnapshot = Boolean(snapshot)
  const serverBadge = usesServerInboxCount(snapshot, localIssues)
  const serverBadgeRef = useLatestRef(serverBadge)
  useEffect(() => {
    inboxUnread.configure(inboxWorkspace && inboxViewer ? {
      workspaceKey: inboxWorkspace, viewerId: inboxViewer, capabilities: JSON.parse(capabilities),
      authzEpoch: inboxEpoch, baseline: inboxBaseline,
    } : undefined)
    if (inboxWorkspace && serverBadge && hasSnapshot) inboxUnread.schedule(inboxWorkspace, 0)
  }, [inboxWorkspace, inboxViewer, capabilities, inboxEpoch, inboxBaseline, serverBadge, hasSnapshot])
  useEffect(() => () => inboxUnread.configure(), [])

  // Pending edits belong to the workspace across list and stream refreshes.
  const outboxRef = useRef<ReturnType<typeof connectLocalOutbox> | undefined>(undefined)
  useEffect(() => {
    if (!viewerId || !workspaceKey || !localWorkspaceId) return
    const scope = { viewerId, workspaceKey, workspaceId: localWorkspaceId }
    const outbox = connectLocalOutbox(scope,
      () => journalRef.current?.(viewerId, workspaceKey), (error, id) => errorRef.current?.(error, id), view => pendingRef.current?.(view))
    outboxRef.current = outbox
    return () => { outboxRef.current = undefined; outbox.close() }
  }, [workspaceKey, viewerId, localWorkspaceId, journalRef, errorRef, pendingRef])

  // A newly confirmed list snapshot can advance without restarting the stream.
  useEffect(() => {
    if (!issueView) return
    listBaseline.current = viewerId && workspaceKey && workspaceId && workspaceId === localWorkspaceId && baselineCursor
      ? { viewerId, workspaceKey, workspaceId, cursor: baselineCursor } : undefined
  }, [issueView, viewerId, workspaceKey, workspaceId, localWorkspaceId, baselineCursor])

  // Presence starts empty and the previous subscription's cleanup empties it again, so there is nothing to
  // reset here before subscribing.
  useEffect(() => {
    const previous = listBaseline.current
    if (!issueView) listBaseline.current = undefined
    if (!workspaceKey) return
    const scope = viewerId && localWorkspaceId ? { viewerId, workspaceKey, workspaceId: localWorkspaceId } : undefined
    // The destination can already have rows when its paged bootstrap replaces the local list.
    // Replay from the snapshot those rows opened on, including edits during the bootstrap.
    const resume = !syncV2 && !resourceWindow && !issueView && paged.current && previous &&
      previous.viewerId === viewerId && previous.workspaceKey === workspaceKey &&
      previous.workspaceId === workspaceId && workspaceId === localWorkspaceId ? previous.cursor : undefined
    const outbox = outboxRef.current
    let disposed = false
    let timer: number | undefined
    let syncing = false
    const queue = new RealtimeEventQueue()
    const updateRoster = (rows: Presence[]) => { presenceVersion.current++; setPresence(rows) }
    // The forced event last announced on arrival and not yet applied. Its apply, or that of a resync it was folded
    // into, repeats the announcement under the same id, so a list that already restarted for it does not again.
    let announcedForce: string | undefined
    let cursorTimer: number | undefined
    let latestCursor = ''
    const checkpoint = (cursor: string) => {
      if (disposed) return
      latestCursor = cursor
      window.clearTimeout(cursorTimer)
      cursorTimer = window.setTimeout(() => {
        if (!disposed && latestCursor) void saveRealtimeCursor(workspaceKey, latestCursor, viewerId, cursorSchema, workspaceId)
      }, 300)
    }
    // Consecutive self-contained entity patches (a bulk edit, an agent run) are applied in one task, so React
    // renders the collection once for the burst instead of once per event. Anything that fetches, or reads
    // the render-time snapshot, still yields between events.
    const MAX_EVENTS_PER_TASK = 64
    const drain = async () => {
      timer = undefined
      if (disposed || syncing || !queue.length) return
      syncing = true
      let failed = false
      try {
        for (let handled = 0; handled < MAX_EVENTS_PER_TASK && !disposed && queue.length && !failed; handled++) {
          const delivery = queue.shiftDelivery()!
          const event = delivery.event
          try {
            // Drop protected rows before awaiting permission reconciliation. A
            // background refresh must never keep revoked data visible on failure.
            const force = forcedInvalidation.test(event.type)
            if (force || event.type === 'issue.deleted') {
              // A resync names the last event folded into it, so the event announced on arrival is named instead.
              const detail: IssueQueryInvalidation = { workspaceKey, issueId: event.aggregateId, issue: event.payload?.issue, force, eventId: force && announcedForce || event.id, appliedEventId: event.type === 'resync' ? event.id : undefined }
              if (event.type === 'issue.deleted') detail.removedIssueIds = removedIssueIds(event)
              if (force) announcedForce = undefined
              window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail }))
            }
            if (scope && issueView && detailRef.current && (event.type === 'workspace.resync_required' || event.type === 'resync')) {
              // Task panels also listen here. The forced invalidation already requested history with a visibility check.
              window.dispatchEvent(Object.assign(new CustomEvent('flow-issue-history-changed', { detail: detailRef.current }), { historyInvalidated: true }))
            }
            // Both local and paged lists read the same badge independently of row recovery.
            if (serverBadgeRef.current && viewerId && (inboxRealtimeRelevant(event, viewerId) || inboxAccessChanged(event, viewerId))) {
              if (inboxAccessChanged(event, viewerId)) inboxUnread.accessChanged(workspaceKey)
              else inboxUnread.schedule(workspaceKey, /^notifications?\./.test(event.type) ? 300 : 'activity')
              window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: event }))
            }
            if (event.type === 'resync' || event.type === 'workspace.resync_required') {
              window.dispatchEvent(new CustomEvent(DOCUMENT_ACCESS_CHANGED_EVENT, { detail: { resync: true } }))
            }
            const cursor = await syncRef.current(event)
            if (!disposed) queue.complete(delivery, cursor || undefined)
            const next = queue.peek()
            if (!canApplyRealtimePatch(event) || !next || !canApplyRealtimePatch(next)) break
          }
          catch {
            failed = true
            queue.recover(delivery)
          }
        }
      } finally {
        syncing = false
        if (!disposed && queue.length) timer = window.setTimeout(() => void drain(), failed ? 1000 : 0)
      }
    }
    const schedule = (event: RealtimeEvent, wireLength: number, acknowledge?: RealtimeAcknowledge) => {
      queue.push(event, wireLength, acknowledge)
      if (timer === undefined && !syncing) timer = window.setTimeout(() => void drain(), 80)
    }
    // One tab per origin/workspace/user/schema holds the EventSource and rebroadcasts
    // it; every tab (leader or not) receives the same raw messages here.
    const onMessage = (message: RealtimeMessage, acknowledge: RealtimeAcknowledge) => {
      if (disposed) return
      let event: RealtimeEvent
      try {
        event = JSON.parse(message.data) as RealtimeEvent
        if (!event || typeof event !== 'object' || typeof event.type !== 'string' || !event.type || typeof event.id !== 'string') throw new Error('Invalid realtime event')
        if (event.payload != null && (typeof event.payload !== 'object' || Array.isArray(event.payload) || event.payload.presence !== undefined && !Array.isArray(event.payload.presence))) throw new Error('Invalid realtime payload')
      }
      catch {
        schedule({ id: message.lastEventId, type: 'resync', createdAt: new Date().toISOString() }, 0, acknowledge)
        return
      }
      if (event.type === 'sync.delta' || event.type === 'resync' || event.type === 'workspace.resync_required') expireProjectProgress(workspaceKey)
      const seq = (event.payload?.transaction as { seq?: string } | undefined)?.seq
      if (windowClient && event.type === 'sync.delta' && seq && /^\d+$/.test(seq) && compareSyncVersions(seq, windowClient.head) <= 0) {
        acknowledge()
        return
      }
      if (windowClient && !windowClient.disposed && (event.type === 'workspace.resync_required' ||
          event.type === 'sync.delta' && event.payload?.authzEpoch && event.payload.authzEpoch !== authzEpoch)) {
        windowClient.requestReset()
        return
      }
      const project = /^(project|project_update|project_relation)\./.test(event.type)
      // A bare project.updated is the server's signal that a move changed visibility.
      const force = forcedInvalidation.test(event.type) || event.type === 'project.updated' && !event.aggregateId ||
        project && (event.payload as { scopeChanged?: boolean })?.scopeChanged === true
      if (!syncV2 && (project || force || event.type === 'trash.restored')) {
        window.dispatchEvent(new CustomEvent('flow:project-directory', { detail: { workspaceKey, force } }))
      }
      const checkResourceBaseline = resourceWindow && message.followerBaseline
      if (['label.deleted', 'issue_label.deleted', 'label_group.deleted'].includes(event.type)) {
        const ids = (event.payload as { labelIds?: unknown } | undefined)?.labelIds
        const labelIds = Array.isArray(ids) ? ids.filter((id): id is string => typeof id === 'string') : []
        if (event.type === 'label_group.deleted' && typeof event.aggregateId === 'string') labelIds.push(event.aggregateId)
        if (labelIds.length) window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, labelIds } satisfies IssueQueryInvalidation }))
      }
      if (!checkResourceBaseline && /^(resync$|workspace\.resync_required$|.*permission|issue\.(shared|unshared)$|team_member\.|workspace_member\.|membership\.)/.test(event.type)) {
        if (!scope || event.type !== 'resync' && event.type !== 'workspace.resync_required') clearNavigationCache(viewerId, workspaceKey)
        // Revoke cached query rows immediately, even while an older apply is
        // waiting on the network. Reconciliation below remains ordered.
        window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey, issueId: event.aggregateId, force: true, eventId: event.id, reconnect: event.type === 'resync' || event.type === 'workspace.resync_required' } satisfies IssueQueryInvalidation }))
        if (forcedInvalidation.test(event.type)) announcedForce = event.id
      }
      // Agent task pushes (streamed thoughts and output) refresh only the task panels of their resource. They skip the
      // workspace sync queue so each chunk reaches the thread at once and never triggers a workspace reload.
      if (event.type.startsWith('agent_task.')) {
        window.dispatchEvent(new CustomEvent(AGENT_TASK_ACTIVITY_EVENT, { detail: event.aggregateId ?? '' }))
        // An agent's reply in a thread updated the Inbox notifications of the people in it.
        if (event.type === 'agent_task.replied') {
          inboxUnread.schedule(workspaceKey, 300)
          window.dispatchEvent(new CustomEvent(INBOX_ACTIVITY_EVENT, { detail: event }))
        }
        acknowledge()
        return
      }
      // coding sessions (track G): coding_session.* pushes refresh open session views without a workspace sync.
      if (dispatchCodingSessionRealtimeEvent(event)) { acknowledge(); return }
      // A resync means pushes were missed (cursor outside the server's replay window, a restart, a new leader that
      // saw no resumable id). Task panels and coding session views refetch only on their own pushes, so tell them
      // all to reload as well (an empty id matches every listener); the workspace sync below reloads the rest.
      if (event.type === 'resync' || event.type === 'workspace.resync_required') {
        window.dispatchEvent(new CustomEvent(AGENT_TASK_ACTIVITY_EVENT, { detail: '' }))
        notifyCodingSessionChanged({ sessionId: '' })
      }
      // Announce this before queueing: a later copy of the project replaces a queued one and would drop the signal.
      if (event.type === 'project.updated' && event.payload?.progressHistory === true && event.aggregateId) {
        announceProjectProgress({ workspaceKey, projectId: event.aggregateId })
      }
      if (event.payload?.presence) (event.type === 'connected' ? setPresence : updateRoster)(event.payload.presence)
      if (event.type === 'connected') {
        acknowledge()
        return
      }
      if (event.type === 'presence.updated') { acknowledge(); return }
      // The journal mirror needs a wakeup for this tab's edits too.
      const verify = forcedInvalidation.test(event.type)
      const notice = event.type === 'notification.created' ? event.payload?.entity as { issueId?: string; actor?: { id: string } } : undefined
      const actor = event.type === 'issue.updated' ? event.actorId : notice?.issueId && notice.actor?.id
      const worker = event.type === 'project.updated' && event.payload?.progressHistory === true && !event.actorId && !force && !event.payload.removedIssueIds?.length
      if (scope && !syncV2 && acknowledge.cursor && /^\d+$/.test(acknowledge.cursor)) {
        if (worker) journalRef.current?.(viewerId, workspaceKey, verify, acknowledge.cursor, true)
        else journalRef.current?.(viewerId, workspaceKey, verify, acknowledge.cursor)
      } else if (verify) journalRef.current?.(viewerId, workspaceKey, true)
      else if (worker || actor && actor !== viewerId && !event.payload?.removedIssueIds?.length) journalRef.current?.(viewerId, workspaceKey, false, undefined, true)
      else journalRef.current?.(viewerId, workspaceKey)
      schedule(checkResourceBaseline ? { ...event, type: 'sync.resource_baseline' } : event, message.data.length, acknowledge)
    }
    const disconnect = connectSharedRealtime({
      workspaceKey,
      workspaceId,
      userId: viewerId,
      schema: cursorSchema,
      authzEpoch,
      localStore: scope && {
        name: localStoreOwnerName(scope),
        issueView,
        // EventSource does not expose an HTTP refusal. Check the journal
        // when the connection fails so an idle owner can revoke its store.
        onDisconnect: () => journalRef.current?.(scope.viewerId, scope.workspaceKey),
      },
      onRole: scope && (role => {
        const owned = role === 'leader'
        ownerRef.current?.(scope.viewerId, scope.workspaceKey, owned)
        outbox?.owner(owned)
      }),
      url: cursor => {
        const params = new URLSearchParams({ workspace: workspaceKey, issues: 'paged' })
        if (syncV2) params.set('sync', '2')
        if (workspaceId) params.set('workspaceId', workspaceId)
        if (surface) params.set('surface', surface)
        if (authzEpoch) params.set('authzEpoch', authzEpoch)
        if (cursor) params.set('since', cursor)
        return `/api/realtime/events?${params.toString()}`
      },
      cursor: () => syncV2 ? syncCursor : scope ? committedRef.current?.() ?? baselineRef.current ?? resume : legacyBaseline,
      onAppliedCursor: checkpoint,
      onStatus: connected => { if (!disposed) { setConnected(connected); if (!connected) updateRoster([]) } },
      onMessage,
    })
    return () => {
      disposed = true
      disconnect()
      window.clearTimeout(timer)
      window.clearTimeout(cursorTimer)
      setConnected(false)
      updateRoster([])
    }
  }, [workspaceKey, workspaceId, viewerId, syncRef, journalRef, detailRef, serverBadgeRef, ownerRef, baselineRef, committedRef, paged, cursorSchema, surface, authzEpoch, windowClient, syncV2, syncCursor, legacyBaseline, resourceWindow, issueView, localWorkspaceId])

  // A title can change the path without the viewer leaving the issue.
  const page = issueId ? undefined : route
  const path = useLatestRef(route)
  const publish = useRef<(remote: boolean) => void>(undefined)
  useEffect(() => {
    if (!workspaceKey) return
    const clientId = realtimeClientId()
    let requested = path.current, active = true
    const heartbeat = (signal?: AbortSignal) => {
      const run = ++presenceVersion.current
      return updatePresence(clientId, issueId, requested).then(rows => {
        if (active && run === presenceVersion.current && !signal?.aborted && Array.isArray(rows)) setPresence(rows)
      }).catch(() => undefined)
    }
    const routes = liveReads(heartbeat)
    publish.current = remote => {
      if (requested === path.current) return
      requested = path.current
      routes.refresh(remote)
    }
    void heartbeat()
    const timer = window.setInterval(() => void heartbeat(), 20_000)
    return () => {
      active = false
      routes.cancel()
      publish.current = undefined
      window.clearInterval(timer)
      const body = new Blob([JSON.stringify({ clientId, issueId, route: requested, active: false })], { type: 'application/json' })
      navigator.sendBeacon(`/api/realtime/presence?workspace=${encodeURIComponent(workspaceKey)}&issues=paged`, body)
    }
  }, [issueId, page, path, workspaceKey, viewerId])
  useEffect(() => publish.current?.(remoteRoute), [route, remoteRoute])

  return { connected, presence, localIssues, clientId: realtimeClientId() }
}
