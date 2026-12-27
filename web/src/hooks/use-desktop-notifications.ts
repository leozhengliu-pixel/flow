import { useEffect } from 'react'

import { effectivePulseFrequency, isPulseSummaryNotification, pulseSummaryText, pulseSummaryTitle } from '@/components/inbox/pulse-summary-model'

import { acknowledgeDesktopNotifications, fetchInboxNotifications, listIssueRecords } from '@/lib/api'
import { pointsAtSessionCard } from '@/components/inbox/agent-reply-notification'
import { inboxPath, issuePath } from '@/lib/app-routes'
import { INBOX_ACTIVITY_EVENT, INBOX_STATE_EVENT, type InboxStateActivity } from '@/lib/inbox-unread'
import type { BootstrapData, Issue, Notification as FlowNotification } from '@/types/flow'
import { markdownPlainText } from '@/lib/markdown-plain-text'
import { playNotificationSound } from '@/lib/notification-sound'
import { useLatestRef } from './use-latest-ref'

export function useDesktopNotifications(data: BootstrapData | null) {
  const latest = useLatestRef(data)
  const workspaceKey = data?.workspace.urlKey
  const viewerId = data?.viewer.id
  const enabled = Boolean(viewerId && data?.notificationPreferences?.[viewerId]?.desktop.enabled)
  const paged = Boolean(data?.issueCollectionPaged)

  useEffect(() => {
    if (!paged || !enabled || !workspaceKey || !viewerId || !('Notification' in window)) return
    const abort = new AbortController()
    let busy = false
    let queued = false
    const refresh = async () => {
      if (Notification.permission !== 'granted' || abort.signal.aborted) return
      if (busy) { queued = true; return }
      busy = true
      try {
        let cursor: string | undefined
        do {
          const params = new URLSearchParams({ pendingDesktop: 'true', includeArchived: 'true', includeSnoozed: 'true', limit: '50' })
          if (cursor) params.set('cursor', cursor)
          const page = await fetchInboxNotifications(`?${params}`, abort.signal, workspaceKey)
          const ids = [...new Set(page.notifications.flatMap(item => item.issueId ? [item.issueId] : []))]
          const issues = ids.length ? await listIssueRecords({ archived: 'all', limit: ids.length, filter: { field: 'id', values: ids } }, abort.signal, workspaceKey) : undefined
          const current = latest.current
          if (abort.signal.aborted || current?.viewer.id !== viewerId || current.workspace.urlKey !== workspaceKey) return
          const issueById = new Map(issues?.items.map(issue => [issue.id, issue]))
          let played = false
          for (const source of page.notifications) {
            played = showDesktopNotification(current, source, issueById.get(source.issueId ?? ''), `flow:desktop-notification:${source.id}`) || played
          }
          if (played && current.notificationPreferences?.[viewerId]?.soundEnabled) void playNotificationSound()
          if (page.notifications.length) await acknowledgeDesktopNotifications(page.notifications.map(item => item.id), workspaceKey)
          if (page.nextCursor === cursor) break
          cursor = page.hasMore ? page.nextCursor : undefined
        } while (cursor && !abort.signal.aborted)
      } catch { /* Realtime activity or window focus retries. */ }
      finally {
        busy = false
        if (queued) { queued = false; void refresh() }
      }
    }
    const onActivity = () => { void refresh() }
    const onState = (event: Event) => {
      const detail = (event as CustomEvent<InboxStateActivity>).detail
      if (detail?.workspaceKey === workspaceKey && detail.viewerId === viewerId) onActivity()
    }
    window.addEventListener(INBOX_ACTIVITY_EVENT, onActivity)
    window.addEventListener(INBOX_STATE_EVENT, onState)
    window.addEventListener('focus', onActivity)
    onActivity()
    return () => {
      abort.abort()
      window.removeEventListener(INBOX_ACTIVITY_EVENT, onActivity)
      window.removeEventListener(INBOX_STATE_EVENT, onState)
      window.removeEventListener('focus', onActivity)
    }
  }, [enabled, latest, paged, viewerId, workspaceKey])

  useEffect(() => {
    if (!data || data.issueCollectionPaged || !('Notification' in window) || Notification.permission !== 'granted') return
    const preferences = data.notificationPreferences?.[data.viewer.id]
    if (!preferences?.desktop.enabled) return
    const pending = (data.notificationDeliveries ?? []).filter(item => item.channel === 'desktop' && item.status === 'pending' && item.recipientId === data.viewer.id)
    const delivered: string[] = []
    for (const delivery of pending) {
      const source = data.notifications.find(item => item.id === delivery.notificationId)
      const issue = source ? data.issues.find(item => item.id === source.issueId) : undefined
      if (!source) continue
      if (showDesktopNotification(data, source, issue, `flow:desktop-delivery:${delivery.id}`)) delivered.push(source.id)
    }
    if (delivered.length) {
      if (preferences.soundEnabled) void playNotificationSound()
      void acknowledgeDesktopNotifications(delivered)
    }
  }, [data])
}

export function desktopInboxLink(workspace: string, id: string) {
  return `${inboxPath(workspace)}?notification=${encodeURIComponent(id)}`
}

function showDesktopNotification(data: BootstrapData, source: FlowNotification, issue: Issue | undefined, marker: string) {
  if (localStorage.getItem(marker)) return false
  const content = desktopNotificationContent(data, source, issue)
  const notification = new Notification(content.title, { body: content.body, tag: source.groupKey || source.id })
  localStorage.setItem(marker, new Date().toISOString())
  notification.onclick = () => {
    const workspace = data.workspace.urlKey
    const comment = source.commentId || (pointsAtSessionCard(source) ? source.sourceId : undefined)
    const anchor = comment ? `#comment-${encodeURIComponent(comment)}`
      : source.activityId ? `#activity-${encodeURIComponent(source.activityId)}` : ''
    window.focus()
    window.location.assign(issue ? `${issuePath(workspace, issue)}${anchor}` : desktopInboxLink(workspace, source.id))
    notification.close()
  }
  return true
}

/** Title and body of a desktop notification; Pulse summaries read "Daily Pulse" / "Update from …". */
export function desktopNotificationContent(data: BootstrapData, source: FlowNotification, issue?: Issue) {
  if (isPulseSummaryNotification(source)) {
    return { title: pulseSummaryTitle(source, effectivePulseFrequency(data)), body: markdownPlainText(pulseSummaryText(source)) }
  }
  // Server-written copy (update comments/reactions and other non-issue notifications).
  if (!issue && (source.title || source.text)) return { title: source.title || data.workspace.name, body: markdownPlainText(source.text) }
  // An agent's reply in a thread carries its own line ("Flow replied: …"); the app's project update reminders read as in the Inbox.
  const body = source.type === 'projectUpdateReminder' ? 'A project update is overdue' : source.type === 'projectUpdateDueReminder' ? 'A project update is due soon' : source.type === 'agentReply' && source.text ? markdownPlainText(source.text) : source.type === 'assignment' ? `${source.actor.displayName} assigned this issue to you` : source.type === 'mention' ? `${source.actor.displayName} mentioned you` : source.type === 'comment' ? `${source.actor.displayName} commented on this issue` : `${source.actor.displayName} updated this issue`
  const project = data.projects.find(item=>item.id===source.projectId)
  return { title: issue ? `${issue.identifier} ${issue.title}` : project?.name ?? data.workspace.name, body }
}
