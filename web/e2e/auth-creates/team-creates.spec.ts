import { expect, request as apiRequest, test, type APIRequestContext, type Page, type Request, type Response, type Route } from '@playwright/test'
import crypto from 'node:crypto'
import { join } from 'node:path'
import { seedFixtureIssues } from '../issue-list-fixture'
import { createFixtureWorkspace } from '../workspace-fixture'
import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance } from '../acceptance-fixture'
import type { BootstrapData, Cycle, FlowDocument, Issue, Project, Release, ReleasePipeline, TeamPinnedResource } from '../../src/types/flow'

// Document creation and Team resources against the real API with authentication on, as a workspace member who is
// not the owner, in a public and a private team: no route mocks for these flows. Each create must reach the server
// exactly once and succeed, cold and after a reload that paints the workspace from its cache (writes held until
// the server confirms the workspace). The last tests degrade only the follow-up workspace refresh (never a write)
// to prove a confirmed create is never reported as failed or kept from opening.

const API = process.env.FLOW_AUTH_CREATES_API ?? 'http://127.0.0.1:4193'
const LOAD = 45_000

type Team = { id: string; key: string }
type SessionState = Awaited<ReturnType<APIRequestContext['storageState']>>
type Fixture = { workspace: string; alternateWorkspace: string; ownerEmail: string; email: string; ownerState: SessionState; memberState: SessionState; password: string; publicTeam: Team; privateTeam: Team }

async function call<T>(context: APIRequestContext, method: 'GET' | 'POST' | 'PATCH', path: string, data?: unknown, workspace?: string): Promise<T> {
  const response = await context.fetch(`${API}${path}`, { method, data, headers: workspace ? { 'X-Workspace-Key': workspace } : {} })
  expect(response.status(), `${method} ${path}`).toBeLessThan(300)
  return response.status() === 204 ? undefined as T : await response.json() as T
}

/** Signs up (dev verification token), verifies and signs in: a real session in this request context. */
async function account(name: string, email: string, password: string) {
  const context = await apiRequest.newContext({ baseURL: API })
  const registered = await call<{ verificationToken: string }>(context, 'POST', '/api/auth/register', { name, email, password })
  await call(context, 'POST', '/api/auth/verify-email', { token: registered.verificationToken })
  await call(context, 'POST', '/api/auth/login', { email, password })
  return context
}

let fixture: Fixture

