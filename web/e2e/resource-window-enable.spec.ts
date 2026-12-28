import { expect, type Page, type Locator } from '@playwright/test'
import { mkdirSync } from 'node:fs'
import { test } from './resource-window-fixture'

const artifacts = process.env.FLOW_SCALE_P20_ARTIFACTS ?? '/tmp/codex-scale-p20-enable'
mkdirSync(`${artifacts}/shots`, { recursive: true })

test.use({ launchOptions: { args: ['--disable-gpu', '--num-raster-threads=1', '--disable-partial-raster'] } })

for (const width of [1440, 390]) {
  test.describe(`resource windows ${width}`, () => {
    const height = width === 1440 ? 900 : 844
    test.use({ viewport: { width, height }, contextOptions: { screen: { width, height } }, deviceScaleFactor: 1, isMobile: width < 500, hasTouch: width < 500 })
    test('real record transports preserve screens and document, trash, people and picker behavior', async ({ page, request, workspaceKey, resourceWindowURL }) => {
      test.setTimeout(180_000)
      const headers = { 'X-Workspace-Key': workspaceKey }
      const language = width === 1440 ? 'en-US' : 'zh-CN'
      const timezone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
      expect((await request.patch('/api/account/settings', { headers, data: {
        language, interfaceTheme: width === 1440 ? 'Dark' : 'Light', timezone, pulseSchedule: 'never',
      } })).ok()).toBe(true)
      expect((await request.patch('/api/account/profile', { headers, data: { displayName: '王明', username: 'p20-viewer' } })).ok()).toBe(true)
      let core = await (await request.get('/api/bootstrap', { headers })).json()
      expect((await request.patch(`/api/workspaces/${workspaceKey}/members/${core.viewer.id}`, { headers, data: { displayName: '王明', email: `p20-${workspaceKey}@example.test` } })).ok()).toBe(true)
      core = await (await request.get('/api/bootstrap', { headers })).json()
      const created = await request.post('/api/documents', { headers, data: { title: 'P20 review document', content: 'The saved current body.', teamIds: [core.teams[0].id], subscriberIds: [core.viewer.id] } })
      expect(created.status()).toBe(201)
      const doc = await created.json()
      const creatorName = doc.creator.displayName || doc.creator.name
      const imported = await request.post(`/api/workspace/documents/${doc.id}/revisions/import`, { headers, data: { title: doc.title, content: 'An earlier saved body.', createdAt: '2026-10-01T12:00:00Z' } })
      expect(imported.ok(), await imported.text()).toBe(true)
      const historical = (await imported.json()).revision.id as string
      const requests: string[] = []
      page.on('request', req => { if (new URL(req.url()).pathname.startsWith('/api/')) requests.push(req.url()) })
      const visit = async (name: string, path: string, prepare: (page: Page) => Promise<Locator | void>) => {
        await page.goto(`${resourceWindowURL}/${workspaceKey}/${path}`)
        const crop = await prepare(page)
        await page.evaluate(() => document.fonts.ready)
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
        const options = { path: `${artifacts}/shots/window-${width}-${name}.png`, animations: 'disabled', caret: 'hide', scale: 'css' } as const
        if (crop) await crop.screenshot(options)
        else await page.screenshot(options)
      }
      const stream = page.waitForRequest(request => new URL(request.url()).pathname === '/api/realtime/events')
      await visit('document', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page')).toContainText('The saved current body.', { timeout: 15_000 })
      })
      const streamParams = new URL((await stream).url()).searchParams
      expect(streamParams.has('sync')).toBe(false)
      expect(streamParams.get('since')).toMatch(/^\d+$/)
      await visit('owner-focus', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page')).toContainText('The saved current body.')
        await page.locator('.document-meta-trigger').click()
        const owner = page.getByRole('button', { name: /^(Change owner|更改所有者)$/ })
        if (width < 500) await owner.tap()
        else {
          await owner.hover()
          await owner.focus()
          await owner.press('Enter')
        }
        const search = page.getByRole('textbox', { name: /Change owner|更改所有者/ })
        await search.fill(creatorName)
        await expect(page.getByRole('option').filter({ hasText: creatorName })).toBeVisible()
        return search.locator('xpath=ancestor::*[@role="dialog"][1]')
      })
      await visit('subscribers-selected', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page')).toContainText('The saved current body.')
        await page.getByRole('button', { name: /^(Change document subscribers|更改文档订阅者)$/ }).click()
        const row = page.locator('.document-subscribers__row').first()
        await expect(row).toHaveAttribute('aria-checked', 'true')
        await row.hover(); await row.focus()
        return page.locator('.document-subscribers')
      })
      await page.route('**/api/documents/*/access', route => route.fulfill({ status: 501, json: {} }))
      await visit('compatibility-access-disabled', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page')).toContainText('The saved current body.')
        await page.locator('.document-title-actions [aria-haspopup="menu"]').click()
        await page.getByRole('menuitem', { name: /^(Share…|分享…)$/ }).click()
        await expect(page.locator('.document-access footer button').last()).toBeDisabled()
        return page.locator('.document-access')
      })
      await page.unroute('**/api/documents/*/access')
      await visit('history-current', `document/${doc.slugId}?history`, async page => {
        await expect(page.locator('.document-history-dialog')).toBeVisible()
        await expect(page.locator('.document-history-doc')).toContainText('saved current body')
        await expect(page.locator('.document-history-doc')).toContainText('earlier')
        await expect(page.locator('.document-history-restore')).toBeDisabled()
        if (width < 500) {
          await page.getByRole('combobox', { name: /Select document version|选择文档版本/ }).selectOption(historical)
          await page.getByRole('combobox', { name: /Select document version|选择文档版本/ }).selectOption('current')
        } else {
          await page.locator('.document-history-version').last().click()
          await page.locator('.document-history-version').first().click()
        }
        await expect(page.locator('.document-history-doc')).toContainText('earlier')
        await page.locator('.document-history-doc').click()
        return page.locator('.document-history-dialog')
      })
      await visit('history-selected', `document/${doc.slugId}?history`, async page => {
        await expect(page.locator('.document-history-dialog')).toBeVisible()
        if (width < 500) await page.getByRole('combobox', { name: /Select document version|选择文档版本/ }).selectOption(historical)
        else await page.locator('.document-history-version').last().click()
        await expect(page.locator('.document-history-doc')).toContainText('An earlier saved body.')
        await expect(page.locator('.document-history-restore')).toBeEnabled()
        await page.locator('.document-history-doc').click()
        return page.locator('.document-history-dialog')
      })
      await visit('directory', `team/${core.teams[0].key}/documents`, async page => {
        const row = page.locator('[data-document-id]').filter({ hasText: doc.title })
        await expect(row).toBeVisible()
        await row.hover(); await row.focus(); await page.keyboard.press('x')
        await expect(row).toHaveAttribute('data-selected', 'true')
      })
      expect((await request.delete(`/api/documents/${doc.id}`, { headers })).ok()).toBe(true)
      await visit('trash-directory', `team/${core.teams[0].key}/archive/recently-deleted-documents`, async page => {
        await expect(page.locator('.archive-doc-row')).toContainText(doc.title)
      })
      await visit('trash-direct', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page.is-deleted')).toContainText('The saved current body.')
        await page.locator('.document-title-actions [aria-haspopup="menu"]').click()
      })
      const trashRead = await request.get(`/api/resource-windows/trash?resourceId=${doc.id}`, { headers })
      expect(trashRead.ok()).toBe(true)
      const entry = await trashRead.json()
      expect(entry.links).toBeUndefined()
      const restored = page.waitForResponse(response => new URL(response.url()).pathname === `/api/trash/${entry.id}/restore`)
      await page.getByRole('menuitem', { name: /^(Restore document|恢复文档)$/ }).click()
      expect((await restored).ok()).toBe(true)
      await visit('restored', `document/${doc.slugId}`, async page => {
        await expect(page.locator('.document-page:not(.is-deleted)')).toContainText('The saved current body.')
      })
      await page.locator('.document-title').fill('P20 metadata-only rename')
      await page.locator('.document-title').press('Tab')
      await expect.poll(async () => (await (await request.get(`/api/documents/${doc.id}`, { headers })).json()).title).toBe('P20 metadata-only rename')
      expect((await (await request.get(`/api/documents/${doc.id}`, { headers })).json()).content).toBe('The saved current body.')
      expect((await request.patch(`/api/workspaces/${workspaceKey}/members/${core.viewer.id}`, { headers, data: { displayName: '王明', email: `p20-${workspaceKey}@example.test` } })).ok()).toBe(true)
      const memberName = '王明'
      await visit('people-search', 'settings/members', async page => {
        await expect(page.locator('.settings-workspace-members')).toBeVisible()
        await page.locator('.settings-members-toolbar input').first().fill(memberName)
        await expect(page.locator('.settings-members-directory')).toContainText(memberName)
      })
      expect(requests.some(url => url.includes('/api/resource-windows/members'))).toBe(true)
      expect(requests.some(url => url.includes('/api/resource-windows/trash?resourceId='))).toBe(true)
      expect(requests.some(url => url.includes(`/history/${historical}`))).toBe(true)
      expect(requests.filter(url => new URL(url).pathname === '/api/bootstrap')).toEqual([])
    })
  })
}
