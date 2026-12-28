import { afterEach, describe, expect, it, vi } from 'vitest'
import { fetchInboxNotifications } from '@/lib/api'
import { inboxAccessChanged, inboxRealtimeRelevant, inboxUnread } from './inbox-unread'

vi.mock('@/lib/api', () => ({ fetchInboxNotifications: vi.fn(async () => ({ notifications: [], unreadCount: 4 })) }))

afterEach(() => { vi.useRealTimers() })

describe('inbox unread (paged workspaces)', () => {
  it('refreshes on notification events and on activity by others, not on presence or own changes', () => {
    expect(inboxRealtimeRelevant({ type: 'notification.read', actorId: 'me' }, 'me')).toBe(true)
    expect(inboxRealtimeRelevant({ type: 'notifications.batch_updated', actorId: 'me' }, 'me')).toBe(true)
    expect(inboxRealtimeRelevant({ type: 'comment.created', actorId: 'other' }, 'me')).toBe(true)
    expect(inboxRealtimeRelevant({ type: 'pulse.summary_scheduled', actorId: '' }, 'me')).toBe(true)
    expect(inboxRealtimeRelevant({ type: 'comment.created', actorId: 'me' }, 'me')).toBe(false)
    expect(inboxRealtimeRelevant({ type: 'presence.updated', actorId: 'other' }, 'me')).toBe(false)
  })

  it('includes issue removals by the viewer', () => {
    expect(inboxRealtimeRelevant({ type: 'issue.deleted', actorId: 'me' }, 'me')).toBe(true)
    expect(inboxRealtimeRelevant({ type: 'issue.batch_updated', actorId: 'me', payload: { removedIssueIds: ['one'] } }, 'me')).toBe(true)
  })

  it('knows the events that can take rows away or bring them back', () => {
    expect(inboxAccessChanged({ type: 'workspace_member.erased' }, 'me')).toBe(true)
    expect(inboxAccessChanged({ type: 'workspace_member.removed' }, 'me')).toBe(true)
    for (const type of ['team_member.updated', 'team.settings_updated', 'issue.permissions_updated', 'document.permission_deleted', 'resync']) expect(inboxAccessChanged({ type }, 'me')).toBe(true)
    expect(inboxAccessChanged({ type: 'workspace_member.updated', payload: { userId: 'me' } }, 'me')).toBe(true)
    expect(inboxAccessChanged({ type: 'workspace_member.updated', payload: { userId: 'other' } }, 'me')).toBe(false)
    for (const type of ['comment.created', 'team.resource_pinned', 'presence.updated']) expect(inboxAccessChanged({ type }, 'me')).toBe(false)
    // A new name or icon opens and closes nothing.
    expect(inboxAccessChanged({ type: 'team.updated', payload: { name: 'Design', icon: 'Pen' } }, 'me')).toBe(false)
    expect(inboxAccessChanged({ type: 'team.updated', payload: { name: 'Design', private: true } }, 'me')).toBe(true)
  })

  it('a steady event stream costs one count request per window', async () => {
    vi.useFakeTimers()
    for (let index = 0; index < 10; index++) { inboxUnread.schedule('acme', 2000); await vi.advanceTimersByTimeAsync(300) }
    // 3s of events every 300ms: the 2s window fired once instead of being postponed.
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    expect(fetchInboxNotifications).toHaveBeenCalledWith('?limit=1')
    await vi.advanceTimersByTimeAsync(2000)
    expect(inboxUnread.state).toEqual({ count: 4, workspaceKey: 'acme' })
  })

  it('a thousand access changes in a second cost two count requests', async () => {
    vi.useFakeTimers()
    let unreadCount = 7
    vi.mocked(fetchInboxNotifications).mockClear()
    vi.mocked(fetchInboxNotifications).mockImplementation(async () => ({ notifications: [], unreadCount }))
    inboxUnread.accessChanged('storm')
    await vi.advanceTimersByTimeAsync(0)
    expect(inboxUnread.state).toEqual({ count: 7, workspaceKey: 'storm' })
    for (let index = 1; index < 1000; index++) { inboxUnread.accessChanged('storm'); await vi.advanceTimersByTimeAsync(1) }
    unreadCount = 2
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(1)
    await vi.advanceTimersByTimeAsync(4010)
    expect(inboxUnread.state.count).toBe(2)
    await vi.advanceTimersByTimeAsync(20_000)
    expect(fetchInboxNotifications).toHaveBeenCalledTimes(2)
  })

  it('bounds retries of a local badge and cancels them when the page changes', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(fetchInboxNotifications).mockClear().mockRejectedValue(new Error('unavailable'))
    try {
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [], baseline: 'one' })
      await inboxUnread.refresh('acme')
      await vi.advanceTimersByTimeAsync(7999)
      expect(read).toHaveBeenCalledTimes(1)
      await vi.advanceTimersByTimeAsync(16000)
      expect(read).toHaveBeenCalledTimes(2)
      await vi.advanceTimersByTimeAsync(60000)
      expect(read).toHaveBeenCalledTimes(3)
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [], baseline: 'two' })
      await inboxUnread.refresh('acme')
      inboxUnread.configure()
      await vi.advanceTimersByTimeAsync(60000)
      expect(read).toHaveBeenCalledTimes(4)
    } finally {
      inboxUnread.configure()
    }
  })

  it('allows a new notice to retry after an earlier outage exhausted its reads', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(fetchInboxNotifications).mockClear().mockRejectedValue(new Error('unavailable'))
    try {
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [], baseline: 'one' })
      inboxUnread.schedule('acme', 300)
      await vi.advanceTimersByTimeAsync(30000)
      expect(read).toHaveBeenCalledTimes(3)
      inboxUnread.schedule('acme', 300)
      await vi.advanceTimersByTimeAsync(300)
      expect(read).toHaveBeenCalledTimes(4)
      read.mockResolvedValueOnce({ notifications: [], unreadCount: 7 })
      await vi.advanceTimersByTimeAsync(8000)
      expect(inboxUnread.state.count).toBe(7)
      expect(read).toHaveBeenCalledTimes(5)
    } finally {
      inboxUnread.configure()
    }
  })

  it('keeps the five-second activity deadline when another tab marks a notice read', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(fetchInboxNotifications).mockClear().mockResolvedValue({ notifications: [], unreadCount: 0 })
    try {
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [] })
      inboxUnread.set(1, 'acme')
      for (let i = 0; i < 10; i++) {
        inboxUnread.schedule('acme', 'activity')
        await vi.advanceTimersByTimeAsync(490)
      }
      expect(read).not.toHaveBeenCalled()
      inboxUnread.schedule('acme', 300)
      await vi.advanceTimersByTimeAsync(100)
      expect(inboxUnread.state.count).toBe(0)
      await vi.advanceTimersByTimeAsync(5000)
      expect(read).toHaveBeenCalledOnce()
    } finally { inboxUnread.configure() }
  })

  it('recovers a paged badge after a network error and silence within the same workspace', async () => {
    vi.useFakeTimers()
    const read = vi.mocked(fetchInboxNotifications).mockClear().mockRejectedValueOnce(new TypeError('offline'))
      .mockResolvedValue({ notifications: [], unreadCount: 7 })
    try {
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [] })
      inboxUnread.schedule('acme', 'activity')
      await vi.advanceTimersByTimeAsync(9999)
      expect(read).toHaveBeenCalledOnce()
      await vi.advanceTimersByTimeAsync(1)
      expect(inboxUnread.state).toEqual({ count: 7, workspaceKey: 'acme' })
      read.mockRejectedValueOnce(new TypeError('offline'))
      await inboxUnread.refresh('acme')
      inboxUnread.configure({ workspaceKey: 'other', viewerId: 'me', capabilities: [] })
      await vi.advanceTimersByTimeAsync(30000)
      expect(read).toHaveBeenCalledTimes(3)
      expect(inboxUnread.state).toEqual({ count: 0, workspaceKey: 'other' })
    } finally { inboxUnread.configure() }
  })

  it('finishes a slow badge read and rechecks once after activity in the same visible workspace', async () => {
    vi.useFakeTimers()
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    const read = vi.mocked(fetchInboxNotifications).mockClear()
    let finish!: () => void
    read.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ notifications: [], unreadCount: 1 }) }))
      .mockResolvedValue({ notifications: [], unreadCount: 7 })
    try {
      inboxUnread.configure({ workspaceKey: 'acme', viewerId: 'me', capabilities: [] })
      void inboxUnread.refresh('acme')
      for (let i = 0; i < 20; i++) {
        inboxUnread.schedule('acme', 'activity')
        await vi.advanceTimersByTimeAsync(500)
      }
      expect(read).toHaveBeenCalledOnce()
      visibility.mockReturnValue('hidden')
      finish()
      await vi.advanceTimersByTimeAsync(5000)
      expect(read).toHaveBeenCalledOnce()
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(5000)
      expect(read).toHaveBeenCalledTimes(2)
      expect(inboxUnread.state.count).toBe(7)
      visibility.mockReturnValue('hidden')
      inboxUnread.schedule('acme', 'activity')
      await vi.advanceTimersByTimeAsync(3000)
      inboxUnread.configure()
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(5000)
      expect(read).toHaveBeenCalledTimes(2)
    } finally { inboxUnread.configure(); visibility.mockRestore() }
  })

  it('the last number is read after the last event', async () => {
    vi.useFakeTimers()
    const answers: ((unreadCount: number) => void)[] = []
    vi.mocked(fetchInboxNotifications).mockImplementation(() => new Promise(resolve => { answers.push(unreadCount => { resolve({ notifications: [], unreadCount }) }) }))
    inboxUnread.schedule('acme', 0)
    await vi.advanceTimersByTimeAsync(0)
    // Access changes while that read waits: the next one starts after it.
    inboxUnread.schedule('acme', 2000)
    await vi.advanceTimersByTimeAsync(2000)
    answers[0](9)
    await vi.advanceTimersByTimeAsync(0)
    expect(answers).toHaveLength(2)
    answers[1](1)
    await vi.advanceTimersByTimeAsync(0)
    expect(inboxUnread.state.count).toBe(1)
    // A number that a list has read meanwhile is newer than the one on its way.
    inboxUnread.schedule('acme', 0)
    await vi.advanceTimersByTimeAsync(0)
    inboxUnread.set(3, 'acme')
    answers[2](9)
    await vi.advanceTimersByTimeAsync(0)
    expect(inboxUnread.state.count).toBe(3)
  })
})
