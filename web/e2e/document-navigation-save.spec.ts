import { expect, type APIRequestContext, type Page } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, FlowDocument } from '../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })
test.skip(({ isMobile }) => isMobile, 'Desktop breadcrumb')

type Patches = { count: number; failing: boolean; release: () => void }

/**
 * Seeds a team document, holds its PATCH responses (the first one until `release`, optionally answering the first
 * PATCH with a 500 while `failing`), types one line and returns the team's Documents path.
 */
async function openEditedDocument(page: Page, request: APIRequestContext, workspaceKey: string, failing = false) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const boot = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const team = boot.teams[0]
  const created = await request.post('/api/documents', { headers, data: { title: 'Navigation save', content: 'Saved body', teamIds: [team.id] } })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  const patches: Patches = { count: 0, failing, release }
  await page.route(url => url.pathname === `/api/documents/${doc.id}`, async route => {
    if (route.request().method() !== 'PATCH') return route.continue()
    patches.count++
    await held
    if (patches.failing) return route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify({ error: 'save failed' }) })
    return route.continue()
  })
  await page.goto(`/${workspaceKey}/document/${doc.slugId}`, { waitUntil: 'domcontentloaded' })
  const first = page.locator('.document-editor .ProseMirror p').first()
  await expect(first).toHaveText('Saved body')
  await first.click()
  await page.keyboard.press('End')
  await page.keyboard.insertText(' typed')
  await expect(first).toHaveText('Saved body typed')
  return { patches, documentsPath: `/${workspaceKey}/team/${team.key}/documents` }
}

test('a held breadcrumb click shows saving feedback at once and navigates when the save is acknowledged', async ({ page, request, workspaceKey }) => {
  const { patches, documentsPath } = await openEditedDocument(page, request, workspaceKey)
  const start = Date.now()
  await page.getByRole('navigation', { name: 'Document breadcrumb' }).getByRole('link', { name: 'Documents' }).click()
  await expect(page.getByText('Saving…')).toBeVisible({ timeout: 500 })
  expect(Date.now() - start).toBeLessThan(1500)
  await expect.poll(() => patches.count).toBeGreaterThan(0)
  expect(new URL(page.url()).pathname).not.toBe(documentsPath)
  patches.release()
  await expect(page).toHaveURL(new RegExp(`${documentsPath}$`))
  await expect(page.getByText('Saving…')).toBeHidden()
})

test('a failed save keeps the page with Retry and Stay on page, and a successful retry navigates', async ({ page, request, workspaceKey }) => {
  const { patches, documentsPath } = await openEditedDocument(page, request, workspaceKey, true)
  await page.getByRole('navigation', { name: 'Document breadcrumb' }).getByRole('link', { name: 'Documents' }).click()
  await expect(page.getByText('Saving…')).toBeVisible({ timeout: 500 })
  patches.release()
  await expect(page.getByText('Could not save your changes')).toBeVisible()
  await expect(page.getByRole('button', { name: 'Stay on page' }).or(page.getByRole('link', { name: 'Stay on page' }))).toBeVisible()
  expect(new URL(page.url()).pathname).not.toBe(documentsPath)
  await expect(page.locator('.document-editor .ProseMirror p').first()).toHaveText('Saved body typed')
  patches.failing = false
  await page.getByRole('button', { name: 'Retry', exact: true }).click()
  await expect(page).toHaveURL(new RegExp(`${documentsPath}$`))
})
