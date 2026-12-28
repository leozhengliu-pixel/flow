import { ISSUE_QUERY_INVALIDATED, type IssueQueryInvalidation } from '@/components/issue-explorer/paged-issue-invalidation'
import { useEffect, useSyncExternalStore } from 'react'
import { fetchInboxNotifications } from '@/lib/api'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { isConnectivityError, request } from '@/lib/api-client'
import { cosmeticTeamChange } from '@/lib/realtime-dispatch'
import { mixedIssueEdits } from '@/lib/realtime-event-queue'
import type { RealtimeEvent } from '@/types/flow'

/**
 * Inbox unread count for paged workspaces. The paged bootstrap ships no
 * notifications, so the sidebar badge reads the server's count
 * (GET /api/notifications → unreadCount) and refreshes it on realtime activity.
 */
type State = { count: number; workspaceKey?: string }

let state: State = { count: 0 }
const listeners = new Set<() => void>()
let inflight: Promise<void> | undefined
let queued = false
let retries = 0
let timer: ReturnType<typeof setTimeout> | undefined
let due = 0
let activity: { deadline: number; controller: AbortController } | undefined
let generation = 0
let countVersion = 0
let activeWorkspace: string | undefined
let recoveryAbort: AbortController | undefined

export const INBOX_STATE_CAPABILITY = 'recipient-inbox-v1'
export const INBOX_STATE_EVENT = 'flow:inbox-state'
export const INBOX_STATE_REALTIME_EVENT = 'notification.state'
export type InboxNotificationState = { revision: string; unreadCount: number; changedIds?: string[]; invalidated: boolean }
export type InboxStateActivity = { workspaceKey: string; viewerId: string; state: InboxNotificationState }
type OverlayScope = { workspaceKey: string; viewerId: string; revision?: string; invalidated?: boolean; recoveredRevision?: string }
let overlay: OverlayScope | undefined
let configured: { workspaceKey: string; viewerId: string; authzEpoch?: string; baseline?: string } | undefined

function validState(value: unknown): value is InboxNotificationState {
  if (!value || typeof value !== 'object') return false
  const item = value as Partial<InboxNotificationState>
  return typeof item.revision === 'string' && /^(0|[1-9][0-9]{0,18})$/.test(item.revision)
    && Number.isSafeInteger(item.unreadCount) && item.unreadCount! >= 0 && typeof item.invalidated === 'boolean'
    && (item.changedIds === undefined || Array.isArray(item.changedIds) && item.changedIds.length <= 50
      && item.changedIds.every(id => typeof id === 'string' && id.length > 0 && id.length <= 191))
}

/**
 * Reads after changes of access: the first change reads at once, and those
 * that follow within `span` share one read at its end. During a sustained
 * burst, optionally wait for a quiet gap up to a fixed deadline.
 */
export function accessReadWindow(span = 5000, burst?: { quiet: number; maximum: number }) {
  let timer: ReturnType<typeof setTimeout> | undefined
  let waiting: (() => void) | undefined
  let started = 0
  const flush = () => {
    timer = undefined
    const next = waiting
    waiting = undefined
    if (next) start(next)
  }
  const start = (read: () => void) => {
    started = Date.now()
    timer = setTimeout(flush, span)
    read()
  }
  return {
    pending() { return Boolean(waiting) },
    changed(read: () => void) {
      if (!timer) return start(read)
      waiting = read
      if (!burst) return
      const now = Date.now()
      const due = Math.min(started + burst.maximum, Math.max(started + span, now + burst.quiet))
      clearTimeout(timer)
      timer = setTimeout(flush, due - now)
    },
    cancel() { clearTimeout(timer); timer = waiting = undefined },
  }
}
const countWindow = accessReadWindow()

function resetRequests(workspaceKey?: string) {
  countWindow.cancel()
  activity?.controller.abort()
  activity = undefined
  generation++
  countVersion++
  activeWorkspace = workspaceKey
  recoveryAbort?.abort()
  recoveryAbort = undefined
  inflight = undefined
  queued = false
  retries = 0
  if (timer) clearTimeout(timer)
  timer = undefined
}

