import type { ReactNode } from 'react'
import { useLayoutEffect, useRef, useState } from 'react'
import { flushSync } from 'react-dom'
import type { BootstrapData, Issue, IssueRelationType, IssueUpdateInput } from '@/types/flow'

import { InboxDetailError, InboxDetailLoading, InboxDetailPreview } from './inbox-detail-preview'
import { InboxListBoundary, InboxListFilteredEmpty } from './inbox-list-state'
import { InboxNotificationList } from './notification-list'
import { InboxPageShell, type InboxDisplayOptions, type InboxTab } from './inbox-page-shell'
import { useInboxController, type InboxPersistenceAdapter } from './inbox-controller'
import type { InboxFilterCondition, InboxFilterOptions } from './inbox-filter-builder'
import type { InboxNotificationRowData } from './notification-row'
import type { PulseFrequency } from './pulse-summary-model'

export interface InboxPageAdapter extends InboxPersistenceAdapter {
  markAllRead: () => Promise<void>
  deleteAll: () => Promise<void>
  deleteAllRead: () => Promise<void>
  deleteAllReadCompleted: () => Promise<void>
}

export interface InboxDetailRenderResult {
  content: ReactNode
  fullBleed?: boolean
  minimalHeader?: boolean
  /** The content brings its own header (an embedded review page), so the inbox detail header is left out. */
  chromeless?: boolean
  loading?: boolean
  error?: boolean
  retry?: () => void
  issue?: Issue
  issues?: Issue[]
  data?: BootstrapData
  onUpdateIssue?: (input: IssueUpdateInput) => Promise<void>
  onDeleteIssue?: () => Promise<void>
  onCreateRelation?: (type: IssueRelationType, relatedIssueId: string) => Promise<void>
}

export interface InboxPageProps {
  notifications: InboxNotificationRowData[]
  selectedId?: string | null
  onNotificationsChange: (notifications: InboxNotificationRowData[]) => void
  onSelectedIdChange: (id: string | null) => void
  adapter: InboxPageAdapter
  displayOptions: InboxDisplayOptions
  onDisplayOptionsChange: (options: InboxDisplayOptions) => void
  filters?: InboxFilterCondition[]
  filterOptions?: InboxFilterOptions
  filterHiddenCount?: number
  onFiltersChange?: (filters: InboxFilterCondition[]) => void
  renderDetail: (notification: InboxNotificationRowData) => InboxDetailRenderResult
  onOpenIssue: (notification: InboxNotificationRowData) => void
  onOpenSidebar?: () => void
  onOpenSettings?: () => void
  onCopyLink?: (notification: InboxNotificationRowData) => void
  onCopyIdentifier?: (notification: InboxNotificationRowData) => void
  /** Pulse summaries: the viewer's effective schedule and the "Pulse frequency" setter. */
  pulseFrequency?: PulseFrequency
  onPulseFrequencyChange?: (frequency: PulseFrequency) => void | Promise<void>
  subscribed?: (notification: InboxNotificationRowData) => boolean
  onSubscribeChange?: (notification: InboxNotificationRowData, subscribed: boolean) => void
  loading?: boolean
  loadError?: boolean
  onRetryLoad: () => void
  onShowAllNotifications?: () => void
  fill?: import('./use-paged-inbox').InboxFill
  hasMore?: boolean
  loadingMore?: boolean
  onLoadMore?: () => void
  activeTab?: InboxTab
  onTabChange?: (tab: InboxTab) => void
  tabCounts?: Partial<Record<InboxTab, number>>
}

