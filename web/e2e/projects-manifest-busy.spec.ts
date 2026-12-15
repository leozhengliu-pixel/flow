import { expect, type APIRequestContext, type Page } from '@playwright/test'
import { test } from './workspace-fixture'

const manifestURL = (url: URL) => url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'projects-page'
const directoryURL = (url: URL) => url.pathname === '/api/projects'

async function seedDirectory(request: APIRequestContext, workspaceKey: string, chinese: boolean) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  expect((await request.patch('/api/account/settings', { headers, data: {
    language: chinese ? 'zh-CN' : 'en-US', interfaceTheme: chinese ? 'Dark' : 'Light',
  } })).ok()).toBeTruthy()
  const bootstrap = await request.get('/api/bootstrap', { headers })
  expect(bootstrap.ok()).toBeTruthy()
  const { teams } = await bootstrap.json() as { teams: Array<{ id: string }> }
  const names = [chinese ? '\u661f\u706b' : 'QA', 'Customer onboarding and reporting follow-up']
  for (const name of names) {
    const created = await request.post('/api/projects', { headers, data: { name, teamIds: [teams[0].id] } })
    expect(created.status()).toBe(201)
  }
  return names
}

async function forceBusyManifest(page: Page) {
  let requests = 0
  await page.route(manifestURL, route => {
    requests++
    return route.fulfill({ status: 503, headers: { 'Retry-After': '30' }, json: { error: 'Workspace is busy' } })
  })
  return () => requests
}

for (const entry of ['direct', 'inbox'] as const) {
  test(`opens Projects from ${entry} after one busy manifest`, async ({ page, request, workspaceKey, isMobile }) => {
    const chinese = entry === 'inbox'
    const names = await seedDirectory(request, workspaceKey, chinese)
    const projectsPath = `/${workspaceKey}/projects/all`
    const loading = page.getByLabel(chinese ? '\u6b63\u5728\u52a0\u8f7d\u9879\u76ee' : 'Loading projects')
    const projectsLabel = chinese ? '\u9879\u76ee' : 'Projects'
    await page.setViewportSize(isMobile ? { width: 390, height: 844 } : { width: 1440, height: 900 })
    const manifestRequests = await forceBusyManifest(page)
    const release = Promise.withResolvers<void>()
    let compatibilityBootstraps = 0
    let directoryRequests = 0
    page.on('response', response => {
      if (new URL(response.url()).pathname === '/api/issue-records/bootstrap' &&
          response.request().headers()['x-flow-projection'] === 'project-list' && response.ok()) compatibilityBootstraps++
    })
    await page.route(directoryURL, async route => {
      expect(route.request().headers()['x-workspace-key']).toBe(workspaceKey)
      directoryRequests++
      await release.promise
      await route.continue()
    })

    try {
      if (entry === 'inbox') {
        await page.goto(`/${workspaceKey}/inbox`)
        await expect(page.getByRole('heading', { name: '\u6536\u4ef6\u7bb1', exact: true })).toBeVisible()
        if (isMobile) await page.getByRole('button', { name: '\u6253\u5f00\u4fa7\u8fb9\u680f', exact: true }).click()
        await page.getByRole('link', { name: projectsLabel, exact: true }).and(page.locator(`a[href="${projectsPath}"]`)).click()
      } else {
        await page.goto(projectsPath)
      }
      await expect(page).toHaveURL(new RegExp(`${projectsPath}$`))
      await expect(page.getByRole('heading', { name: projectsLabel, exact: true })).toBeVisible()
      await expect(page.locator('html')).toHaveAttribute('data-theme', chinese ? 'dark' : 'light')
      await expect(loading).toBeVisible()
      await expect.poll(() => directoryRequests).toBe(1)
      // From the inbox, Projects opens on the loaded workspace snapshot: no manifest or compatibility bootstrap.
      if (entry === 'inbox') expect(compatibilityBootstraps).toBe(0)
      else expect(compatibilityBootstraps).toBeGreaterThan(0)
      expect(manifestRequests()).toBe(entry === 'inbox' ? 0 : 1)
      for (const name of names) await expect(page.getByText(name, { exact: true })).toHaveCount(0)
      if (process.env.FLOW_CI_SHOTS) {
        await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/projects-${entry}-${isMobile ? 'phone' : 'desktop'}-loading.png`, scale: 'css', animations: 'disabled' })
      }
    } finally {
      release.resolve()
    }

    const directory = page.locator('.lp-projects')
    for (const name of names) await expect(directory.getByText(name, { exact: true })).toBeVisible()
    await expect(loading).toBeHidden()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    expect(manifestRequests()).toBe(entry === 'inbox' ? 0 : 1)
    if (process.env.FLOW_CI_SHOTS) {
      await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/projects-${entry}-${isMobile ? 'phone' : 'desktop'}-ready.png`, scale: 'css', animations: 'disabled' })
    }
  })
}