function applyState(workspaceKey: string, viewerId: string, next: InboxNotificationState, recovery = false) {
  const current = overlay
  if (!current || current.workspaceKey !== workspaceKey || current.viewerId !== viewerId || !validState(next)) return false
  const sameRevision = current.revision === next.revision
  if (!recovery && sameRevision && current.recoveredRevision === next.revision) return false
  const recoveredChange = recovery && (!sameRevision || state.count !== next.unreadCount)
  const gap = current.revision !== undefined && BigInt(next.revision) > BigInt(current.revision) + 1n
  if (current.revision !== undefined) {
    const order = BigInt(next.revision) - BigInt(current.revision)
    if (order < 0n || order === 0n && !recovery && (!next.invalidated || current.invalidated)) return false
  }
  current.revision = next.revision
  current.invalidated = next.invalidated || gap
  if (recovery) current.recoveredRevision = next.revision
  countVersion++
  if (!sameRevision || recovery) set({ count: next.unreadCount, workspaceKey })
  window.dispatchEvent(new CustomEvent<InboxStateActivity>(INBOX_STATE_EVENT, {
    detail: { workspaceKey, viewerId, state: { ...next, invalidated: next.invalidated || recoveredChange || gap, changedIds: next.changedIds?.slice() } },
  }))
  if ((next.invalidated || gap) && !recovery) inboxUnread.schedule(workspaceKey, 0)
  return true
}

function set(next: State) {
  if (next.count === state.count && next.workspaceKey === state.workspaceKey) return
  state = next
  for (const listener of listeners) listener()
}

/** Dispatched by the app for realtime events that can change the viewer's inbox. */
export const INBOX_ACTIVITY_EVENT = 'flow:inbox-activity'

// A reconnect can be announced before the Inbox route mounts.
let baseline: { workspaceKey: string; eventId: string } | undefined
if (typeof window !== 'undefined') window.addEventListener(ISSUE_QUERY_INVALIDATED, event => {
  const change = (event as CustomEvent<IssueQueryInvalidation>).detail
  if (change?.reconnect && change.eventId) baseline = { workspaceKey: change.workspaceKey, eventId: change.eventId }
})
export const inboxSummaryBaseline = (workspace: string) => baseline?.workspaceKey === workspace ? baseline : undefined

/**
 * New notifications are written inside other entity events (issue, comment,
 * update, Pulse summary delivery …), so any event caused by someone else may
 * add one; the viewer's own read/archive/snooze arrive as notification events.
 */
export function inboxRealtimeRelevant(event: Pick<RealtimeEvent, 'type' | 'actorId' | 'payload'>, viewerId: string) {
  if (overlay?.viewerId === viewerId) return false
  if (/^notifications?\./.test(event.type) || event.type === 'issue.deleted' || event.payload?.removedIssueIds?.length) return true
  if (event.type === 'presence.updated' || event.type.startsWith('favorite') || event.type.startsWith('subscription.')) return false
  if (event.type === 'project.updated' && event.payload?.progressHistory === true && !event.actorId) return false
  // Loop run progress signals never create notifications.
  if (event.type.startsWith('loop_run.')) return false
  return event.actorId !== viewerId || mixedIssueEdits.has(event as RealtimeEvent)
}

/**
 * What the viewer can open may have changed, so loaded rows can go or come
 * back. Unlike other events this counts when the viewer is the actor too.
 */
export function inboxAccessChanged(event: { type: string; payload?: unknown }, viewerId: string) {
  if (cosmeticTeamChange(event as RealtimeEvent)) return false
  if (event.type.startsWith('workspace_member.')) {
    const userId = (event.payload as { userId?: unknown } | undefined)?.userId
    return typeof userId !== 'string' || !userId || userId === viewerId
  }
  return /^(team_member|membership)\./.test(event.type)
    || event.type === 'issue.shared' || event.type === 'issue.unshared'
    || /^team\.(updated|settings_updated|archived|unarchived|deleted)$/.test(event.type)
    || /\.permissions?_(updated|deleted)$/.test(event.type)
    || event.type === 'resync' || event.type === 'workspace.resync_required' || event.type === 'sync.resource_baseline'
}

