import { useCallback, useEffect, useMemo, useRef } from 'react'
import { useStoredState } from '@/hooks/use-stored-state'
import { ClientStorage } from '@/lib/client-storage'
import type { InboxDisplayOptions } from './inbox-page-shell'

const defaults: InboxDisplayOptions = {
  ordering: 'newest', showSnoozed: false, showRead: true, showUnreadFirst: false, priorityInbox: false, unreadGrouping: 'none',
}

const displayKey = 'flow.inbox.display-options'
function readDisplay(): Partial<InboxDisplayOptions> {
  const value = ClientStorage.get<Partial<InboxDisplayOptions>>(displayKey)
  const valid = value && ['newest', 'oldest', 'priority'].includes(value.ordering ?? '') && typeof value.showSnoozed === 'boolean' && typeof value.showRead === 'boolean' && typeof value.showUnreadFirst === 'boolean'
  return { ...defaults, ...(valid ? value : {}),
    priorityInbox: typeof value?.priorityInbox === 'boolean' ? value.priorityInbox : undefined,
    unreadGrouping: value?.unreadGrouping === 'focus' ? 'focus' : 'none',
  }
}

export function useInboxDisplayOptions(legacy?: unknown) {
  // Keep only unsaved fields local. Other fields can still follow changes in another tab.
  const pending = useRef<Partial<InboxDisplayOptions>>({})
  const read = useCallback(() => ({ ...readDisplay(), ...pending.current }), [])
  const [value, save] = useStoredState(displayKey, undefined, 'local', read)
  const options = useMemo<InboxDisplayOptions>(() => ({ ...defaults, ...value, priorityInbox: value?.priorityInbox ?? legacy === true }), [legacy, value])
  useEffect(() => {
    if (typeof legacy === 'boolean' && value?.priorityInbox === undefined) {
      const latest = readDisplay()
      save({ ...latest, priorityInbox: latest.priorityInbox ?? legacy })
    }
  }, [legacy, save, value])
  const update = (next: InboxDisplayOptions) => {
    const changes = Object.fromEntries(Object.entries(next).filter(([key, v]) => options[key as keyof InboxDisplayOptions] !== v))
    save({ ...read(), ...changes })
    const stored = ClientStorage.get<Partial<InboxDisplayOptions>>(displayKey)
    pending.current = Object.fromEntries(Object.entries({ ...pending.current, ...changes })
      .filter(([key, v]) => stored?.[key as keyof InboxDisplayOptions] !== v))
  }
  return [options, update] as const
}
