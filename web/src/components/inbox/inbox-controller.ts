import { currentWorkspaceKey, currentWriteSession, sessionWrite } from '@/lib/api-client'
import { createContext, useCallback, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useLatestRef } from '@/hooks/use-latest-ref'

import type { InboxNotificationRowData, InboxSnoozePreset } from './notification-row'
import type { BaseUpdateItem } from './hosts/base-update-inbox-view'
export type UpdateForm = { posted?: BaseUpdateItem[]; draft?: { body: string; health: BaseUpdateItem['health'] }; composing?: boolean; saving?: boolean }
export const useInboxUpdates = () => useState<Record<string, UpdateForm>>({})
export const InboxUpdates = createContext<ReturnType<typeof useInboxUpdates> | null>(null)
export type InboxMutationKind = 'open' | 'read' | 'delete' | 'snooze' | 'favorite'

export interface InboxPersistenceAdapter {
  setRead: (id: string, read: boolean) => Promise<void | (() => void)>
  delete: (id: string) => Promise<void>
  snooze: (id: string, preset: InboxSnoozePreset) => Promise<void>
  setFavorite: (id: string, favorite: boolean) => Promise<void>
}

export interface InboxMutationError {
  id: string
  kind: InboxMutationKind
  message: string
}

export interface InboxControllerOptions {
  notifications: InboxNotificationRowData[]
  selectedId?: string | null
  onNotificationsChange: (notifications: InboxNotificationRowData[]) => void
  onSelectedIdChange: (id: string | null) => void
  persistence: InboxPersistenceAdapter
}

export function useInboxController(options: InboxControllerOptions) {
  const { notifications, selectedId = null, onNotificationsChange, onSelectedIdChange, persistence } = options
  const [pending, setPending] = useState<Record<string, InboxMutationKind | undefined>>({})
  const [error, setError] = useState<InboxMutationError | null>(null)
  const retryRef = useRef<null | (() => Promise<void>)>(null)
  const writes = useRef(new Map<string, ReturnType<InboxPersistenceAdapter['setRead']>>())
  const updates = useInboxUpdates(), [, setForms] = updates
  useLayoutEffect(() => {
    const session = currentWriteSession(), clear = () => setForms({})
    session.addEventListener('abort', clear)
    const queue = writes.current
    return () => { session.removeEventListener('abort', clear); queue.clear() }
  }, [setForms])
  const selection = useLatestRef(selectedId)
  const latestRef = useLatestRef(notifications)

  const commit = useCallback((items: InboxNotificationRowData[]) => {
    latestRef.current = items
    onNotificationsChange(items)
  }, [latestRef, onNotificationsChange])

  const setPendingFor = useCallback((id: string, kind?: InboxMutationKind) => {
    setPending((current) => {
      if (kind) return { ...current, [id]: kind }
      const { [id]: _completed, ...remaining } = current
      return remaining
    })
  }, [])

  const run = useCallback(async (
    id: string,
    kind: InboxMutationKind,
    optimistic: (items: InboxNotificationRowData[]) => InboxNotificationRowData[],
    rollback: (items: InboxNotificationRowData[]) => InboxNotificationRowData[],
    persist: () => ReturnType<InboxPersistenceAdapter['setRead']>,
  ) => {
    const session = currentWriteSession()
    const workspace = currentWorkspaceKey()
    const previousSelected = selectedId
    setPendingFor(id, kind)
    setError(null)
    commit(optimistic(latestRef.current))

    let receiptFailed = false
    const attempt = async () => {
      if ((kind === 'delete' || kind === 'snooze') && selection.current === id) onSelectedIdChange(null)
      const prior = writes.current.get(id)
      const send = sessionWrite(() => writes.current.has(id) && currentWorkspaceKey() === workspace ? persist() : Promise.resolve(), session)
      const write = prior ? prior.then(send, () => { receiptFailed = true; return send() }) : persist()
      writes.current.set(id, write)
      try {
        const apply = await write
        if (session.aborted || writes.current.get(id) !== write) return
        apply?.()
        retryRef.current = null
        setError(null)
      } catch (cause) {
        if (session.aborted || writes.current.get(id) !== write) return
        const restored = rollback(latestRef.current)
        commit(receiptFailed ? patchItem(restored, id, { read: false }) : restored)
        if (previousSelected === id && !selection.current && (kind === 'delete' || kind === 'snooze')) onSelectedIdChange(id)
        const nextError = {
          id,
          kind,
          message: cause instanceof Error ? cause.message : 'The notification update failed.',
        }
        setError(nextError)
        retryRef.current = async () => {
          setPendingFor(id, kind)
          commit(optimistic(latestRef.current))
          await attempt()
        }
        throw cause
      } finally {
        if (writes.current.get(id) === write) { writes.current.delete(id); setPendingFor(id) }
      }
    }
    await attempt()
  }, [commit, latestRef, onSelectedIdChange, selectedId, selection, setPendingFor])

  const actions = useMemo(() => ({
    open: (notification: InboxNotificationRowData) => {
      onSelectedIdChange(notification.id)
      if (!notification.read && !writes.current.has(notification.id)) {
        void run(notification.id, 'open', items => patchItem(items, notification.id, { read: true }), items => patchItem(items, notification.id, { read: notification.read }), () => persistence.setRead(notification.id, true)).catch(() => undefined)
      }
    },
    close: () => onSelectedIdChange(null),
    setRead: (notification: InboxNotificationRowData, read: boolean) => run(notification.id, 'read', items => patchItem(items, notification.id, { read }), items => patchItem(items, notification.id, { read: notification.read }), () => persistence.setRead(notification.id, read)),
    delete: (notification: InboxNotificationRowData) => run(notification.id, 'delete', items => items.filter(item => item.id !== notification.id), items => restoreItem(items, notification, notifications.findIndex(item => item.id === notification.id)), async () => {
      await persistence.delete(notification.id)
    }),
    snooze: (notification: InboxNotificationRowData, preset: InboxSnoozePreset) => run(notification.id, 'snooze', items => items.filter(item => item.id !== notification.id), items => restoreItem(items, notification, notifications.findIndex(item => item.id === notification.id)), async () => {
      await persistence.snooze(notification.id, preset)
    }),
    setFavorite: (notification: InboxNotificationRowData, favorite: boolean) => run(notification.id, 'favorite', items => patchItem(items, notification.id, { favorite }), items => patchItem(items, notification.id, { favorite: notification.favorite }), () => persistence.setFavorite(notification.id, favorite)),
  }), [notifications, onSelectedIdChange, persistence, run])

  return {
    updates,
    actions,
    error,
    pending,
    retry: async () => {
      const retry = retryRef.current
      if (!retry) return
      setError(null)
      await retry().catch(() => undefined)
    },
    dismissError: () => setError(null),
  }
}

function patchItem(items: InboxNotificationRowData[], id: string, patch: Partial<InboxNotificationRowData>) {
  return items.map(item => item.id === id ? { ...item, ...patch } : item)
}

function restoreItem(items: InboxNotificationRowData[], item: InboxNotificationRowData, originalIndex: number) {
  if (items.some(candidate => candidate.id === item.id)) return items
  const next = [...items]
  next.splice(Math.max(0, Math.min(originalIndex, next.length)), 0, item)
  return next
}
