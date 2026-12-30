import { expect, type Locator } from '@playwright/test'
import { test } from './workspace-fixture'
import { bootstrap, capture, preferences, withinViewport } from './review-findings-fixture'
import { settingsPath, teamIssuesPath, teamMembersPath, webhookSettingsPath } from '../src/lib/app-routes'
import type { BootstrapData, Team, User } from '../src/types/flow'

for (const [width, height, theme, locale] of [
  [1440, 900, 'Light', 'en-US'],
  [1440, 900, 'Dark', 'zh-CN'],
  [375, 667, 'Light', 'zh-CN'],
  [390, 844, 'Dark', 'en-US'],
] as const) {
  test(`limits webhook scope and warns the last owner at ${width}, ${theme}, ${locale}`, async ({ page, request, workspaceKey }, info) => {
    test.skip(info.project.name === 'mobile-chromium', 'This spec sets its own viewports.')
    // Seven navigations took up to a minute in paired CI runs. Leave room for
    // the final team lookup and the full visibility assertion after leaving.
    test.setTimeout(75_000)
    const zh = locale === 'zh-CN'
    const phone = width < 500
    const headers = { 'X-Workspace-Key': workspaceKey }
    const leaveLabel = zh ? '\u79bb\u5f00\u56e2\u961f' : 'Leave team'
    const openMenu = zh ? '\u6253\u5f00\u83dc\u5355' : 'Open menu'
    await preferences(request, workspaceKey, theme, locale)
    const { viewer, teams: [initialTeam] } = await bootstrap(request, workspaceKey)
    await page.setViewportSize({ width, height })
    await page.goto(settingsPath(workspaceKey, 'team', initialTeam.key))
    await expect(page.getByRole('button', { name: `${leaveLabel}\u2026`, exact: true })).toBeDisabled({ timeout: 15_000 })

    const createTeam = async (key: string, name: string, privateTeam: boolean): Promise<Team> => {
      const response = await request.post(`/api/workspaces/${workspaceKey}/teams`, {
        headers, data: { key, name, private: privateTeam },
      })
      expect(response.status()).toBe(201)
      return response.json()
    }
    const publicTeam = await createTeam('OPS', 'Ops', false)
    const privateTeam = await createTeam('PRV', zh ? '\u98de\u884c' : 'Infrastructure Observability and Reliability', true)
    const outside = await createTeam('OUT', 'Outside webhook scope', true)
    const membership = (team: Team) => `/api/workspaces/${workspaceKey}/teams/${team.id}/members/${viewer.id}`
    const removal = await request.put(membership(outside), { headers, data: { member: false } })
    expect(removal.status()).toBe(204)

    await page.goto(webhookSettingsPath(workspaceKey, 'new'))
    const scope = page.locator('.webhook-edit-teams')
    const all = scope.getByRole('radio', { name: zh ? '\u6240\u6709\u516c\u5f00\u56e2\u961f' : 'All public teams' })
    const publicChoice = scope.getByRole('radio', { name: publicTeam.name, exact: true })
    const privateChoice = scope.getByRole('radio', { name: privateTeam.name })
    await expect(all).toBeChecked()
    await expect(scope.getByText(outside.name)).toHaveCount(0)
    const submit = page.locator('.webhook-edit-footer').getByRole('button').last()
    await expect(submit).toBeDisabled()
    await all.scrollIntoViewIfNeeded()
    await withinViewport(scope, page)
    await publicChoice.hover()
    await all.focus()
    await expect(scope.locator('input:focus-visible')).toHaveCount(1)
    await page.keyboard.press('ArrowDown')
    await expect(all).not.toBeChecked()
    await privateChoice.check()
    await expect(privateChoice).toBeChecked()
    await expect(publicChoice).not.toBeChecked()
    await capture(scope, `webhook-${width}-${theme}-${locale}`)
    const fields = page.locator('.webhook-edit-field input')
    await fields.nth(0).fill('Team events')
    await fields.nth(1).fill('https://example.com/flow')
    const resource = page.locator('.webhook-edit-resources').getByRole('checkbox').first()
    if (!await resource.isChecked()) await resource.check()
    const path = (url: URL) => url.pathname === '/api/webhooks'
    await page.route(path, async route => {
      if (route.request().method() === 'POST') {
        await expect(privateChoice).toBeDisabled()
        if (width === 1440 || width === 375) await capture(scope, `webhook-saving-${width}-${theme}-${locale}`)
      }
      await route.continue()
    })
    const created = page.waitForResponse(response => path(new URL(response.url())) && response.request().method() === 'POST')
    await submit.click()
    expect((await created).status()).toBe(201)
    await page.unroute(path)

    let leftTeam = false
    const displayName = zh ? '\u6797 \u821f' : viewer.displayName
    const nameViewer = (user: User) => user.id === viewer.id ? { ...user, displayName, avatarUrl: undefined } : user
    // Give the owner a CJK avatar and model the authenticated directory after leaving.
    await page.route(url => ['/api/bootstrap', '/api/issue-records/bootstrap'].includes(url.pathname), async route => {
      const response = await route.fetch()
      const data = await response.json() as BootstrapData
      await route.fulfill({ response, json: {
        ...data,
        teams: leftTeam ? data.teams.filter(team => team.id !== privateTeam.id) : data.teams,
        users: data.users.map(nameViewer),
        members: data.members.map(member => ({ ...member, user: nameViewer(member.user) })),
      } })
    })
    const dialog = page.getByRole('alertdialog').or(page.getByRole('dialog')).filter({ hasText: zh ? '\u6700\u540e\u4e00\u4f4d\u8d1f\u8d23\u4eba' : "You're the last team owner." })
    const confirm = dialog.getByRole('button', { name: leaveLabel, exact: true })
    const checkWarning = async (leave: Locator, entry: string) => {
      await expect(leave).toBeEnabled()
      await leave.hover()
      if (phone) await leave.click()
      else await leave.press('Enter')
      await expect(confirm).toBeVisible()
      await withinViewport(dialog, page)
      if (entry === 'leave' || width === 375 || width === 1440 && !zh) {
        await capture(dialog, `${entry}-${width}-${theme}-${locale}`)
      }
      if (entry !== 'leave') {
        await dialog.getByRole('button', { name: zh ? '\u53d6\u6d88' : 'Cancel', exact: true }).click()
        await expect(dialog).toBeHidden()
      }
    }
    const membersSettings = settingsPath(workspaceKey, 'team', privateTeam.key, 'members')
    await page.goto(membersSettings)
    const ownerRow = page.getByRole('row').filter({ has: page.locator('.settings-member-role.is-owner') })
    if (zh) {
      await expect(ownerRow.locator('[data-user-avatar]')).toHaveText(displayName.replace(' ', ''))
      if (width === 375) await capture(ownerRow, 'cjk-owner-375')
    }
    await ownerRow.locator('.settings-member-more').click()
    await checkWarning(page.getByRole(phone ? 'option' : 'menuitem', { name: leaveLabel, exact: true }), 'leave-member-settings')
    await page.goto(teamMembersPath(workspaceKey, privateTeam.key))
    await page.locator('.team-members-directory').getByRole('button', { name: openMenu, exact: true }).click()
    await checkWarning(page.getByRole('menuitem', { name: `${leaveLabel}\u2026` }), 'leave-member-directory')
    await page.goto(teamIssuesPath(workspaceKey, privateTeam.key, 'all'))
    if (phone) await page.getByRole('button', { name: zh ? '\u6253\u5f00\u4fa7\u8fb9\u680f' : 'Open sidebar', exact: true }).click()
    await page.locator('.sidebar-team').filter({ has: page.getByRole('button', { name: privateTeam.name, exact: true }) }).locator('.team-menu-trigger').click()
    await checkWarning(page.getByRole('menuitem', { name: `${leaveLabel}\u2026` }), 'leave-sidebar')

    await page.goto(settingsPath(workspaceKey, 'team', privateTeam.key))
    await checkWarning(page.getByRole('button', { name: `${leaveLabel}\u2026`, exact: true }), 'leave')
    const write = page.waitForResponse(response => response.request().method() === 'PUT' && new URL(response.url()).pathname === membership(privateTeam))
    await confirm.click()
    expect((await write).status()).toBe(204)
    await expect(dialog).toBeHidden()
    leftTeam = true
    await page.goto(membersSettings)
    await expect(page.locator('.settings-team-members-page')).toBeVisible()
    await expect(page.locator('.settings-team-members-page').getByText(displayName, { exact: true })).toHaveCount(0)
  })
}