test.beforeAll(async () => {
  const run = crypto.randomBytes(4).toString('hex')
  const password = crypto.randomBytes(12).toString('base64url')
  const ownerEmail = `owner-${run}@example.test`
  const owner = await account('张 伟', ownerEmail, password)
  const workspace = `creates-${run}`
  await createFixtureWorkspace(owner, 'Creates', workspace)
  const publicTeam = await call<Team>(owner, 'POST', `/api/workspaces/${workspace}/teams`, { name: 'Platform', key: `PL${run.slice(0, 3).toUpperCase()}` })
  const privateTeam = await call<Team>(owner, 'POST', `/api/workspaces/${workspace}/teams`, { name: 'Security', key: `SE${run.slice(0, 3).toUpperCase()}`, private: true })
  const email = `member-${run}@example.test`
  const member = await account('Team Member', email, password)
  const invitations = await call<Array<{ token: string }>>(owner, 'POST', `/api/workspaces/${workspace}/invitations`, { emails: [email], role: 'member', teamIds: [publicTeam.id, privateTeam.id] })
  await call(member, 'POST', '/api/invitations/accept', { token: invitations[0].token })
  const alternateWorkspace = `alternate-${run}`
  await createFixtureWorkspace(owner, 'Alternate', alternateWorkspace)
  const ownerState = await owner.storageState()
  const memberState = await member.storageState()
  await owner.dispose()
  await member.dispose()
  fixture = { workspace, alternateWorkspace, ownerEmail, email, ownerState, memberState, password, publicTeam, privateTeam }
})

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('keeps the requested workspace when visiting sign-in', async ({ page }) => {
    const rememberAlternate = async (context: APIRequestContext) => {
      const response = await context.put('/api/account/last-workspace', { data: { workspaceKey: fixture.alternateWorkspace } })
      expect(response.status()).toBe(204)
    }
    const owner = await apiRequest.newContext({ baseURL: API, storageState: fixture.ownerState })
    try {
      await rememberAlternate(owner)
      await call(owner, 'PATCH', '/api/account/settings', { language: profile.locale, interfaceTheme: profile.colorScheme }, fixture.workspace)
      await setAcceptanceAppearance(page, profile)
      const destination = `/${fixture.workspace}/team/${fixture.publicTeam.key}/documents?source=sign-in#documents`
      const loginPath = `/login?returnTo=${encodeURIComponent(destination)}`
      const documents = page.getByRole('button', { name: profile.locale === 'zh-CN' ? '新建文档' : 'New document', exact: true }).first()
      // Cover password submission on both layouts without exhausting the local auth budget.
      if (profile.name === 'desktop-en-US-light' || profile.name === 'phone-zh-CN-dark') {
        await page.goto(loginPath)
        await page.locator('input[name="email"]').fill(fixture.ownerEmail)
        await page.locator('input[name="password"]').fill(fixture.password)
        await page.locator('form .auth-primary').click()
        await expect(page).toHaveURL(destination, { timeout: LOAD })
        await expect(documents).toBeVisible({ timeout: LOAD })
      } else {
        await page.context().addCookies(fixture.ownerState.cookies)
      }

      await rememberAlternate(page.request)
      await page.goto(loginPath)
      await expect(page).toHaveURL(destination)
      await expect(documents).toBeVisible({ timeout: LOAD })
      await expectAcceptanceAppearance(page, profile)
      await acceptanceShot(page, 'sign-in-target', profile.name)
    } finally {
      await page.close()
      await call(owner, 'PATCH', '/api/account/settings', { language: 'en-US', interfaceTheme: 'system' }, fixture.workspace)
      await owner.dispose()
    }
  })
})

