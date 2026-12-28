import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { expect, test } from './issue-list-fixture'
import { documentPath } from '../src/lib/app-routes'
import type { FlowDocument } from '../src/types/flow'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('acknowledges a document create from a stale page before the server replies', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    const path = `/${workspaceKey}/team/${team.key}/documents`
    const headers = workspaceHeaders(workspaceKey)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    // Delay realtime delivery so the mounted directory keeps the team name it loaded.
    await page.route(url => url.pathname === '/api/realtime/events', () => undefined)
    await page.goto(path)
    const newDocument = page.getByRole('button', { name: profile.locale === 'zh-CN' ? '新建文档' : 'New document', exact: true }).first()
    await expect(newDocument).toBeEnabled()
    const renamed = await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, { data: { name: 'Updated team name' }, headers })
    expect(renamed.ok()).toBe(true)
    await expect(page.getByRole('heading', { name: team.name, exact: true })).toBeVisible()

    let releaseWrite!: () => void
    const write = new Promise<void>(resolve => { releaseWrite = resolve })
    let writes = 0
    await page.route('**/api/documents', async route => {
      if (route.request().method() !== 'POST') return route.continue()
      writes += 1
      await write
      await route.continue()
    })
    try {
      const pendingPage = 'main.document-page[aria-busy="true"]'
      const canvasSelector = `${pendingPage} .document-canvas`
      const canvas = page.locator(canvasSelector)
      await newDocument.evaluate((button, selector) => button.addEventListener('click', () => {
        performance.mark('document-create-click')
        const observer = new MutationObserver(() => {
          if (window.document.querySelector(selector)) {
            performance.measure('document-create-feedback', 'document-create-click')
            observer.disconnect()
          }
        })
        observer.observe(window.document.body, { childList: true, subtree: true })
      }, { capture: true, once: true }), canvasSelector)
      await newDocument.click()
      await expect(canvas).toBeVisible({ timeout: 2500 })
      await expect(canvas.locator('.document-title')).toHaveJSProperty('readOnly', true)
      await expect(page.locator(`${pendingPage} .document-breadcrumb-team`)).toHaveText(team.name)
      await expect(newDocument).toBeHidden()
      await expect(page).toHaveURL(path)
      const feedback = await page.evaluate(() => performance.getEntriesByName('document-create-feedback')[0]?.duration)
      expect(feedback).toBeDefined()
      expect(feedback!).toBeLessThan(300)
      await expect.poll(() => writes).toBe(1)
      await expectAcceptanceAppearance(page, profile)
      await acceptanceShot(page, 'document-pending', profile.name)
      const saved = page.waitForResponse(response => response.url().endsWith('/api/documents') && response.request().method() === 'POST')
      releaseWrite()
      const response = await saved
      expect(response.status()).toBe(201)
      const document = await response.json() as FlowDocument
      expect(document.teamIds).toContain(team.id)
      await expect(page).toHaveURL(documentPath(workspaceKey, document))
      await expect(page.locator('.document-page .ProseMirror')).toBeEditable()
      expect(writes).toBe(1)
    } finally {
      releaseWrite()
    }
  })
})
