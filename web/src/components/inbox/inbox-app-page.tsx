import { StatusName } from '@/components/property/status-name'
import { workflowStateName } from '@/lib/team-workflow'
import { useSubscriberPreview } from '@/lib/issue-label-choices'
import { sameJsonValue } from '@/lib/same-json-value'
import { refreshAfterConfirmedWrite } from '@/lib/confirmed-write'
import { workspaceFeatureEnabled } from '@/components/layout/sidebar-customization-state'
import { useEffect, useMemo, useRef, useState } from 'react'
import { useResetOnChange } from '@/hooks/use-reset-on-change'
import { useCurrentTimeMs } from '@/hooks/use-current-time'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { toast } from '@/lib/toast'
import { useRequestEntityUpdates } from '@/lib/entity-updates'
import { ProjectGlyph } from '@/components/views/project-glyph'

import type { ActivityEvent, Attachment, BootstrapData, CodeReview, Initiative, InitiativeUpdate, Issue, IssueRelationType, IssueUpdateInput, Notification, Presence, Project, ProjectUpdate } from '@/types/flow'
import { DetailPane } from '@/components/detail/detail-pane'
import { NoProjectIcon, PriorityIcon, TeamIcon, WorkflowStatusGlyph } from '@/components/issue/issue-icons'
import type { SubIssueInput } from '@/components/issue/sub-issue-editor'
import { useI18n } from '@/i18n/i18n'
import { Button } from '@/components/ui/button'
import { ApiError, batchNotifications, updateInboxNotification, updateUserSettings, type AttachmentUploadOptions } from '@/lib/api'
import { inboxUnread } from '@/lib/inbox-unread'
import {
  InitiativeOverviewInboxView,
  InitiativeUpdatesInboxView,
  ProjectOverviewInboxView,
  ProjectUpdatesInboxView,
  classifyInboxHost,
  notificationTypeMatchesPriorityRules,
} from './hosts'

import { defaultPriorityInboxRuleState, PRIORITY_INBOX_RULES_STORAGE_KEY, readPriorityInboxOverrides, type PriorityInboxRuleId } from './hosts/priority-inbox-settings-metadata'
import { type InboxFilterCondition, type InboxFilterOptions } from './inbox-filter-builder'
import { INBOX_NOTIFICATION_TYPE_OPTIONS, INBOX_REVIEW_STATUS_OPTIONS, normalizeInboxFilters } from './inbox-filter-types'
import { inboxActorOptions, inboxNotificationCategory, matchesInboxFilter as notificationMatchesFilter } from './inbox-filter-model'
import { InboxPage, type InboxPageAdapter } from './inbox-page'
import type { InboxDisplayOptions, InboxTab } from './inbox-page-shell'
import type { InboxNotificationKind, InboxNotificationRowData, InboxSnoozePreset } from './notification-row'
import { resolveSnoozeDate } from './snooze-presets'
import { effectivePulseFrequency, isPulseSummaryNotification, pulseSummaryText, pulseSummaryTitle, type PulseFrequency } from './pulse-summary-model'
import { agentReplyLine, finishedSessionTarget, pointsAtSessionCard } from './agent-reply-notification'
import { PulseSummaryView } from './pulse-summary-view'
import { useStoredState } from '@/hooks/use-stored-state'
import { useInboxDisplayOptions } from './inbox-display-options'
import { usePagedInbox } from './use-paged-inbox'
import { ReviewDraftHost } from '@/components/reviews/review-drafts'
import { EmbeddedReview } from '@/components/reviews/embedded-review'
import { markdownPlainText } from '@/lib/markdown-plain-text'
import { DocumentInboxView } from './hosts/document-inbox-view'
import { ProjectAgentReplyInboxView } from './hosts/project-agent-reply-inbox-view'
import { WorkspaceWelcomeInboxView } from './hosts/workspace-welcome-inbox-view'
import { issuePath } from '@/lib/app-routes'
import { documentNotificationKind, documentNotificationLine, isDocumentNotification, notificationDocument } from './hosts/document-inbox-model'

const priorityRule: Record<string, PriorityInboxRuleId> = {
  assignment: 'assigned-to-you', triage: 'triage-responsibility', activity: 'subscribed-issue-activity', codeReview: 'reviews',
  mention: 'mentions', documentMention: 'mentions', documentCommentMention: 'mentions', codingApproval: 'mentions',
  comment: 'replies', agentReply: 'replies', documentNewComment: 'replies', documentThreadResolved: 'resolved-threads',
  projectUpdateReminder: 'update-reminders', projectUpdateDueReminder: 'update-reminders', documents: 'document-activity',
  updateComment: 'project-updates', updateReaction: 'project-updates', project: 'project-updates', subscriptions: 'subscribed-project-activity',
}

interface InboxProjection extends InboxNotificationRowData {
  occurrenceCount?: number
  issueId: string
  sourceType: 'comment' | 'activity'
  sourceId: string
  notificationType: string
  priorityOverride?: boolean
  actorId: string
  snoozedUntil?: string
  projectId?: string
  /** Teams the notification's issue, project, or initiative belongs to. */
  teamIds?: string[]
  initiativeId?: string
  initiativeIds: string[]
  issuePriority: number
  issueStatusType: string
  reviewId?: string
  reviewStatus?: string
  updateId?: string
  hostKind?: ReturnType<typeof classifyInboxHost>
  /** Document notifications render the document host. */
  documentId?: string
  /** An agent's reply in a project comment thread renders the project thread host. */
  agentReplyProjectId?: string
  /** A finished coding session with a pull request opens that review beside the session's agent panel. */
  sessionId?: string
  sessionReviewId?: string
  welcomeMessage?: string
}

export interface InboxAppPageProps {
  /** The workspace on screen is a cached snapshot: it holds no notifications yet, so the list is loading, not empty. */
  pending?: boolean
  data: BootstrapData
  presence?: Presence[]
  onReload: () => Promise<void> | void
  onOpenIssue: (issue: Issue) => void
  onOpenProject?: (project: Project) => void
  onOpenInitiative?: (initiative: Initiative) => void
  /** `sessionId` opens the review with that coding session's agent panel. */
  onOpenReview?: (review: CodeReview, sessionId?: string) => void
  onOpenSettings?: () => void
  /** Paths from an embedded review page (its issue breadcrumb, open in full page). */
  onNavigate?: (path: string) => void
  onCreateProjectUpdate?: (projectId: string, input: { body: string; health?: Project['health'] }) => Promise<ProjectUpdate | void>
  onCreateInitiativeUpdate?: (initiativeId: string, input: { body: string; health?: Project['health'] }) => Promise<InitiativeUpdate | void>
  onSubscriberChange?: (issue: Issue, subscribed: boolean) => Promise<void> | void
  onUpdateIssue?: (issue: Issue, input: IssueUpdateInput) => Promise<void>
  onDeleteIssue?: (issue: Issue) => Promise<void>
  onCreateRelation?: (issue: Issue, type: IssueRelationType, relatedIssueId: string) => Promise<void>
  onDeleteRelation: (issue: Issue, relationId: string) => Promise<void>
  onCreateSubIssue: (issue: Issue, input: SubIssueInput) => Promise<void>
  onReactIssue: (issue: Issue, emoji: string) => Promise<void>
  onCreateComment: (issue: Issue, body: string, bodyData?: Record<string, unknown>, parentId?: string, creationKey?: string) => Promise<void>
  onEditComment: (issue: Issue, commentId: string, body: string, bodyData?: Record<string, unknown>) => Promise<void>
  onDeleteComment: (issue: Issue, commentId: string) => Promise<void>
  onReactComment: (issue: Issue, commentId: string, emoji: string) => Promise<void>
  onUploadAttachment: (issue: Issue, file: File, options?: AttachmentUploadOptions) => Promise<Attachment | void>
  onDeleteAttachment: (issue: Issue, attachmentId: string) => Promise<void>
  onCopyIssueLink?: (issue: Issue) => Promise<void> | void
  onOpenSidebar?: () => void
  activeTab?: InboxTab
  onTabChange?: (tab: InboxTab) => void
  /** Paged workspaces: load the full issue and its history into the app before showing it. */
  onLoadIssueContext?: (issueId: string) => Promise<void> | void
}

