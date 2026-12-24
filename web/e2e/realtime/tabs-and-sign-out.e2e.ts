import { randomBytes } from 'node:crypto'
import { expect, test, type Page } from '@playwright/test'
import { apiFetch, signIn, signUp, startApi } from '../security/harness'
import type { BootstrapData, Issue, Project } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

/**
 * Two tabs of one person on different pages, against the production build: both follow another person's edits, also
 * after one of them closes, and signing out in one saves its last edit and ends the other before anyone else signs in.
 */
async function send<T>(tab: Page, key: string, method: string, path: string, body?: unknown, status = 200) {
  const result = await apiFetch(tab, method, '/api/' + path, body, key)
  expect(result.status, `${method} ${path}: ${result.text}`).toBe(status)
  return result.json as T
}

for (const first of ['issues', 'projects'] as const) {
  test(`Issues and Projects both stay live in two tabs, ${first} opened first`, async ({ browser, context, page }) => {
    const api = await startApi({ csp: 'off', env: { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } })
    const other = await browser.newContext()
    try {
      const { workspaceKey: key } = await signUp(context, api.origin, 'tabs-reader')
      const editor = await other.newPage()
      const account = await signUp(other, api.origin, 'tabs-editor')
      for (const tab of [page, editor]) await tab.goto(api.origin + '/sw.js')
      const data = await send<BootstrapData>(page, key, 'GET', 'issue-records/bootstrap')
      const team = data.teams[0]
      const [invite] = await send<{ token: string }[]>(page, key, 'POST', `workspaces/${key}/invitations`, { emails: [account.email], role: 'member', teamIds: [team.id] }, 201)
      await send(editor, key, 'POST', 'invitations/accept', { token: invite.token })
      const project = await send<Project>(page, key, 'POST', 'projects', { name: 'Shared project', teamIds: [team.id] }, 201)
      const issue = await send<Issue>(page, key, 'POST', 'issue-records', { title: 'Shared issue', teamId: team.id, projectId: project.id }, 201)

      const second = await context.newPage()
      const [issues, projects] = first === 'issues' ? [page, second] : [second, page]
      const open = {
        issues: () => issues.goto(`${api.origin}/${key}/team/${team.key}/all`),
        projects: () => projects.goto(`${api.origin}/${key}/projects`),
      }
      const loads: string[] = []
      projects.on('request', request => {
        const { pathname } = new URL(request.url())
        if (pathname === '/api/issue-records/bootstrap' || pathname === '/api/bootstrap') loads.push(pathname)
      })
      const issueRow = (title: string) => issues.getByText(title, { exact: true }).first()
      const projectRow = (name: string) => projects.getByRole('row', { name })
      for (const name of first === 'issues' ? ['issues', 'projects'] as const : ['projects', 'issues'] as const) {
        await open[name]()
        if (name === 'issues') await expect(issueRow('Shared issue')).toBeVisible()
        else await expect(projectRow('Shared project')).toBeVisible()
      }
      // A second visit starts from the retained list.
      await issues.reload()
      await expect(issueRow('Shared issue')).toBeVisible()
      for (const tab of [issues, projects]) await tab.waitForLoadState('networkidle')
      loads.length = 0

      const count = (n: number) => projects.getByRole('row', { name: 'Shared project' }).getByText(String(n), { exact: true })
      const edit = async (title: string) => {
        await send(editor, key, 'PATCH', `issue-records/${issue.id}`, { title })
        await send(editor, key, 'POST', 'issue-records', { title: 'Next to ' + title, teamId: team.id, projectId: project.id }, 201)
      }
      await expect(count(1)).toBeVisible()
      await edit('Edited once')
      await expect(issueRow('Edited once')).toBeVisible({ timeout: 10_000 })
      await expect(issueRow('Next to Edited once')).toBeVisible({ timeout: 10_000 })
      await expect(count(2)).toBeVisible({ timeout: 10_000 })
      expect(loads).toEqual([])

      // The page that opened first ends, the other one keeps following. Projects reads its counts again after 30 seconds.
      await (first === 'issues' ? issues : projects).close()
      await edit('Edited twice')
      if (first === 'issues') await expect(count(3)).toBeVisible({ timeout: 40_000 })
      else await expect(issueRow('Edited twice')).toBeVisible({ timeout: 15_000 })
      expect(loads).toEqual([])
    } finally {
      await other.close()
      await api.stop()
    }
  })
}

