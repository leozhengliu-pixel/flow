import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import { seedFixtureIssues } from './issue-list-fixture'
import type { BootstrapData } from '../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

test('the team list finishes its first load while issues are being created, then shows them', async ({ page, request, workspaceKey }) => {
  const bootstrap = await request.get('/api/issue-records/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
  expect(bootstrap.ok()).toBe(true)
  const data = await bootstrap.json() as BootstrapData
  expect(data.issueCollectionPaged).toBe(true)
  const team = data.teams[0]
  const [existing] = await seedFixtureIssues(request, workspaceKey, team.id, ['Existing issue'])
  // Above the local startup limit the team list pages from the server, as it does on a large workspace.
  await page.route(url => url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'local-store', async route => {
    const response = await route.fetch()
    const manifest = await response.json() as { issueCount?: number }
    if (typeof manifest.issueCount === 'number') manifest.issueCount = 10_000
    await route.fulfill({ response, json: manifest })
  })
  // Requests the page gives up once the writes begin (a development mount may restart the list before that).
  let writing = false
  const abandoned: string[] = []
  page.on('requestfailed', item => {
    if (writing && item.method() === 'GET' && new URL(item.url()).pathname === '/api/issue-records') abandoned.push(item.failure()?.errorText ?? 'failed')
  })
  // Hold the list's first page, as a busy server would, while another client creates issues in the same team.
  let releasing = false
  let release!: () => void
  const released = new Promise<void>(resolve => { release = resolve })
  let holding!: () => void
  const held = new Promise<void>(resolve => { holding = resolve })
  await page.route('**/api/issue-records?*', async route => {
    const url = new URL(route.request().url())
    if (releasing || route.request().method() !== 'GET' || url.searchParams.get('limit') !== '100' || url.searchParams.has('cursor')) return route.continue()
    holding()
    await released
    await route.continue().catch(() => undefined)
  })
  await page.goto(`/${workspaceKey}/team/${team.key}/all`)
  await held
  await page.waitForTimeout(1000)
  writing = true
  const created = await seedFixtureIssues(request, workspaceKey, team.id, ['Live write 1', 'Live write 2', 'Live write 3'])
  // Their realtime events reach the page while the first page is still held.
  await page.waitForTimeout(1500)
  const firstPage = page.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records' && response.request().method() === 'GET')
  releasing = true
  release()
  expect((await firstPage).status()).toBe(200)
  await expect(page.locator(`[data-issue-row-id="${existing.id}"]`)).toBeVisible()
  for (const issue of created) await expect(page.locator(`[data-issue-row-id="${issue.id}"]`)).toBeVisible()
  await expect(page.locator('[data-issue-row-id]')).toHaveCount(4)
  expect(abandoned).toEqual([])
})
