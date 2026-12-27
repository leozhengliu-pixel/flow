import { useEffect, useMemo } from 'react'
import { useStoredState } from '@/hooks/use-stored-state'
import { ClientStorage } from '@/lib/client-storage'
import type { InboxDisplayOptions } from './inbox-page-shell'

const defaults: InboxDisplayOptions = {
  ordering: 'newest', showSnoozed: false, showRead: true, showUnreadFirst: false, priorityInbox: false, unreadGrouping: 'none',
}

const displayKey = 'flow.inbox.display-options'
const readDisplay = () => ClientStorage.get<Partial<InboxDisplayOptions>>(displayKey)
export function useInboxDisplayOptions(legacy?: unknown) {
  const [value, save] = useStoredState(displayKey, undefined, 'local', readDisplay)
  const options = useMemo<InboxDisplayOptions>(() => {
    const valid = value && ['newest', 'oldest', 'priority'].includes(value.ordering ?? '') && typeof value.showSnoozed === 'boolean' && typeof value.showRead === 'boolean' && typeof value.showUnreadFirst === 'boolean'
    const priorityInbox = typeof value?.priorityInbox === 'boolean' ? value.priorityInbox : legacy === true
    return { ...defaults, ...(valid ? value : {}), priorityInbox, unreadGrouping: value?.unreadGrouping === 'focus' ? 'focus' : 'none' }
  }, [legacy, value])
  useEffect(() => {
    if (typeof legacy === 'boolean' && value?.priorityInbox === undefined) save({ ...options, ...readDisplay() })
  }, [legacy, options, save, value])
  const update = (next: InboxDisplayOptions) => {
    const changes = Object.fromEntries(Object.entries(next).filter(([key, v]) => options[key as keyof InboxDisplayOptions] !== v))
    const { priorityInbox: _priority, ...other } = defaults
    save({ ...other, ...readDisplay(), ...changes })
  }
  return [options, update] as const
}