for (const chinese of [false, true]) test(`retries Projects startup and directory errors in ${chinese ? 'zh-CN' : 'en-US'}`, async ({ page, request, workspaceKey, isMobile }) => {
  const [name] = await seedDirectory(request, workspaceKey, chinese)
  await page.addInitScript(({ locale, theme }) => {
    localStorage.setItem('flow:locale', locale)
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: theme }))
  }, { locale: chinese ? 'zh-CN' : 'en-US', theme: chinese ? 'dark' : 'light' })
  await page.setViewportSize(isMobile ? chinese ? { width: 375, height: 812 } : { width: 390, height: 844 } : { width: 1440, height: 900 })
  const manifestRequests = await forceBusyManifest(page)
  let compatibilityRequests = 0
  let directoryRequests = 0
  await page.route('**/api/issue-records/bootstrap', route => {
    if (route.request().headers()['x-flow-projection'] !== 'project-list') return route.continue()
    if (++compatibilityRequests > 3) return route.continue()
    return route.fulfill({ status: 503, json: { error: 'Workspace is busy' } })
  })
  await page.route(directoryURL, route => {
    if (++directoryRequests > 1) return route.continue()
    return route.fulfill({ status: 503, json: { error: 'Directory is busy' } })
  })

  await page.goto(`/${workspaceKey}/projects/all`)
  await expect(page.getByRole('alert').getByText(chinese ? '\u65e0\u6cd5\u52a0\u8f7d\u5de5\u4f5c\u533a' : 'Unable to load workspace')).toBeVisible()
  await expect(page.locator('html')).toHaveAttribute('data-theme', chinese ? 'dark' : 'light')
  expect(directoryRequests).toBe(0)
  expect(compatibilityRequests).toBe(3)
  expect(manifestRequests()).toBe(3)
  const startupRetry = page.getByRole('alert').getByRole('button', { name: chinese ? '\u91cd\u8bd5' : 'Retry', exact: true })
  await expect(startupRetry).toBeEnabled()
  if (!isMobile) await startupRetry.hover()
  await startupRetry.focus()
  await expect(startupRetry).toBeFocused()
  const reviewKey = `${isMobile ? 'phone' : 'desktop'}-${chinese ? 'zh-CN' : 'en-US'}`
  if (process.env.FLOW_CI_SHOTS) {
    await startupRetry.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/projects-startup-retry-${reviewKey}.png`, scale: 'css', animations: 'disabled' })
  }
  await startupRetry.press('Enter')
  await expect(page.getByRole('heading', { name: chinese ? '\u65e0\u6cd5\u52a0\u8f7d\u9879\u76ee' : "Projects couldn't load" })).toBeVisible()
  const directoryRetry = page.getByRole('alert').getByRole('button', { name: chinese ? '\u91cd\u8bd5' : 'Try again', exact: true })
  await expect(directoryRetry).toBeEnabled()
  if (!isMobile) await directoryRetry.hover()
  await directoryRetry.focus()
  await expect(directoryRetry).toBeFocused()
  if (process.env.FLOW_CI_SHOTS) {
    await directoryRetry.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/projects-directory-retry-${reviewKey}.png`, scale: 'css', animations: 'disabled' })
  }
  await directoryRetry.press('Enter')
  await expect(page.locator('.lp-projects').getByText(name, { exact: true })).toBeVisible()
  expect(compatibilityRequests).toBeGreaterThanOrEqual(4)
  expect(directoryRequests).toBe(2)
  expect(manifestRequests()).toBe(4)
})
