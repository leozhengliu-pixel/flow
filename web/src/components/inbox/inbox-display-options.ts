import { useEffect, useMemo } from 'react'
import { useStoredState } from '@/hooks/use-stored-state'
import type { InboxDisplayOptions } from './inbox-page-shell'

const defaults: InboxDisplayOptions = {
  ordering: 'newest', showSnoozed: false, showRead: true, showUnreadFirst: false, priorityInbox: false, unreadGrouping: 'none',
}

export function useInboxDisplayOptions(legacy?: unknown) {
  const [value, save] = useStoredState<Partial<InboxDisplayOptions> | null>('flow.inbox.display-options', null, 'local')
  const options = useMemo<InboxDisplayOptions>(() => {
    const valid = value && ['newest', 'oldest', 'priority'].includes(value.ordering ?? '') && typeof value.showSnoozed === 'boolean' && typeof value.showRead === 'boolean' && typeof value.showUnreadFirst === 'boolean'
    const priorityInbox = typeof value?.priorityInbox === 'boolean' ? value.priorityInbox : legacy === true
    return { ...defaults, ...(valid ? value : {}), priorityInbox, unreadGrouping: value?.unreadGrouping === 'focus' ? 'focus' : 'none' }
  }, [legacy, value])
  useEffect(() => {
    if (typeof legacy === 'boolean' && typeof value?.priorityInbox !== 'boolean') save(options)
  }, [legacy, options, save, value])
  return [options, save] as const
}