export function InboxAppPage({ data, presence = [], onReload, onOpenIssue, onOpenProject, onOpenInitiative, onOpenReview, onOpenSettings, onNavigate, onCreateProjectUpdate, onCreateInitiativeUpdate, onSubscriberChange, onUpdateIssue, onDeleteIssue, onCreateRelation, onDeleteRelation, onCreateSubIssue, onReactIssue, onCreateComment, onEditComment, onDeleteComment, onReactComment, onUploadAttachment, onDeleteAttachment, onCopyIssueLink, onOpenSidebar, activeTab = 'all', onTabChange, onLoadIssueContext, pending = false }: InboxAppPageProps) {
  const { t } = useI18n()
  const subscribers = useSubscriberPreview()
  // Paged workspaces ship no notifications in the bootstrap: read them from the API.
  const paged = Boolean(data.issueCollectionPaged)
  // Desktop/email notifications link to `/inbox?notification=<id>`.
  const [linkedId, setLinkedId] = useState<string | null>(() => typeof window === 'undefined' ? null : new URL(window.location.href).searchParams.get('notification'))
  const linkedSession = useRef(Boolean(linkedId))
  const [selectedId, setSelectedId] = useState(paged ? null : linkedId)
  const pagedInbox = usePagedInbox({ enabled: paged, workspaceKey: data.workspace.urlKey, viewerId: data.viewer.id, live: data.notifications, loadedIssues: data.issues, selectedId: linkedId, activeId: selectedId })
  const inboxData = useMemo(() => paged ? { ...data, notifications: pagedInbox.notifications, issues: pagedInbox.issues } : data, [data, paged, pagedInbox.issues, pagedInbox.notifications])
  const [changes] = useStoredState(PRIORITY_INBOX_RULES_STORAGE_KEY, {}, 'local', readPriorityInboxOverrides)
  const source = useMemo(() => projectInbox(inboxData, t, changes), [inboxData, t, changes])
  const savedPulseFrequency = effectivePulseFrequency(data)
  const [pulseFrequency, setPulseFrequency] = useState<PulseFrequency>(savedPulseFrequency)
  const [seenPulseFrequency, setSeenPulseFrequency] = useState(savedPulseFrequency)
  if (seenPulseFrequency !== savedPulseFrequency) {
    setSeenPulseFrequency(savedPulseFrequency)
    setPulseFrequency(savedPulseFrequency)
  }
  const changePulseFrequency = async (next: PulseFrequency) => {
    const previous = pulseFrequency
    if (next === previous) return
    setPulseFrequency(next)
    try {
      await updateUserSettings({ pulseSchedule: next })
    } catch {
      setPulseFrequency(previous)
      toast.error(t('Couldn’t update Pulse frequency'))
    }
  }
  const issueById = useMemo(() => new Map(inboxData.issues.map(issue => [issue.id, issue])), [inboxData.issues])
  const [notifications, setNotifications] = useState<InboxProjection[]>(source)
  const selectedProjection = selectedId ? notifications.find(item => item.id === selectedId) : undefined
  // Paged workspaces load the opened notification's project/initiative updates on demand.
  useRequestEntityUpdates('project', [selectedProjection?.projectId])
  useRequestEntityUpdates('initiative', [selectedProjection?.initiativeId ?? (selectedProjection?.hostKind?.startsWith('initiative') ? selectedProjection.sourceId : undefined)])
  // …and the opened issue's full record and history (the list only holds summaries).
  const [opening, setOpening] = useState<{ id: string; issueId: string }>()
  const openingIssue = opening && opening.id === selectedId && !issueById.has(opening.issueId) ? opening.issueId : undefined
  const { waitForSummary } = pagedInbox
  useEffect(() => {
    if (openingIssue) waitForSummary(openingIssue, () => setOpening(undefined))
  }, [openingIssue, pagedInbox.notifications, waitForSummary])
  if (opening && !openingIssue) setOpening(undefined)
  const selectedIssueId = selectedProjection?.issueId || openingIssue
  const selectedIssue = selectedIssueId ? data.issues.find(issue => issue.id === selectedIssueId) : undefined
  const selectedIssueSummary = !selectedIssue || selectedIssue.isSummary
  const version = selectedIssue?.version ?? 0
  const contextScope = JSON.stringify([data.workspace.id, data.workspace.urlKey, data.viewer.id])
  const context = useRef({ scope: contextScope, requests: new Map<string, number | 'pending'>() })
  const [contextReads, setContextReads] = useState(0)
  const contextKey = JSON.stringify([contextScope, selectedIssueId, version, selectedIssueSummary])
  const activeContext = useLatestRef(contextKey)
  const [failedContext, setFailedContext] = useState<{ key: string; missing: boolean }>()
  if (failedContext && failedContext.key !== contextKey) setFailedContext(undefined)
  useEffect(() => {
    if (context.current.scope !== contextScope) context.current = { scope: contextScope, requests: new Map() }
    if (!paged || !selectedIssueId || !onLoadIssueContext || failedContext) return
    const { requests } = context.current
    const requested = requests.get(selectedIssueId)
    if (requested === 'pending') return
    if (!selectedIssueSummary) {
      requests.delete(selectedIssueId)
      return
    }
    if (requested !== undefined && requested >= version) return
    requests.set(selectedIssueId, 'pending')
    void Promise.resolve(onLoadIssueContext(selectedIssueId)).then(() => {
      // A newer summary can win the merge. Check again after the read, once per version.
      requests.set(selectedIssueId, version)
      setContextReads(count => count + 1)
    }).catch(error => {
      requests.delete(selectedIssueId)
      if (activeContext.current === contextKey && context.current.requests === requests) setFailedContext({ key: contextKey, missing: error instanceof ApiError && error.status === 404 })
      else setContextReads(count => count + 1)
    })
  }, [activeContext, contextKey, contextReads, contextScope, failedContext, onLoadIssueContext, paged, selectedIssueId, selectedIssueSummary, version])
  const [displayOptions, setDisplayOptions] = useInboxDisplayOptions()
  const [filters, setFilters] = useState<InboxFilterCondition[]>(readInboxFilters)
  // Opening a notification marks it read. With "unreads only" on it must not vanish from under the open
  // detail (or break J/K navigation from it):, anything opened stays listed until the Inbox is
  // left or the read filter is toggled again.
  const [retained, setRetained] = useState(() => ({ showRead: displayOptions.showRead, ids: new Set<string>() }))
  const retainedIds = retained.showRead === displayOptions.showRead ? retained.ids : NO_RETAINED_IDS
  if (selectedId && !retainedIds.has(selectedId)) setRetained({ showRead: displayOptions.showRead, ids: new Set(retainedIds).add(selectedId) })
  const now = useCurrentTimeMs()
  useResetOnChange([now], () => {
    const rows = notifications.map(row => {
      const timeLabel = relativeTime(row.timestamp, now)
      return timeLabel === row.timeLabel ? row : { ...row, timeLabel }
    })
    if (rows.some((row, index) => row !== notifications[index])) setNotifications(rows)
  })
  const { users, teams, projects, initiatives, workspaceSettings } = inboxData
  const filterOptions = useMemo<InboxFilterOptions>(
    () => buildInboxFilterOptions(notifications, displayOptions, { users, teams, projects, initiatives, workspaceSettings }, retainedIds, now),
    [users, teams, projects, initiatives, workspaceSettings, displayOptions, notifications, retainedIds, now],
  )
  const notificationsRef = useLatestRef(notifications)
  const sourceById = useMemo(() => new Map(source.map(notification => [notification.id, notification])), [source])
  const sourceByIdRef = useLatestRef(sourceById)

  useEffect(() => {
    const url = new URL(window.location.href)
    if (filters.length) url.searchParams.set('filter', encodeInboxFilters(filters))
    else url.searchParams.delete('filter')
    window.history.replaceState(window.history.state, '', url)
    const restore = () => {
      const id = new URL(window.location.href).searchParams.get('notification')
      linkedSession.current = Boolean(id)
      setLinkedId(paged ? id : null)
      setSelectedId(paged ? null : id)
    }
    window.addEventListener('popstate', restore)
    return () => window.removeEventListener('popstate', restore)
  }, [filters, paged])

  useEffect(() => {
    if (linkedId) return
    const url = new URL(window.location.href)
    if (!linkedSession.current) return
    if (selectedId) url.searchParams.set('notification', selectedId)
    else url.searchParams.delete('notification')
    window.history.replaceState(window.history.state, '', url)
  }, [linkedId, selectedId])

  // Until the first paged load lands, keep a `?notification=` selection from a desktop/email link.
  // Paged workspaces fetch notifications directly via GET /api/notifications, so once that authorized
  // read settles (rows, empty, or error), render it even while a cached workspace bootstrap is still pending.
  const listPending = paged
    ? (pagedInbox.loading || !pagedInbox.settled) && !pagedInbox.notifications.length
    : pending
  // The local list follows a fresh source (adjusted while rendering; unset so the first render also reconciles the selection).
  const [syncedSource, setSyncedSource] = useState<{ listPending: boolean; source: InboxProjection[] }>()
  if (syncedSource?.listPending !== listPending || syncedSource.source !== source) {
    setSyncedSource({ listPending, source })
    const prior = new Map(notifications.map(row => [row.id, row]))
    const rows = source.map(row => {
      const previous = prior.get(row.id)
      const next = row.read && previous && previous.occurrenceCount === row.occurrenceCount ? { ...row, timestamp: previous.timestamp, timeLabel: relativeTime(previous.timestamp) } : row
      return previous && sameJsonValue(previous, next) ? previous : next
    })
    if (rows.length !== notifications.length || rows.some((row, index) => row !== notifications[index])) setNotifications(rows)
    if (!listPending) setSelectedId(current => source.some(notification => notification.id === current) ? current : null)
  }

  if (paged && linkedId && !pagedInbox.selecting) {
    setLinkedId(null)
    if (source.some(item => item.id === linkedId)) setSelectedId(linkedId)
    const issueId = pagedInbox.notifications.find(item => item.id === linkedId)?.issueId
    if (issueId && !issueById.has(issueId)) setOpening({ id: linkedId, issueId })
  }

  const { replace: replacePaged, reload: reloadPaged } = pagedInbox
  const adapter = useMemo<InboxPageAdapter>(() => {
    // Paged rows live in the inbox's own list: apply the server's answer there and refresh the badge.
    const applied = (updated: Notification | undefined) => {
      if (!paged) return
      replacePaged(updated)
      inboxUnread.schedule(data.workspace.urlKey, 0)
    }
    const batch = async (action: Parameters<typeof batchNotifications>[0]) => {
      await batchNotifications(action)
      if (paged) { refreshAfterConfirmedWrite(reloadPaged) }
    }
    return {
    setRead: (id, read) => updateInboxNotification(id, { read }).then(updated => () => applied(updated)),
    delete: async id => {
      applied(await updateInboxNotification(id, { deleted: true }))
    },
    snooze: async (id, preset) => {
      const snoozedUntil = resolveSnoozedUntil(preset)
      applied(await updateInboxNotification(id, { snoozedUntil }))
      setNotifications(current => {
        const existing = current.find(notification => notification.id === id) ?? sourceByIdRef.current.get(id)
        return existing ? putProjection(current, { ...existing, snoozedUntil }) : current
      })
    },
    setFavorite: async (id, favorite) => {
      applied(await updateInboxNotification(id, { favorite }))
    },
    markAllRead: async () => {
      const snapshot = notificationsRef.current
      setNotifications(current => current.map(notification => ({ ...notification, read: true })))
      try { await batch('markAllRead') } catch (error) { setNotifications(snapshot); throw error }
    },
    deleteAll: async () => {
      const snapshot = notificationsRef.current
      setNotifications([])
      try { await batch('deleteAll') } catch (error) { setNotifications(snapshot); throw error }
    },
    deleteAllRead: async () => {
      const snapshot = notificationsRef.current
      setNotifications(current => current.filter(notification => !notification.read))
      try { await batch('deleteRead') } catch (error) { setNotifications(snapshot); throw error }
    },
    deleteAllReadCompleted: async () => {
      const completedIssueIds = new Set(inboxData.issues.filter(issue => issue.state.type === 'completed').map(issue => issue.id))
      const snapshot = notificationsRef.current
      setNotifications(current => current.filter(notification => !(notification.read && completedIssueIds.has(notification.issueId))))
      try { await batch('deleteReadCompleted') } catch (error) { setNotifications(snapshot); throw error }
    },
  }
  }, [data.workspace.urlKey, inboxData.issues, notificationsRef, paged, reloadPaged, sourceByIdRef, replacePaged])

  const tabNotifications = useMemo(() => {
    const scope = activeTab === 'all' && displayOptions.priorityInbox ? 'priority' : activeTab
    return notifications.filter(notification => matchesInboxTab(notification, scope))
  }, [activeTab, displayOptions.priorityInbox, notifications])
  useEffect(() => {
    if (listPending) return
    const scope = activeTab === 'all' && displayOptions.priorityInbox ? 'priority' : activeTab
    // The list state lags a fresh source by one render: look the row up in either.
    setSelectedId(current => {
      if (!current) return current
      const projection = tabNotifications.find(notification => notification.id === current) ?? sourceByIdRef.current.get(current)
      return projection && (linkedSession.current || matchesInboxTab(projection, scope)) ? current : null
    })
  }, [activeTab, displayOptions.priorityInbox, listPending, sourceByIdRef, tabNotifications])
  const unreadFirst = displayOptions.showUnreadFirst || displayOptions.unreadGrouping === 'focus'
  const [openedUnread, setOpenedUnread] = useState(NO_RETAINED_IDS)
  if (!unreadFirst && openedUnread.size) setOpenedUnread(NO_RETAINED_IDS)
  const visibleNotifications = useMemo(() => {
    let visible = tabNotifications.filter(notification => {
      if (!displayOptions.showSnoozed && notification.snoozedUntil && new Date(notification.snoozedUntil).getTime() > now) return false
      return (displayOptions.showRead || !notification.read || retainedIds.has(notification.id)) && filters.every(filter => notificationMatchesFilter(notification, filter))
    })
    const read = (row: InboxProjection) => row.read && !openedUnread.has(row.id)
    visible = [...visible].sort((left, right) => {
      if (unreadFirst && read(left) !== read(right)) return read(left) ? 1 : -1
      if (displayOptions.ordering === 'priority') return sortablePriority(left.issuePriority) - sortablePriority(right.issuePriority) || new Date(right.timestamp).getTime() - new Date(left.timestamp).getTime()
      const delta = new Date(right.timestamp).getTime() - new Date(left.timestamp).getTime()
      return displayOptions.ordering === 'newest' ? delta : -delta
    })
    return visible
  }, [displayOptions, filters, now, openedUnread, retainedIds, tabNotifications, unreadFirst])
  const filterHiddenCount = useMemo(() => {
    const withoutFilters = tabNotifications.filter(notification => notificationVisibleForDisplay(notification, displayOptions, retainedIds, now))
    return Math.max(0, withoutFilters.length - withoutFilters.filter(notification => filters.every(filter => notificationMatchesFilter(notification, filter))).length)
  }, [displayOptions, filters, retainedIds, tabNotifications, now])

  const tabCounts = useMemo(() => ({
    priority: notifications.filter(item => matchesInboxTab(item, 'priority') && !item.read && (!item.snoozedUntil || new Date(item.snoozedUntil).getTime() <= now)).length,
    other: notifications.filter(item => matchesInboxTab(item, 'other') && !item.read && (!item.snoozedUntil || new Date(item.snoozedUntil).getTime() <= now)).length,
  }), [notifications, now])

  const updateVisible = (nextVisible: InboxNotificationRowData[]) => {
    const visibleIds = new Set(visibleNotifications.map(item => item.id))
    const nextById = new Map(nextVisible.map(item => [item.id, item as InboxProjection]))
    setNotifications(current => [
      ...current.filter(item => !visibleIds.has(item.id)),
      ...nextVisible.map(item => nextById.get(item.id) as InboxProjection),
    ])
  }

  return <ReviewDraftHost key={contextScope}><InboxPage
    notifications={visibleNotifications}
    selectedId={selectedId}
    onNotificationsChange={updateVisible}
    onSelectedIdChange={id => {
      if (unreadFirst && id && visibleNotifications.some(row => row.id === id && !row.read)) {
        setOpenedUnread(current => new Set(current).add(id))
      }
      setLinkedId(null)
      setSelectedId(id)
    }}
    adapter={adapter}
    displayOptions={displayOptions}
    onDisplayOptionsChange={setDisplayOptions}
    filters={filters}
    filterOptions={filterOptions}
    filterHiddenCount={filterHiddenCount}
    onFiltersChange={setFilters}
    onOpenSidebar={onOpenSidebar}
    onOpenSettings={onOpenSettings}
    onRetryLoad={() => void (paged ? reloadPaged() : onReload())}
    loading={listPending}
    loadError={paged && pagedInbox.refreshFailed && !pagedInbox.notifications.length}
    hasMore={paged && (pagedInbox.hasMore || pagedInbox.refreshFailed)}
    fill={{ scope: JSON.stringify([contextScope, activeTab, displayOptions.priorityInbox, displayOptions.showRead, displayOptions.showSnoozed, filters, changes, visibleNotifications.map(row => row.id)]),
      pages: pagedInbox.pages, failed: pagedInbox.error }}
    loadingMore={paged && pagedInbox.loadingMore}
    onLoadMore={!paged ? undefined : pagedInbox.refreshFailed ? reloadPaged : pagedInbox.loadMore}
    onShowAllNotifications={() => {
      if (activeTab !== 'all') onTabChange?.('all')
      setFilters([])
      setDisplayOptions({ ...displayOptions, priorityInbox: false, showRead: true, showSnoozed: true, showUnreadFirst: false, unreadGrouping: 'none' })
    }}
    onOpenIssue={notification => {
      const projection = notifications.find(item => item.id === notification.id)
      const issue = projection ? issueById.get(projection.issueId) : undefined
      const project = projection?.projectId ? data.projects.find(item => item.id === projection.projectId) : undefined
      const sessionReview = projection?.sessionReviewId ? data.reviews.find(item => item.id === projection.sessionReviewId) : undefined
      if (projection?.sessionId && sessionReview) onOpenReview?.(sessionReview, projection.sessionId)
      else if (issue) onOpenIssue(issue)
      else if (project) onOpenProject?.(project)
      else if (projection?.reviewId) {
        const review = data.reviews.find(item => item.id === projection.reviewId)
        if (review) onOpenReview?.(review)
      }
    }}
    onCopyIdentifier={notification => void copyText(notification.identifier)}
    pulseFrequency={pulseFrequency}
    onPulseFrequencyChange={changePulseFrequency}
    activeTab={activeTab}
    onTabChange={onTabChange}
    tabCounts={tabCounts}
    onCopyLink={notification => {
      const projection = notifications.find(item => item.id === notification.id)
      const issue = projection ? issueById.get(projection.issueId) : undefined
      if (issue && onCopyIssueLink) void onCopyIssueLink(issue)
      else if (notification.href) void copyText(new URL(notification.href, window.location.origin).href)
    }}
    subscribed={notification => {
      const projection = notifications.find(item => item.id === notification.id)
      const issue = projection ? issueById.get(projection.issueId) : undefined
      return Boolean(issue && subscribers(issue).includes(data.viewer.id))
    }}
    onSubscribeChange={onSubscriberChange ? async (notification, subscribed) => {
      const projection = notifications.find(item => item.id === notification.id)
      const issue = projection ? issueById.get(projection.issueId) : undefined
      if (!issue) throw new Error('The source issue is no longer available.')
      await onSubscriberChange(issue, subscribed)
    } : undefined}
    renderDetail={notification => {
      if (openingIssue) return { loading: true, content: null }
      const projection = notifications.find(item => item.id === notification.id)
      const issue = projection ? issueById.get(projection.issueId) : undefined
      const project = projection?.projectId ? data.projects.find(item => item.id === projection.projectId) : undefined
      const initiative = projection?.initiativeId
        ? data.initiatives.find(item => item.id === projection.initiativeId)
        : data.initiatives.find(item => item.id === projection?.sourceId)
      const review = projection?.reviewId ? data.reviews.find(item => item.id === projection.reviewId) : undefined
      const hostKind = projection?.hostKind
        ?? (projection
          ? classifyInboxHost({
              type: projection.notificationType === 'reminder' ? (inboxData.notifications.find(item => item.id === projection.id)?.type ?? projection.notificationType) : (inboxData.notifications.find(item => item.id === projection.id)?.type ?? projection.notificationType),
              projectId: projection.projectId,
              issueId: projection.issueId || undefined,
              sourceType: projection.sourceType,
              sourceId: projection.sourceId,
              identifier: projection.identifier,
            })
          : 'other')

      if (projection?.documentId) {
        const raw = inboxData.notifications.find(item => item.id === projection.id)
        if (raw) return { content: <DocumentInboxView key={raw.id} data={data} notification={raw}/> }
      }

      if (projection?.welcomeMessage !== undefined) {
        return {
          content: <WorkspaceWelcomeInboxView title={projection.title} message={projection.welcomeMessage} />,
          minimalHeader: true,
        }
      }

      if (projection?.agentReplyProjectId && project) {
        const raw = inboxData.notifications.find(item => item.id === projection.id)
        if (raw) return { content: <ProjectAgentReplyInboxView key={raw.id} workspaceKey={data.workspace.urlKey} project={project} notification={raw}/> }
      }

      if (projection?.kind === 'pulse') {
        return {
          content: <PulseSummaryView key={projection.id} notificationId={projection.id} title={projection.title} data={data} onOpenProject={onOpenProject} onOpenInitiative={onOpenInitiative} />,
          fullBleed: true,
        }
      }

      if (hostKind === 'project-updates' && project) {
        const updates = data.projectUpdates?.[project.id] ?? []
        const rawType = inboxData.notifications.find(item => item.id === projection!.id)?.type ?? ''
        return {
          content: (
            <ProjectUpdatesInboxView
              project={project}
              updates={updates}
              viewer={data.viewer}
              initialUpdateId={projection!.updateId ?? (projection!.sourceId && updates.some(item => item.id === projection!.sourceId) ? projection!.sourceId : undefined)}
              promptMode={/prompt|due|reminder/i.test(rawType) || project.health === 'noUpdate'}
              onOpenProject={() => onOpenProject?.(project)}
              onCreateUpdate={onCreateProjectUpdate ? input => onCreateProjectUpdate(project.id, input) : undefined}
            />
          ),
        }
      }

      if (hostKind === 'initiative-updates' && initiative) {
        const updates = data.initiativeUpdates?.[initiative.id] ?? []
        const rawType = inboxData.notifications.find(item => item.id === projection!.id)?.type ?? ''
        return {
          content: (
            <InitiativeUpdatesInboxView
              initiative={initiative}
              updates={updates}
              viewer={data.viewer}
              initialUpdateId={projection!.updateId ?? (projection!.sourceId && updates.some(item => item.id === projection!.sourceId) ? projection!.sourceId : undefined)}
              promptMode={/prompt|due|reminder/i.test(rawType) || initiative.health === 'noUpdate'}
              onOpenInitiative={() => onOpenInitiative?.(initiative)}
              onCreateUpdate={onCreateInitiativeUpdate ? input => onCreateInitiativeUpdate(initiative.id, input) : undefined}
            />
          ),
        }
      }

      if (hostKind === 'project-overview' && project) {
        const updates = data.projectUpdates?.[project.id] ?? []
        return {
          content: (
            <ProjectOverviewInboxView
              project={project}
              teams={data.teams}
              latestUpdate={updates[0]}
              onOpenProject={() => onOpenProject?.(project)}
            />
          ),
        }
      }

      if (hostKind === 'initiative-overview' && initiative) {
        const updates = data.initiativeUpdates?.[initiative.id] ?? []
        return {
          content: (
            <InitiativeOverviewInboxView
              initiative={initiative}
              teams={data.teams}
              projects={data.projects}
              latestUpdate={updates[0]}
              onOpenInitiative={() => onOpenInitiative?.(initiative)}
            />
          ),
        }
      }

      const sessionReview = projection?.sessionReviewId ? data.reviews.find(item => item.id === projection.sessionReviewId) : undefined
      if (projection?.sessionId && sessionReview) {
        const sessionId = projection.sessionId
        return {
          content: <EmbeddedReview key={projection.id} data={data} review={sessionReview} sessionId={sessionId} onReload={async () => { await onReload() }}
            onNavigate={path => onNavigate ? onNavigate(path) : onOpenReview?.(sessionReview, sessionId)} />,
          fullBleed: true,
          chromeless: true,
        }
      }
      if (projection && review && !issue) {
        // A review request (no coding session): the same review page, without the agent panel.
        return {
          content: <EmbeddedReview key={projection.id} data={data} review={review} onReload={async () => { await onReload() }}
            onNavigate={path => onNavigate ? onNavigate(path) : onOpenReview?.(review)} />,
          fullBleed: true,
          chromeless: true,
        }
      }
      // Reminder fallback still uses the compact reminder card when host classification did not claim the row.
      if (projection && project && !issue) return { content: <ProjectReminderDetail overdue={project.health==='noUpdate'} project={project} onOpen={() => onOpenProject?.(project)}/> }
      if (!projection || !issue || failedContext?.missing) return { content: <InboxMissingIssue /> }
      return {
        content: <DetailPane
          key={issue.id}
          descriptionFallback={failedContext && <div className="issue-history-state" role="alert">{t('Could not load issue')}
            <Button variant="ghost" size="sm" onClick={() => setFailedContext(undefined)}>{t('Retry')}</Button>
          </div>}
          issue={issue}
          data={inboxData}
          presence={presence}
          workspacePresence={presence}
          comments={data.comments[issue.id] ?? []}
          activities={data.activities[issue.id] ?? []}
          highlightTarget={{ kind: projection.sourceType, id: projection.sourceId, key: projection.id }}
          embedded
          onClose={() => setSelectedId(null)}
          onNavigateIssue={onOpenIssue}
          onUpdate={input => onUpdateIssue?.(issue, input) ?? Promise.resolve()}
          onDelete={() => onDeleteIssue?.(issue) ?? Promise.resolve()}
          onCreateSubIssue={input => onCreateSubIssue(issue, input)}
          onReactIssue={emoji => onReactIssue(issue, emoji)}
          onComment={(...args) => onCreateComment(issue, ...args)}
          onEditComment={(commentId, body, bodyData) => onEditComment(issue, commentId, body, bodyData)}
          onDeleteComment={commentId => onDeleteComment(issue, commentId)}
          onReactComment={(commentId, emoji) => onReactComment(issue, commentId, emoji)}
          onRelation={(type, relatedIssueId) => onCreateRelation?.(issue, type, relatedIssueId) ?? Promise.resolve()}
          onDeleteRelation={relationId => onDeleteRelation(issue, relationId)}
          onUpload={(file, options) => onUploadAttachment(issue, file, options)}
          onDeleteAttachment={attachmentId => onDeleteAttachment(issue, attachmentId)}
        />,
        fullBleed: true,
        issue,
        issues: inboxData.issues,
        data: inboxData,
        onUpdateIssue: onUpdateIssue ? input => onUpdateIssue(issue, input) : undefined,
        onDeleteIssue: onDeleteIssue ? () => onDeleteIssue(issue) : undefined,
        onCreateRelation: onCreateRelation ? (type, relatedIssueId) => onCreateRelation(issue, type, relatedIssueId) : undefined,
      }
    }}
  /></ReviewDraftHost>
}