export function InboxPage(props: InboxPageProps) {
  const [pageError, setPageError] = useState<string | null>(null)
  const [bulkPending, setBulkPending] = useState<string | null>(null)
  const compositionRef = useRef<HTMLDivElement>(null)
  const controller = useInboxController({
    notifications: props.notifications,
    selectedId: props.selectedId,
    onNotificationsChange: props.onNotificationsChange,
    onSelectedIdChange: props.onSelectedIdChange,
    persistence: props.adapter,
  })
  // Keep the last complete issue in place while the list moves. Selection,
  // read receipts and context requests still follow every arrow immediately.
  const selected = props.notifications.find(notification => notification.id === props.selectedId)
  const [pendingDetail, setPendingDetail] = useState<{ from: string; to: string; pane: ReactNode }>()
  const moving = pendingDetail && pendingDetail.to === selected?.id && selected.issueState &&
    props.notifications.some(row => row.id === pendingDetail.from && row.issueState)
  const recent = useRef(false)
  useLayoutEffect(() => {
    // Measure the pause after the selection paints. Mounting the first
    // issue can itself take longer than the interval between key presses.
    if (pendingDetail && !moving) { setPendingDetail(undefined); return }
    if (!props.selectedId) return
    recent.current = true
    let timer = 0
    let frame = requestAnimationFrame(() => {
      frame = requestAnimationFrame(() => {
        timer = window.setTimeout(() => {
          recent.current = false
          setPendingDetail(undefined)
        }, 120)
      })
    })
    return () => { cancelAnimationFrame(frame); window.clearTimeout(timer) }
  }, [props.selectedId, moving, pendingDetail])
  useLayoutEffect(() => {
    if (!moving) return
    // Switch before shortcut handlers or a pointer interaction reaches the pane.
    const finish = (event: Event) => {
      if (event instanceof KeyboardEvent && (event.key === 'ArrowDown' || event.key === 'ArrowUp')) return
      if (event.type !== 'keydown' && !(event.target instanceof Element && event.target.closest('.flow-inbox-detail'))) return
      flushSync(() => setPendingDetail(undefined))
    }
    const events = ['keydown', 'pointermove', 'pointerdown', 'focusin']
    for (const type of events) window.addEventListener(type, finish, true)
    return () => {
      for (const type of events) window.removeEventListener(type, finish, true)
    }
  }, [moving])
  const detail = selected && !moving ? props.renderDetail(selected) : null
  const mutationError = controller.error?.message ?? pageError
  const closeDetail = () => {
    const id = selected?.id
    controller.actions.close()
    window.requestAnimationFrame(() => {
      if (!id) return
      compositionRef.current?.querySelector<HTMLElement>(`[data-notification-id="${escapeSelector(id)}"] [role="link"]`)?.focus()
    })
  }

  const runPageAction = async (action: string, work: () => Promise<void>) => {
    if (bulkPending) return
    setPageError(null)
    setBulkPending(action)
    try {
      await work()
    } catch (cause) {
      setPageError(cause instanceof Error ? cause.message : 'The Inbox action failed.')
    } finally {
      setBulkPending(null)
    }
  }

  const preview = moving ? pendingDetail.pane : selected && detail ? (
    <InboxDetailPreview
      notification={selected}
      pending={Boolean(controller.pending[selected.id])}
      issue={detail.issue}
      issues={detail.issues}
      data={detail.data}
      fullBleed={detail.fullBleed}
      chromeless={detail.chromeless}
      minimalHeader={detail.minimalHeader}
      subscribed={props.subscribed?.(selected)}
      onBack={closeDetail}
      onOpenIssue={props.onOpenIssue}
      onFavoriteChange={(notification, favorite) => void controller.actions.setFavorite(notification, favorite).catch(() => undefined)}
      onReadChange={(notification, read) => void controller.actions.setRead(notification, read).catch(() => undefined)}
      onSubscribeChange={props.onSubscribeChange}
      onSnooze={(notification, preset) => void controller.actions.snooze(notification, preset).catch(() => undefined)}
      onDelete={notification => void controller.actions.delete(notification).catch(() => undefined)}
      onUpdateIssue={detail.onUpdateIssue}
      onDeleteIssue={detail.onDeleteIssue}
      onCreateRelation={detail.onCreateRelation}
      onCopyLink={props.onCopyLink}
      onCopyIdentifier={props.onCopyIdentifier}
      pulseFrequency={props.pulseFrequency}
      onPulseFrequencyChange={props.onPulseFrequencyChange}
    >
      {detail.loading ? <InboxDetailLoading /> : detail.error ? <InboxDetailError onRetry={detail.retry ?? props.onRetryLoad} /> : detail.content}
    </InboxDetailPreview>
  ) : undefined

  const navigate = (next: InboxNotificationRowData) => {
    setPendingDetail((moving || recent.current) && selected?.issueState && next.issueState && (moving || detail?.issue)
      ? { from: moving ? pendingDetail.from : selected.id, to: next.id, pane: preview }
      : undefined)
    controller.actions.open(next)
  }

  return (
    <div className="flow-framed-workspace flow-inbox-page-composition" ref={compositionRef}>
      <InboxPageShell
        detail={preview}
        unreadCount={props.notifications.filter(notification => !notification.read).length}
        displayOptions={props.displayOptions}
        filters={props.filters}
        filterOptions={props.filterOptions}
        filterHiddenCount={props.filterHiddenCount}
        showFilterFooter={false}
        bulkPending={Boolean(bulkPending)}
        onFiltersChange={props.onFiltersChange}
        onDisplayOptionsChange={props.onDisplayOptionsChange}
        onOpenSidebar={props.onOpenSidebar}
        onOpenSettings={props.onOpenSettings}
        activeTab={props.activeTab}
        onTabChange={props.onTabChange}
        tabCounts={props.tabCounts}
        onDeleteAll={() => void runPageAction('all', props.adapter.deleteAll)}
        onDeleteAllRead={() => void runPageAction('read', props.adapter.deleteAllRead)}
        onDeleteAllReadCompleted={() => void runPageAction('completed', props.adapter.deleteAllReadCompleted)}
        onMarkAllRead={() => void runPageAction('mark-read', props.adapter.markAllRead)}
      >
        {(props.filterHiddenCount ?? 0) > 0 && !props.hasMore && !props.notifications.length ? (
          <InboxListFilteredEmpty hiddenCount={props.filterHiddenCount ?? 0} onClear={() => props.onFiltersChange?.([])} />
        ) : (
          <InboxListBoundary loading={Boolean(props.loading)} error={props.loadError} empty={!props.hasMore && !props.notifications.length} emptyTitle={props.displayOptions.showRead ? 'No notifications' : 'No unreads'} onShowAll={props.onShowAllNotifications} retry={props.onRetryLoad}>
            <InboxNotificationList
              notifications={props.notifications}
              filterHiddenCount={props.filterHiddenCount}
              onClearFilters={() => props.onFiltersChange?.([])}
              selectedId={props.selectedId}
              pending={controller.pending}
              fill={props.fill}
              hasMore={props.hasMore}
              loadingMore={props.loadingMore}
              onLoadMore={props.onLoadMore}
              onOpen={row => { setPendingDetail(undefined); controller.actions.open(row) }}
              onNavigate={navigate}
              onReadChange={(notification, read) => void controller.actions.setRead(notification, read).catch(() => undefined)}
              onDelete={notification => void controller.actions.delete(notification).catch(() => undefined)}
              onSnooze={(notification, preset) => void controller.actions.snooze(notification, preset).catch(() => undefined)}
              onFavoriteChange={(notification, favorite) => void controller.actions.setFavorite(notification, favorite).catch(() => undefined)}
              onCopyLink={props.onCopyLink}
              onCopyIdentifier={props.onCopyIdentifier}
              pulseFrequency={props.pulseFrequency}
              onPulseFrequencyChange={props.onPulseFrequencyChange ? (_, frequency) => props.onPulseFrequencyChange?.(frequency) : undefined}
            />
          </InboxListBoundary>
        )}
      </InboxPageShell>
      {mutationError ? (
        <div className="flow-inbox-mutation-error" role="alert">
          <span>{mutationError}</span>
          {controller.error ? <button type="button" onClick={() => void controller.retry()}>Retry</button> : null}
          <button type="button" aria-label="Dismiss error" onClick={() => { controller.dismissError(); setPageError(null) }}>×</button>
        </div>
      ) : null}
    </div>
  )
}

function escapeSelector(value: string) {
  return globalThis.CSS?.escape ? globalThis.CSS.escape(value) : value.replace(/["\\]/g, '\\$&')
}
