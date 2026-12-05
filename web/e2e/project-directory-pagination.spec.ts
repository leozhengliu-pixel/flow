import { expect, type Request, type Response } from '@playwright/test'
import { test } from './workspace-fixture'
import type { ProjectServerWindowPage } from '../src/lib/query-window-api'

test.setTimeout(90_000)
test.use({ timezoneId: 'UTC' })

function projectPage(request: Request, continuation = false) {
  const url = new URL(request.url())
  return request.method() === 'GET' && url.pathname === '/api/sync/records' &&
    url.searchParams.get('kind') === 'projects' && url.searchParams.has('window') &&
    url.searchParams.has('cursor') === continuation
}

test('renders the first project page and recovers Next after a concurrent write', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const settings = await request.patch('/api/account/settings', { headers, data: { timezone: 'UTC' } })
  expect(settings.ok()).toBe(true)
  const bootstrap = await request.get('/api/bootstrap?projection=project-list', { headers })
  expect(bootstrap.ok()).toBeTruthy()
  const { teams: [team] } = await bootstrap.json()
  for (let index = 0; index < 110; index++) {
    const response = await request.post('/api/projects', {
      headers, data: { name: `Project ${String(index).padStart(4, '0')}`, teamIds: [team.id] },
    })
    expect(response.status()).toBe(201)
  }
  let continuations = 0
  page.on('request', request => {
    if (projectPage(request, true)) continuations++
  })
  const continuationPages: Response[] = []
  page.on('response', response => {
    if (projectPage(response.request(), true)) continuationPages.push(response)
  })
  // Hold realtime delivery so Next uses the cursor from the visible page.
  await page.route(url => url.pathname === '/api/realtime/events', () => undefined)
  await page.addInitScript(key => {
    localStorage.setItem(`flow:projects:view:${key}:workspace:all`, JSON.stringify({
      grouping: 'No grouping', groupOrder: 'asc', layout: 'list', ordering: 'Name', orderingDirection: 'asc',
      properties: ['Priority', 'Status', 'Health', 'Lead'], showClosed: 'All', showEmptyGroups: false,
    }))
  }, workspaceKey)
  const [manifest, firstPage] = await Promise.all([
    page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'projects-page'
    }),
    page.waitForResponse(response => projectPage(response.request())),
    page.goto(`/${workspaceKey}/projects/all`),
  ])
  expect(manifest.ok()).toBe(true)
  expect(firstPage.ok()).toBe(true)
  const { items: firstItems, nextCursor, offset, total, revision, authzEpoch } = await firstPage.json() as ProjectServerWindowPage
  expect(offset).toBe(0)
  expect(total).toBe(110)
  expect(firstItems).toHaveLength(100)
  expect(nextCursor).toBeTruthy()
  await expect(page.getByText('Project 0000', { exact: true })).toBeVisible()
  expect(await page.locator('.lp-project-row').count()).toBeLessThan(50)
  const pager = page.locator('.scale-p19-project-pager')
  const previous = pager.getByRole('button').first()
  const next = pager.getByRole('button').last()
  await expect(previous).toBeDisabled()
  await expect(next).toBeEnabled()
  const scroller = page.locator('[data-virtual-columns] > div').nth(1)
  await scroller.evaluate(element => { element.scrollTop = element.scrollHeight })
  await expect(page.getByText('Project 0099', { exact: true })).toBeInViewport()
  expect(continuations).toBe(0)
  const renamedProject = 'Z project renamed during paging'
  await page.route(url => url.pathname === '/api/sync/records' && url.searchParams.get('kind') === 'projects' &&
    url.searchParams.has('window') && url.searchParams.has('cursor'), async route => {
    const write = await request.patch(`/api/projects/${firstItems[0].id}`, { headers, data: { name: renamedProject } })
    expect(write.ok()).toBe(true)
    await route.continue()
  }, { times: 1 })
  const [stalePage] = await Promise.all([
    page.waitForResponse(response => projectPage(response.request(), true)),
    next.click(),
  ])
  expect(stalePage.status()).toBe(409)
  expect(await stalePage.json()).toMatchObject({ code: 'CONFLICT', error: 'Sync cursor changed; reload the manifest' })
  await expect(pager).toContainText('101\u2013110 / 110')
  expect(continuationPages.map(response => response.status())).toEqual([409, 200])
  const recovered = await continuationPages[1].json() as ProjectServerWindowPage
  expect(recovered).toMatchObject({ offset: 100, total: 110, authzEpoch, hasMore: false })
  expect(recovered.revision).not.toBe(revision)
  expect(recovered.items).toHaveLength(10)
  expect(recovered.items[0].name).toBe('Project 0101')
  expect(recovered.items.at(-1)?.name).toBe(renamedProject)
  await expect(page.getByText('Project 0101', { exact: true })).toBeVisible()
  await expect(previous).toBeEnabled()
  await expect(next).toBeDisabled()
  expect(continuations).toBe(2)
  await expect(page.getByText('Sync cursor changed; reload the manifest')).toHaveCount(0)
  await previous.click()
  await scroller.evaluate(element => { element.scrollTop = 0 })
  await expect(page.getByText('Project 0001', { exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth)).toBe(false)
})
