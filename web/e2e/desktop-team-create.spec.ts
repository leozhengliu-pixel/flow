import { expect } from '@playwright/test'
import { test as workspaceTest } from './workspace-fixture'

for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }]) {
  workspaceTest.describe(`${viewport.width}px create a team`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 2, isMobile: viewport.width < 768, hasTouch: viewport.width < 768, colorScheme: viewport.width < 768 ? 'dark' : 'light', timezoneId: 'Asia/Tokyo', workspaceNamePrefix: '[team-create]' })

    workspaceTest('opens inside the settings layout, goes back, and creates a team', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      await page.goto(`/${workspaceKey}/settings/teams`)
      await page.getByRole('button', { name: viewport.width < 768 ? 'Create team' : 'Create new team', exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/settings/new-team$`))
      // The form is a settings page: the settings sidebar (desktop) or settings header (phone) is there, with the Back link.
      if (viewport.width >= 768) await expect(page.locator('aside.settings-sidebar')).toBeVisible()
      else await expect(page.locator('.settings-mobile-header')).toBeVisible()
      await expect(page.getByRole('heading', { name: 'Create a new team', exact: true })).toBeVisible()
      await expect(page.getByText('Create a new team to manage separate cycles, workflows, and notifications')).toBeVisible()
      await page.getByRole('button', { name: 'Back', exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/settings/teams$`))

      await page.getByRole('button', { name: viewport.width < 768 ? 'Create team' : 'Create new team', exact: true }).click()
      const name = page.getByRole('textbox', { name: 'Icon & Name', exact: true })
      await expect(name).toBeFocused()
      const timezone = page.getByRole('combobox', { name: 'Set timezone', exact: true })
      await expect(timezone).toContainText('Tokyo')
      const shots = process.env.FLOW_CI_SHOTS
      if (viewport.width >= 768) {
        await timezone.hover()
        expect(await timezone.evaluate(element => element.matches(':hover'))).toBeTruthy()
        await timezone.press('Shift+Tab')
        await page.keyboard.press('Tab')
        await expect(timezone).toBeFocused()
        expect(await timezone.evaluate(element => element.matches(':focus-visible'))).toBeTruthy()
        if (shots) await timezone.screenshot({ path: `${shots}/team-timezone-focus.png`, animations: 'disabled' })
        await page.keyboard.press('Enter')
      } else await timezone.click()
      await expect(page.getByRole('option', { name: /Tokyo/ })).toHaveAttribute('aria-selected', 'true')
      if (shots) await page.screenshot({ path: `${shots}/team-timezone-${viewport.width}.png`, animations: 'disabled' })
      await page.keyboard.press('Escape')
      const identifier = page.getByRole('textbox', { name: 'Identifier', exact: true })
      // Submitting an empty form explains what is missing and creates nothing.
      await page.getByRole('button', { name: 'Create team', exact: true }).click()
      await expect(page.getByText('Name must be at least 1 character long')).toBeVisible()
      await name.fill('Create QA Team')
      await expect(identifier).toHaveValue('CRE')
      await identifier.fill('crq')
      await expect(identifier).toHaveValue('CRQ')
      await page.getByRole('button', { name: 'Create team', exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/settings/teams/CRQ$`))
      const data = await (await request.get('/api/bootstrap', { headers })).json() as { teams: { id: string; name: string; key: string }[]; teamSettings: Record<string, { timezone: string }> }
      const team = data.teams.find(team => team.key === 'CRQ')!
      expect(team.name).toBe('Create QA Team')
      expect(data.teamSettings[team.id].timezone).toBe('Asia/Tokyo')
    })

    workspaceTest('a parent team is preselected from the link and fixes the copy source', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const created = await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name: 'Parent QA', key: 'PQA' } })
      expect(created.status()).toBe(201)
      const parent = await created.json()
      await page.goto(`/${workspaceKey}/settings/new-team?parentTeamId=${encodeURIComponent(parent.id)}`)
      await expect(page.getByRole('combobox', { name: 'Set parent team', exact: true })).toContainText('Parent QA')
      const copy = page.getByRole('combobox', { name: 'Copy from team', exact: true })
      await expect(copy).toBeDisabled()
      const shots = process.env.FLOW_CI_SHOTS
      if (shots) await copy.screenshot({ path: `${shots}/team-copy-disabled-${viewport.width}.png`, animations: 'disabled' })
    })
  })
}

for (const [width, height, colorScheme] of [[1440, 900, 'dark'], [375, 667, 'light']] as const) {
  workspaceTest.describe(`${width}px create a team in zh-CN`, () => {
    workspaceTest.use({ viewport: { width, height }, locale: 'zh-CN', colorScheme, isMobile: width < 768, hasTouch: width < 768, timezoneId: 'Asia/Tokyo' })

    workspaceTest('uses the creator account timezone ahead of the browser timezone', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      expect((await request.patch('/api/account/settings', {
        headers, data: { language: 'zh-CN', timezone: 'Pacific/Auckland', interfaceTheme: colorScheme === 'light' ? 'Light' : 'Dark' },
      })).ok()).toBeTruthy()
      await page.goto(`/${workspaceKey}/settings/new-team`)
      const timezone = page.getByRole('combobox', { name: '\u8bbe\u7f6e\u65f6\u533a', exact: true })
      await expect(page.locator('html')).toHaveAttribute('lang', 'zh-CN')
      await expect(page.locator('html')).toHaveAttribute('data-theme', colorScheme)
      await expect(timezone).toContainText('Auckland')
      await timezone.click()
      await expect(page.getByRole('option', { name: /Auckland/ })).toHaveAttribute('aria-selected', 'true')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBeTruthy()
      if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/team-timezone-${width}-zh-CN.png`, animations: 'disabled' })
    })
  })
}
