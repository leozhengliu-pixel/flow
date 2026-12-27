import { useWindowedRows } from '@/hooks/use-windowed-rows'
import { useEffect, useRef } from 'react'
import { useOptionalTranslate } from '@/i18n/i18n'
import { useInboxContinuation, type InboxFill } from './use-paged-inbox'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { Virtuoso, type Components, type VirtuosoHandle } from 'react-virtuoso'

import { InboxNotificationRow, type InboxNotificationRowData, type InboxNotificationRowProps } from './notification-row'

export interface InboxNotificationListProps extends Pick<InboxNotificationRowProps, 'onOpen' | 'onReadChange' | 'onDelete' | 'onSnooze' | 'onFavoriteChange' | 'onCopyLink' | 'onCopyIdentifier' | 'pulseFrequency' | 'onPulseFrequencyChange'> {
  notifications: InboxNotificationRowData[]
  filterHiddenCount?: number
  onClearFilters?: () => void
  selectedId?: string | null
  pending?: Record<string, unknown>
  fill?: InboxFill
  hasMore?: boolean
  loadingMore?: boolean
  onLoadMore?: () => void
}

type InboxListContext = { action?: React.ReactNode; filterHiddenCount: number; loadingMore: boolean; onClearFilters?: () => void }
const INBOX_VIRTUAL_COMPONENTS: Components<InboxNotificationRowData, InboxListContext> = { Header: InboxVirtualHeader, Footer: InboxVirtualFooter }

function InboxVirtualHeader() { return <div aria-hidden style={{ height: 8 }}/> }

function InboxVirtualFooter({ context }: { context: InboxListContext }) {
  return <>{context.action}{context.loadingMore ? <div className="flow-inbox-notification-list__loading" role="status">Loading…</div> : null}{context.filterHiddenCount > 0 ? <InboxFilterNotice hiddenCount={context.filterHiddenCount} onClear={context.onClearFilters} /> : null}</>
}

