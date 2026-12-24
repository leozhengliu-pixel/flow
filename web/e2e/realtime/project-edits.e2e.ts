import { randomBytes } from 'node:crypto'
import { expect, test, type Page } from '@playwright/test'
import { apiFetch, signUp, startApi } from '../security/harness'
import type { BootstrapData, Project, Team } from '../../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

async function projectMembers(origin: string, page: Page, editor: Page, ownerReads: boolean) {
  const { workspaceKey: key } = await signUp(ownerReads ? page.context() : editor.context(), origin, 'project-owner')
  const member = await signUp(ownerReads ? editor.context() : page.context(), origin, 'project-reader')
  for (const tab of [page, editor]) await tab.goto(origin + '/sw.js')
  async function send<T>(tab: Page, method: string, path: string, body?: unknown, status = 200) {
    const result = await apiFetch(tab, method, '/api/' + path, body, key)
    expect(result.status, method + ' ' + path).toBe(status)
    return result.json as T
  }
  const [owner, guest] = ownerReads ? [page, editor] : [editor, page]
  const teamIds = [(await send<BootstrapData>(owner, 'GET', 'issue-records/bootstrap')).teams[0].id]
  const [invite] = await send<{ token: string }[]>(owner, 'POST', `workspaces/${key}/invitations`, { emails: [member.email], role: 'member', teamIds }, 201)
  await send(guest, 'POST', 'invitations/accept', { token: invite.token })
  return { key, teamIds, send, owner }
}