test('displays a two-character author avatar and lead chip on phone Activity', async ({ page }) => {
  const profile = acceptanceProfiles.find(item => item.name === 'phone-zh-CN-dark')!
  const { workspace, publicTeam } = fixture
  await page.context().addCookies(fixture.ownerState.cookies)
  await page.setViewportSize(profile.viewport)
  await page.emulateMedia({ colorScheme: profile.colorScheme })
  await setAcceptanceAppearance(page, profile, workspace)
  try {
    const { viewer } = await call<BootstrapData>(page.request, 'GET', '/api/bootstrap', undefined, workspace)
    const project = await call<Project>(page.request, 'POST', '/api/projects', { name: '项目', teamIds: [publicTeam.id], leadId: viewer.id }, workspace)
    await call(page.request, 'POST', `/api/projects/${project.id}/updates`, { body: '项目进展顺利。', health: 'onTrack' }, workspace)
    await page.goto(`/${workspace}/project/${project.slugId}/activity`)
    const update = page.locator('.project-activity__update')
    await expect(update.getByText('项目进展顺利。')).toBeVisible({ timeout: LOAD })
    await expect(update.locator('[data-script="cjk"][data-initials="2"]')).toHaveText('张伟')
    await expectAcceptanceAppearance(page, profile)
    await acceptanceCrop(update, 'activity-cjk-avatar')
    await page.getByRole('button', { name: '打开项目详情', exact: true }).click()
    const lead = page.locator('.project-lead-trigger')
    await expect(lead.locator('[data-script="cjk"][data-initials="2"]')).toHaveText('张伟')
    await expect(lead).toContainText('张 伟')
    await acceptanceCrop(lead, 'activity-cjk-lead')
  } finally {
    await call(page.request, 'PATCH', '/api/account/settings', { language: 'en-US', interfaceTheme: 'system' }, workspace)
  }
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

async function signInWithBusyAccount(page: Page) {
  const destination = `/${fixture.workspace}/team/${fixture.publicTeam.key}/documents`
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(`/login?returnTo=${encodeURIComponent(destination)}`)
  await page.getByLabel('Email address').fill(fixture.email)
  await page.locator('input[name="password"]').fill(fixture.password)
  const submit = page.getByRole('button', { name: 'Continue', exact: true })
  const shots = process.env.FLOW_CONFIRMED_WRITE_SHOTS
  let sendLogin!: () => void
  const heldLogin = new Promise<void>(resolve => { sendLogin = resolve })
  await page.route('**/api/auth/login', async route => {
    await heldLogin
    await route.continue()
  })
  let finishRead!: () => void
  const heldRead = new Promise<void>(resolve => { finishRead = resolve })
  let reading = false
  const matcher = (url: URL) => url.pathname === '/api/account/bootstrap'
  await page.route(matcher, async route => {
    reading = true
    await heldRead
    await route.fulfill({ status: 503, json: { error: 'Account read temporarily unavailable' } })
  })
  const login = page.waitForResponse(response => new URL(response.url()).pathname === '/api/auth/login' && response.request().method() === 'POST')
  try {
    await submit.hover()
    await page.getByRole('button', { name: 'Forgot password?' }).press('Tab')
    await expect(submit).toBeFocused()
    if (shots) await page.screenshot({ path: join(shots, 'sign-in-ready.png'), animations: 'disabled' })
    await submit.click()
    await expect(page.locator('form .auth-primary')).toBeDisabled()
    if (shots) await page.screenshot({ path: join(shots, 'sign-in-pending.png'), animations: 'disabled' })
    sendLogin()
    expect((await login).status()).toBe(200)
    await expect.poll(() => reading).toBe(true)
    await expect(page).toHaveURL(destination)
    await expect(page.getByRole('heading', { name: 'Log in to Flow' })).toBeHidden()
  } finally {
    sendLogin()
    finishRead()
  }
  await expect(page.getByText('Unable to load workspace')).toBeVisible()
  await page.unroute(matcher)
  await page.getByRole('button', { name: 'Retry', exact: true }).click()
  await expect(page.getByRole('button', { name: 'New document', exact: true }).first()).toBeEnabled({ timeout: LOAD })
  if (shots) await page.screenshot({ path: join(shots, 'sign-in-destination.png'), animations: 'disabled' })
}

for (const provider of ['email', 'google']) {
  test(`${provider} sign-in hands off to mobile while account bootstrap is held`, async ({ page, context }) => {
    await page.setViewportSize({ width: 390, height: 844 })
    await page.emulateMedia({ colorScheme: 'dark' })
    const params = new URLSearchParams({ isMobileAppLogin: '1', mobileRedirectUri: 'flow://auth' })
    let path = '/auth/google/callback'
    const account = (url: URL) => url.pathname === '/api/account/bootstrap'
    if (provider === 'email') {
      const { loginToken } = await call<{ loginToken: string }>(page.request, 'POST', '/api/auth/magic-link', { email: fixture.email })
      params.set('email', fixture.email)
      params.set('authToken', loginToken)
      path = '/auth/email'
    } else {
      // The web callback starts after the provider redirect, with a valid server session in the browser.
      await context.addCookies(fixture.memberState.cookies)
    }
    let hold = false
    let exchanges = 0
    if (provider === 'email') {
      page.on('request', request => { if (new URL(request.url()).pathname === '/api/auth/token-login') exchanges++ })
      page.on('response', response => {
        if (new URL(response.url()).pathname === '/api/auth/token-login' && response.ok()) hold = true
      })
    }
    let requested = false
    let release!: () => void
    const held = new Promise<void>(resolve => { release = resolve })
    await page.route(account, async route => {
      if (!hold) {
        if (provider === 'google') hold = true
        await route.continue()
        return
      }
      requested = true
      await held
      await route.fulfill({ status: 503, json: { error: 'Account read temporarily unavailable' } })
    })
    try {
      await page.goto(`${path}?${params}`)
      await expect.poll(() => requested).toBe(true)
      await expect(page.getByRole('link', { name: 'Open Flow' })).toHaveAttribute('href', 'flow://auth')
      await expect(page).toHaveURL(/\/mobile-auth\?/)
      if (provider === 'email') expect(exchanges).toBe(1)
      const shots = process.env.FLOW_CONFIRMED_WRITE_SHOTS
      if (shots) await page.screenshot({ path: join(shots, `sign-in-${provider}-handoff.png`), animations: 'disabled' })
    } finally {
      release()
    }
  })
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
      await signInWithBusyAccount(page)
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
      await page.context().addCookies(fixture.memberState.cookies)
      const creates = ['/api/documents', `/api/teams/${fixture.publicTeam.id}/resources`]
      let refreshAfterCreate = false
      page.on('request', request => {
        if (request.isNavigationRequest()) refreshAfterCreate = false
      })
      page.on('response', response => {
        if (response.status() === 201 && response.request().method() === 'POST' && creates.includes(new URL(response.url()).pathname)) {
          refreshAfterCreate = true
        }
      })
      await page.route(workspaceRead, route => refreshAfterCreate ? degrade(route) : route.continue())
      await createFromDocumentsTab(page, fixture.publicTeam)
      await pinNewDocument(page, fixture.publicTeam)
      await addLink(page, fixture.publicTeam, `https://example.com/${name.replace(/\W+/g, '-')}`)
      await expect(notice(page).filter({ hasText: /Could not create document/ })).toHaveCount(0)
      await page.unrouteAll({ behavior: 'ignoreErrors' })
    })
  }
})