export function InboxNotificationList({ notifications, selectedId = null, pending, fill, hasMore = false, loadingMore = false, onLoadMore, filterHiddenCount = 0, onClearFilters, ...rowActions }: InboxNotificationListProps) {
  const listRef = useRef<HTMLElement | null>(null)
  const virtuosoRef = useRef<VirtuosoHandle | null>(null)
  const loadingRef = useLatestRef(loadingMore)
  const focusedRowRef = useRef<{ id: string; index: number } | null>(null)
  const { windowed: virtualized, focus } = useWindowedRows(notifications.length > 80)
  const t = useOptionalTranslate()
  const label = useInboxContinuation(listRef, fill, notifications.length, hasMore && !loadingMore ? onLoadMore : undefined)
  const action = label && <div className="flow-inbox-filter-notice"><button type="button" onClick={() => onLoadMore?.()}>{t(label)}</button></div>

  useEffect(() => {
    const list = listRef.current
    if (!list || virtualized || !hasMore || !onLoadMore) return
    const onScroll = () => {
      if (!loadingRef.current && list.scrollHeight - list.scrollTop - list.clientHeight <= 165) onLoadMore()
    }
    list.addEventListener('scroll', onScroll, { passive: true })
    return () => list.removeEventListener('scroll', onScroll)
  }, [hasMore, loadingRef, onLoadMore, virtualized])

  useEffect(() => {
    const focused = focusedRowRef.current
    if (!focused) return
    const current = notifications.findIndex(item => item.id === (selectedId ?? focused.id))
    if (current >= 0 && notifications[current].id === focused.id) { focused.index = current; return }
    const index = current >= 0 ? current : Math.min(focused.index, notifications.length - 1)
    const next = notifications[index]
    if (!next) {
      focusedRowRef.current = null
      return
    }
    focusedRowRef.current = { id: next.id, index }
    if (virtualized) virtuosoRef.current?.scrollToIndex({ index, align: 'center' })
    focusRow(listRef.current, next.id)
  }, [notifications, selectedId, virtualized])

  const moveFocus = (direction: -1 | 1, notification: InboxNotificationRowData) => {
    const current = notifications.findIndex(item => item.id === notification.id)
    if (current < 0) return
    const next = Math.max(0, Math.min(notifications.length - 1, current + direction))
    const target = notifications[next]
    if (!target) return
    focusedRowRef.current = { id: target.id, index: next }
    // Directional navigation carries the active detail to the adjacent row.
    if (next !== current) rowActions.onOpen(target)
    focusRow(listRef.current, target.id)
    if (virtualized) virtuosoRef.current?.scrollToIndex({ index: next, align: 'center' })
  }

  const renderNotification = (notification: InboxNotificationRowData) => <div role="listitem" key={notification.id} data-notification-id={notification.id}
    ref={node => {
      // An offscreen destination takes focus as soon as its row mounts.
      if (node && focusedRowRef.current?.id === notification.id && !node.contains(document.activeElement)) {
        node.querySelector<HTMLElement>('[role="link"]')?.focus()
      }
    }}
    onKeyDownCapture={event => {
      if ((selectedId && selectedId !== notification.id) || (focusedRowRef.current && focusedRowRef.current.id !== notification.id)) {
        event.preventDefault()
        event.stopPropagation()
      }
    }}>
    <InboxNotificationRow
      {...rowActions}
      notification={pending?.[notification.id] === 'open' ? { ...notification, read: true } : notification}
      active={selectedId === notification.id}
      disabled={Boolean(pending?.[notification.id] && pending[notification.id] !== 'open')}
      pending={Boolean(pending?.[notification.id])}
      onMoveFocus={moveFocus}
      onFocus={(focused) => {
        const index = notifications.findIndex(notification => notification.id === focused.id)
        if (selectedId && selectedId !== focused.id && focusedRowRef.current?.id !== focused.id) rowActions.onOpen(focused)
        if (index >= 0) focusedRowRef.current = { id: focused.id, index }
      }}
      onBlur={() => { if (focusedRowRef.current?.id === notification.id) focusedRowRef.current = null }}
    />
  </div>

  if (virtualized) return <Virtuoso {...focus}
    className="flow-inbox-notification-list"
    role="list"
    ref={virtuosoRef}
    scrollerRef={element => { listRef.current = element instanceof HTMLElement ? element : null }}
    data={notifications}
    computeItemKey={(_index, notification) => notification.id}
    components={INBOX_VIRTUAL_COMPONENTS}
    context={{ action, filterHiddenCount, loadingMore, onClearFilters }}
    increaseViewportBy={{ top: 220, bottom: 550 }}
    itemContent={(_index, notification) => renderNotification(notification)}
    endReached={() => { if (hasMore && !loadingRef.current) onLoadMore?.() }}
  />

  // A short list cannot emit scroll events after the automatic page limit.
  const resume = (list: HTMLElement) => {
    if (hasMore && !loadingMore && list.scrollHeight <= list.clientHeight) onLoadMore?.()
  }
  return (
    <div {...focus} className="flow-inbox-notification-list" role="list" ref={element => { listRef.current = element }}
      onWheel={event => { if (event.deltaY > 0) resume(event.currentTarget) }} onTouchMove={event => resume(event.currentTarget)}>
      {notifications.map(renderNotification)}
      {action}
      {loadingMore ? <div className="flow-inbox-notification-list__loading" role="status">Loading…</div> : null}
      {filterHiddenCount > 0 && notifications.length > 0 ? <InboxFilterNotice hiddenCount={filterHiddenCount} onClear={onClearFilters} /> : null}
    </div>
  )
}

function InboxFilterNotice({ hiddenCount, onClear }: { hiddenCount: number; onClear?: () => void }) {
  return <div className="flow-inbox-filter-notice" role="status">
    <div><span className="flow-inbox-filter-notice__count">{hiddenCount} {hiddenCount === 1 ? 'notification' : 'notifications'}</span><span> hidden by filters</span></div>
    {onClear ? <button type="button" onClick={onClear}>Clear Filters <span aria-hidden="true">×</span></button> : null}
  </div>
}

function focusRow(list: HTMLElement | null, id: string) {
  list?.querySelector<HTMLElement>(`[data-notification-id="${cssEscape(id)}"] [role="link"]`)?.focus()
}

function cssEscape(value: string) {
  return globalThis.CSS?.escape ? globalThis.CSS.escape(value) : value.replace(/["\\]/g, '\\$&')
}
