import { expect, type APIRequestContext, type Locator, type Page, type Request, type Route } from '@playwright/test'
import { test } from './workspace-fixture'

// A workspace painted from its cached copy holds writes until a fresh bootstrap confirms it. Here the first
// bootstrap fails (503, so the cached view stays and the load is retried) and the retry hangs: a create action
// must say it is waiting and has not been sent, and must reach the server exactly once after the confirmation.

type Boot = { viewer: { id: string }; teams: Array<{ id: string; key: string }> }

// The dev server compiles route chunks on first use.
const LOAD = 30_000

async function workspaceBoot(request: APIRequestContext, workspaceKey: string) {
  const response = await request.get('/api/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
  expect(response.status()).toBe(200)
  return response.json() as Promise<Boot>
}

async function waitForCachedWorkspace(page: Page, workspaceKey: string, viewerId: string) {
  const cacheKey = `flow:navigation:${viewerId}:${workspaceKey}`
  await expect.poll(async () => page.evaluate(key => Boolean(localStorage.getItem(key)), cacheKey), { timeout: 15_000 }).toBe(true)
}

const isBootstrap = (url: URL) => url.pathname === '/api/bootstrap' || url.pathname === '/api/issue-records/bootstrap'

/**
 * Waits until the app has cached the workspace, then makes the next bootstrap fail and the one after it hang.
 * holdAccountConfirmation() also holds the cheaper write-authority confirmation (a fresh account read) from then
 * on, so a held write waits for the bootstrap; release() lets both through.
 */
async function cacheThenStallBootstrap(page: Page, workspaceKey: string, viewerId: string) {
  await waitForCachedWorkspace(page, workspaceKey, viewerId)
  let release!: () => void
  const released = new Promise<void>(resolve => { release = resolve })
  const held: Route[] = []
  let failed = false
  let accountHeld = false
  await page.route(isBootstrap, async (route, request) => {
    if (request.headers()['x-workspace-key'] !== workspaceKey) return route.continue()
    if (!failed) {
      failed = true
      return route.fulfill({ status: 503, contentType: 'application/json', body: JSON.stringify({ error: 'unavailable' }) })
    }
    held.push(route)
    await released
    await route.continue().catch(() => undefined)
  })
  await page.route(url => url.pathname === '/api/account/bootstrap', async route => {
    if (!accountHeld) return route.continue()
    await released
    await route.continue().catch(() => undefined)
  })
  return { release, held: () => held.length, failedOnce: () => failed, holdAccountConfirmation: () => { accountHeld = true } }
}

function countPosts(page: Page, path: string) {
  const posts: Request[] = []
  page.on('request', request => {
    if (request.method() === 'POST' && new URL(request.url()).pathname === path) posts.push(request)
  })
  return posts
}

test.describe('writes held for a cached workspace', () => {
  test.use({ viewport: { width: 1440, height: 900 } })

  test('New document waits visibly, then posts once when the workspace is confirmed', async ({ page, request, workspaceKey }) => {
    const boot = await workspaceBoot(request, workspaceKey)
    const team = boot.teams[0]
    await page.goto(`/${workspaceKey}/team/${team.key}/documents`)
    const newDocument = page.getByRole('button', { name: 'New document', exact: true })
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    const bootstrap = await cacheThenStallBootstrap(page, workspaceKey, boot.viewer.id)
    const posts = countPosts(page, '/api/documents')

    await page.reload()
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    await expect.poll(bootstrap.held, { timeout: 10_000 }).toBeGreaterThan(0)
    bootstrap.holdAccountConfirmation()
    expect(bootstrap.failedOnce()).toBe(true)
    await newDocument.click()

    const notice = page.locator('[data-flow-toast]').filter({ hasText: 'Waiting for the workspace to be confirmed' })
    await expect(notice).toBeVisible()
    await expect(notice).toContainText('has not been sent yet')
    await expect(notice.getByRole('button', { name: 'Cancel', exact: true })).toBeVisible()
    await page.waitForTimeout(500)
    expect(posts).toHaveLength(0)

    bootstrap.release()
    await expect(page).toHaveURL(/\/document\//, { timeout: 10_000 })
    await expect(notice).toBeHidden()
    await page.waitForTimeout(500)
    expect(posts).toHaveLength(1)
  })

  test('New document posts once after the account confirms access, while the bootstrap never answers', async ({ page, request, workspaceKey }) => {
    const boot = await workspaceBoot(request, workspaceKey)
    await page.goto(`/${workspaceKey}/team/${boot.teams[0].key}/documents`)
    const newDocument = page.getByRole('button', { name: 'New document', exact: true })
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    await waitForCachedWorkspace(page, workspaceKey, boot.viewer.id)
    // Every bootstrap of this workspace stays pending, as on a server that never sends its first byte.
    const pending: Route[] = []
    await page.route(isBootstrap, (route, request) => {
      if (request.headers()['x-workspace-key'] !== workspaceKey) return route.continue()
      pending.push(route)
    })
    const accountReads: Request[] = []
    page.on('request', request => {
      if (request.method() === 'GET' && new URL(request.url()).pathname === '/api/account/bootstrap') accountReads.push(request)
    })
    const posts = countPosts(page, '/api/documents')

    await page.reload()
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    await expect.poll(() => pending.length, { timeout: 10_000 }).toBeGreaterThan(0)
    const readsBeforeClick = accountReads.length
    await newDocument.click()

    await expect(page).toHaveURL(/\/document\//, { timeout: 10_000 })
    await page.waitForTimeout(500)
    expect(posts).toHaveLength(1)
    // The write was confirmed by a fresh account read, not by the bootstrap, which is still unanswered.
    expect(accountReads.length).toBeGreaterThan(readsBeforeClick)
    await expect(page.locator('[data-flow-toast]').filter({ hasText: 'Waiting for the workspace to be confirmed' })).toBeHidden()
    await page.unrouteAll({ behavior: 'ignoreErrors' })
  })

  test('Create project waits visibly, then posts once when the workspace is confirmed', async ({ page, request, workspaceKey }) => {
    const boot = await workspaceBoot(request, workspaceKey)
    await page.goto(`/${workspaceKey}/projects/all`)
    const newProject = page.getByRole('button', { name: 'New project', exact: true }).first()
    await expect(newProject).toBeVisible({ timeout: LOAD })
    const bootstrap = await cacheThenStallBootstrap(page, workspaceKey, boot.viewer.id)
    const posts = countPosts(page, '/api/projects')

    await page.reload()
    await expect(newProject).toBeVisible({ timeout: LOAD })
    await expect.poll(bootstrap.held, { timeout: 10_000 }).toBeGreaterThan(0)
    bootstrap.holdAccountConfirmation()
    await newProject.click()
    const dialog = page.getByRole('dialog', { name: 'Create project', exact: true })
    await dialog.getByRole('textbox', { name: 'Project name', exact: true }).fill('Held project')
    await dialog.getByRole('button', { name: 'Create project', exact: true }).click()

    await expect(dialog.getByRole('status').filter({ hasText: 'The project has not been sent yet.' })).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Waiting for workspace…', exact: true })).toBeDisabled()
    await expect(dialog.getByRole('button', { name: 'Cancel', exact: true })).toBeEnabled()
    // The dialog reports the wait itself, so the global notice stays out of its way.
    await expect(page.locator('[data-flow-toast]').filter({ hasText: 'Waiting for the workspace to be confirmed' })).toBeHidden()
    await page.waitForTimeout(500)
    expect(posts).toHaveLength(0)

    bootstrap.release()
    await expect(dialog).toBeHidden({ timeout: 10_000 })
    await expect(page.locator('[data-flow-toast]').filter({ hasText: 'Waiting for the workspace to be confirmed' })).toBeHidden()
    await page.waitForTimeout(500)
    expect(posts).toHaveLength(1)
    expect(posts[0].postDataJSON()).toMatchObject({ name: 'Held project' })
  })

  test('Cancel stops a held create without sending it', async ({ page, request, workspaceKey }) => {
    const boot = await workspaceBoot(request, workspaceKey)
    await page.goto(`/${workspaceKey}/projects/all`)
    const newProject = page.getByRole('button', { name: 'New project', exact: true }).first()
    await expect(newProject).toBeVisible({ timeout: LOAD })
    const bootstrap = await cacheThenStallBootstrap(page, workspaceKey, boot.viewer.id)
    const posts = countPosts(page, '/api/projects')

    await page.reload()
    await expect(newProject).toBeVisible({ timeout: LOAD })
    await expect.poll(bootstrap.held, { timeout: 10_000 }).toBeGreaterThan(0)
    bootstrap.holdAccountConfirmation()
    await newProject.click()
    const dialog = page.getByRole('dialog', { name: 'Create project', exact: true })
    await dialog.getByRole('textbox', { name: 'Project name', exact: true }).fill('Cancelled project')
    await dialog.getByRole('button', { name: 'Create project', exact: true }).click()
    await expect(dialog.getByRole('status').filter({ hasText: 'The project has not been sent yet.' })).toBeVisible()
    await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()

    await expect(dialog.getByRole('alert')).toContainText('The change was not sent.')
    await expect(dialog.getByRole('button', { name: 'Create project', exact: true })).toBeEnabled()
    bootstrap.release()
    await page.waitForTimeout(1000)
    expect(posts).toHaveLength(0)
  })

  /** Opens the held document create, then reaches Projects by client navigation so the notice stays on screen. */
  async function openProjectDialogUnderNotice(page: Page, request: APIRequestContext, workspaceKey: string) {
    const boot = await workspaceBoot(request, workspaceKey)
    await page.goto(`/${workspaceKey}/team/${boot.teams[0].key}/documents`)
    const newDocument = page.getByRole('button', { name: 'New document', exact: true })
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    const bootstrap = await cacheThenStallBootstrap(page, workspaceKey, boot.viewer.id)
    const projectPosts = countPosts(page, '/api/projects')
    await page.reload()
    await expect(newDocument).toBeVisible({ timeout: LOAD })
    await expect.poll(bootstrap.held, { timeout: 10_000 }).toBeGreaterThan(0)
    bootstrap.holdAccountConfirmation()
    await newDocument.click()
    const notice = page.locator('[data-flow-toast]').filter({ hasText: 'Waiting for the workspace to be confirmed' })
    await expect(notice).toBeVisible()
    await page.locator(`a[href="/${workspaceKey}/projects/all"]`).first().click()
    const newProject = page.getByRole('button', { name: 'New project', exact: true }).first()
    await expect(newProject).toBeVisible({ timeout: LOAD })
    await newProject.click()
    const dialog = page.getByRole('dialog', { name: 'Create project', exact: true })
    await dialog.getByRole('textbox', { name: 'Project name', exact: true }).fill('Under notice')
    const submit = dialog.getByRole('button', { name: 'Create project', exact: true })
    await expect(submit).toBeVisible()
    return { bootstrap, projectPosts, notice, dialog, submit }
  }

  /** The element under the button's center must be the button itself (or inside it); returns that point. */
  async function expectReachable(button: Locator) {
    // Let the dialog's own open animation settle: the button's center must stop moving first.
    let previous = ''
    await expect.poll(async () => {
      const now = JSON.stringify(await button.boundingBox())
      const settled = now === previous
      previous = now
      return settled
    }, { intervals: [150] }).toBe(true)
    const box = (await button.boundingBox())!
    const x = box.x + box.width / 2
    const y = box.y + box.height / 2
    const hit = await button.evaluate((element, point) => {
      const top = document.elementFromPoint(point.x, point.y)
      if (top && (top === element || element.contains(top))) return 'button'
      return top ? `${top.tagName}.${top.className}` : 'nothing'
    }, { x, y })
    expect(hit).toBe('button')
    return { x, y }
  }

  test('a visible notice does not cover the project dialog: a pointer click submits once after confirmation', async ({ page, request, workspaceKey }) => {
    const { bootstrap, projectPosts, notice, dialog, submit } = await openProjectDialogUnderNotice(page, request, workspaceKey)
    const point = await expectReachable(submit)
    await page.mouse.click(point.x, point.y)
    await expect(dialog.getByRole('status').filter({ hasText: 'The project has not been sent yet.' })).toBeVisible()
    await expect(notice).toBeHidden()
    await page.waitForTimeout(500)
    expect(projectPosts).toHaveLength(0)
    bootstrap.release()
    await expect(dialog).toBeHidden({ timeout: 10_000 })
    await page.waitForTimeout(500)
    expect(projectPosts).toHaveLength(1)
  })

  test('a visible notice does not cover the project dialog: cancelling sends nothing', async ({ page, request, workspaceKey }) => {
    const { bootstrap, projectPosts, dialog, submit } = await openProjectDialogUnderNotice(page, request, workspaceKey)
    const point = await expectReachable(submit)
    await page.mouse.click(point.x, point.y)
    await expect(dialog.getByRole('status').filter({ hasText: 'The project has not been sent yet.' })).toBeVisible()
    const cancelPoint = await expectReachable(dialog.getByRole('button', { name: 'Cancel', exact: true }))
    await page.mouse.click(cancelPoint.x, cancelPoint.y)
    await expect(dialog.getByRole('alert')).toContainText('The change was not sent.')
    bootstrap.release()
    await page.waitForTimeout(1000)
    expect(projectPosts).toHaveLength(0)
  })
})
