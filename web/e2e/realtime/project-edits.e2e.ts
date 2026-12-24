import { randomBytes } from 'node:crypto'
import { expect, test, type Page } from '@playwright/test'
import { apiFetch, signUp, startApi } from '../security/harness'
import type { BootstrapData, Project, Team } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

for (const [mode, windows, ownerReads] of [
  ['query windows', true, true],
  ['directory pages', false, false],
  ['query windows and a private team', true, false],
] as const) test(`Projects follows another member's edits with ${mode}`, async ({ browser, context, page }) => {
  const api = await startApi({ csp: 'off', env: windows ? { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } : {} })
  const other = await browser.newContext()
  try {
    const { workspaceKey: key } = await signUp(ownerReads ? context : other, api.origin, 'project-owner')
    const editor = await other.newPage()
    const member = await signUp(ownerReads ? other : context, api.origin, 'project-reader')
    for (const tab of [page, editor]) await tab.goto(api.origin + '/sw.js')
    async function send<T>(tab: Page, method: string, path: string, body?: unknown, status = 200) {
      const result = await apiFetch(tab, method, '/api/' + path, body, key)
      expect(result.status, method + ' ' + path).toBe(status)
      return result.json as T
    }
    const [owner, guest] = ownerReads ? [page, editor] : [editor, page]
    const teamIds = [(await send<BootstrapData>(owner, 'GET', 'issue-records/bootstrap')).teams[0].id]
    const [invite] = await send<{ token: string }[]>(owner, 'POST', `workspaces/${key}/invitations`, { emails: [member.email], role: 'member', teamIds }, 201)
    await send(guest, 'POST', 'invitations/accept', { token: invite.token })
    const destination = ownerReads ? undefined : await send<Team>(owner, 'POST', `workspaces/${key}/teams`, { name: 'Private group', key: 'PRV', private: true }, 201)
    const project = await send<Project>(page, 'POST', 'projects', { name: 'Shared project', teamIds }, 201)
    const row = (name: string) => page.getByRole('row', { name })
    const reads: string[] = []
    page.on('request', request => {
      const url = new URL(request.url())
      if (url.pathname === '/api/realtime/events') reads.push(url.searchParams.has('sync') ? 'journal' : 'legacy')
      else if (url.pathname.endsWith('/bootstrap')) reads.push('bootstrap')
    })
    await page.goto(`${api.origin}/${key}/projects`)
    await expect(row(project.name)).toBeVisible()
    await expect.poll(() => reads).toContain(windows ? 'journal' : 'legacy')
    await page.waitForLoadState('networkidle')
    reads.length = 0
    for (let n = 1; n <= 3; n++) {
      const name = 'Renamed ' + n
      await send(editor, 'PATCH', `projects/${project.id}`, { name })
      await expect(row(name)).toBeVisible()
      expect(reads).not.toContain('bootstrap')
      if (windows) expect(reads).not.toContain('legacy')
      await page.waitForTimeout(3000)
    }
    const added = await send<Project>(editor, 'POST', 'projects', { name: 'Added project', teamIds }, 201)
    await expect(row(added.name)).toBeVisible()
    await send(editor, 'DELETE', `projects/${added.id}`, undefined, 204)
    await expect(row(added.name)).toHaveCount(0)
    await expect(row('Renamed 3')).toBeVisible()
    if (!destination) return
    await page.waitForLoadState('networkidle')
    await send(editor, 'PATCH', `projects/${project.id}`, { teamIds: [destination.id] })
    await expect(row('Renamed 3')).toHaveCount(0)
    await page.waitForLoadState('networkidle')
    await expect(row('Renamed 3')).toHaveCount(0)
  } finally { await other.close(); await api.stop() }
})