function readInboxFilters(): InboxFilterCondition[] {
  if (typeof window === 'undefined') return []
  const raw = new URL(window.location.href).searchParams.get('filter')
  if (!raw) return []
  try {
    const decoded = decodeInboxFilters(raw)
    const allowed = new Set<InboxFilterCondition['property']>(['notificationType', 'from', 'team', 'project', 'initiative', 'issuePriority', 'issueStatusType', 'reviewStatus'])
    const values = Array.isArray(decoded) ? decoded.filter(item => item && allowed.has(item.property) && Array.isArray(item.values)) : []
    return normalizeInboxFilters(values)
  } catch {
    return []
  }
}

function encodeInboxFilters(filters: InboxFilterCondition[]) {
  const bytes = new TextEncoder().encode(JSON.stringify(filters))
  let binary = ''
  for (const byte of bytes) binary += String.fromCharCode(byte)
  return btoa(binary).replaceAll('+', '-').replaceAll('/', '_').replace(/=+$/, '')
}

function decodeInboxFilters(value: string): unknown {
  const normalized = value.replaceAll('-', '+').replaceAll('_', '/')
  const binary = atob(normalized.padEnd(Math.ceil(normalized.length / 4) * 4, '='))
  const bytes = Uint8Array.from(binary, character => character.charCodeAt(0))
  return JSON.parse(new TextDecoder().decode(bytes))
}

