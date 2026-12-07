import type { APIRequestContext, Locator, Page } from '@playwright/test'
import { expect, test } from '@playwright/test'
import type { BootstrapData } from '../src/types/flow'

const viewports = [
  { name: 'desktop', phone: false, viewport: { width: 1440, height: 900 } },
  { name: 'phone', phone: true, viewport: { width: 390, height: 844 } },
  { name: 'phone-375', phone: true, viewport: { width: 375, height: 667 } },
]

export const acceptanceProfiles = viewports.flatMap(({ name, phone, viewport }) =>
  (['en-US', 'zh-CN'] as const).flatMap(locale =>
    (['light', 'dark'] as const).map(colorScheme => ({
      phone, locale, colorScheme,
      name: `${name}-${locale}-${colorScheme}`, viewport,
    })),
  ),
).filter(profile => {
  const defaultAppearance = profile.phone ? profile.locale === 'zh-CN' && profile.colorScheme === 'dark' : profile.locale === 'en-US' && profile.colorScheme === 'light'
  if (profile.viewport.width === 375) return process.env.FLOW_ACCEPTANCE_MATRIX === 'all' && defaultAppearance
  return process.env.FLOW_ACCEPTANCE_MATRIX === 'all' || defaultAppearance
})

type Appearance = Pick<(typeof acceptanceProfiles)[number], 'locale' | 'colorScheme'>

export async function setAcceptanceAppearance(page: Page, { locale, colorScheme }: Appearance, ...workspaces: string[]) {
  await page.addInitScript(({ locale, colorScheme }) => {
    localStorage.setItem('flow:locale', locale)
    localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: colorScheme }))
  }, { locale, colorScheme })
  for (const workspace of workspaces) {
    const response = await page.request.patch('/api/account/settings', {
      headers: workspaceHeaders(workspace), data: { language: locale, interfaceTheme: colorScheme },
    })
    expect(response.ok()).toBe(true)
  }
}

export async function expectAcceptanceAppearance(page: Page, { locale, colorScheme }: Appearance) {
  await expect(page.locator('html')).toHaveAttribute('lang', locale === 'zh-CN' ? 'zh-CN' : 'en')
  await expect(page.locator('html')).toHaveAttribute('data-theme', colorScheme)
}

export async function acceptanceShot(page: Page, subject: string, profile: string) {
  if (process.env.FLOW_ACCEPTANCE_SHOTS) {
    await page.screenshot({ path: `${process.env.FLOW_ACCEPTANCE_SHOTS}/${subject}-${profile}.png`, animations: 'disabled' })
  }
}

export async function acceptanceCrop(region: Locator, subject: string) {
  if (process.env.FLOW_ACCEPTANCE_SHOTS) {
    await region.screenshot({ path: `${process.env.FLOW_ACCEPTANCE_SHOTS}/crop-${subject}.png`, animations: 'disabled' })
  }
}

type Feedback = { selector: string; text?: string; hidden?: boolean }

export async function withinBudget(page: Page, label: string, trigger: Locator, event: 'click' | 'pointerover' | 'keydown' | 'blur', act: () => Promise<unknown>, feedback: Feedback, triggerSelector?: string) {
  await expect(trigger).toBeVisible()
  await trigger.evaluate((element, { event, feedback, label, triggerSelector }) => {
    const source = triggerSelector ? element.ownerDocument : element
    const onInput = (input: Event) => {
      if (triggerSelector && !input.composedPath().some(target => target instanceof Element && target.matches(triggerSelector))) return
      source.removeEventListener(event, onInput, true)
      const start = input.timeStamp
      const observeFrame = () => {
        const shown = Array.from(document.querySelectorAll(feedback.selector)).some(target => {
          const text = target instanceof HTMLInputElement ? target.value : target.textContent
          if (feedback.text && !text?.includes(feedback.text)) return false
          const rect = target.getBoundingClientRect()
          return rect.width > 0 && rect.height > 0 && rect.bottom > 0 && rect.top < innerHeight &&
            rect.right > 0 && rect.left < innerWidth && target.checkVisibility({ opacityProperty: true, visibilityProperty: true })
        })
        if (shown !== Boolean(feedback.hidden)) performance.measure(label, { start })
        else if (performance.now() - start < 3000) requestAnimationFrame(observeFrame)
      }
      requestAnimationFrame(observeFrame)
    }
    source.addEventListener(event, onInput, true)
  }, { event, feedback, label, triggerSelector })
  await act()
  const measured = await page.waitForFunction(name => performance.getEntriesByName(name)[0]?.duration, label, { timeout: 3500 })
  const ms = await measured.jsonValue()
  test.info().annotations.push({ type: 'visible feedback', description: `${label}: ${Math.round(ms)} ms` })
  expect(ms, label).toBeLessThan(300)
}

export const workspaceHeaders = (key: string) => ({ 'X-Workspace-Key': key })

export async function workspaceBootstrap(request: APIRequestContext, key: string) {
  const response = await request.get('/api/bootstrap', { headers: workspaceHeaders(key) })
  expect(response.ok()).toBe(true)
  return await response.json() as BootstrapData
}

export const workspaceRead = (url: URL) => ['/api/bootstrap', '/api/issue-records/bootstrap'].includes(url.pathname)