const workspaceRead = (url: URL) => ['/api/bootstrap', '/api/issue-records/bootstrap'].includes(url.pathname)
const retryable = (route: Route) => route.fulfill({ status: 503, headers: { 'Retry-After': '30' }, json: { error: 'Workspace snapshot is busy; retry later' } })

type Write = readonly [method: 'POST' | 'PATCH' | 'PUT', path: string, status: number]

async function confirmedWhileReadsAreDegraded(page: Page, mode: 'held' | '503', writes: Write[], complete: () => Promise<void>, expectRefresh = false) {
  const requests = writes.map(() => [] as Request[])
  const observe = (request: Request) => {
    const index = writes.findIndex(([method, path]) => request.method() === method && new URL(request.url()).pathname === path)
    if (index >= 0) requests[index].push(request)
  }
  const errors: string[] = []
  const recordError = (error: Error) => errors.push(error.message)
  let intercepted = 0
  let release!: () => void
  const gate = new Promise<void>(resolve => { release = resolve })
  const intercept = async (route: Route) => {
    if (route.request().method() !== 'GET') return route.fallback()
    intercepted++
    if (mode === 'held') await gate
    await retryable(route)
  }
  page.on('request', observe)
  page.on('pageerror', recordError)
  await page.route(workspaceRead, intercept)
  try {
    await complete()
    if (expectRefresh) await expect.poll(() => intercepted).toBeGreaterThan(0)
    await expect(page.locator('[data-flow-toast][data-kind="error"]')).toHaveCount(0)
    const results = await Promise.all(requests.map(async (batch, index) => {
      expect(batch, `${writes[index][0]} ${writes[index][1]}`).toHaveLength(1)
      const response = await batch[0].response()
      expect(response?.status()).toBe(writes[index][2])
      return response!
    }))
    release()
    await page.unrouteAll({ behavior: 'wait' })
    await expect(page.locator('[data-flow-toast][data-kind="error"]')).toHaveCount(0)
    for (const batch of requests) expect(batch).toHaveLength(1)
    expect(errors).toEqual([])
    return results
  } finally {
    release()
    await page.unrouteAll({ behavior: 'wait' })
    page.off('request', observe)
    page.off('pageerror', recordError)
  }
}

