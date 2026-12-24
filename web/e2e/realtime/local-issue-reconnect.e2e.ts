import { expect, test, type Page } from '@playwright/test'
import { apiFetch, signUp, startApi } from '../security/harness'
import type { BootstrapData, Issue } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 }, serviceWorkers: 'block' })

test('two local issue lists recover together and resume live edits after one reset', async ({ browser, context, page }) => {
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
    const streams: { head: number; resets: number; edits: number }[] = []
    session.on('Network.eventSourceMessageReceived', ({ data }) => {
      const event = JSON.parse(data)
      if (event.type === 'connected') streams.push({ head: event.payload.cursor, resets: 0, edits: 0 })
      if (event.type === 'workspace.resync_required') streams.at(-1)!.resets++
      if (event.type === 'issue.updated' && event.aggregateId === issue.id) streams.at(-1)!.edits++
    })
    const requests: (string | null)[] = []
    let resetNext = false
    await context.route(url => url.pathname === '/api/realtime/events', route => {
      const url = new URL(route.request().url())
      requests.push(url.searchParams.get('since'))
      if (!resetNext) return route.continue()
      // A cursor outside the stored range asks the real server for the
      // same reset as a gap of 10,049 events, without seeding those rows.
      resetNext = false
      url.searchParams.set('since', String(Number.MAX_SAFE_INTEGER))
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

    await context.setOffline(true)
    await disconnect()
    await edit('Edited while offline')
    await visible(issue.title)
    const before = requests.length
    // Going online also wakes the journal. Let the reset arrive first so
    // the test covers a tab still waiting for its issue rows.
    let releaseJournal!: () => void
    const journal = new Promise<void>(resolve => { releaseJournal = resolve })
    await context.route(url => url.pathname === '/api/sync/changes' && url.searchParams.get('mode') === 'issues', async route => {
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
    expect(streams[1].head).toBeGreaterThan(Number(requests[0]))
    await visible('Edited while offline')
    expect(streams[1].edits).toBe(0)
    expect(await page.evaluate(() => performance.getEntriesByName('flow:local-store:delta-write').length)).toBeGreaterThan(0)
    await page.waitForTimeout(20_000)
    expect(requests.slice(before)).toEqual([requests[0]])
    expect(streams.map(stream => stream.resets)).toEqual([0, 1])

    // A second, deliberate disconnect proves the tab retained the new
    // position even though it received no replayed issue on the reset.
    await disconnect()
    await expect.poll(() => streams.length).toBe(3)
    expect(requests.at(-1)).toBe(String(streams[1].head))
    await edit('Edited live')
    await expect.poll(() => streams[2].edits).toBeGreaterThan(0)
    await visible('Edited live')
    expect(requests).toHaveLength(before + 2)
    expect(streams.map(stream => stream.resets)).toEqual([0, 1, 0])
    expect(reloads).toBe(0)
    await session.detach()
  } finally {
    await other.close()
    await api.stop()
  }
})
