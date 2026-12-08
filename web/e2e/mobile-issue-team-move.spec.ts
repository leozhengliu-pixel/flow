import { expect } from '@playwright/test'
import { acceptanceCrop, expectAcceptanceAppearance, setAcceptanceAppearance, withinBudget } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { BootstrapData, Issue, Team } from '../src/types/flow'

const shots = process.env.FLOW_TEAM_MOVE_SHOTS

for (const width of [390, 375]) {
  test(`changes team from phone issue options without a property chip at ${width}px`, async ({ page, request, workspaceKey }) => {
    await page.setViewportSize({ width, height: width === 390 ? 844 : 667 })
    const appearance = width === 390 ? { locale: 'en-US', colorScheme: 'light' } as const : { locale: 'zh-CN', colorScheme: 'dark' } as const
    const en = appearance.locale === 'en-US'
    await setAcceptanceAppearance(page, appearance, workspaceKey)
    const headers = { 'X-Workspace-Key': workspaceKey }
    const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
    const response = await request.post(`/api/workspaces/${workspaceKey}/teams`, {
      headers, data: { name: en ? 'International Platform Operations and Infrastructure' : '移动', key: 'DST' },
    })
    expect(response.status()).toBe(201)
    const target = await response.json() as Team
    const created = await request.post('/api/issues', { headers, data: { title: 'Move from phone options', teamId: data.teams[0].id } })
    expect(created.status()).toBe(201)
    const issue = await created.json() as Issue
    const oldURL = `/${workspaceKey}/issue/${issue.identifier}`
    await page.goto(oldURL)
    await expectAcceptanceAppearance(page, appearance)
    await expect(page.locator('.issue-mobile-properties')).toBeVisible()
    await expect(page.locator('.issue-mobile-properties [data-property=team]')).toHaveCount(0)
    if (shots) await page.screenshot({ path: `${shots}/phone-${width}-detail.png`, animations: 'disabled' })
    const optionsName = en ? 'Issue options' : '事项选项'
    const teamName = en ? 'Team' : '团队'
    await page.getByRole('button', { name: optionsName, exact: true }).tap()
    const options = page.getByRole('dialog', { name: optionsName, exact: true })
    await expect(options.getByRole('option').first()).toHaveText(teamName)
    if (shots) await options.screenshot({ path: `${shots}/phone-${width}-options.png`, animations: 'disabled' })
    await options.getByRole('option', { name: teamName, exact: true }).tap()
    const teams = page.getByRole('dialog', { name: teamName, exact: true })
    await expect(teams.getByRole('heading', { name: en ? 'Showing all items' : '显示所有项目' })).toBeAttached()
    await expect(teams.locator('[data-current=true]')).toContainText(issue.team.name)
    if (shots) await teams.screenshot({ path: `${shots}/phone-${width}-team.png`, animations: 'disabled' })
    await acceptanceCrop(teams, `phone-${width}-team-open`)
    const destination = teams.getByRole('option', { name: target.name, exact: true })
    const expectDestinationToFit = async () => {
      const [row, dialog] = await Promise.all([destination.boundingBox(), teams.boundingBox()])
      expect(row!.x).toBeGreaterThanOrEqual(dialog!.x)
      expect(row!.x + row!.width).toBeLessThanOrEqual(dialog!.x + dialog!.width)
    }
    await expectDestinationToFit()
    const path = `/api/issue-records/${issue.id}`
    let release!: () => void
    const held = new Promise<void>(resolve => { release = resolve })
    await page.route(url => url.pathname === path, async route => {
      if (route.request().method() === 'PATCH') await held
      await route.continue()
    })
    const pending = '[data-issue-team-move-pending]'
    const success = page.getByText(en ? `Moved to ${target.name}` : `已移至 ${target.name}`, { exact: true })
    await expect(page).toHaveURL(new RegExp(`/issue/${issue.identifier}(?:/|$)`))
    const beforeMove = page.url()
    try {
      await withinBudget(page, 'Show team move in progress', destination, 'click', () => destination.tap(), {
        selector: pending, text: en ? `Moving to ${target.name}` : `正在移至 ${target.name}`,
      })
      await expect(destination).toBeDisabled()
      await expect(page).toHaveURL(beforeMove)
      await expect(success).toHaveCount(0)
      await expectDestinationToFit()
      await acceptanceCrop(destination, `phone-${width}-move-pending`)
    } finally { release() }
    await expect(success).toBeVisible()
    const moved = await (await request.get(path, { headers })).json() as Issue
    expect(moved.team.id).toBe(target.id)
    expect(moved.identifier).toMatch(/^DST-\d+$/)
    await expect(page.locator('.issue-breadcrumb-current')).toContainText(moved.identifier)
    await acceptanceCrop(success, `phone-${width}-move-confirmed`)
    await page.goto(oldURL)
    await expect(page).toHaveURL(new RegExp(`/issue/${moved.identifier}(?:/|$)`))
    await expect(page.locator('.issue-mobile-properties [data-property=team]')).toHaveCount(0)
  })
}
