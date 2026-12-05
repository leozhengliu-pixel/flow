import { expect } from '@playwright/test'
import { test } from './workspace-fixture'

// Native scale so the composer's half-pixel border keeps its width, as the reference reports it.
const nativeScaleTest = test.extend({ launchOptions: { args: ['--force-device-scale-factor=2'] } })

// Measured in the reference with touch emulation (iPhone user agent, 3x, mobile) at 390x844 and 375x667.
// The rects are the same in both themes; the colours were read with prefers-color-scheme emulated per theme.
const colors = {
  dark: { track: 'lch(13.861 1.043 272)', pill: 'lch(20.418 1.429 272)', selected: 'lch(90.826 1.425 272)', muted: 'lch(63.304 1.425 272)' },
  light: { track: 'lch(95.543 0 282)', pill: 'lch(100 0 282)', selected: 'lch(20 1 282)', muted: 'lch(40 1 282)' },
}

for (const scheme of ['dark', 'light'] as const) {
  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    test.describe(`phone project activity composer tabs, ${scheme}, ${viewport.width}px`, () => {
      test.use({ viewport, isMobile: true, hasTouch: true, colorScheme: scheme })

      nativeScaleTest('tab row and composer match the reference rects', async ({ page, request, workspaceKey }) => {
        const headers = { 'X-Workspace-Key': workspaceKey }
        const created = await request.post('/api/projects', { headers, data: { name: 'Compare Test', summary: 'Activity tabs parity', statusId: 'ps_progress' } })
        expect(created.status()).toBe(201)
        const project = await created.json() as { slugId: string }
        await page.goto(`/${workspaceKey}/project/${project.slugId}/activity`)
        const composer = page.locator('.project-activity__composer')
        await expect(composer).toHaveAttribute('data-mode', 'update')
        await page.evaluate(() => document.fonts.ready)

        const rect = async (selector: string) => (await page.locator(selector).first().boundingBox())!
        const expectRect = async (selector: string, x: number, y: number, width: number, height: number) => {
          const box = await rect(selector)
          expect([box.x, box.y, box.width, box.height].map(value => Math.round(value * 100) / 100)).toEqual([x, y, width, height])
        }
        const inner = viewport.width - 33
        await expectRect('.project-activity__composer', 16, 125.5, viewport.width - 32, (await rect('.project-activity__composer')).height)
        await expectRect('.project-activity__composer > header', 16.5, 126, inner, 40)
        await expectRect('.project-activity__composer [role=tablist]', 28.5, 138, 129.27, 28)
        await expectRect('.project-activity__composer [role=tab]:nth-child(1)', 28.5, 138, 71.72, 28)
        await expectRect('.project-activity__composer [role=tab][aria-selected="true"]', 100.22, 138, 57.55, 28)
        await expectRect('.project-activity__editor', 16.5, 178, inner, (await rect('.project-activity__editor')).height)

        const style = (selector: string) => page.locator(selector).first().evaluate(element => {
          const computed = getComputedStyle(element)
          return { padding: computed.padding, fontSize: computed.fontSize, fontWeight: computed.fontWeight, lineHeight: computed.lineHeight, color: computed.color, background: computed.backgroundColor, border: computed.borderTopWidth, radius: computed.borderTopLeftRadius }
        })
        const track = await style('.project-activity__composer [role=tablist]')
        expect(track.background).toBe(colors[scheme].track)
        expect(track.border).toBe('0px')
        const comment = await style('.project-activity__composer [role=tab]:nth-child(1)')
        expect(comment).toMatchObject({ padding: '0px 8px', fontSize: '12px', fontWeight: '500', lineHeight: '18px', color: colors[scheme].muted, radius: '9999px' })
        const selected = await style('.project-activity__composer [role=tab][aria-selected="true"]')
        expect(selected).toMatchObject({ padding: '0px 8px', fontSize: '12px', fontWeight: '500', lineHeight: '18px', color: colors[scheme].selected, background: colors[scheme].pill })
        expect(await composer.evaluate(element => getComputedStyle(element).borderTopWidth)).toBe('0.5px')

        await page.getByRole('tab', { name: 'Comment', exact: true }).click()
        await expect(composer).toHaveAttribute('data-mode', 'comment')
        await expectRect('.project-activity__composer [role=tab][aria-selected="true"]', 28.5, 138, 71.72, 28)
        await expectRect('.project-activity__editor', 16.5, 178, inner, (await rect('.project-activity__editor')).height)
        expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      })
    })
  }
}
