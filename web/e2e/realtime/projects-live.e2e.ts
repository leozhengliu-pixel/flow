import { randomBytes } from 'node:crypto'
import { expect, test, type Page } from '@playwright/test'
import { apiFetch, signUp, startApi } from '../security/harness'
import type { BootstrapData, Issue, Project } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

test('Projects stays live through issue edits and clears on loss of access', async ({ browser, context, page }) => {
  const api = await startApi({ csp: 'off', env: { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } })
  const other = await browser.newContext()
  try {
    const { workspaceKey: key } = await signUp(context, api.origin, 'projects-editor')
    const viewer = await other.newPage()
    const account = await signUp(other, api.origin, 'projects-viewer')
    for (const tab of [page, viewer]) await tab.goto(api.origin + '/sw.js')
    async function send<T>(tab: Page, method: string, path: string, body?: unknown, status = 200) {
      const result = await apiFetch(tab, method, '/api/' + path, body, key)
      expect(result.status, method + ' ' + path).toBe(status)
      return result.json as T
    }
    const data = await send<BootstrapData>(page, 'GET', 'issue-records/bootstrap')
    const teamId = data.teams[0].id
    const [invite] = await send<{ token: string }[]>(page, 'POST', `workspaces/${key}/invitations`, { emails: [account.email], role: 'member', teamIds: [teamId] }, 201)
    await send(viewer, 'POST', 'invitations/accept', { token: invite.token })
    const { user } = await send<{ user: { id: string } }>(viewer, 'GET', 'viewer')
    const project = await send<Project>(page, 'POST', 'projects', { name: 'Live project', teamIds: [teamId] }, 201)
    const create = (tab: Page, title: string) => send<Issue>(tab, 'POST', 'issue-records', { title, teamId, projectId: project.id }, 201)
    const plain = await create(page, 'Editor issue')
    const followed = await create(viewer, 'Followed issue')
    const detail = await create(viewer, 'History issue')
    const edit = (issue: Issue, body: object) => 'body' in body
      ? send(page, 'POST', `issue-records/${issue.id}/comments`, body, 201)
      : send(page, 'PATCH', `issue-records/${issue.id}`, body)

    const latest = new Map<string, Partial<Issue>>()
    let deliveries = 0
    const session = await other.newCDPSession(viewer)
    await session.send('Network.enable')
    session.on('Network.eventSourceMessageReceived', ({ data }) => {
      const { type, payload } = JSON.parse(data)
      if (type === 'notification.created') deliveries++
      if (type === 'sync.delta') {
        for (const row of payload.transaction.upserts) {
          if (row.key.kind === 'issues') latest.set(row.key.id, row.data)
        }
      }
    })
    const requests: string[] = []
    viewer.on('request', request => {
      const url = new URL(request.url())
      if (url.pathname.startsWith('/api/')) requests.push(url.pathname === '/api/realtime/events'
        ? url.searchParams.get('sync') === '2' ? 'summary' : 'legacy'
        : url.pathname.slice(5))
    })
    const projects = `${api.origin}/${key}/projects`
    const row = viewer.getByRole('row', { name: project.name })
    const badge = viewer.locator('a[href$="/inbox"] .nav-unread')
    await viewer.goto(projects)
    await expect(row).toBeVisible()
    await expect.poll(() => requests).toContain('summary')
    await viewer.waitForLoadState('networkidle')
    await expect(viewer.locator('a[href$="/inbox"]').first()).toBeVisible()
    const resets = await viewer.evaluateHandle(() => {
      const stats = { count: 0 }
      const selector = 'a[href$="/inbox"]'
      let mounted = Boolean(document.querySelector(selector))
      new MutationObserver(() => {
        const next = Boolean(document.querySelector(selector))
        if (mounted && !next) stats.count++
        mounted = next
      }).observe(document.body, { childList: true, subtree: true })
      return stats
    })
    const before = await badge.allTextContents()
    requests.length = 0
    let badgeReads = 0
    let windowReads = 0
    let checkedReads = 0
    viewer.on('response', response => {
      const url = new URL(response.url())
      if (url.pathname === '/api/notifications' && response.ok()) badgeReads++
      if (url.pathname === '/api/sync/records' && url.searchParams.has('window')) windowReads++
      if (url.pathname === '/api/sync/manifest' && !url.search && windowReads) checkedReads = windowReads
    })
    const perEdit: number[] = []
    for (let i = 0; i < 4; i++) {
      const issue = i % 2 ? followed : plain
      const stateId = data.states.find(state => state.type === (i < 2 ? 'started' : 'completed'))!.id
      for (const patch of [{ title: 'Revision ' + i }, { priority: i + 1 }, { stateId }, { assigneeId: i < 2 ? data.viewer.id : user.id }, { body: 'Comment ' + i }]) {
        const start = requests.length
        await edit(issue, patch)
        // Pace the edits across the first window read and its cooldown.
        await viewer.waitForTimeout(800)
        await expect(row).toBeVisible()
        perEdit.push(requests.length - start)
      }
    }
    expect(windowReads).toBe(1)
    // Keep the viewer mounted through the trailing read and its access check.
    await expect.poll(() => checkedReads, { timeout: 20_000 }).toBe(2)
    await expect(row).toBeVisible()
    const counts = { resets: (await resets.jsonValue()).count, fallbacks: requests.filter(path => path === 'legacy').length }
    const after = await badge.allTextContents()
    console.log({ ...counts, perEdit, total: requests.length, before, after })
    expect.soft(counts).toEqual({ resets: 0, fallbacks: 0 })
    expect.soft(deliveries).toBeGreaterThan(0)
    expect(badgeReads).toBeGreaterThan(0)
    expect.soft(after).not.toEqual(before)
    const live = await row.innerText()
    await viewer.reload()
    await expect(row).toBeVisible()
    expect.soft(await row.innerText()).toBe(live)
    await expect.soft(badge).toHaveText(after)

    for (const { id } of [plain, followed]) {
      const fresh = await send<Issue>(viewer, 'GET', 'issue-records/' + id)
      expect.soft(latest.get(id)).toMatchObject({
        title: fresh.title, priority: fresh.priority, state: { id: fresh.state.id }, assignee: { id: fresh.assignee!.id },
      })
    }

    await viewer.goto(`${api.origin}/${key}/issue/${detail.identifier}`)
    await expect(viewer.locator('[id^="activity-"]').first()).toBeVisible()
    await viewer.waitForLoadState('networkidle')
    await edit(detail, { priority: 2 })
    await expect.soft(viewer.locator('.timeline-item.event').filter({ hasText: /priority/i }).first()).toBeVisible()
    await edit(detail, { body: 'Live reply' })
    await expect.soft(viewer.locator('.comment-card').filter({ hasText: 'Live reply' })).toBeVisible()

    await viewer.goto(projects)
    await expect(row).toBeVisible()
    await viewer.waitForLoadState('networkidle')
    // Observe the edit in the viewer's queue. The badge and project window
    // can refresh together, so their response order cannot identify delivery.
    const initialReads = windowReads
    const delivered = await viewer.evaluateHandle(id => {
      const issue = { title: '' }
      window.addEventListener('flow:inbox-activity', event => {
        const change = (event as CustomEvent).detail
        if (change.type !== 'sync.delta') return
        for (const row of change.payload.transaction.upserts) {
          if (row.key.kind === 'issues' && row.key.id === id) issue.title = row.data.title
        }
      })
      return issue
    }, followed.id)
    await edit(followed, { title: 'Pending refresh' })
    await expect.poll(() => delivered.jsonValue()).toEqual({ title: 'Pending refresh' })
    await expect.poll(() => latest.get(followed.id)?.title).toBe('Pending refresh')
    expect(windowReads).toBe(initialReads)
    await session.detach()
    // The old row must disappear even if loading a replacement is blocked.
    await viewer.route('**/api/sync/manifest*', route => route.abort())
    await send(page, 'DELETE', `workspaces/${key}/members/${user.id}`, undefined, 204)
    await expect.soft(row).toHaveCount(0)
  } finally {
    await other.close()
    await api.stop()
  }
})
