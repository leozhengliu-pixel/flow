import { expect } from '@playwright/test'
import { test } from './workspace-fixture'

// Issue #221: the light phone footer pill used to clip "Restore version" at 390px.
for (const theme of ['light', 'dark'] as const) {
  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }, { width: 1440, height: 900 }]) {
    test(`history footer actions are inside the viewport at ${viewport.width}px ${theme}`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', interfaceTheme: theme } })).ok()).toBe(true)
      const created = await request.post('/api/documents', { headers, data: { title: 'Footer visibility', content: 'Current paragraph.' } })
      expect(created.status()).toBe(201)
      const document = await created.json() as { id: string; slugId: string; updatedAt: string }
      for (const [index, content] of ['Previous paragraph.', 'Original paragraph.'].entries()) {
        const imported = await request.post(`/api/workspace/documents/${document.id}/revisions/import`, {
          headers, data: { title: 'Footer visibility', content, createdAt: new Date(Date.parse(document.updatedAt) - (index + 1) * 60_000).toISOString() },
        })
        expect(imported.status()).toBe(201)
      }
      await page.setViewportSize(viewport)
      await page.emulateMedia({ colorScheme: theme })
      await page.addInitScript(theme => {
        localStorage.setItem('flow:locale', 'en-US')
        localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: theme }))
      }, theme)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)
      await page.locator('.document-meta-trigger').click()
      await page.locator('.document-meta-popover').getByRole('button', { name: /Open document history/ }).click()
      const dialog = page.locator('.document-history-dialog')
      await expect(dialog).toBeVisible()
      await dialog.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
      if (viewport.width < 721) await dialog.locator('select').selectOption({ index: 1 })
      else await dialog.getByRole('option').nth(1).click()
      const restore = dialog.getByRole('button', { name: 'Restore version' })
      await expect(restore).toBeEnabled()
      const footer = dialog.getByRole('toolbar')
      for (const target of [restore, ...(await footer.locator('button, input').all())]) {
        const box = (await target.boundingBox())!
        expect(box.width).toBeGreaterThan(0)
        expect(box.x).toBeGreaterThanOrEqual(0)
        expect(box.x + box.width).toBeLessThanOrEqual(viewport.width)
        expect(box.y + box.height).toBeLessThanOrEqual(viewport.height)
        // Not clipped by an ancestor: the element at its centre is the element itself.
        expect(await target.evaluate(element => {
          const rect = element.getBoundingClientRect()
          const hit = window.document.elementFromPoint(rect.left + rect.width / 2, rect.top + rect.height / 2)
          return hit === element || element.contains(hit)
        })).toBe(true)
      }
    })
  }
}
