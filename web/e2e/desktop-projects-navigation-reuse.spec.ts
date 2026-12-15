import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData } from '../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

const reloadPath = (url: URL) => url.pathname === '/api/issue-records/bootstrap' || url.pathname === '/api/sync/manifest'

// Projects opens on the loaded workspace snapshot: going to Projects and back,
// and into a project and back, reads only the project directory. It never
// reloads the workspace bootstrap and never shows the startup screen.
test('opens Projects and returns without a workspace reload or the startup screen', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  for (const name of ['Navigation alpha', 'Navigation beta']) {
    expect((await request.post('/api/projects', { headers, data: { name, teamIds: [data.teams[0].id] } })).status()).toBe(201)
  }
  const reloads: string[] = []
  page.on('request', request => {
    const url = new URL(request.url())
    if (reloadPath(url)) reloads.push(`${url.pathname}${url.search} ${request.headers()['x-flow-projection'] ?? 'full'}`)
  })
  await page.goto(`/${workspaceKey}/inbox`)
  await expect(page.locator('.flow-startup')).toHaveCount(0, { timeout: 15_000 })
  const projectsLink = page.getByRole('complementary', { name: 'Workspace navigation' }).locator(`a[href="/${workspaceKey}/projects/all"]`)
  await expect(projectsLink).toBeVisible()
  // Startup and the realtime refresh for the seeded projects settle first.
  await expect.poll(async () => {
    const seen = reloads.length
    await page.waitForTimeout(1500)
    return reloads.length === seen
  }, { timeout: 20_000 }).toBe(true)
  reloads.length = 0
  await page.evaluate(() => {
    const flags = window as unknown as { startupSeen: boolean }
    flags.startupSeen = false
    new MutationObserver(() => { if (document.querySelector('.flow-startup')) flags.startupSeen = true }).observe(document.body, { childList: true, subtree: true })
  })
  const row = page.getByRole('row', { name: 'Navigation alpha' })

  await projectsLink.click()
  await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/projects/all$`))
  await expect(row).toBeVisible()
  await page.goBack()
  await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/inbox$`))
  await expect(projectsLink).toBeVisible()
  await page.goForward()
  await expect(row).toBeVisible()
  await row.getByText('Navigation alpha', { exact: true }).click()
  await expect(page).toHaveURL(/\/project\/[^/]+\/overview$/)
  await expect(page.getByRole('textbox', { name: 'Project name' })).toHaveValue('Navigation alpha')
  await page.goBack()
  await expect(row).toBeVisible()
  await expect(page.getByRole('row', { name: 'Navigation beta' })).toBeVisible()

  expect(reloads).toEqual([])
  expect(await page.evaluate(() => (window as unknown as { startupSeen: boolean }).startupSeen)).toBe(false)
})
