import { expect, request as apiRequest, test, type APIRequestContext, type Page, type Request, type Response } from '@playwright/test'
import crypto from 'node:crypto'

// Document creation and Team resources against the real API with authentication on, as a workspace member who is
// not the owner, in a public and a private team: no route mocks for these flows. Each create must reach the server
// exactly once and succeed, cold and after a reload that paints the workspace from its cache (writes held until
// the server confirms the workspace). The last tests degrade only the follow-up workspace refresh (never a write)
// to prove a confirmed create is never reported as failed or kept from opening.

const API = process.env.FLOW_AUTH_CREATES_API ?? 'http://127.0.0.1:4193'
const LOAD = 45_000

type Team = { id: string; key: string }
type Fixture = { workspace: string; email: string; password: string; publicTeam: Team; privateTeam: Team }

async function call<T>(context: APIRequestContext, method: 'GET' | 'POST', path: string, data?: unknown, workspace?: string): Promise<T> {
  const response = await context.fetch(`${API}${path}`, { method, data, headers: workspace ? { 'X-Workspace-Key': workspace } : {} })
  expect(response.status(), `${method} ${path}`).toBeLessThan(300)
  return response.status() === 204 ? undefined as T : await response.json() as T
}

/** Signs up (dev verification token), verifies and signs in: a real session in this request context. */
async function account(name: string, email: string, password: string) {
  const context = await apiRequest.newContext()
  const registered = await call<{ verificationToken: string }>(context, 'POST', '/api/auth/register', { name, email, password })
  await call(context, 'POST', '/api/auth/verify-email', { token: registered.verificationToken })
  await call(context, 'POST', '/api/auth/login', { email, password })
  return context
}

let fixture: Fixture

test.beforeAll(async () => {
  const run = crypto.randomBytes(4).toString('hex')
  const password = crypto.randomBytes(12).toString('base64url')
  const owner = await account('Workspace Owner', `owner-${run}@example.test`, password)
  const workspace = `creates-${run}`
  await call(owner, 'POST', '/api/workspaces', { name: 'Creates', urlKey: workspace, tutorial: false })
  const publicTeam = await call<Team>(owner, 'POST', `/api/workspaces/${workspace}/teams`, { name: 'Platform', key: `PL${run.slice(0, 3).toUpperCase()}` })
  const privateTeam = await call<Team>(owner, 'POST', `/api/workspaces/${workspace}/teams`, { name: 'Security', key: `SE${run.slice(0, 3).toUpperCase()}`, private: true })
  const email = `member-${run}@example.test`
  const member = await account('Team Member', email, password)
  const invitations = await call<Array<{ token: string }>>(owner, 'POST', `/api/workspaces/${workspace}/invitations`, { emails: [email], role: 'member', teamIds: [publicTeam.id, privateTeam.id] })
  await call(member, 'POST', '/api/invitations/accept', { token: invitations[0].token })
  await owner.dispose()
  await member.dispose()
  fixture = { workspace, email, password, publicTeam, privateTeam }
})

/** Every API request of the page, its status and timing, kept for the failure report. */
function recordRequests(page: Page) {
  const log: string[] = []
  const started = new Map<Request, number>()
  page.on('request', request => { if (new URL(request.url()).pathname.startsWith('/api/')) started.set(request, Date.now()) })
  page.on('requestfinished', async request => {
    const began = started.get(request)
    if (began === undefined) return
    started.delete(request)
    log.push(`${request.method()} ${new URL(request.url()).pathname} ${(await request.response())?.status()} ${Date.now() - began}ms`)
  })
  page.on('requestfailed', request => { if (started.delete(request)) log.push(`${request.method()} ${new URL(request.url()).pathname} failed: ${request.failure()?.errorText}`) })
  page.on('console', message => { if (message.type() === 'error') log.push(`console: ${message.text().slice(0, 200)}`) })
  return log
}

/** Responses of `method path` from now on. */
function responses(page: Page, method: string, path: string) {
  const seen: Response[] = []
  page.on('response', response => { if (response.request().method() === method && new URL(response.url()).pathname === path) seen.push(response) })
  return seen
}

async function signIn(page: Page) {
  await page.goto('/login')
  await page.locator('input[name="email"]').fill(fixture.email)
  await page.locator('input[name="password"]').fill(fixture.password)
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`/${fixture.workspace}(/|$)`), { timeout: LOAD })
}

const notice = (page: Page) => page.locator('[data-flow-toast]')

async function createFromDocumentsTab(page: Page, team: Team) {
  await page.goto(`/${fixture.workspace}/team/${team.key}/documents`)
  const posts = responses(page, 'POST', '/api/documents')
  const button = page.getByRole('button', { name: 'New document', exact: true }).first()
  await expect(button).toBeEnabled({ timeout: LOAD })
  await button.click()
  await expect(page).toHaveURL(/\/document\//, { timeout: LOAD })
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0].status()).toBe(201)
}

