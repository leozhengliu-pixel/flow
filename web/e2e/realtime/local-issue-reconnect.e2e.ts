import { expect, test, type Browser, type BrowserContext, type Page } from '@playwright/test'
import { apiFetch, signUp, startApi } from '../security/harness'
import type { BootstrapData, Issue } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 }, serviceWorkers: 'block' })

test('two local issue lists recover together and resume live edits after one reset', async ({ browser, context, page }) => {
  await recover(browser, context, page, 'idle')
})

test('both local issue badges follow a new notice and a read after a reset', async ({ browser, context, page }) => {
  await recover(browser, context, page, 'badge')
})

test('a short break after a reset resumes from the latest local edit', async ({ browser, context, page }) => {
  await recover(browser, context, page, 'break')
})

test('both issue tabs receive successive live edits after the workspace moves back', async ({ browser, context, page }) => {
  await recover(browser, context, page, 'restore')
})

async function recover(browser: Browser, context: BrowserContext, page: Page, scenario: 'idle' | 'badge' | 'break' | 'restore') {
  const api = await startApi({ csp: 'off' })
  const other = await browser.newContext()
  try {
    const { workspaceKey: key } = await signUp(context, api.origin, 'issues-reader')
    const account = await signUp(other, api.origin, 'issues-editor')
    const editor = await other.newPage()
    for (const tab of [page, editor]) await tab.goto(api.origin + '/sw.js')
    async function send<T>(tab: Page, method: string, path: string, body?: unknown, status = 200) {
      const result = await apiFetch(tab, method, '/api/' + path, body, key)
      expect(result.status, method + ' ' + path).toBe(status)
      return result.json as T
    }
    const { teams: [team] } = await send<BootstrapData>(page, 'GET', 'issue-records/bootstrap')
    const [invite] = await send<{ token: string }[]>(page, 'POST', `workspaces/${key}/invitations`, {
      emails: [account.email], role: 'member', teamIds: [team.id],
    }, 201)
    await send(editor, 'POST', 'invitations/accept', { token: invite.token })
    const issue = await send<Issue>(editor, 'POST', 'issue-records', { teamId: team.id, title: 'Before disconnect' }, 201)
    const edit = (title: string) => send(editor, 'PATCH', 'issue-records/' + issue.id, { title })

    // Offline emulation can leave an established stream open. Let the app
    // handle a transport error and close the native stream itself.
    await page.addInitScript(() => {
      const Native = window.EventSource
      window.EventSource = class extends Native {
        constructor(url: string | URL, init?: EventSourceInit) {
          super(url, init)
          window.addEventListener('disconnect-stream', () => {
            if (this.readyState === Native.OPEN) this.dispatchEvent(new Event('error'))
          }, { once: true })
        }
      }
    })
    const disconnect = () => page.evaluate(() => window.dispatchEvent(new Event('disconnect-stream')))
    const session = await context.newCDPSession(page)
    await session.send('Network.enable')
    let lastEdit = 0
    const streams: { head: number; resets: number; edits: number }[] = []
    session.on('Network.eventSourceMessageReceived', ({ data }) => {
      const event = JSON.parse(data)
      if (event.type === 'connected') streams.push({ head: event.payload.cursor, resets: 0, edits: 0 })
      if (event.type === 'workspace.resync_required') streams.at(-1)!.resets++
      if (event.type === 'issue.updated' && event.aggregateId === issue.id) {
        streams.at(-1)!.edits++
        lastEdit = Number(event.seq)
      }
    })
    const requests: (string | null)[] = []
    // Give both tabs a pre-restore event position. Keep the issue rows and
    // their journal intact so the same mounted lists can recover in place.
    const issueJournal = (url: URL) => url.pathname === '/api/sync/changes' && url.searchParams.get('mode') === 'issues'
    if (scenario === 'restore') {
      await context.route(issueJournal, async route => {
        const response = await route.fetch()
        await route.fulfill({ response, json: { ...await response.json(), eventCursor: '5000' } })
      })
    }
    let resetNext = false
    await context.route(url => url.pathname === '/api/realtime/events', route => {
      const url = new URL(route.request().url())
      requests.push(url.searchParams.get('since'))
      if (scenario === 'restore' && requests.length === 1) {
        url.searchParams.delete('since')
        return route.continue({ url: url.href })
      }
      if (!resetNext) return route.continue()
      // An expired event ID requests the real reset on an open stream
      // without seeding more than 10,000 changes.
      resetNext = false
      url.searchParams.set('since', 'expired-event')
      return route.continue({ url: url.href })
    })

    const tabs = [page, await context.newPage()]
    const row = (tab: Page, title: string) => tab.getByText(title, { exact: true })
    const visible = async (title: string) => {
      for (const tab of tabs) await expect(row(tab, title)).toBeVisible({ timeout: 10_000 })
    }
    let reloads = 0
    for (const tab of tabs) {
      await tab.goto(`${api.origin}/${key}/team/${team.key.toLowerCase()}/all`)
      await expect(row(tab, issue.title)).toBeVisible()
      await expect.poll(() => tab.evaluate(() => performance.getEntriesByName('flow:local-store:checksum-match').length)).toBeGreaterThan(0)
      tab.on('request', request => { if (request.isNavigationRequest() && request.frame() === tab.mainFrame()) reloads++ })
    }
    expect(await tabs[1].evaluate(() => performance.getEntriesByName('flow:local-store:resume').length)).toBeGreaterThan(0)
    await expect.poll(() => streams.length).toBe(1)
    expect(requests).toHaveLength(1)
    expect(requests[0]).toMatch(/^\d+$/)

    if (scenario === 'restore') {
      expect(requests[0]).toBe('5000')
      await context.unroute(issueJournal)
    }
    await context.setOffline(true)
    await disconnect()
    await edit('Edited while offline')
    await visible(issue.title)
    const before = requests.length
    // Going online also wakes the journal. Let the reset arrive first so
    // the test covers a tab still waiting for its issue rows.
    let releaseJournal!: () => void
    const journal = new Promise<void>(resolve => { releaseJournal = resolve })
    await context.route(issueJournal, async route => {
      await journal
      await route.continue()
    })
    resetNext = true
    try {
      await context.setOffline(false)
      await expect.poll(() => streams[1]?.resets, { timeout: 10_000 }).toBe(1)
    } finally {
      releaseJournal()
    }
    if (scenario === 'restore') expect(streams[1].head).toBeLessThan(Number(requests[0]))
    else expect(streams[1].head).toBeGreaterThan(Number(requests[0]))
    await visible('Edited while offline')
    expect(streams[1].edits).toBe(0)
    expect(await page.evaluate(() => performance.getEntriesByName('flow:local-store:delta-write').length)).toBeGreaterThan(0)
    if (scenario === 'restore') {
      // Observe each tab's deliveries too. A commit from the writer can
      // refresh both lists even if the follower missed the stream event.
      const deliveries = await Promise.all(tabs.map(tab => tab.evaluateHandle(id => {
        const received: string[] = []
        window.addEventListener('flow:inbox-activity', event => {
          const change = (event as CustomEvent).detail
          if (change.type === 'issue.updated' && change.aggregateId === id) received.push(change.id)
        })
        return received
      }, issue.id)))
      for (const index of [1, 2, 3]) {
        const title = 'After restore ' + index
        await edit(title)
        await visible(title)
        for (const received of deliveries) await expect.poll(() => received.jsonValue()).toHaveLength(index)
      }
      expect(streams[1].edits).toBe(3)
      expect(requests).toHaveLength(before + 1)
      expect(streams.map(stream => stream.resets)).toEqual([0, 1])
    } else if (scenario === 'badge') {
      const badge = async (expected: number) => {
        for (const tab of tabs) {
          await expect(tab.locator('a[href$="/inbox"]').first()).toBeVisible()
          await expect(tab.locator('a[href$="/inbox"] .nav-unread')).toHaveText(expected ? [String(expected)] : [], { timeout: 10_000 })
        }
      }
      const { unreadCount } = await send<{ unreadCount: number }>(page, 'GET', 'notifications?limit=1')
      await badge(unreadCount)
      const reminder = await send<{ id: string }>(page, 'POST', `issues/${issue.id}/reminders`, {
        remindAt: new Date(Date.now() + 60_000).toISOString(),
      }, 201)
      await send(page, 'PATCH', 'notifications/' + reminder.id, { snoozedUntil: '' })
      await badge(unreadCount + 1)
      await send(page, 'PATCH', 'notifications/' + reminder.id, { read: true })
      await badge(unreadCount)
      expect(requests).toHaveLength(before + 1)
      expect(streams.map(stream => stream.resets)).toEqual([0, 1])
    } else {
      if (scenario === 'idle') {
        await page.waitForTimeout(20_000)
        expect(requests.slice(before)).toEqual([requests[0]])
        expect(streams.map(stream => stream.resets)).toEqual([0, 1])
      } else {
        await edit('Applied after reset')
        await visible('Applied after reset')
        await expect.poll(() => lastEdit).toBeGreaterThan(streams[1].head)
      }
      const checkpoint = lastEdit || streams[1].head
      await disconnect()
      await expect.poll(() => streams.length).toBe(3)
      expect(requests.at(-1)).toBe(String(checkpoint))
      await edit('Edited live')
      await expect.poll(() => streams[2].edits).toBeGreaterThan(0)
      await visible('Edited live')
      expect(requests).toHaveLength(before + 2)
      expect(streams.map(stream => stream.resets)).toEqual([0, 1, 0])
    }
    expect(reloads).toBe(0)
    await session.detach()
  } finally {
    await other.close()
    await api.stop()
  }
}
