import { expect, type Request } from '@playwright/test'
import { test } from './workspace-fixture'
import type { ProjectServerWindowPage } from '../src/lib/query-window-api'

test.setTimeout(90_000)

function projectPage(request: Request, continuation = false) {
  const url = new URL(request.url())
  return request.method() === 'GET' && url.pathname === '/api/sync/records' &&
    url.searchParams.get('kind') === 'projects' && url.searchParams.has('window') &&
    url.searchParams.has('cursor') === continuation
}

test('renders the first project page and requests the next page from the pager', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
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
  const { items: firstItems, nextCursor, offset, total } = await firstPage.json() as ProjectServerWindowPage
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
  const [secondPage] = await Promise.all([
    page.waitForResponse(response => projectPage(response.request(), true)),
    next.click(),
  ])
  expect(secondPage.ok()).toBe(true)
  const { items: lastItems, offset: lastOffset, hasMore } = await secondPage.json() as ProjectServerWindowPage
  expect(lastOffset).toBe(100)
  expect(lastItems).toHaveLength(10)
  expect(hasMore).toBe(false)
  await expect(page.getByText('Project 0100', { exact: true })).toBeVisible()
  await expect(previous).toBeEnabled()
  await expect(next).toBeDisabled()
  expect(continuations).toBe(1)
  await previous.click()
  await scroller.evaluate(element => { element.scrollTop = 0 })
  await expect(page.getByText('Project 0000', { exact: true })).toBeVisible()
  expect(await page.evaluate(() => document.documentElement.scrollWidth > innerWidth)).toBe(false)
})
