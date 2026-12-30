import { expect } from '@playwright/test'
import { test } from './workspace-fixture'

test('opens team Documents without waiting for the Loops page module', async ({ isMobile, page, request, workspaceKey }) => {
  await page.setViewportSize(isMobile ? { width: 390, height: 844 } : { width: 1440, height: 900 })
  const headers = { 'X-Workspace-Key': workspaceKey }
  const bootstrap = await request.get('/api/bootstrap', { headers })
  expect(bootstrap.ok()).toBe(true)
  const { teams: [team] } = await bootstrap.json()
  const title = 'Team startup document'
  const document = await request.post('/api/documents', { headers, data: { title, teamIds: [team.id] } })
  expect(document.status()).toBe(201)

  let release = () => {}
  const pending = new Promise<void>(resolve => { release = resolve })
  const loopsModule = (url: URL) => /\/components\/loops\/loops-page\.tsx$|\/assets\/loops-page-[^/]+\.js$/.test(url.pathname)
  await page.route(loopsModule, async route => {
    await pending
    await route.continue()
  })

  const teamPath = `/${workspaceKey}/team/${team.key}`
  const tabs = page.getByRole('navigation', { name: 'Team views' })
  try {
    await page.goto(`${teamPath}/overview`)
    // The Loops module stays held back, so a slow first page load only needs time.
    const documents = tabs.getByRole('link', { name: 'Documents', exact: true })
    await expect(documents).toBeVisible({ timeout: 20_000 })
    await documents.click()
    await expect(page).toHaveURL(`${teamPath}/documents`)
    await expect(page.locator('.team-documents').getByText(title, { exact: true })).toBeVisible()

    let loops = tabs.getByRole('link', { name: 'Loops', exact: true })
    if (!await loops.isVisible()) {
      await tabs.locator('[data-team-tab-active], button.team-home-tabs-overflow-pill').click()
      loops = page.getByRole('menu', { name: 'Team views' }).getByRole('menuitem', { name: 'Loops', exact: true })
    }
    await Promise.all([
      page.waitForRequest(request => loopsModule(new URL(request.url()))),
      loops.click(),
    ])
    await expect(page).toHaveURL(`${teamPath}/loops`)
    await expect(tabs.locator('a[aria-current="page"]')).toHaveAttribute('href', `${teamPath}/loops`)
  } finally {
    release()
  }
  await expect(page.getByRole('region', { name: 'Loops' })).toBeVisible()
})
