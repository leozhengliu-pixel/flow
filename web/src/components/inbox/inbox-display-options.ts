import type { InboxDisplayOptions } from './inbox-page-shell'

const initialDisplayOptions: InboxDisplayOptions = {
  ordering: 'newest',
  showSnoozed: false, showRead: true, showUnreadFirst: false,
  priorityInbox: false,
  unreadGrouping: 'none',
}

export function readInboxDisplayOptions(): InboxDisplayOptions {
  if (typeof window === 'undefined') return initialDisplayOptions
  try {
    const value = JSON.parse(window.localStorage.getItem('flow.inbox.display-options') ?? '') as Partial<InboxDisplayOptions>
    if ((value.ordering === 'newest' || value.ordering === 'oldest' || value.ordering === 'priority') && typeof value.showSnoozed === 'boolean' && typeof value.showRead === 'boolean' && typeof value.showUnreadFirst === 'boolean') {
      return { ...initialDisplayOptions, ...value, priorityInbox: value.priorityInbox === true, unreadGrouping: value.unreadGrouping === 'focus' ? 'focus' : 'none' }
    }
  } catch {
    // Keep the known-good defaults when an older or malformed preference exists.
  }
  return initialDisplayOptions
}