for (const [mode, windows, ownerReads] of [
  ['query windows', true, true],
  ['directory pages', false, false],
  ['query windows and a private team', true, false],
] as const) test(`Projects follows another member's edits with ${mode}`, async ({ browser, page }) => {
  const api = await startApi({ csp: 'off', env: windows ? { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } : {} })
  const other = await browser.newContext()
  try {
    const editor = await other.newPage()
    const { key, teamIds, send, owner } = await projectMembers(api.origin, page, editor, ownerReads)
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

test('An offscreen deletion keeps the second directory page in place', async ({ browser, page }) => {
  const api = await startApi({ csp: 'off' })
  const other = await browser.newContext()
  try {
    const editor = await other.newPage()
    const { key, teamIds, send } = await projectMembers(api.origin, page, editor, false)
    const projects: Project[] = []
    for (let i = 0; i < 192; i++) {
      projects.push(await send<Project>(editor, 'POST', 'projects', { name: 'Project ' + String(i).padStart(3, '0'), teamIds }, 201))
    }
    await page.addInitScript(key => {
      localStorage.setItem(`flow:projects:view:${key}:workspace:all`, JSON.stringify({
        grouping: 'No grouping', layout: 'list', ordering: 'Name', orderingDirection: 'asc',
        properties: ['Priority', 'Status', 'Health', 'Lead'], showClosed: 'All', showEmptyGroups: false,
      }))
    }, key)
    await page.goto(`${api.origin}/${key}/projects`)
    const scroller = page.locator('[data-virtual-columns] > div').nth(1)
    const row = (index: number) => page.getByRole('row', { name: projects[index].name, exact: true })
    await expect(scroller.locator('.lp-project-row').first()).toBeVisible()
    const height = await scroller.evaluate(el => el.scrollHeight)
    await scroller.evaluate(el => { el.scrollTop = el.scrollHeight })
    await expect.poll(() => scroller.evaluate(el => el.scrollHeight)).toBeGreaterThan(height * 1.8)
    await scroller.evaluate(el => { el.scrollTop = el.scrollHeight * 0.60 })
    await expect(row(120)).toBeInViewport()
    await expect(row(191)).not.toBeInViewport()
    await page.waitForLoadState('networkidle')
    const watch = await scroller.evaluateHandle(el => {
      const { top, bottom } = el.getBoundingClientRect()
      const visible = Array.from(el.querySelectorAll('.lp-project-row')).filter(row => {
        const rect = row.getBoundingClientRect()
        return rect.top >= top && rect.bottom <= bottom
      })
      const position = el.scrollTop
      const state = { blank: false, moved: false, lost: false, position, count: visible.length }
      const check = () => {
        if (!document.querySelector('.lp-project-row')) state.blank = true
        if (el.scrollTop !== position) state.moved = true
        if (visible.some(row => !row.isConnected)) state.lost = true
      }
      const observer = new MutationObserver(check)
      observer.observe(document.body, { childList: true, subtree: true })
      el.addEventListener('scroll', check)
      return () => { check(); observer.disconnect(); el.removeEventListener('scroll', check); return state }
    })
    const cursors: boolean[] = []
    page.on('response', response => {
      const url = new URL(response.url())
      if (url.pathname === '/api/projects' && response.ok()) cursors.push(url.searchParams.has('cursor'))
    })
    await send(editor, 'DELETE', `projects/${projects[191].id}`, undefined, 204)
    await expect.poll(() => cursors.length).toBeGreaterThan(0)
    await page.waitForLoadState('networkidle')
    const result = await watch.evaluate(stop => stop())
    expect(result.count).toBeGreaterThan(0)
    expect(result.position).toBeGreaterThan(height)
    expect(result).toMatchObject({ blank: false, lost: false, moved: false })
    await expect(row(120)).toBeInViewport()
    expect(await scroller.evaluate(el => el.scrollTop)).toBe(result.position)
    expect(cursors).toEqual([false, true])
    await scroller.evaluate(el => { el.scrollTop = el.scrollHeight })
    await expect(row(190)).toBeInViewport()
    await expect(row(191)).toHaveCount(0)
  } finally { await other.close(); await api.stop() }
})

test('A tab catching up after an access change leaves a current Projects tab in place', async ({ browser, page }) => {
  const api = await startApi({ csp: 'off', env: { FLOW_CONNECTOR_SECRET_KEY: randomBytes(32).toString('base64') } })
  const other = await browser.newContext()
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  try {
    const editor = await other.newPage()
    const { key, teamIds, send } = await projectMembers(api.origin, page, editor, false)
    const destination = await send<Team>(editor, 'POST', `workspaces/${key}/teams`, { name: 'Private group', key: 'PRV', private: true }, 201)
    const project = await send<Project>(editor, 'POST', 'projects', { name: 'Shared project', teamIds }, 201)
    const projects = `${api.origin}/${key}/projects`
    const row = (tab: Page) => tab.getByRole('row', { name: project.name })
    const journal = (url: URL) => url.pathname === '/api/realtime/events' && url.searchParams.has('authzEpoch')
    await page.route(journal, async route => { await held; await route.continue() }, { times: 1 })
    const oldStream = page.waitForRequest(request => journal(new URL(request.url())))
    await page.goto(projects)
    await oldStream
    await expect(row(page)).toBeVisible()
    const added = await send<Project>(editor, 'POST', 'projects', { name: 'New project', teamIds }, 201)
    const fresh = await page.context().newPage()
    const newStream = fresh.waitForRequest(request => journal(new URL(request.url())))
    await fresh.goto(projects)
    await newStream
    await expect(fresh.getByRole('row', { name: added.name })).toBeVisible()
    const original = await row(fresh).elementHandle()
    await page.bringToFront()
    release()
    await expect(page.getByRole('row', { name: added.name })).toBeVisible()
    expect(await original.evaluate(el => el.isConnected)).toBe(true)
    await send(editor, 'PATCH', `projects/${project.id}`, { teamIds: [destination.id] })
    for (const tab of [page, fresh]) {
      await tab.bringToFront()
      await expect(row(tab)).toHaveCount(0)
      await expect(tab.getByRole('row', { name: added.name })).toBeVisible()
      await expect(row(tab)).toHaveCount(0)
    }
  } finally { release(); await other.close(); await api.stop() }
})

test('Projects keeps its rows through an offline refresh and catches up on reconnect', async ({ browser, page }) => {
  const api = await startApi({ csp: 'off' })
  const other = await browser.newContext()
  try {
    const editor = await other.newPage()
    const { key, teamIds, send } = await projectMembers(api.origin, page, editor, false)
    const project = await send<Project>(editor, 'POST', 'projects', { name: 'Before reconnect', teamIds }, 201)
    await page.goto(`${api.origin}/${key}/projects`)
    const row = page.getByRole('row', { name: project.name })
    await expect(row).toBeVisible()
    await page.waitForLoadState('networkidle')
    const original = await row.elementHandle()
    const directory = (url: URL) => url.pathname === '/api/projects'
    // Keep the event stream available while the directory request is offline.
    await page.route(directory, route => route.abort('internetdisconnected'))
    const failed = page.waitForEvent('requestfailed', request => directory(new URL(request.url())))
    await send(editor, 'PATCH', `projects/${project.id}`, { name: 'After reconnect' })
    await failed
    await expect(row).toBeVisible()
    await page.unroute(directory)
    await page.evaluate(() => window.dispatchEvent(new Event('online')))
    await expect(page.getByRole('row', { name: 'After reconnect' })).toBeVisible()
    expect(await original.evaluate(el => el.isConnected)).toBe(true)
  } finally { await other.close(); await api.stop() }
})