test('signing out sends a waiting edit and ends the other tab before the next person signs in', async ({ browser, context, page }) => {
  const api = await startApi({ csp: 'off', env: { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } })
  const guest = await browser.newContext()
  try {
    const { workspaceKey: key } = await signUp(context, api.origin, 'leaving-owner')
    const next = await signUp(guest, api.origin, 'arriving-member')
    await page.goto(api.origin + '/sw.js')
    const data = await send<BootstrapData>(page, key, 'GET', 'issue-records/bootstrap')
    const team = data.teams[0]
    const [invite] = await send<{ token: string }[]>(page, key, 'POST', `workspaces/${key}/invitations`, { emails: [next.email], role: 'member', teamIds: [team.id] }, 201)
    const member = await guest.newPage()
    await member.goto(api.origin + '/sw.js')
    await send(member, key, 'POST', 'invitations/accept', { token: invite.token })
    const issue = await send<Issue>(page, key, 'POST', 'issue-records', { title: 'Before', teamId: team.id }, 201)

    await page.goto(`${api.origin}/${key}/issue/${issue.identifier}`)
    const title = page.locator('.issue-view .title-editor')
    await expect(title).toHaveText('Before')
    const second = await context.newPage()
    await second.goto(`${api.origin}/${key}/team/${team.key}/all`)
    await expect(second.getByText('Before', { exact: true }).first()).toBeVisible()
    for (const tab of [page, second]) await tab.waitForLoadState('networkidle')

    const writes: string[] = []
    context.on('request', request => {
      const path = new URL(request.url()).pathname
      if (path === '/api/auth/logout' || request.method() === 'PATCH' && path.startsWith('/api/issue-records/')) writes.push(request.method())
    })
    // The first attempts to send the edit fail, so it waits in the queue.
    let failed = 0
    await context.route('**/api/issue-records/*', route => {
      if (route.request().method() !== 'PATCH') return route.fallback()
      failed++
      return route.abort('internetdisconnected')
    })
    await title.click()
    await page.keyboard.press('ControlOrMeta+A')
    await page.keyboard.type('Saved while leaving')
    await expect.poll(() => failed, { timeout: 15_000 }).toBeGreaterThan(1)
    await context.unrouteAll()
    writes.length = 0
    await page.locator('.workspace-menu-trigger').click()
    await page.locator('.workspace-primary-menu').getByRole('menuitem', { name: /^Log out/ }).click()
    await expect(page.locator('input[type="email"]').first()).toBeVisible({ timeout: 10_000 })
    await expect(second.locator('input[type="email"]').first()).toBeVisible({ timeout: 10_000 })
    await expect(second.locator('[data-sidebar-surface]')).toHaveCount(0)
    expect(writes).toEqual(['PATCH', 'POST'])

    const saved = await send<Issue>(member, key, 'GET', 'issue-records/' + issue.id)
    expect(saved.title).toBe('Saved while leaving')

    // Another person signs in here. The old tab must neither come back as the first person nor write.
    writes.length = 0
    await signIn(page, { ...next, workspaceKey: key })
    await page.goto(`${api.origin}/${key}/team/${team.key}/all`)
    await expect(page.getByText('Saved while leaving', { exact: true }).first()).toBeVisible()
    // A delayed session read in the other tab still names the previous viewer.
    const checked = page.waitForResponse(response => new URL(response.url()).pathname === '/api/auth/session')
    await second.evaluate(id => localStorage.setItem('flow:local-store:viewer', id), data.viewer.id)
    await checked
    await page.waitForTimeout(2500)
    await expect(page.getByText('Saved while leaving', { exact: true }).first()).toBeVisible()
    expect(writes).toEqual([])
    expect((await send<BootstrapData>(page, key, 'GET', 'issue-records/bootstrap')).viewer.email).toBe(next.email)
  } finally {
    await guest.close()
    await api.stop()
  }
})
