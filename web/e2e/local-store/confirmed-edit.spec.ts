import { expect } from '@playwright/test'
import { join } from 'node:path'
import { readLocalRow, test } from './fixture'

test.use({ workspaceNamePrefix: 'Confirmed edit', serviceWorkers: 'block' })

for (const variant of ['sender', 'follower', 'phone-follower']) {
  test(`finishes a confirmed issue edit in the ${variant} tab while reads are held`, async ({ page, context, request, workspaceKey }) => {
    const follower = variant !== 'sender'
    const phone = variant === 'phone-follower'
    const headers = { 'X-Workspace-Key': workspaceKey }
    const language = phone ? 'zh-CN' : 'en-US'
    const interfaceTheme = phone ? 'dark' : 'light'
    expect((await request.patch('/api/account/settings', { headers, data: { language, interfaceTheme, pulseSchedule: 'never', timezone: 'UTC' } })).ok()).toBe(true)
    if (phone) {
      const profile = { displayName: '\u6668\u5149', username: 'confirmed-edit-reviewer' }
      expect((await request.patch('/api/account/profile', { headers, data: profile })).ok()).toBe(true)
    }
    await context.addInitScript(language => localStorage.setItem('flow:locale', language), language)
    const { workspace, teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json()
    const title = phone ? '\u590d\u6838' : 'Durable issue edit with a long title in the team issue list'
    const response = await request.post('/api/issue-records', { headers, data: { teamId: team.id, title } })
    expect(response.status()).toBe(201)
    const { id, version } = await response.json()
    const path = `/api/issue-records/${id}`
    const issues = `/${workspaceKey}/team/${team.key.toLowerCase()}/all`
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(issues)
    await expect(page.getByText(title, { exact: true })).toBeVisible()
    await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toHaveProperty('resume')
    await expect.poll(() => page.evaluate(async () => (await navigator.locks.query()).held?.filter(lock => lock.name?.startsWith('flow-sync:')).length)).toBe(1)

    const editingTab = follower ? await context.newPage() : page
    if (follower) {
      await editingTab.setViewportSize(phone ? { width: 390, height: 844 } : { width: 1440, height: 900 })
      await editingTab.goto(issues)
      await expect(editingTab.getByText(title, { exact: true })).toBeVisible()
    }
    if (!phone) await editingTab.getByRole('button', { name: 'Open details', exact: true }).click()
    await editingTab.getByText(title, { exact: true }).first().click()
    await expect(editingTab.locator('html')).toHaveAttribute('lang', phone ? 'zh-CN' : 'en')
    await expect(editingTab.locator('html')).toHaveAttribute('data-theme', interfaceTheme)
    const menu = editingTab.getByRole('button', { name: /^(?:Issue options|\u4e8b\u9879\u9009\u9879)$/ })
    if (!phone) {
      await menu.hover()
      await menu.focus()
      await expect(menu).toBeFocused()
    }
    await menu.click()
    const unsubscribe = editingTab.getByRole('option', { name: /^(?:Unsubscribe\b|\u53d6\u6d88\u8ba2\u9605)/ })
    await expect(unsubscribe).toBeVisible()

    let confirmed = false
    let heldPointReads = 0
    let failedPointReads = 0
    let finishReads!: () => void
    const gate = new Promise<void>(resolve => { finishReads = resolve })
    await context.route(url => url.pathname === path || (url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'local-store'), async route => {
      if (route.request().method() === 'PATCH') {
        expect(route.request().frame().page()).toBe(page)
        expect(route.request().headers()['x-flow-local-mutation']).toBeTruthy()
        const result = await route.fetch()
        expect(result.status()).toBe(200)
        expect((await result.json()).version).toBe(version + 1)
        confirmed = true
        await route.fulfill({ response: result })
      } else if (confirmed) {
        const editingTabRead = new URL(route.request().url()).pathname === path && route.request().frame().page() === editingTab
        if (editingTabRead) heldPointReads++
        await gate
        await route.fulfill({ status: 503, json: { error: 'Issue reconciliation temporarily unavailable' } })
        if (editingTabRead) failedPointReads++
      } else {
        await route.continue()
      }
    })

    try {
      const shots = process.env.FLOW_CONFIRMED_WRITE_SHOTS
      if (shots) {
        await unsubscribe.scrollIntoViewIfNeeded()
        await editingTab.screenshot({ path: join(shots, `issue-edit-${variant}-menu.png`), animations: 'disabled' })
      }
      await unsubscribe.click()
      await expect.poll(() => confirmed).toBe(true)
      if (follower) await expect.poll(() => heldPointReads).toBeGreaterThan(0)
      await expect(editingTab.getByText(/^(?:Unsubscribed from issue|\u5df2\u53d6\u6d88\u8ba2\u9605.*)$/)).toBeVisible()
      await expect(unsubscribe).toBeHidden()
      if (shots) await editingTab.screenshot({ path: join(shots, `issue-edit-${variant}-confirmed.png`), animations: 'disabled' })
      await menu.click()
      await expect(editingTab.getByRole('option', { name: /^(?:Subscribe\b|\u8ba2\u9605)/ })).toBeVisible()
    } finally {
      finishReads()
    }
    if (follower) await expect.poll(() => failedPointReads).toBeGreaterThan(0)
    await expect(editingTab.getByText('Could not update issue', { exact: true })).toBeHidden()
  })
}