function projectInbox(data: BootstrapData, t: (source: string) => string, changes: ReturnType<typeof readPriorityInboxOverrides>): InboxProjection[] {
  const pulseFrequency = effectivePulseFrequency(data)
  const issues = new Map(data.issues.map(issue => [issue.id, issue]))
  // Bootstrap may contain workspace-wide notification history in development
  // mode; Inbox itself is strictly recipient-scoped so every mutation maps to
  // a notification the current viewer can update.
  const rows = data.notifications.filter(notification => notification.recipientId === data.viewer.id).flatMap<InboxProjection>(notification => {
    // Billing/usage alerts are intentionally excluded from Flow's product
    // surface; they belong to the removed commercial account area.
    if (notification.type === 'usageAlert') return []
    if (notification.type === 'welcomeMessage') {
      if (notification.deletedAt || notification.archivedAt) return []
      const content = (data.workspaceSettings.welcomeMessage ?? '').trim()
      return [{
        id: notification.id,
        issueId: '',
        sourceType: 'activity' as const,
        sourceId: notification.sourceId,
        notificationType: inboxNotificationCategory(notification),
        actorId: notification.actor.id,
        actor: notification.actor.displayName,
        actorAvatarUrl: notification.actor.avatarUrl,
        kind: 'generic' as const,
        identifier: '',
        title: data.workspaceSettings.welcomeMessageTitle?.trim() || `Welcome to ${data.workspace.name}`,
        body: markdownPlainText(content.split('\n').find(line => line.trim()) ?? ''),
        welcomeMessage: content,
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        initiativeIds: [],
        issuePriority: 0,
        issueStatusType: 'started' as const,
      }]
    }
    if (notification.reviewId) {
      const review = data.reviews.find(item => item.id === notification.reviewId)
      if (!review || notification.deletedAt || notification.archivedAt) return []
      return [{ id: notification.id, href: `/${data.workspace.urlKey}/review/${review.slugId}`, issueId: '', sourceType: 'activity' as const, sourceId: notification.sourceId, notificationType: 'review', actorId: notification.actor.id, actor: notification.actor.displayName, actorAvatarUrl: notification.actor.avatarUrl, kind: 'review' as const, identifier: `${review.provider}#${review.number}`, title: review.title, body: `${notification.actor.displayName} requested your review`, timeLabel: relativeTime(notification.updatedAt), timestamp: notification.updatedAt, read: Boolean(notification.readAt), favorite: notification.favorite, snoozedUntil: notification.snoozedUntil, initiativeIds: [], issuePriority: 0, issueStatusType: 'started' as const, reviewId: review.id, reviewStatus: review.draft ? 'draft' : review.status }]
    }
    if (isPulseSummaryNotification(notification)) {
      if (notification.deletedAt || notification.archivedAt) return []
      return [{
        id: notification.id,
        issueId: '',
        sourceType: 'activity' as const,
        sourceId: notification.sourceId,
        notificationType: 'pulse',
        actorId: notification.actor.id,
        // Summaries come from Pulse itself, not a person.
        actor: '',
        kind: 'pulse' as const,
        identifier: '',
        title: t(pulseSummaryTitle(notification, pulseFrequency)),
        body: localizePulseText(pulseSummaryText(notification), t),
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        initiativeIds: [],
        issuePriority: 0,
        issueStatusType: 'started' as const,
        hostKind: 'other',
      }]
    }
    if (isDocumentNotification(notification) && !notification.issueId) {
      if (notification.deletedAt || notification.archivedAt) return []
      const document = notificationDocument(data, notification)
      return [{
        id: notification.id,
        issueId: '',
        sourceType: notification.commentId ? 'comment' as const : 'activity' as const,
        sourceId: notification.sourceId,
        notificationType: inboxNotificationCategory(notification),
        actorId: notification.actor.id,
        actor: notification.actor.displayName,
        actorAvatarUrl: notification.actor.avatarUrl,
        kind: documentNotificationKind(notification),
        identifier: notification.type === 'documentReminder' ? t('Reminder') : t('Document'),
        title: document?.title || notification.title || t('Untitled document'),
        body: documentNotificationLine(notification, t),
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        projectId: document?.projectIds[0],
        initiativeIds: [],
        issuePriority: 0,
        issueStatusType: 'started' as const,
        documentId: notification.sourceId,
      }]
    }
    const issue = notification.issueId ? issues.get(notification.issueId) : undefined
    const reminderProject = notification.projectId ? data.projects.find(project => project.id === notification.projectId) : undefined
    // An agent's reply in a project comment thread: one row per thread, like issue threads.
    if (!issue && reminderProject && notification.type === 'agentReply') {
      if (notification.deletedAt || notification.archivedAt) return []
      return [{
        id: notification.id,
        issueId: '',
        sourceType: notification.commentId ? 'comment' as const : 'activity' as const,
        sourceId: notification.commentId ?? notification.sourceId,
        notificationType: inboxNotificationCategory(notification),
        actorId: notification.actor.id,
        actor: notification.actor.displayName,
        actorAvatarUrl: notification.actor.avatarUrl,
        kind: 'comment' as const,
        identifier: t('Project'),
        title: reminderProject.name,
        body: agentReplyLine(notification, t),
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        projectId: reminderProject.id,
        initiativeIds: data.initiatives.filter(initiative => initiative.projectIds.includes(reminderProject.id)).map(initiative => initiative.id),
        issuePriority: 0,
        issueStatusType: 'started' as const,
        hostKind: 'project-overview',
        agentReplyProjectId: reminderProject.id,
      }]
    }
    if (!issue && reminderProject && (/project/i.test(notification.type) || (/^update(Comment|Reaction)$/.test(notification.type) && notification.sourceType !== 'initiativeUpdate')) && !notification.deletedAt && !notification.archivedAt) {
      const hostKind = classifyInboxHost({
        type: notification.type,
        projectId: reminderProject.id,
        sourceType: notification.sourceType,
        sourceId: notification.sourceId,
      })
      const isUpdateHost = hostKind === 'project-updates' || /update/i.test(notification.type)
      return [{
        id: notification.id,
        issueId: '',
        sourceType: 'activity' as const,
        sourceId: notification.sourceId,
        notificationType: isUpdateHost || notification.type.includes('Update') ? 'project' : 'reminder',
        actorId: notification.actor.id,
        actor: notification.actor.displayName,
        actorAvatarUrl: notification.actor.avatarUrl,
        kind: 'project' as const,
        identifier: notification.type === 'projectReminder' ? 'Reminder' : 'Project update',
        title: reminderProject.name,
        // Server-written text (e.g. updateComment / updateReaction: "Ann commented on your update") wins.
        body: notification.text ? notification.text : notification.type === 'projectReminder'
          ? `${notification.actor.displayName} set a reminder`
          : notification.type === 'projectUpdateDueReminder'
            ? 'A project update is due soon'
            : /created|comment|mention|prompt/i.test(notification.type)
              ? `${notification.actor.displayName} shared a project update`
              : 'A project update is overdue',
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        projectId: reminderProject.id,
        initiativeIds: data.initiatives.filter(initiative => initiative.projectIds.includes(reminderProject.id)).map(initiative => initiative.id),
        issuePriority: 0,
        issueStatusType: 'started' as const,
        updateId: notification.sourceType === 'projectUpdate' ? notification.sourceId : undefined,
        hostKind: isUpdateHost ? 'project-updates' : hostKind === 'project-overview' ? 'project-overview' : 'project-updates',
      }]
    }
    // Notifications can target resources that are not represented in the
    // issue bootstrap (documents, loops, customer requests, integrations,
    // and product announcements). Keep them visible instead of silently
    // dropping them from the inbox; the detail surface can still be opened by
    // a future resource-specific handler.
    if (!issue && !reminderProject && !notification.deletedAt && !notification.archivedAt) {
      const initiative = data.initiatives.find(item => item.id === notification.sourceId)
        ?? (notification.sourceType === 'initiative' ? data.initiatives.find(item => item.id === notification.sourceId) : undefined)
        // updateComment / updateReaction on an initiative update name the initiative in the payload.
        ?? (notification.sourceType === 'initiativeUpdate' ? data.initiatives.find(item => item.id === notification.payload?.updates?.[0]?.sourceId) : undefined)
      const hostKind = classifyInboxHost({
        type: notification.type,
        sourceType: notification.sourceType,
        sourceId: notification.sourceId,
      })
      const isInitiative = Boolean(initiative) || /initiative/i.test(notification.type) || notification.sourceType === 'initiative' || notification.sourceType === 'initiativeUpdate'
      return [{
        id: notification.id,
        issueId: '',
        sourceType: 'activity' as const,
        sourceId: notification.sourceId,
        notificationType: inboxNotificationCategory(notification),
        actorId: notification.actor.id,
        actor: notification.actor.displayName,
        actorAvatarUrl: notification.actor.avatarUrl,
        kind: isInitiative ? 'project' as const : 'generic' as const,
        identifier: notification.type === 'initiativeReminder' || notification.type === 'documentReminder' ? 'Reminder' : genericNotificationTitle(notification),
        title: notification.title || initiative?.name || (notification.sourceType === 'document' ? data.documents?.find(item => item.id === notification.sourceId)?.title : undefined) || genericNotificationTitle(notification),
        body: notification.text ? notification.text : notification.type === 'initiativeReminder' || notification.type === 'documentReminder'
          ? `${notification.actor.displayName} set a reminder`
          : /initiativeUpdate/i.test(notification.type)
            ? `${notification.actor.displayName} shared an initiative update`
            : withOccurrence(genericNotificationBody(notification), notification.occurrenceCount, t),
        timeLabel: relativeTime(notification.updatedAt),
        timestamp: notification.updatedAt,
        read: Boolean(notification.readAt),
        favorite: notification.favorite,
        snoozedUntil: notification.snoozedUntil,
        initiativeId: initiative?.id,
        initiativeIds: initiative ? [initiative.id] : [],
        issuePriority: 0,
        issueStatusType: 'started' as const,
        updateId: notification.sourceType === 'initiativeUpdate' ? notification.sourceId : undefined,
        hostKind: isInitiative
          ? (hostKind === 'initiative-overview' ? 'initiative-overview' : 'initiative-updates')
          : hostKind,
      }]
    }
    if (!issue || issue.archivedAt || notification.deletedAt || notification.archivedAt) return []
    const agentReply = notification.type === 'agentReply' ? agentReplyLine(notification, t) : undefined
    const comment = !agentReply && notification.commentId ? (data.comments[issue.id] ?? []).find(item => item.id === notification.commentId) : undefined
    const event = notification.activityId ? (data.activities[issue.id] ?? []).find(item => item.id === notification.activityId) : undefined
    // A delegated session's own row on the issue (no source comment) is anchored like a comment, so opening it scrolls to the session card and outlines it.
    const sessionCard = pointsAtSessionCard(notification)
    const sourceType = notification.commentId || notification.sourceType === 'comment' || sessionCard ? 'comment' : 'activity'
    const sourceId = sourceType === 'comment' ? notification.commentId ?? notification.sourceId : notification.activityId ?? notification.sourceId
    return [{
      id: notification.id,
      issueId: issue.id,
      href: issuePath(data.workspace.urlKey, issue),
      sourceType,
      sourceId,
      notificationType: inboxNotificationCategory(notification, comment ? 'comment' : event ? activityKind(event) : notification.type),
      actorId: notification.actor.id,
      actor: notification.actor.displayName,
      actorAvatarUrl: notification.actor.avatarUrl,
      kind: agentReply && notification.payload?.agentActivity === 'finished' ? 'finished' : agentReply || comment ? 'comment' : event ? activityKind(event) : notificationKind(notification),
      identifier: issue.identifier,
      title: issue.title,
      body: agentReply ?? withOccurrence(comment
        ? `${notification.actor.displayName} ${t('commented: {comment}').replace('{comment}', () => markdownPlainText(comment.body))}`
        : event ? describeActivity(event, issue, data, t) : describeNotification(notification, issue, t), notification.occurrenceCount, t),
      timeLabel: relativeTime(notification.updatedAt),
      timestamp: notification.updatedAt,
      read: Boolean(notification.readAt),
      favorite: notification.favorite,
      snoozedUntil: notification.snoozedUntil,
      projectId: issue.project?.id,
      initiativeIds: issue.project ? data.initiatives.filter(initiative => initiative.projectIds.includes(issue.project!.id)).map(initiative => initiative.id) : [],
      issuePriority: issue.priority,
      issueState: issue.state,
      issueStatusType: issue.state.name.toLowerCase() === 'triage' ? 'triage' : issue.state.name.toLowerCase() === 'duplicate' ? 'duplicate' : issue.state.type,
      ...finishedSessionTarget(data, notification),
    }]
  })
  const overrides = new Map(data.notifications.map(({ id, type, category, sourceType }) =>
    [id, changes[priorityRule[category === 'documents' || (sourceType === 'project' && category === 'subscriptions') ? category : type]]]))
  const occurrences = new Map(data.notifications.map(item => [item.id, item.occurrenceCount]))
  return rows.map(row => ({ ...row, occurrenceCount: occurrences.get(row.id), priorityOverride: overrides.get(row.id), teamIds: inboxRowTeamIds(row, data) }))
}

