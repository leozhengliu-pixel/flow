import { InboxUpdates, useInboxUpdates } from './hosts/base-update-inbox-view'
import type { ReactNode } from 'react'
import { useRef, useState } from 'react'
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
  const updates = useInboxUpdates()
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
  const selected = props.notifications.find(notification => notification.id === props.selectedId)
  const detail = selected ? props.renderDetail(selected) : null
  const mutationError = controller.error?.message ?? pageError
  const closeDetail = () => {
    const id = selected?.id
    controller.actions.close()
    window.requestAnimationFrame(() => {
      if (!id || document.activeElement !== document.body) return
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

  const preview = selected && detail ? (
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
      {detail.loading ? <InboxDetailLoading /> : detail.error ? <InboxDetailError onRetry={detail.retry ?? props.onRetryLoad} /> : <InboxUpdates value={updates}>{detail.content}</InboxUpdates>}
    </InboxDetailPreview>
  ) : undefined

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
              onOpen={controller.actions.open}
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