async function openResourceMenu(page: Page, team: Team) {
  await page.goto(`/${fixture.workspace}/team/${team.key}/overview`)
  const add = page.getByRole('button', { name: 'Add resources' }).first()
  await expect(add).toBeVisible({ timeout: LOAD })
  await add.click()
}

async function pinNewDocument(page: Page, team: Team) {
  const posts = responses(page, 'POST', '/api/documents')
  const pins = responses(page, 'POST', `/api/teams/${team.id}/resources`)
  await openResourceMenu(page, team)
  await page.getByRole('menuitem', { name: 'New document', exact: true }).click()
  await expect(page).toHaveURL(/\/document\//, { timeout: LOAD })
  await expect.poll(() => pins.length, { timeout: LOAD }).toBe(1)
  expect(posts.map(response => response.status())).toEqual([201])
  expect(pins[0].status()).toBe(201)
}

async function addLink(page: Page, team: Team, url: string) {
  const pins = responses(page, 'POST', `/api/teams/${team.id}/resources`)
  await openResourceMenu(page, team)
  await page.getByRole('menuitem', { name: 'New link…', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Add link to team' })
  await dialog.getByLabel('URL').fill(url)
  await dialog.getByRole('button', { name: 'Add link', exact: true }).click()
  await expect(dialog).toBeHidden()
  await expect.poll(() => pins.length, { timeout: LOAD }).toBe(1)
  expect(pins[0].status()).toBe(201)
  await expect(page.locator(`a.team-resource-row[href="${url}"]`)).toBeVisible({ timeout: LOAD })
  await expect(notice(page).filter({ hasText: /membership required|Could not/i })).toHaveCount(0)
}

test.describe('creates as a team member with authentication on', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('documents, team documents and team links, cold and after a cached reload', async ({ page }, testInfo) => {
    const log = recordRequests(page)
    try {
      await signIn(page)
      for (const team of [fixture.publicTeam, fixture.privateTeam]) {
        await createFromDocumentsTab(page, team)
        await pinNewDocument(page, team)
        await addLink(page, team, `https://example.com/${team.key.toLowerCase()}-runbook`)
      }
      // The workspace is cached now: a reload paints it from the cache and holds writes until the server confirms
      // the workspace (its bootstrap, or the cheaper account answer). Act at once, before the bootstrap lands.
      const accountReads = responses(page, 'GET', '/api/account/bootstrap')
      const posts = responses(page, 'POST', '/api/documents')
      await page.goto(`/${fixture.workspace}/team/${fixture.publicTeam.key}/documents`)
      await page.reload()
      const button = page.getByRole('button', { name: 'New document', exact: true }).first()
      await expect(button).toBeEnabled({ timeout: LOAD })
      await button.click()
      await expect(page).toHaveURL(/\/document\//, { timeout: LOAD })
      await expect.poll(() => posts.length).toBe(1)
      expect(posts[0].status()).toBe(201)
      expect(accountReads.every(response => response.status() === 200)).toBe(true)
      await pinNewDocument(page, fixture.publicTeam)
      await addLink(page, fixture.publicTeam, 'https://example.com/after-reload')
    } finally {
      await testInfo.attach('requests', { body: log.join('\n'), contentType: 'text/plain' })
    }
  })

  // Only the workspace refresh that follows a confirmed create is degraded (the create itself goes to the server).
  for (const [name, degrade] of [
    ['a refresh that answers 503', (route: import('@playwright/test').Route) => route.fulfill({ status: 503, headers: { 'Retry-After': '30' }, contentType: 'application/json', body: '{"error":"Workspace snapshot is busy; retry later"}' })],
    ['a refresh that never answers', () => undefined],
  ] as const) {
    test(`a confirmed create opens and stays created with ${name}`, async ({ page }) => {
      await signIn(page)
      await page.goto(`/${fixture.workspace}/team/${fixture.publicTeam.key}/documents`)
      await expect(page.getByRole('button', { name: 'New document', exact: true }).first()).toBeEnabled({ timeout: LOAD })
      await page.route(url => url.pathname === '/api/issue-records/bootstrap' || url.pathname === '/api/bootstrap', route => degrade(route))
      await createFromDocumentsTab(page, fixture.publicTeam)
      await pinNewDocument(page, fixture.publicTeam)
      await addLink(page, fixture.publicTeam, `https://example.com/${name.replace(/\W+/g, '-')}`)
      await expect(notice(page).filter({ hasText: /Could not create document/ })).toHaveCount(0)
      await page.unrouteAll({ behavior: 'ignoreErrors' })
    })
  }
})
