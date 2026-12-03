import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders, workspaceRead } from './acceptance-fixture'
import { expect, test } from './issue-list-fixture'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('acknowledges a document create from a stale page before the server replies', async ({ context, page, request, workspaceKey }) => {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const team = bootstrap.teams[0]
    const path = `/${workspaceKey}/team/${team.key}/documents`
    const headers = workspaceHeaders(workspaceKey)
    const cacheKey = `flow:navigation:${bootstrap.viewer.id}:${workspaceKey}`
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(path)
    await expect.poll(() => page.evaluate(key => Boolean(localStorage.getItem(key)), cacheKey)).toBe(true)
    await page.close()
    const renamed = await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, { data: { name: 'Updated team name' }, headers })
    expect(renamed.ok()).toBe(true)

    const reopened = await context.newPage()
    await setAcceptanceAppearance(reopened, profile)
    let releaseRead!: () => void
    let releaseWrite!: () => void
    const read = new Promise<void>(resolve => { releaseRead = resolve })
    const write = new Promise<void>(resolve => { releaseWrite = resolve })
    let writes = 0
    await reopened.route(workspaceRead, async route => { await read; await route.continue() })
    await reopened.route('**/api/documents', async route => {
      if (route.request().method() !== 'POST') return route.continue()
      writes += 1
      await write
      await route.continue()
    })
    try {
      await reopened.goto(path)
      const newDocument = reopened.getByRole('button', { name: profile.locale === 'zh-CN' ? '新建文档' : 'New document', exact: true }).first()
      await expect(newDocument).toBeEnabled()
      await expect(reopened.getByText(team.name, { exact: true }).filter({ visible: true }).first()).toBeVisible()
      await newDocument.evaluate(button => button.addEventListener('click', () => {
        performance.mark('document-create-click')
        const observer = new MutationObserver(() => {
          const toast = document.querySelector('[data-flow-toast][data-kind="loading"]')
          if (toast?.textContent?.match(/Creating document|正在创建文档/)) {
            performance.measure('document-create-feedback', 'document-create-click')
            observer.disconnect()
          }
        })
        observer.observe(document.body, { childList: true, subtree: true })
      }, { capture: true, once: true }))
      await newDocument.click()
      await expect(newDocument).toBeDisabled()
      await expect(reopened.getByText(/^(Creating document…|正在创建文档…|正在创建文档……)$/)).toBeVisible({ timeout: 2500 })
      const feedback = await reopened.evaluate(() => performance.getEntriesByName('document-create-feedback')[0]?.duration)
      expect(feedback).toBeDefined()
      expect(feedback!).toBeLessThan(300)
      await expectAcceptanceAppearance(reopened, profile)
      await acceptanceShot(reopened, 'document-pending', profile.name)
      const saved = reopened.waitForResponse(response => response.url().endsWith('/api/documents') && response.request().method() === 'POST')
      releaseWrite()
      releaseRead()
      expect((await saved).status()).toBe(201)
      await expect(reopened.locator('.ProseMirror').first()).toBeVisible()
      expect(writes).toBe(1)
    } finally {
      releaseRead()
      releaseWrite()
    }
  })
})