/** Team membership for the Team filter: the issue's team, the project's teams, or the initiative's teams. */
function inboxRowTeamIds(row: InboxProjection, data: BootstrapData): string[] {
  const ids = new Set<string>()
  const issue = row.issueId ? data.issues.find(item => item.id === row.issueId) : undefined
  const issueTeam = issue?.team?.id
  if (issueTeam) ids.add(issueTeam)
  if (row.projectId) {
    const project = data.projects.find(item => item.id === row.projectId)
    project?.teamIds?.forEach(id => ids.add(id))
  }
  for (const initiativeId of row.initiativeIds ?? []) {
    const initiative = data.initiatives.find(item => item.id === initiativeId)
    if (initiative?.leadTeamId) ids.add(initiative.leadTeamId)
    initiative?.contributingTeamIds?.forEach(id => ids.add(id))
  }
  return [...ids]
}

/** Localizes the server's summary line ("Update from X" / "A, B and N other updates"); source names stay as written. */
function localizePulseText(text: string, t: (source: string) => string) {
  const single = /^Update from (.+)$/.exec(text)
  if (single) return t('Update from {name}').replace('{name}', () => single[1])
  const many = /^(.+) and (\d+) other updates?$/.exec(text)
  if (many) return t(many[2] === '1' ? '{names} and 1 other update' : '{names} and {count} other updates').replace('{names}', () => many[1]).replace('{count}', () => many[2])
  return t(text)
}

