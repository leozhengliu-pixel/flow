import { expect } from '@playwright/test'
import { test } from './workspace-fixture'

// Native scale, like the strict phone gate, so fractional offsets are not snapped to the test browser's scale.
const nativeScaleTest = test.extend({ launchOptions: { args: ['--force-device-scale-factor=2'] } })

// Header buttons of the reference, measured with touch emulation (iPhone user agent, 3x, mobile, 5 touch points).
// Without touch emulation the reference reports 28px; with it, 32px, which is what Flow uses.
// The header row is 43.5px tall, so every 32px button sits at y 5.75. Each entry is the label and its x.
const reference = {
  390: [['Open sidebar', 8], ['Add to favorites', 202], ['Document options', 240], ['Share', 278], ['Copy document URL', 314], ['Change document subscribers', 350]],
  375: [['Open sidebar', 8], ['Add to favorites', 187], ['Document options', 225], ['Share', 263], ['Copy document URL', 299], ['Change document subscribers', 335]],
} as const

test.describe('phone document header buttons', () => {
  for (const scheme of ['dark', 'light'] as const) {
    for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }] as const) {
      test.describe(`${scheme} ${viewport.width}px`, () => {
        test.use({ viewport, isMobile: true, hasTouch: true, colorScheme: scheme })

        nativeScaleTest('header icon buttons are 32px squares at the measured positions', async ({ page, request, workspaceKey }) => {
          const headers = { 'X-Workspace-Key': workspaceKey }
          const response = await request.post('/api/documents', { headers, data: { title: '[mobile] Header', content: '[mobile] Body' } })
          expect(response.status()).toBe(201)
          const document = await response.json() as { slugId: string }
          await page.goto(`/${workspaceKey}/document/${document.slugId}`)
          await expect(page.locator('.document-header')).toBeVisible()
          await page.evaluate(() => window.document.fonts.ready)
          expect((await page.locator('.document-header-row').boundingBox())?.height).toBe(43.5)
          for (const [label, x] of reference[viewport.width]) {
            const box = (await page.locator(`.document-header [aria-label="${label}"]`).boundingBox())!
            expect([label, box.x, box.y, box.width, box.height]).toEqual([label, x, 5.75, 32, 32])
          }
        })
      })
    }
  }
})
