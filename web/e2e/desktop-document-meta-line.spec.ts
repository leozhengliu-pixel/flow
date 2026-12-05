import { expect } from '@playwright/test'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument } from '../src/types/flow'
import { modelRecordKey, type SyncWireRecord } from '../src/lib/sync-wire'

const NOW = '2026-12-02T12:00:00.000Z'
const EDITED = '2026-12-02T11:58:00.000Z'

for (const profile of acceptanceProfiles) test.describe(`document metadata line ${profile.name}`, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone, timezoneId: 'America/Los_Angeles' })

  test('names the last editor under the title, counts up on its own and opens owner and last edit', async ({ page, request, workspaceKey }) => {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const team = bootstrap.teams[0]
    const created = await request.post('/api/documents', { headers: workspaceHeaders(workspaceKey), data: { title: 'Meta line check', content: 'A paragraph that gives the document a body.', teamIds: [team.id] } })
    expect(created.status()).toBe(201)
    const doc = await created.json() as FlowDocument
    const editor = { id: 'editor-1', name: 'Ada Lovelace', displayName: 'Ada Lovelace', email: 'ada@example.test', active: true }
    const restyle = (item: FlowDocument): FlowDocument => ({ ...item, updatedAt: EDITED, updatedBy: editor, revisions: [] })
    await page.route(url => url.pathname === '/api/sync/batch' && url.searchParams.get('surface') === 'resource-window', async route => {
      const response = await route.fetch()
      if (!response.ok()) return route.fulfill({ response })
      const data = await response.json() as { items: SyncWireRecord[] }
      for (const item of data.items) {
        const { kind, id } = modelRecordKey(item.key)
        if (kind === 'document' && id === doc.id && item.data) item.data = restyle(item.data as FlowDocument)
      }
      await route.fulfill({ response, json: data })
    })
    await page.route(/\/api\/documents\/[^/?]+(?:\?.*)?$/, async route => {
      if (route.request().method() !== 'GET') return route.continue()
      const response = await route.fetch()
      await route.fulfill({ response, json: restyle(await response.json() as FlowDocument) })
    })
    await page.clock.install({ time: new Date(NOW) })
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await expectAcceptanceAppearance(page, profile)

    const trigger = page.locator('.document-meta-trigger')
    const label = trigger.locator('.document-meta-trigger__text')
    const zh = profile.locale === 'zh-CN'
    await expect(label).toHaveText(zh ? '更新于2分钟前' : 'Updated 2min ago')
    await expect(trigger).toHaveAttribute('aria-label', zh ? /^文档信息; / : /^Document metadata; Updated 2 minutes ago; Owned by .+; Last edited by Ada Lovelace$/)

    // It sits right under the title: 4px below it, a 24px pill whose left padding keeps the avatar on the title's edge.
    const title = (await page.getByRole('textbox', { name: /Document title|文档标题/ }).boundingBox())!
    const box = (await trigger.boundingBox())!
    expect(box.height).toBe(24)
    expect(Math.round(box.y - (title.y + title.height))).toBe(4)
    expect(Math.round(box.x + 6 - title.x)).toBe(0)
    await expect(trigger.locator('[data-user-avatar]')).toHaveCount(2)
    expect((await trigger.locator('[data-user-avatar]').first().boundingBox())!.width).toBe(14)
    await expect(trigger).toHaveCSS('font-size', '12px')
    await expect(trigger).toHaveCSS('border-radius', '9999px')
    await expect(page.locator('.document-header .document-meta-trigger')).toHaveCount(0)

    // The label counts up without a reload.
    await page.clock.fastForward('03:00')
    await expect(label).toHaveText(zh ? '更新于5分钟前' : 'Updated 5min ago')

    // Hover tints the pill; a click opens the popover with the owner and the last edit.
    if (!profile.phone) {
      const resting = await trigger.evaluate(element => getComputedStyle(element).backgroundColor)
      await trigger.hover()
      await expect.poll(() => trigger.evaluate(element => getComputedStyle(element).backgroundColor)).not.toBe(resting)
    }
    await trigger.click()
    const popover = page.locator('.document-meta-popover')
    await expect(popover).toBeVisible()
    await popover.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
    await expect(popover.locator('.document-meta-popover__label')).toHaveText(zh ? ['所有者', '最后编辑者'] : ['Owned by', 'Last edit by'])
    await expect(popover).toContainText('Ada Lovelace')
    const popoverBox = (await popover.boundingBox())!
    expect(Math.round(popoverBox.y - (box.y + box.height))).toBe(4)
    expect(popoverBox.height).toBeGreaterThanOrEqual(72)
    if (profile.name === 'desktop-en-US-light') {
      const refreshed = page.waitForResponse(response => response.request().method() === 'GET' && new URL(response.url()).pathname === '/api/account/settings')
      const updated = await request.patch('/api/account/settings', { headers: workspaceHeaders(workspaceKey), data: { timezone: 'UTC' } })
      expect(updated.ok()).toBe(true)
      expect((await refreshed).ok()).toBe(true)
      await expect(popover).toBeVisible()
    }
    const history = popover.getByRole('button', { name: /Open document history|打开文档历史/ })
    if (!profile.phone) {
      await page.mouse.move(0, 0)
      await history.focus()
    }
    await acceptanceShot(page, 'document-meta-line', profile.name)

    // The last edit opens the document history.
    await history.click()
    await expect(page.getByRole('dialog').filter({ hasText: /History|历史/ }).first()).toBeVisible()
  })

  test('says Created while the body is empty and keeps the line for a document without a recorded editor', async ({ page, request, workspaceKey }) => {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const created = await request.post('/api/documents', { headers: workspaceHeaders(workspaceKey), data: { title: '', teamIds: [bootstrap.teams[0].id] } })
    const doc = await created.json() as FlowDocument
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    const trigger = page.locator('.document-meta-trigger')
    await expect(trigger.locator('.document-meta-trigger__text')).toHaveText(profile.locale === 'zh-CN' ? /^创建于/ : /^Created /)
    await expect(trigger.locator('[data-user-avatar]')).toHaveCount(1)
  })
})