function withOccurrence(body: string, count: number, t: (source: string) => string) {
  return count > 1 ? `${body} · ${t('{count} updates').replace('{count}', () => String(count))}` : body
}

function activityKind(event: ActivityEvent): InboxNotificationKind {
  if (event.type.startsWith('comment.')) return 'comment'
  if (event.type === 'issue.updated' && ('assigneeId' in event.metadata || 'assignee' in event.metadata)) return 'assignment'
  if (event.type.startsWith('project.')) return 'project'
  return 'status'
}

function notificationKind(notification: Notification): InboxNotificationKind {
  if (notification.type === 'comment') return 'comment'
  if (notification.type === 'assignment') return 'assignment'
  if (notification.type === 'mention') return 'mention'
  if (notification.type === 'project' || notification.type === 'projectUpdateReminder' || notification.type === 'projectUpdateDueReminder') return 'project'
  return 'status'
}

function describeNotification(notification: Notification, issue: Issue, t: (source: string) => string) {
  if (notification.type === 'assignment') return `${notification.actor.displayName} ${t('assigned the issue to you')}`
  if (notification.type === 'mention') return `${notification.actor.displayName} ${t('mentioned you in {identifier}').replace('{identifier}', () => issue.identifier)}`
  if (notification.type === 'triage') return `New issue in triage from ${notification.actor.displayName}`
  return `${notification.actor.displayName} ${t('updated the issue')}`
}