test.describe('confirmed writes with degraded workspace reads', () => {
  test.use({ viewport: { width: 1440, height: 900 } })
  let owner: APIRequestContext
  let targetProject: Project
  let targetIssue: Issue
  let cycle: Cycle
  let pipeline: ReleasePipeline
  let release: Release
  const candidates: Record<string, { id: string; name: string }> = {}

  const read = <T,>(path: string) => call<T>(owner, 'GET', path, undefined, fixture.workspace)

  test.beforeAll(async () => {
    owner = await apiRequest.newContext({ baseURL: API, storageState: fixture.ownerState })
    const { workspace, publicTeam } = fixture
    const issues = await seedFixtureIssues(owner, workspace, publicTeam.id, Array.from({ length: 120 }, (_, index) => `Metadata fixture issue ${index + 1}`))
    targetIssue = issues[0]
    for (let index = 0; index < 12; index++) {
      const project = await call<Project>(owner, 'POST', '/api/projects', { name: `Metadata fixture project ${index + 1}`, teamIds: [publicTeam.id] }, workspace)
      if (!index) targetProject = project
      await call(owner, 'POST', '/api/documents', { title: `Metadata fixture document ${index + 1}`, projectIds: [project.id], teamIds: [publicTeam.id] }, workspace)
    }
    await call(owner, 'PATCH', `/api/teams/${publicTeam.id}/cycle-settings`, { enabled: true, autoCreate: true, durationWeeks: 2, upcomingCount: 1 }, workspace)
    cycle = (await read<BootstrapData>('/api/bootstrap')).cycles.find(item => item.teamId === publicTeam.id && item.status === 'upcoming')!
    expect(cycle?.id).toBeTruthy()
    pipeline = await call(owner, 'POST', '/api/release-pipelines', { name: 'Deployments', type: 'scheduled', teamIds: [publicTeam.id], stages: ['Planned'], stageStatuses: { Planned: 'planned' } }, workspace)
    release = await call(owner, 'POST', '/api/releases', { name: 'Release notes fixture', pipelineId: pipeline.id, stage: 'Planned', status: 'planned' }, workspace)
    for (const mode of ['held', '503']) {
      const name = `Candidate ${mode}`
      const email = `${mode}-${workspace}@example.test`
      const candidate = await account(name, email, fixture.password)
      try {
        const invitations = await call<Array<{ token: string }>>(owner, 'POST', `/api/workspaces/${workspace}/invitations`, { emails: [email], role: 'member', teamIds: [fixture.privateTeam.id] })
        await call(candidate, 'POST', '/api/invitations/accept', { token: invitations[0].token })
        const boot = await read<BootstrapData>('/api/bootstrap')
        candidates[mode] = { id: boot.users.find(user => user.email === email)!.id, name }
      } finally { await candidate.dispose() }
    }
  })

  test.afterAll(async () => { await owner?.dispose() })

  for (const mode of ['held', '503'] as const) {
    test(`each core write completes with ${mode} workspace reads`, async ({ page }, testInfo) => {
      const log = recordRequests(page)
      try {
        await page.context().addCookies(fixture.ownerState.cookies)
        const { workspace, publicTeam: team } = fixture
        const root = `/${workspace}`
        const teamRoot = `${root}/team/${team.key}`
        const projectRoute = `${root}/project/${targetProject.slugId}/overview`
        const documentWrite: Write = ['POST', '/api/documents', 201]
        const pinWrite: Write = ['POST', `/api/teams/${team.id}/resources`, 201]
        const openEditor = async (button: ReturnType<Page['getByRole']>) => {
          await button.click()
          await expect(page).toHaveURL(/\/document\//)
          await expect(page.getByRole('textbox', { name: 'Document content' })).toBeEditable()
        }
        const documentCount = async () => (await read<FlowDocument[]>('/api/documents')).length
        const createDocumentOnce = async (button: ReturnType<Page['getByRole']>, also: Write[] = [], expectRefresh = true) => {
          const before = await documentCount()
          const [created] = await confirmedWhileReadsAreDegraded(page, mode, [documentWrite, ...also], () => openEditor(button), expectRefresh)
          const document = await created.json() as FlowDocument
          expect(new URL(page.url()).pathname).toBe(`${root}/document/${document.slugId}`)
          expect(await documentCount()).toBe(before + 1)
          return document
        }

        await test.step('document from Documents', async () => {
          await page.goto(`${teamRoot}/documents`)
          const button = page.getByRole('button', { name: 'New document', exact: true }).first()
          await expect(button).toBeEnabled({ timeout: LOAD })
          await createDocumentOnce(button)
        })
        await test.step('document from Team resources', async () => {
          await openResourceMenu(page, team)
          const document = await createDocumentOnce(page.getByRole('menuitem', { name: 'New document', exact: true }), [pinWrite])
          const pins = await read<{ resources: TeamPinnedResource[] }>(`/api/teams/${team.id}/resources`)
          expect(pins.resources.filter(pin => pin.resourceId === document.id)).toHaveLength(1)
        })
        await test.step('document from Project Overview', async () => {
          await page.goto(projectRoute)
          await page.getByRole('button', { name: 'Add document or link…' }).click()
          const doc = await createDocumentOnce(page.getByRole('menuitem', { name: 'Create new document…' }))
          expect((await read<Project>(`/api/projects/${targetProject.id}`)).resources.filter(item => item.id === doc.id)).toHaveLength(1)
        })
        await test.step('document from Cycle details', async () => {
          await page.goto(`${teamRoot}/cycle/${cycle.number}`)
          const details = page.getByRole('button', { name: 'Open cycle details' })
          await expect(page.getByRole('button', { name: /cycle details/ })).toBeVisible()
          if (await details.isVisible()) await details.click()
          await page.getByRole('button', { name: 'Add document or link…' }).click()
          const doc = await createDocumentOnce(page.getByRole('button', { name: 'Create new document…' }), [['POST', `/api/cycles/${cycle.id}/resources`, 201]])
          const boot = await read<BootstrapData>('/api/bootstrap')
          expect(boot.cycles.find(item => item.id === cycle.id)?.resources.filter(item => item.documentId === doc.id)).toHaveLength(1)
        })
        await test.step('document from Release details', async () => {
          await page.goto(`${root}/pipeline/${pipeline.slugId}/release/${release.slugId}/issues`)
          await page.getByRole('button', { name: 'Add document or link…' }).click()
          const doc = await createDocumentOnce(page.getByRole('menuitem', { name: 'Create new document…' }), [['PATCH', `/api/releases/${release.id}`, 200]])
          expect((await read<Release>(`/api/releases/${release.id}`)).resources?.filter(item => item.documentId === doc.id)).toHaveLength(1)
        })
        await test.step('document from an issue', async () => {
          await page.goto(`${root}/issue/${targetIssue.identifier}`)
          await page.getByRole('button', { name: 'Issue options', exact: true }).click()
          const doc = await createDocumentOnce(page.getByRole('option', { name: /^Add document/ }), [], false)
          expect(doc.issueId).toBe(targetIssue.id)
          const shots = process.env.FLOW_CI_SHOTS
          if (shots) await page.screenshot({ path: join(shots, `issue-document-${mode}.png`), animations: 'disabled' })
        })
        await test.step('team and project links', async () => {
          const link = `https://example.com/${mode}/runbook`
          await openResourceMenu(page, team)
          await page.getByRole('menuitem', { name: 'New link…', exact: true }).click()
          const teamDialog = page.getByRole('dialog', { name: 'Add link to team' })
          await teamDialog.getByLabel('URL').fill(link)
          await confirmedWhileReadsAreDegraded(page, mode, [pinWrite], async () => {
            await teamDialog.getByRole('button', { name: 'Add link', exact: true }).click()
            await expect(teamDialog).toBeHidden()
            await expect(page.locator(`a.team-resource-row[href="${link}"]`)).toHaveCount(1)
          })
          expect((await read<{ resources: TeamPinnedResource[] }>(`/api/teams/${team.id}/resources`)).resources.filter(item => item.url === link)).toHaveLength(1)

          await page.goto(projectRoute)
          await page.getByRole('button', { name: 'Add document or link…' }).click()
          await page.getByRole('menuitem', { name: 'Add a link…' }).click()
          const projectDialog = page.getByRole('dialog', { name: 'Add link to project' })
          await projectDialog.getByLabel('URL').fill(link)
          await confirmedWhileReadsAreDegraded(page, mode, [['POST', `/api/projects/${targetProject.id}/resources`, 201]], async () => {
            await projectDialog.getByRole('button', { name: 'Add link', exact: true }).click()
            await expect(projectDialog).toBeHidden()
            await expect(page.locator(`.project-overview__resources a[href="${link}"]`)).toHaveCount(1)
          })
          expect((await read<Project>(`/api/projects/${targetProject.id}`)).resources.filter(item => item.url === link)).toHaveLength(1)
        })
        await test.step('create a project and issue', async () => {
          const projectName = `Confirmed project ${mode}`
          await page.goto(`${root}/projects/all`)
          await page.getByRole('button', { name: 'New project', exact: true }).first().click()
          const projectDialog = page.getByRole('dialog', { name: 'Create project', exact: true })
          await projectDialog.getByRole('textbox', { name: 'Project name', exact: true }).fill(projectName)
          await confirmedWhileReadsAreDegraded(page, mode, [['POST', '/api/projects', 201]], async () => {
            await projectDialog.getByRole('button', { name: 'Create project', exact: true }).click()
            await expect(projectDialog).toBeHidden()
          })
          expect((await read<BootstrapData>('/api/bootstrap')).projects.filter(item => item.name === projectName)).toHaveLength(1)

          const issueTitle = `Confirmed issue ${mode}`
          await page.goto(`${teamRoot}/all`)
          await page.getByRole('button', { name: 'New issue', exact: true }).first().click()
          const issueDialog = page.getByRole('dialog', { name: /(?:New|Create) issue/ })
          await issueDialog.getByLabel('Issue title').fill(issueTitle)
          await confirmedWhileReadsAreDegraded(page, mode, [['POST', '/api/issue-records', 201]], async () => {
            await issueDialog.getByRole('button', { name: 'Create issue', exact: true }).click()
            await expect(issueDialog).toBeHidden()
          })
          expect((await read<BootstrapData>('/api/bootstrap')).issues.filter(item => item.title === issueTitle)).toHaveLength(1)
        })
        await test.step('rename a team and add a member', async () => {
          const name = `Platform ${mode}`
          await page.goto(`${teamRoot}/overview`)
          const title = page.getByRole('textbox', { name: 'Team name', exact: true })
          await title.fill(name)
          await confirmedWhileReadsAreDegraded(page, mode, [['PATCH', `/api/workspaces/${workspace}/teams/${team.id}`, 200]], async () => {
            await title.press('Tab')
            await expect(page.getByRole('heading', { name, exact: true })).toBeVisible()
          }, true)
          expect((await read<BootstrapData>('/api/bootstrap')).teams.filter(item => item.name === name).map(item => item.id)).toEqual([team.id])

          await page.goto(`${teamRoot}/members`)
          await page.getByRole('button', { name: 'Add a member' }).click()
          const members = page.getByRole('dialog', { name: /Add members to/ })
          await members.getByRole('button', { name: 'Select members' }).click()
          await page.getByRole('menuitemcheckbox', { name: candidates[mode].name }).click()
          await page.keyboard.press('Escape')
          await confirmedWhileReadsAreDegraded(page, mode, [['PUT', `/api/workspaces/${workspace}/teams/${team.id}/members/${candidates[mode].id}`, 204]], async () => {
            await members.getByRole('button', { name: 'Add members', exact: true }).click()
            await expect(members).toBeHidden()
            await expect(page.getByRole('link', { name: new RegExp(candidates[mode].name) })).toHaveCount(1)
          }, true)
          const boot = await read<BootstrapData>('/api/bootstrap')
          expect(boot.teamMembers.filter(item => item.teamId === team.id && item.userId === candidates[mode].id)).toHaveLength(1)
        })
      } finally {
        await testInfo.attach('requests', { body: log.join('\n'), contentType: 'text/plain' })
      }
    })
  }
})
