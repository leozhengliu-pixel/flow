import { expect, type Locator } from '@playwright/test'
import { test } from './workspace-fixture'
import { preferences } from './review-findings-fixture'
import type { BootstrapData, Issue, IssueLabel } from '../src/types/flow'

const reviewCases = [
  { width: 1440, height: 900, theme: 'Light', locale: 'en-US' },
  { width: 1440, height: 900, theme: 'Dark', locale: 'zh-CN' },
  { width: 375, height: 812, theme: 'Light', locale: 'zh-CN' },
  { width: 390, height: 844, theme: 'Dark', locale: 'en-US' },
] as const

for (const { width, height, theme, locale } of reviewCases) {
  const mode = `${width}-${theme.toLowerCase()}-${locale}`
  test(`deleting a label updates open issue and list tabs (${mode})`, async ({ page, context, request, workspaceKey }, testInfo) => {
    test.skip(testInfo.project.name === 'mobile-chromium', 'This spec sets both desktop and phone viewports.')
    await preferences(request, workspaceKey, theme, locale)
    await page.setViewportSize({ width, height })
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await request.get('/api/issue-records/bootstrap', { headers })
    expect(bootstrap.ok()).toBe(true)
    const data = await bootstrap.json() as BootstrapData
    expect(data.issueCollectionPaged).toBe(true)
    const [team] = data.teams
    const createLabel = async (name: string) => {
      const response = await request.post('/api/labels', { headers, data: { name, resourceType: 'issue' } })
      expect(response.status()).toBe(201)
      return response.json() as Promise<IssueLabel>
    }
    const chinese = locale === 'zh-CN'
    const drop = await createLabel(chinese ? '需要移除的客户反馈与历史记录跟进标签' : 'Customer feedback and follow-up review')
    const keep = await createLabel(chinese ? '保留' : 'QA')
    const created = await request.post('/api/issue-records', { headers, data: { title: 'Issue kept after label deletion', teamId: team.id, labelIds: [drop.id, keep.id] } })
    expect(created.status()).toBe(201)
    const issue = await created.json() as Issue

    const detail = await context.newPage()
    await detail.setViewportSize({ width, height })
    await detail.goto(`/${workspaceKey}/issue/${issue.identifier}`)
    const phone = width < 600
    const count = detail.getByRole('button', { name: chinese ? '更改标签' : 'Change labels', exact: true })
    const applied = phone ? detail.locator('.phone-menu-surface.property-command-labels') : detail.locator('.issue-label-chips:visible')
    if (phone) {
      await expect(count).toHaveText('2')
      await count.click()
    }
    await expect(applied).toContainText(drop.name)
    await expect(applied).toContainText(keep.name)
    const list = await context.newPage()
    await list.setViewportSize({ width, height })
    await list.goto(`/${workspaceKey}/team/${team.key}/all`)
    const issueRow = list.locator(`[data-issue-row-id="${issue.id}"]`)
    await expect(issueRow).toContainText(drop.name)

    const take = async (locator: Locator, name: string) => {
      const shots = process.env.LABEL_DELETION_SHOTS
      if (shots) await locator.screenshot({ path: `${shots}/${mode}-${name}.png`, animations: 'disabled' })
    }
    await page.goto(`/${workspaceKey}/settings/labels`)
    const row = page.getByTestId('domain-label-row').filter({ hasText: drop.name })
    const trigger = row.locator('.domain-label-menu-button')
    const select = row.getByRole('checkbox')
    const dialog = page.locator('.domain-label-confirm')
    const deleteText = chinese ? '删除' : 'Delete'
    const confirm = dialog.getByRole('button', { name: deleteText, exact: true })
    const cancel = dialog.getByRole('button', { name: chinese ? '取消' : 'Cancel', exact: true })
    await expect(row).toBeVisible()
    await trigger.hover()
    await expect(trigger).toHaveCSS('opacity', '1')
    await select.check()
    await expect(select).toBeChecked()
    await select.uncheck()
    await page.mouse.move(0, 0)
    await page.keyboard.press('Tab')
    await trigger.focus()
    await expect(trigger).toBeFocused()
    await expect(trigger).toHaveCSS('opacity', '1')
    await expect(trigger.and(page.locator(':focus-visible'))).toHaveCount(1)
    const openDelete = async () => {
      await trigger.click()
      await expect(trigger).toHaveAttribute('data-state', 'open')
      await page.getByRole(phone ? 'option' : 'menuitem', { name: deleteText, exact: true }).click()
      await expect(dialog).toBeVisible()
    }
    await openDelete()
    await cancel.click()
    await expect(row).toBeVisible()
    await expect(applied).toContainText(drop.name)

    const deletePath = `/api/labels/${drop.id}`
    let releaseDelete!: () => void
    const held = new Promise<void>(resolve => { releaseDelete = resolve })
    await page.route(url => url.pathname === deletePath, async route => {
      if (route.request().method() === 'DELETE') await held
      await route.continue()
    })
    await openDelete()
    const deleted = page.waitForResponse(response => response.request().method() === 'DELETE' && new URL(response.url()).pathname === deletePath)
    try {
      await confirm.click()
      await expect(confirm).toBeDisabled()
      await expect(cancel).toBeDisabled()
      await take(dialog, 'pending')
    } finally {
      releaseDelete()
    }
    expect((await deleted).status()).toBe(204)
    await expect(row).toHaveCount(0)
    await expect(page.getByTestId('domain-label-row').filter({ hasText: keep.name })).toBeVisible()
    await expect(applied).not.toContainText(drop.name)
    await expect(applied).toContainText(keep.name)
    await expect(issueRow).not.toContainText(drop.name)
    await expect(issueRow).toContainText(keep.name)
    await expect(issueRow).toContainText(issue.title)
    await take(applied, 'detail-after')
    if (phone) {
      await detail.keyboard.press('Escape')
      await expect(applied).toBeHidden()
      await expect(count).toHaveText('1')
    }
    if (width === 1440) await take(issueRow, 'list-after')
  })
}
