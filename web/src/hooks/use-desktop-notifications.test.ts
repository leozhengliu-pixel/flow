import { describe, expect, it } from 'vitest'

import type { BootstrapData, Notification } from '@/types/flow'
import { desktopNotificationContent } from './use-desktop-notifications'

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
