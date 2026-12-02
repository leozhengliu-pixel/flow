import { expect } from '@playwright/test'
import { join } from 'node:path'
import { test } from './workspace-fixture'

test.use({ workspaceNamePrefix: 'Push devices', serviceWorkers: 'block' })

for (const optOut of [false, true]) {
  test(`removes a confirmed push device while waiting for ${optOut ? 'local-store cleanup and ' : ''}the device list`, async ({ page, request, workspaceKey }) => {
    test.setTimeout(60_000)
    const headers = { 'X-Workspace-Key': workspaceKey }
    const shortName = 'Test browser'
    const longName = 'Test browser on a managed desktop workstation in the office'
    const create = async (userAgent: string) => {
      const response = await request.post('/api/push-subscriptions', {
        headers: { ...headers, 'User-Agent': userAgent },
        data: { endpoint: `https://push.example.test/${encodeURIComponent(userAgent)}`, p256dh: 'fixture', auth: 'fixture' },
      })
      expect(response.status()).toBe(201)
      return (await response.json()).id as string
    }
    const removedId = await create(shortName)
    await create(longName)
    if (optOut) {
      await page.setViewportSize({ width: 390, height: 844 })
      await page.emulateMedia({ colorScheme: 'dark' })
      expect((await request.patch('/api/account/settings', { headers, data: { language: 'zh-CN', interfaceTheme: 'dark' } })).ok()).toBe(true)
      await page.addInitScript(() => localStorage.setItem('flow:locale', 'zh-CN'))
    } else {
      await page.setViewportSize({ width: 1440, height: 900 })
      expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', interfaceTheme: 'light' } })).ok()).toBe(true)
    }

    const listPath = '/api/push-subscriptions'
    const loaded = page.waitForResponse(response => new URL(response.url()).pathname === listPath && response.ok())
    await page.goto(`/${workspaceKey}/settings/account/notifications/desktop`)
    await loaded
    await expect(page.getByText(shortName, { exact: true })).toBeVisible()
    await expect(page.getByText(longName, { exact: true })).toBeVisible()
    await expect(page.locator('html')).toHaveAttribute('lang', optOut ? 'zh-CN' : 'en')
    await expect(page.locator('html')).toHaveAttribute('data-theme', optOut ? 'dark' : 'light')

    if (optOut) {
      await page.evaluate(() => {
        Object.defineProperty(indexedDB, 'databases', { configurable: true, value: () => new Promise(resolve => {
          document.documentElement.dataset.fixtureStorageCleanup = 'waiting'
          window.addEventListener('fixture:finish-storage-cleanup', () => resolve([]), { once: true })
        }) })
      })
    }
    let deleteConfirmed = false
    let listRequested = false
    let finishRead!: () => void
    const heldRead = new Promise<void>(resolve => { finishRead = resolve })
    await page.route(url => url.pathname === listPath, async route => {
      if (!deleteConfirmed) { await route.continue(); return }
      listRequested = true
      await heldRead
      await route.fulfill({ status: 503, json: { error: 'Device list temporarily unavailable' } })
    })
    await page.route(url => url.pathname === `${listPath}/${removedId}`, async route => {
      const response = await route.fetch()
      expect(response.status()).toBe(204)
      deleteConfirmed = true
      await route.fulfill(optOut
        ? { response, headers: { ...response.headers(), 'X-Flow-Local-Store': 'disabled' } }
        : { response })
    })

    const removeName = optOut ? '\u79fb\u9664' : 'Remove'
    const row = page.locator('.settings-row').filter({ has: page.getByText(shortName, { exact: true }) })
    const remove = row.getByRole('button', { name: removeName, exact: true })
    const shots = process.env.FLOW_CONFIRMED_WRITE_SHOTS
    const variant = optOut ? 'phone' : 'desktop'
    const failedRead = page.waitForResponse(response => new URL(response.url()).pathname === listPath && response.status() === 503)
    try {
      if (!optOut) await remove.hover()
      await remove.focus()
      await expect(remove).toBeFocused()
      if (shots) await page.screenshot({ path: join(shots, `push-device-${variant}-before.png`), animations: 'disabled' })
      await remove.click()
      await expect.poll(() => deleteConfirmed).toBe(true)
      if (optOut) await expect(page.locator('html')).toHaveAttribute('data-fixture-storage-cleanup', 'waiting')
      await expect(page.getByText(shortName, { exact: true })).toBeHidden()
      await expect.poll(() => listRequested).toBe(true)
      await expect(page.getByText(longName, { exact: true })).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(page.viewportSize()!.width)
      if (shots) await page.screenshot({ path: join(shots, `push-device-${variant}-confirmed.png`), animations: 'disabled' })
    } finally {
      finishRead()
      if (optOut) await page.evaluate(() => window.dispatchEvent(new Event('fixture:finish-storage-cleanup')))
    }
    await failedRead
    const devices = await request.get(listPath, { headers })
    expect((await devices.json()).map((device: { userAgent: string }) => device.userAgent)).toEqual([longName])
    await expect(page.locator('[data-flow-toast]')).toHaveCount(0)
  })
}