export const inboxUnread = {
  get state() { return state },
  subscribe(listener: () => void) {
    listeners.add(listener)
    return () => { listeners.delete(listener) }
  },
  /** Sync v2 configures this from each manifest and clears it on logout/epoch change. */
  configure(options?: { workspaceKey: string; viewerId: string; capabilities: readonly string[]; authzEpoch?: string; baseline?: string }) {
    const enabled = Boolean(options?.capabilities.includes(INBOX_STATE_CAPABILITY))
    const next = enabled && options ? { workspaceKey: options.workspaceKey, viewerId: options.viewerId } : undefined
    if (options && configured?.workspaceKey === options.workspaceKey && configured.viewerId === options.viewerId && configured.authzEpoch === options.authzEpoch && configured.baseline === options.baseline && Boolean(overlay) === enabled) return
    const sameIdentity = options && configured?.workspaceKey === options.workspaceKey && configured.viewerId === options.viewerId && configured.authzEpoch === options.authzEpoch
    const count = sameIdentity && state.workspaceKey === options.workspaceKey ? state.count : 0
    const restoreLegacy = overlay && !enabled && options
    resetRequests(options?.workspaceKey)
    overlay = next
    configured = options ? { workspaceKey: options.workspaceKey, viewerId: options.viewerId, authzEpoch: options.authzEpoch, baseline: options.baseline } : undefined
    set({ count, workspaceKey: options?.workspaceKey })
    if (restoreLegacy) inboxUnread.schedule(restoreLegacy.workspaceKey, 0)
  },
  overlayEnabled(workspaceKey: string, viewerId?: string) { return overlay?.workspaceKey === workspaceKey && (viewerId === undefined || overlay.viewerId === viewerId) },
  /** Sync v2 forwards recipient frames here before its ordinary business-event path. */
  receive(workspaceKey: string, viewerId: string, event: { type: string; aggregateId?: string; payload?: unknown }) {
    if (overlay?.workspaceKey !== workspaceKey || overlay.viewerId !== viewerId || event.type !== INBOX_STATE_REALTIME_EVENT) return false
    if (event.aggregateId !== viewerId) return true
    if (!validState(event.payload)) { inboxUnread.schedule(workspaceKey, 0); return true }
    applyState(workspaceKey, viewerId, event.payload)
    return true
  },
  apply(workspaceKey: string, viewerId: string, next: InboxNotificationState) { return applyState(workspaceKey, viewerId, next) },
  async refresh(workspaceKey: string) {
    if (configured && configured.workspaceKey !== workspaceKey) return
    if (activeWorkspace !== workspaceKey) resetRequests(workspaceKey)
    if (inflight) { queued = true; return inflight }
    const run = generation
    const version = countVersion
    const scope = overlay?.workspaceKey === workspaceKey ? overlay : undefined
    const local = configured?.baseline !== undefined
    const controller = scope || local ? new AbortController() : undefined
    recoveryAbort = controller
    const response = scope
      ? request<InboxNotificationState>('/api/notifications/state', { headers: { 'X-Workspace-Key': workspaceKey }, signal: controller?.signal }).then(result => {
        if (generation !== run || countVersion !== version || !validState(result)) return
        applyState(workspaceKey, scope.viewerId, result, true)
      })
      : (local ? fetchInboxNotifications('?limit=1', controller?.signal, workspaceKey) : fetchInboxNotifications('?limit=1')).then(result => {
        if (generation === run) retries = 0
        if (generation === run && countVersion === version) set({ count: Math.max(0, result.unreadCount ?? 0), workspaceKey })
      })
    inflight = response
      .catch((error: unknown) => {
        if (generation === run && countVersion === version && !scope && !queued && retries < 2 && (local || isConnectivityError(error))) {
          inboxUnread.schedule(workspaceKey, 8000 * 2 ** retries++, true)
        }
        if (generation !== run || !scope || !error || typeof error !== 'object' || !('status' in error)) return
        if (error.status === 404 || error.status === 405 || error.status === 501) {
          // A server without the negotiated endpoint restores the old path.
          inboxUnread.configure({ workspaceKey, viewerId: scope.viewerId, capabilities: [], authzEpoch: configured?.authzEpoch })
          inboxUnread.schedule(workspaceKey, 0)
        }
      })
      .finally(() => {
        if (generation !== run) return
        recoveryAbort = undefined
        inflight = undefined
        if (queued) { queued = false; void inboxUnread.refresh(workspaceKey) }
      })
    return inflight
  },
  // Direct notices keep the earliest deadline. Other activity may produce a
  // notification, so check after quiet and at least every five seconds while visible.
  schedule(workspaceKey: string, delay: number | 'activity' = 600, retry = false) {
    if (configured && configured.workspaceKey !== workspaceKey) return
    if (activeWorkspace !== workspaceKey) resetRequests(workspaceKey)
    if (!retry) retries = 0
    const now = Date.now()
    const deadline = activity?.deadline ?? now + 5000
    const at = delay === 'activity' ? Math.min(deadline, now + 2000)
      : activity && !retry ? Math.min(due, now + delay) : now + delay
    if ((timer && !activity || retry && activity) && due <= at) return
    if (activity && delay === 'activity' && due === at) return
    clearTimeout(timer)
    activity?.controller.abort()
    const pending = activity = delay === 'activity' ? { deadline, controller: new AbortController() } : undefined
    due = at
    timer = setTimeout(async () => {
      timer = undefined
      if (pending) {
        const { signal } = pending.controller
        if (inflight) await inflight
        if (signal.aborted) return
        if (document.visibilityState === 'hidden') await waitForVisibility(signal).catch(() => undefined)
        if (signal.aborted) return
        activity = undefined
      }
      void inboxUnread.refresh(workspaceKey)
    }, at - now)
  },
  /** What the viewer can open may have changed. */
  accessChanged(workspaceKey: string) {
    if (configured && configured.workspaceKey !== workspaceKey) return
    if (activeWorkspace !== workspaceKey) resetRequests(workspaceKey)
    countWindow.changed(() => inboxUnread.schedule(workspaceKey, 0))
  },
  set(count: number, workspaceKey: string) {
    // Legacy notification pages carry no revision and can finish after a push.
    if (overlay || configured && configured.workspaceKey !== workspaceKey) return
    countVersion++
    set({ count: Math.max(0, count), workspaceKey })
  },
}

/** Paged and local issue lists have no complete notification list. */
export function usesServerInboxCount(snapshot: { issueCollectionPaged?: boolean } | null | undefined, localIssues = false) {
  return Boolean(snapshot?.issueCollectionPaged || localIssues)
}

/** The server's unread count while enabled, undefined otherwise. */
export function useInboxUnread(workspaceKey: string | undefined, enabled: boolean) {
  const count = useInboxUnreadCount(enabled ? workspaceKey : undefined)
  useEffect(() => {
    if (!enabled || !workspaceKey) return
    void inboxUnread.refresh(workspaceKey)
    const refresh = () => inboxUnread.schedule(workspaceKey, 0)
    window.addEventListener('focus', refresh)
    window.addEventListener('online', refresh)
    return () => {
      window.removeEventListener('focus', refresh)
      window.removeEventListener('online', refresh)
    }
  }, [enabled, workspaceKey])
  return count
}

const skipUnreadSubscription = () => () => undefined

export function useInboxUnreadCount(workspaceKey?: string) {
  const count = () => !workspaceKey ? undefined : state.workspaceKey === workspaceKey ? state.count : 0
  return useSyncExternalStore(workspaceKey ? inboxUnread.subscribe : skipUnreadSubscription, count, count)
}
