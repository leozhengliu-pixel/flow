import { renderHook } from "@testing-library/react"
import { makeBootstrap } from "@/test/fixtures"
import { parseAppRoute } from "@/lib/app-routes"
import { activityTargetFromHash } from "@/components/activity/activity-highlight"
import { describe, expect, it, onTestFinished, vi } from 'vitest'

import type { BootstrapData, Notification } from '@/types/flow'
import { desktopNotificationContent, useDesktopNotifications } from './use-desktop-notifications'

describe('desktopNotificationContent', () => {
  const data = { workspace: { name: 'Acme' }, projects: [{ id: 'project-1', name: 'Launch' }] } as unknown as BootstrapData
  const reminder = (type: string, projectId = 'project-1') => ({ id: 'n1', type, projectId, actor: { displayName: 'Ann' } }) as unknown as Notification

  it('names the project and says why it reminds, like the Inbox', () => {
    expect(desktopNotificationContent(data, reminder('projectUpdateReminder'))).toEqual({ title: 'Launch', body: 'A project update is overdue' })
    expect(desktopNotificationContent(data, reminder('projectUpdateDueReminder'))).toEqual({ title: 'Launch', body: 'A project update is due soon' })
  })

  it('does not name a project the reader cannot open', () => {
    expect(desktopNotificationContent(data, reminder('projectUpdateReminder', 'hidden')).title).toBe('Acme')
  })
})

it.each([
  [{ type: 'mention', commentId: 'c1' }, 'comment', 'c1'],
  [{ type: 'status', activityId: 'a1' }, 'activity', 'a1'],
  [{ type: 'agentReply', sourceType: 'agentSession', sourceId: 's1' }, 'comment', 's1'],
] as const)('opens the source of a desktop %j notification', (source, kind, id) => {
  const data = makeBootstrap()
  const issue = data.issues[0]
  const marker = 'flow:desktop-delivery:' + id
  let click!: () => void
  class Notice {
    static permission = 'granted'
    set onclick(handler: () => void) { click = handler }
    close() {}
  }
  const assign = vi.fn()
  vi.stubGlobal('Notification', Notice)
  vi.stubGlobal('window', Object.create(window, {
    location: { value: { assign } }, focus: { value: vi.fn() }, Notification: { value: Notice },
  }))

  onTestFinished(() => { vi.unstubAllGlobals(); localStorage.removeItem(marker) })
  renderHook(() => useDesktopNotifications({
    ...data, issueCollectionPaged: false,
    notificationPreferences: { [data.viewer.id]: { desktop: { enabled: true } } },
    notifications: [{ id, issueId: issue.id, actor: data.viewer, ...source }],
    notificationDeliveries: [{ id, notificationId: id, recipientId: data.viewer.id, channel: 'desktop', status: 'pending' }],
  } as unknown as BootstrapData))
  click()
  const url = new URL(assign.mock.calls[0][0], location.origin)
  expect(parseAppRoute(url.pathname)).toMatchObject({ kind: 'issue', identifier: issue.identifier })
  expect(activityTargetFromHash(url.hash)).toMatchObject({ kind, id })
})
vi.mock('@/lib/api', () => ({ acknowledgeDesktopNotifications: vi.fn() }))