function genericNotificationTitle(notification: Notification) {
  const type = notification.type.replaceAll(/([a-z])([A-Z])/g, '$1 $2').replaceAll(/[._-]+/g, ' ').trim()
  return type ? type.charAt(0).toUpperCase() + type.slice(1) : 'Notification'
}

function genericNotificationBody(notification: Notification) {
  const actor = notification.actor.displayName || 'Someone'
  const category = notification.category.replaceAll(/([a-z])([A-Z])/g, '$1 $2').replaceAll(/[._-]+/g, ' ').trim()
  return category ? `${actor} sent a ${category} notification` : `${actor} sent a notification`
}

function describeActivity(event: ActivityEvent, issue: Issue, data: BootstrapData, t: (source: string) => string) {
  const actor = event.actor.displayName
  if (event.type === 'issue.created') return `${actor} ${t('created the issue')}`
  if (event.type === 'comment.created') return `${actor} ${t('commented on the issue')}`
  if (event.type === 'comment.updated') return `${actor} ${t('edited a comment')}`
  if (event.type === 'comment.deleted') return `${actor} ${t('deleted a comment')}`
  if (event.type === 'attachment.created') return `${actor} ${t('attached {name}').replace('{name}', () => String(event.metadata.title || t('a file')))}`
  if (event.type === 'attachment.deleted') return `${actor} ${t('removed an attachment')}`
  if (event.type === 'issue.relation_added') return `${actor} ${t('added an issue relation')}`
  if (event.type === 'issue.relation_removed') return `${actor} ${t('removed an issue relation')}`
  if (event.type === 'issue.updated' && event.metadata.assigneeId === data.viewer.id) return `${actor} ${t('assigned the issue to you')}`
  if (event.type === 'issue.updated' && (event.metadata.state || event.metadata.stateId)) {
    const { state, stateId, stateType } = event.metadata
    const recorded = state && stateType ? undefined : data.states.find(item => item.id === stateId)
    const target = state ? { id: stateId, name: state, type: stateType || recorded?.type || '' } : recorded ?? issue.state
    return `${actor} ${t('moved the issue to {state}').replace('{state}', () => workflowStateName(target, t))}`
  }
  if (event.type === 'issue.updated') return `${actor} ${t('updated the issue')}`
  return `${actor} ${event.type.replaceAll('.', ' ').replaceAll('_', ' ')}`
}

