import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, Issue } from '../src/types/flow'

for (const [width, height, locale, colorScheme] of [
  [1440, 900, 'en-US', 'light'],
  [1440, 900, 'zh-CN', 'dark'],
  [390, 844, 'en-US', 'dark'],
  [375, 667, 'zh-CN', 'light'],
] as const) {
  test.describe(`${width}px ${locale} ${colorScheme}`, () => {
    const mobile = width < 768
    const chinese = locale === 'zh-CN'
    const backlogLabel = chinese ? '\u5f85\u89c4\u5212' : 'Backlog'
    const todoLabel = chinese ? '\u5f85\u529e' : 'Todo'
    test.use({ viewport: { width, height }, colorScheme, locale, isMobile: mobile, hasTouch: mobile, timezoneId: 'Asia/Tokyo' })

    test('selects a cycle from Backlog and clears it when Backlog is selected again', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
      const team = bootstrap.teams[0]
      expect((await request.patch('/api/account/settings', { headers, data: { language: locale, interfaceTheme: colorScheme === 'light' ? 'Light' : 'Dark' } })).ok()).toBeTruthy()
      if (chinese) {
        const tokenResponse = await request.post('/api/scim/tokens', { headers, data: { name: 'Cycle composer fixture' } })
        expect(tokenResponse.status()).toBe(201)
        const token = await tokenResponse.json() as { id: string; secret: string }
        const member = await request.post(`/scim/v2/${workspaceKey}/Users`, {
          headers: { Authorization: `Bearer ${token.secret}` },
          data: { displayName: '\u5c0f \u6797', userName: `cycle-${workspaceKey}@example.test`, active: true },
        })
        expect(member.status()).toBe(201)
        expect((await request.delete(`/api/scim/tokens/${token.id}`, { headers })).ok()).toBeTruthy()
      }
      expect((await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { triageEnabled: false } })).ok()).toBeTruthy()
      expect((await request.patch(`/api/teams/${team.id}/cycle-settings`, { headers, data: { enabled: true, autoCreate: true, upcomingCount: 2 } })).ok()).toBeTruthy()
      const planned = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
      const cycle = planned.cycles.find(item => item.teamId === team.id && item.status === 'upcoming')!
      const name = chinese ? '\u8ba1\u5212' : mobile ? 'Plan' : 'December planning and release follow-ups'
      expect((await request.patch(`/api/cycles/${cycle.id}`, { headers, data: { name } })).ok()).toBeTruthy()
      await page.addInitScript(({ locale, colorScheme }) => {
        localStorage.setItem('flow:locale', locale)
        localStorage.setItem('flow.theme', JSON.stringify({ interfaceTheme: colorScheme === 'light' ? 'Light' : 'Dark' }))
      }, { locale, colorScheme })
      await page.goto(`/${workspaceKey}/team/${team.key}/all`)
      if (mobile) await page.locator('[data-sidebar-trigger]').first().click()
      await page.getByRole('button', { name: /^(Create new issue|\u521b\u5efa\u65b0\u4e8b\u9879)$/ }).click()
      await expect(page.locator('html')).toHaveAttribute('lang', chinese ? 'zh-CN' : 'en')
      await expect(page.locator('html')).toHaveAttribute('data-theme', colorScheme)
      const composer = page.getByRole('dialog', { name: /^(New issue|\u65b0\u5efa\u4e8b\u9879)$/ })
      const status = composer.locator('[data-property="status"]')
      const cycleChip = composer.locator('[data-property="cycle"]')
      const shots = process.env.FLOW_CI_SHOTS
      const shot = (state: string) => shots ? page.screenshot({ path: `${shots}/cycle-composer-${width}-${locale}-${state}.png`, animations: 'disabled' }) : Promise.resolve()

      if (chinese) {
        const assignee = composer.locator('[data-property="assignee"]')
        await assignee.click()
        await page.getByRole('option', { name: /\u5c0f \u6797/ }).click()
        await expect(assignee.locator('.user-avatar-initials')).toHaveText('\u5c0f\u6797')
      }
      await status.click()
      const backlog = page.getByRole('option', { name: new RegExp(`^${backlogLabel}(?: 1)?$`) })
      await backlog.click()
      if (!mobile) {
        await cycleChip.hover()
        expect(await cycleChip.evaluate(element => element.matches(':hover'))).toBeTruthy()
        await shot('hover')
        await cycleChip.press('Shift+Tab')
        await page.keyboard.press('Tab')
        await expect(cycleChip).toBeFocused()
        expect(await cycleChip.evaluate(element => element.matches(':focus-visible'))).toBeTruthy()
        await shot('focus')
        await page.keyboard.press('Enter')
      } else await cycleChip.click()
      const option = page.getByRole('option', { name, exact: true })
      await expect(option).toBeVisible()
      await shot('open')
      await option.click()
      await expect(status).toContainText(todoLabel)
      await expect(cycleChip).toContainText(name)
      await shot('selected')
      await cycleChip.click()
      await expect(option).toHaveAttribute('aria-selected', 'true')
      await shot('selected-menu')
      if (mobile) await option.tap()
      else await page.keyboard.press('Escape')
      await expect(option).toBeHidden()
      await status.click()
      await backlog.click()
      await expect(cycleChip).not.toContainText(name)
      await expect(status).toContainText(backlogLabel)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy()
      await shot('cleared')
    })
  })
}

test('adding an existing Backlog issue to an upcoming cycle puts it in Todo', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const before = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const team = before.teams[0]
  const backlog = before.states.find(state => state.type === 'backlog' && (!state.teamId || state.teamId === team.id))!
  expect((await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { triageEnabled: false } })).ok()).toBeTruthy()
  expect((await request.patch(`/api/teams/${team.id}/cycle-settings`, { headers, data: { enabled: true, autoCreate: true } })).ok()).toBeTruthy()
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const cycle = data.cycles.find(item => item.teamId === team.id && item.status === 'upcoming')!
  const response = await request.post('/api/issue-records', { headers, data: { title: 'Backlog item for planning', teamId: team.id, stateId: backlog.id } })
  expect(response.status()).toBe(201)
  const issue = await response.json() as Issue
  await page.goto(`/${workspaceKey}/issue/${issue.identifier}`)
  const properties = page.locator('.issue-properties')
  await expect(properties.getByRole('combobox', { name: 'Change status. Current status is Backlog' })).toBeVisible()
  await properties.getByRole('combobox', { name: 'Add to cycle', exact: true }).click()
  const saved = page.waitForResponse(res => res.request().method() === 'PATCH' && res.url().endsWith(`/api/issue-records/${issue.id}`))
  await page.getByRole('option', { name: cycle.name, exact: true }).click()
  expect((await saved).ok()).toBeTruthy()
  await expect(properties.getByRole('combobox', { name: 'Change status. Current status is Todo' })).toBeVisible()
  if (process.env.FLOW_CI_SHOTS) await properties.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/cycle-existing-backlog.png`, animations: 'disabled' })
})