function InboxMissingIssue() {
  return <div className="flow-inbox-detail-state flow-inbox-detail-state--error" role="alert"><strong>Issue is no longer available</strong></div>
}


function ProjectReminderDetail({ project, onOpen, overdue }: { project: Project; onOpen: () => void; overdue: boolean }) {
  return <div className="flow-inbox-project-reminder"><header><span style={{ background: project.color }}/><div><small>Project update reminder</small><h2 data-i18n-ignore>{project.name}</h2></div></header><p>{overdue?'This project is missing its scheduled update.':'The next project update is due soon.'} Post an update to reset the cadence and notify subscribers.</p><dl><div><dt>Health</dt><dd>{overdue?'No update':project.health.replace(/([A-Z])/g,' $1')}</dd></div><div><dt>Status</dt><dd><StatusName projectStatus={project.status}/></dd></div>{project.targetDate&&<div><dt>Target date</dt><dd>{project.targetDate}</dd></div>}</dl><button type="button" onClick={onOpen}>Open project</button></div>
}

function relativeTime(value: string, now = Date.now()) {
  const elapsed = Math.max(0, now - new Date(value).getTime())
  const minute = 60_000
  const hour = 60 * minute
  const day = 24 * hour
  if (elapsed < hour) return `${Math.max(1, Math.floor(elapsed / minute))}m`
  if (elapsed < day) return `${Math.floor(elapsed / hour)}h`
  if (elapsed < 30 * day) return `${Math.floor(elapsed / day)}d`
  if (elapsed < 365 * day) return `${Math.floor(elapsed / (30 * day))}mo`
  return `${Math.floor(elapsed / (365 * day))}y`
}

async function copyText(value: string) {
  await navigator.clipboard?.writeText(value)
}

function putProjection(items: InboxProjection[], next: InboxProjection) {
  const index = items.findIndex(item => item.id === next.id)
  if (index < 0) return [...items, next]
  return items.map(item => item.id === next.id ? next : item)
}

function sortablePriority(priority: number) {
  return priority === 0 ? Number.MAX_SAFE_INTEGER : priority
}

const NO_RETAINED_IDS: ReadonlySet<string> = new Set()

function notificationVisibleForDisplay(notification: InboxProjection, display: InboxDisplayOptions, retainedIds: ReadonlySet<string>, now: number) {
  if (!display.showRead && notification.read && !retainedIds.has(notification.id)) return false
  return display.showSnoozed || !notification.snoozedUntil || new Date(notification.snoozedUntil).getTime() <= now
}

/** Priority membership follows LS-0715 rule groups when Priority inbox is on. */
function matchesInboxTab(notification: InboxProjection, tab: InboxTab) {
  if (tab === 'all') return true
  if (notification.priorityOverride !== undefined) return notification.priorityOverride === (tab === 'priority')
  const rules = defaultPriorityInboxRuleState()
  const otherTypes = ['reaction', 'reactions', 'subscription', 'subscriptions', 'pulse', 'apps', 'integration', 'customerRequest', 'customerRequests', 'document', 'documents', 'loop', 'loops', 'system']
  const priority = notificationTypeMatchesPriorityRules(notification.notificationType, notification.kind, rules)
    || (!otherTypes.includes(notification.notificationType)
      && !notificationTypeMatchesPriorityRules(notification.notificationType, notification.kind, rules)
      && ['assignment', 'mention', 'comment', 'finished', 'project'].includes(notification.kind)
      && (rules['assigned-to-you'] || rules['mentions'] || rules['replies'] || rules['project-updates']))
  return tab === 'priority' ? priority : !priority
}

function buildInboxFilterOptions(notifications: InboxProjection[], display: InboxDisplayOptions, data: Pick<BootstrapData, 'users' | 'teams' | 'projects' | 'initiatives' | 'workspaceSettings'>, retainedIds: ReadonlySet<string>, now: number): InboxFilterOptions {
  // Menu counts describe the Inbox collection before user predicates, so a
  // zero-result filter never hides the options needed to change it.
  const candidates = notifications.filter(notification => notificationVisibleForDisplay(notification, display, retainedIds, now))
  const count = (property: InboxFilterCondition['property'], value: string) => candidates.filter(notification => notificationMatchesFilter(notification, {
    id: 'count', property, operator: 'is', values: [{ value, valueLabel: value }],
  })).length
  const statusDefinitions = [
    { id: 'triage', label: 'Triage', type: 'backlog' as const, color: 'var(--inbox-status-triage)' },
    { id: 'backlog', label: 'Backlog', type: 'backlog' as const, color: 'var(--inbox-status-backlog)' },
    { id: 'unstarted', label: 'Unstarted', type: 'unstarted' as const, color: 'var(--inbox-status-unstarted)' },
    { id: 'started', label: 'Started', type: 'started' as const, color: 'var(--inbox-status-started)' },
    { id: 'completed', label: 'Completed', type: 'completed' as const, color: 'var(--inbox-status-completed)' },
    { id: 'canceled', label: 'Canceled', type: 'canceled' as const, color: 'var(--inbox-status-canceled)' },
    { id: 'duplicate', label: 'Duplicate', type: 'canceled' as const, color: 'var(--inbox-status-canceled)' },
  ]

  return {
    notificationType: INBOX_NOTIFICATION_TYPE_OPTIONS.map(option => ({ ...option, count: count('notificationType', option.id) })),
    from: inboxActorOptions(candidates, data.users),
    team: data.teams.map(team => ({ id: team.id, label: team.name, color: team.color, icon: <TeamIcon team={team} size={14}/>, count: count('team', team.id), i18nIgnore: true })),
    project: [
      { id: '__none__', label: 'No project', keywords: 'none empty', icon: <NoProjectIcon size={15} />, count: count('project', '__none__') },
      ...data.projects.map(project => ({ id: project.id, label: project.name, color: project.color, icon: <ProjectGlyph project={project} size={15} />, count: count('project', project.id), i18nIgnore: true })),
    ],
    // Like the reference app, properties with nothing to filter on are left out of the menu.
    initiative: !workspaceFeatureEnabled(data.workspaceSettings?.featureFlags, 'initiatives') || !data.initiatives.length ? [] : [
      { id: '__none__', label: 'No initiative', keywords: 'none empty', icon: <InitiativeGlyph />, count: count('initiative', '__none__') },
      ...data.initiatives.map(initiative => ({ id: initiative.id, label: initiative.name, color: initiative.color, icon: <InitiativeGlyph color={initiative.color} />, count: count('initiative', initiative.id), i18nIgnore: true })),
    ],
    issuePriority: ['No priority', 'Urgent', 'High', 'Medium', 'Low'].map((label, priority) => ({ id: String(priority), label, icon: <PriorityIcon priority={priority} size={15} />, count: count('issuePriority', String(priority)) })),
    issueStatusType: statusDefinitions.map(status => {
      const state = status.id === 'duplicate'
        ? { id: 'duplicate', name: 'Duplicate', type: 'canceled' as const, color: status.color }
        : { id: status.id, name: status.label, type: status.type, color: status.color }
      return { id: status.id, label: status.label, color: status.color, icon: <WorkflowStatusGlyph state={state} size={14} />, count: count('issueStatusType', status.id) }
    }),
    reviewStatus: !notifications.some(notification => notification.kind === 'review') ? [] : INBOX_REVIEW_STATUS_OPTIONS.map(status => ({ id: status.id, label: status.label, color: status.color, count: count('reviewStatus', status.id) })),
  }
}

function InitiativeGlyph({ color = 'currentColor' }: { color?: string }) {
  return <svg width="15" height="15" viewBox="0 0 16 16" fill="none" aria-hidden="true" style={{ color }}><path d="M3 2.25v11.5M4 3h7.25l-1.5 2.25 1.5 2.25H4" stroke="currentColor" strokeWidth="1.4" strokeLinecap="round" strokeLinejoin="round" /></svg>
}

function resolveSnoozedUntil(preset: InboxSnoozePreset): string {
  if (typeof preset === 'object') return preset.snoozedUntil
  return resolveSnoozeDate(new Date(), preset).toISOString()
}
