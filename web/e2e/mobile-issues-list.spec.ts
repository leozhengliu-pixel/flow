import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData } from '../src/types/flow'

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`phone triage ${viewport.width}`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Triage' })

    test('shows three two-line rows and keeps navigation and display controls usable', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
      const team = data.teams[0]
      const settings = await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { triageEnabled: true } })
      expect(settings.ok()).toBe(true)
      for (let index = 1; index <= 3; index += 1) {
        const issue = await request.post('/api/issues', { headers, data: { title: `[mobile] Triage issue ${index}`, teamId: team.id, stateId: data.states.find(state => state.type === 'backlog')!.id } })
        expect(issue.status()).toBe(201)
      }
      await page.goto(`/${workspaceKey}/team/${team.key}/triage`)
      const header = page.locator('.flow-triage-list__header')
      await expect(header).toBeVisible()
      expect((await header.boundingBox())?.height).toBe(44)
      const rows = page.locator('a[data-triage-row]')
      await expect(rows).toHaveCount(3)
      await expect(rows.first()).toBeVisible()
      expect(await rows.first().boundingBox()).toMatchObject({ x: 0, y: 52, width: viewport.width, height: 59 })
      await expect(rows.first().locator('.flow-triage-row__title')).toHaveCSS('font-size', '13px')
      await expect(rows.first().locator('.flow-triage-row__creator')).toHaveCSS('font-size', '12px')
      const now = Date.now()
      const day = 86_400_000
      await page.clock.setFixedTime(new Date(now + 29 * day))
      await page.reload()
      const age = rows.first().locator('.flow-triage-row__date')
      const expectReadableAge = async () => {
        await expect(age).toBeVisible()
        const box = (await age.boundingBox())!
        const metadata = (await rows.first().locator('.flow-triage-row__line.is-meta').boundingBox())!
        const creator = (await rows.first().locator('.flow-triage-row__creator').boundingBox())!
        expect(box.x).toBeGreaterThanOrEqual(creator.x + creator.width)
        expect(box.x + box.width).toBeCloseTo(metadata.x + metadata.width, 1)
        expect(box.y).toBeGreaterThanOrEqual(metadata.y)
        expect(box.y + box.height).toBeLessThanOrEqual(metadata.y + metadata.height)
        expect(await age.evaluate(element => {
          const range = document.createRange()
          range.selectNodeContents(element)
          const text = range.getBoundingClientRect()
          const bounds = element.getBoundingClientRect()
          return range.getClientRects().length === 1 && text.left >= bounds.left - 0.5 && text.right <= bounds.right + 0.5
        })).toBe(true)
        return box
      }
      await expect(age).toHaveText('4w ago')
      await page.evaluate(() => document.fonts.ready)
      const weeks = await expectReadableAge()
      await expect(age).toHaveCSS('font-size', '12px')
      await expect(age).toHaveCSS('font-weight', '450')
      await page.clock.setFixedTime(new Date(now + 31 * day))
      await page.reload()
      await expect(age).toHaveText('1mo ago')
      await page.evaluate(() => document.fonts.ready)
      const months = await expectReadableAge()
      expect(months.width).toBeGreaterThan(weeks.width)
      expect(months.x).toBeLessThan(weeks.x)
      await header.getByRole('button', { name: 'Display options', exact: true }).click()
      const display = page.getByRole('dialog', { name: 'Display options', exact: true })
      await display.getByRole('button', { name: 'ID', exact: true }).click()
      await expect(rows.first().locator('.flow-triage-row__id')).toHaveCount(0)
      await display.getByRole('button', { name: 'ID', exact: true }).click()
      await page.keyboard.press('Escape')
      await header.getByRole('button', { name: 'Add filter', exact: true }).click()
      await expect(page.getByRole('dialog', { name: 'Add Filter…', exact: true })).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByRole('dialog', { name: 'Add Filter…', exact: true })).toBeHidden()
      await header.getByRole('button', { name: 'Open sidebar', exact: true }).click()
      await expect(page.getByRole('complementary', { name: 'Workspace navigation' })).toBeVisible()
      await page.getByRole('button', { name: 'Close sidebar', exact: true }).click({ position: { x: viewport.width - 8, y: 300 } })
      await expect(page.locator('.sidebar-scrim')).not.toHaveClass(/open/)
      await rows.first().click()
      await expect(page).toHaveURL(/\/issue\//)
      await expect(header).toBeHidden()
      await page.goBack()
      await expect(header).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`phone Views directory ${viewport.width}`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Views' })

    test('matches the directory and opens its tabs, display settings and saved view', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const settings = await request.patch('/api/workspace/preferences', { headers, data: { featureFlags: { dashboards: false } } })
      expect(settings.ok()).toBe(true)
      const created = await request.post('/api/views', { headers, data: { name: '[mobile] All issues', resource: 'issues', scope: 'workspace', icon: 'CustomView', color: '#bec2c8' } })
      expect(created.status()).toBe(201)
      await page.goto(`/${workspaceKey}/views/issues`)
      const directory = page.getByTestId('views-directory')
      const toolbar = directory.getByTestId('views-toolbar')
      await expect(toolbar.getByRole('link', { name: 'Issues', exact: true })).toHaveAttribute('aria-current', 'page')
      await expect(toolbar.getByRole('link', { name: 'Dashboards', exact: true })).toHaveCount(0)
      expect((await directory.locator('header').boundingBox())?.height).toBe(44)
      expect((await toolbar.boundingBox())?.height).toBe(43.5)
      expect((await directory.getByTestId('views-group-header').boundingBox())?.y).toBe(87.5)
      await expect(directory.getByTestId('views-group-scope')).toBeVisible()
      expect((await directory.getByTestId('views-group-avatar').boundingBox())?.x).toBe(17)
      expect((await directory.getByTestId('views-group-name').boundingBox())?.x).toBe(45)
      const row = directory.getByTestId('views-row')
      const box = await row.boundingBox()
      expect(box).toMatchObject({ x: 0, y: 125.5, width: viewport.width, height: 60 })
      await expect(row.locator('strong')).toHaveCSS('font-size', '13px')
      await expect(row.locator('strong')).toHaveCSS('line-height', '24px')
      await expect(row.locator('small')).toBeHidden()
      await directory.getByRole('button', { name: 'Display options', exact: true }).click()
      await expect(page.getByText('Ordering', { exact: true })).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByText('Ordering', { exact: true })).toBeHidden()
      await toolbar.getByRole('link', { name: 'Projects', exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/views/projects$`))
      await expect(page.getByTestId('views-toolbar').getByRole('link', { name: 'Projects', exact: true })).toHaveAttribute('aria-current', 'page')
      await page.getByTestId('views-toolbar').getByRole('link', { name: 'Issues', exact: true }).click()
      await expect(page.getByTestId('views-toolbar').getByRole('link', { name: 'Issues', exact: true })).toHaveAttribute('aria-current', 'page')
      await page.getByTestId('views-row').click()
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/view/`))
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`phone filter command menu ${viewport.width}`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Filter menu' })

    test('matches the filter command rows and keeps search and field navigation usable', async ({ page, workspaceKey }) => {
      await page.goto(`/${workspaceKey}/my-issues/activity`)
      await page.getByRole('button', { name: 'Add filter', exact: true }).click()
      const menu = page.getByRole('dialog', { name: 'Add Filter…', exact: true })
      await expect.poll(async () => (await menu.boundingBox())?.x).toBe(16)
      const panel = await menu.boundingBox()
      expect(panel?.x).toBe(16)
      expect(panel?.width).toBe(viewport.width - 32)
      expect(panel?.height).toBe(450)
      expect(Math.abs((panel?.y ?? 0) - viewport.height * .13)).toBeLessThanOrEqual(1)
      const ai = menu.getByRole('option', { name: 'AI filter', exact: true })
      expect((await ai.boundingBox())?.height).toBe(46)
      await expect(ai.locator('span').nth(1)).toHaveCSS('font-size', '13px')
      await expect(ai.locator('span').nth(1)).toHaveCSS('font-weight', '450')
      await expect(menu.locator('[cmdk-separator]').first()).toHaveCSS('height', '12px')
      const team = menu.getByRole('option', { name: 'Team', exact: true })
      await expect(team.locator('svg')).toHaveAttribute('viewBox', '0 0 16 16')
      await expect(team.locator('path')).toHaveCount(3)
      const search = menu.getByRole('combobox', { name: 'Add Filter…' })
      await search.fill('Status')
      const status = menu.getByRole('option', { name: 'Status', exact: true })
      await expect(status).toBeVisible()
      expect((await status.boundingBox())?.y).toBeLessThan((panel?.y ?? 0) + 100)
      await expect(team).toHaveCount(0)
      // A mouse click hovers first and can open the values over this row.
      await status.tap()
      await expect(page.getByRole('listbox', { name: 'Status', exact: true })).toBeVisible()
      await page.keyboard.press('Escape')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
    test(`matches the status value picker with counts ${viewport.width}`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
      const team = bootstrap.teams[0]
      const createState = async (name: string, type: string, color?: string) => {
        const response = await request.post(`/api/teams/${team.id}/states`, { headers, data: { name, type, color } })
        expect(response.status()).toBe(201)
        return response.json() as Promise<{ id: string }>
      }
      const triage = await createState('Triage', 'backlog', '#FF6B2C')
      const review = await createState('In Review', 'started', 'lch(60% 64.37 141.95)')
      const afterStates = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
      const teamStates = afterStates.states.filter(state => state.teamId === team.id)
      const stateId = (name: string) => teamStates.find(state => state.name === name)!.id
      const reorder = await request.post(`/api/teams/${team.id}/states/reorder`, { headers, data: {
        stateIds: [triage.id, stateId('Backlog'), stateId('Todo'), stateId('In Progress'), review.id, stateId('Done'), stateId('Canceled'), stateId('Duplicate')],
      } })
      expect(reorder.ok()).toBe(true)
      const createIssue = async (index: number, stateId: string) => {
        const response = await request.post('/api/issues', { headers, data: { title: `[mobile] Status picker ${index}`, description: '', teamId: team.id, stateId, assigneeId: afterStates.viewer.id } })
        expect(response.status()).toBe(201)
      }
      await createIssue(1, triage.id)
      for (let index = 2; index <= 12; index += 1) await createIssue(index, stateId('Todo'))
      for (let index = 13; index <= 19; index += 1) await createIssue(index, stateId('In Progress'))

      await page.goto(`/${workspaceKey}/my-issues/activity`)
      await page.getByRole('button', { name: 'Display options', exact: true }).click()
      await page.locator('[role="dialog"][aria-label="Display options"] button[aria-label="Grouping"]').click()
      await page.getByRole('option', { name: 'My activity', exact: true }).click()
      await page.keyboard.press('Escape')
      await page.getByRole('button', { name: 'Add filter', exact: true }).click()
      await page.locator('[data-surface="my-issues"][data-variant="root"] [data-value="Status"]').click()
      const panel = page.locator('[data-field="status"]')
      expect(await panel.evaluate(element => element.clientHeight)).toBe(425)
      await expect(panel.getByRole('option')).toHaveCount(8)
      await expect(panel.getByRole('option', { name: 'Triage 1 issue', exact: true })).toBeVisible()
      await expect(panel.getByRole('option', { name: 'Todo 11 issues', exact: true })).toBeVisible()
      await expect(panel.getByRole('option', { name: 'In Progress 7 issues', exact: true })).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

test.describe('mobile issue lists and views', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true })

  test('keeps list, triage and views surfaces inside the phone viewport', async ({ page, request, workspaceKey }) => {
    const response = await request.get('/api/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
    expect(response.ok()).toBeTruthy()
    const workspace = await response.json() as { teams?: Array<{ key: string }> }
    const teamKey = workspace.teams?.[0]?.key
    expect(teamKey).toBeTruthy()

    const routes = [
      `/${workspaceKey}/my-issues/assigned`,
      `/${workspaceKey}/issues/all`,
      `/${workspaceKey}/views/issues`,
      `/${workspaceKey}/team/${teamKey}/triage`,
    ]
    for (const route of routes) {
      await page.goto(route)
      await expect(page.locator('main').first()).toBeVisible()
      const geometry = await page.evaluate(() => ({
        width: innerWidth,
        height: innerHeight,
        scrollWidth: document.documentElement.scrollWidth,
        overflow: document.documentElement.scrollWidth <= innerWidth,
      }))
      expect(geometry.width).toBe(390)
      expect(geometry.height).toBe(844)
      expect(geometry.overflow, `${route} should not overflow horizontally`).toBe(true)
    }
  })

  test('keeps filter, display and overflow views usable on the phone', async ({ page, request, workspaceKey }, testInfo) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await request.get('/api/bootstrap', { headers })
    expect(bootstrap.ok()).toBeTruthy()
    const data = await bootstrap.json() as BootstrapData
    const issue = await request.post('/api/issues', { headers, data: { title: 'Assigned phone issue', teamId: data.teams[0].id, assigneeId: data.viewer.id } })
    expect(issue.status()).toBe(201)
    await page.goto(`/${workspaceKey}/my-issues/assigned`)
    await page.getByRole('button', { name: 'Add filter', exact: true }).click()
    await expect(page.getByRole('dialog', { name: 'Add Filter…' })).toBeVisible()
    if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/filter-${testInfo.project.name}.png`, scale: 'css', animations: 'disabled' })
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    await expect(page.getByRole('dialog', { name: 'Display options' })).toBeVisible()
    await page.keyboard.press('Escape')

    // My issues / Assigned: the reference tab strip keeps two views plus an overflow pill,
    // 32px pills, a 36px group header and 44px rows.
    const tabBar = page.locator('[data-content-view-subheader]')
    await expect(tabBar).toHaveCSS('height', '43.5px')
    const assignedTab = await page.getByRole('link', { name: /^Assigned/ }).boundingBox()
    expect(assignedTab?.height).toBe(32)
    const overflow = page.getByRole('button', { name: /more$/ })
    await expect(overflow).toBeVisible()
    expect(await overflow.evaluate(node => node.scrollWidth <= node.clientWidth)).toBe(true)
    await expect(page.locator('[data-my-issues-surface] [class*="groupHeader"]').first()).toHaveCSS('height', '36px')
    const row = page.locator('[data-my-issues-surface] a[data-issue-row-id]').first()
    expect((await row.boundingBox())?.height).toBe(44)
    await overflow.click()
    const moreViewsMenu = page.getByRole('menu', { name: 'More views' })
    await expect(moreViewsMenu).toBeVisible()
    await expect(moreViewsMenu.getByRole('menuitem')).toHaveCount(3)
    await expect(moreViewsMenu.getByRole('menuitem', { name: 'Subscribed', exact: true })).toBeVisible()
    await expect(moreViewsMenu.getByRole('menuitem', { name: 'Activity', exact: true })).toBeVisible()
    await expect(moreViewsMenu.getByRole('menuitem', { name: 'Shared with me', exact: true })).toBeVisible()
    await page.keyboard.press('Escape')

    // The selected view moves into the active overflow pill when it does not fit.
    await page.goto(`/${workspaceKey}/my-issues/subscribed`)
    const activeOverflow = page.getByRole('button', { name: /^Subscribed & \d+ more$/ })
    await expect(activeOverflow).toHaveAttribute('data-active', 'true')
    await activeOverflow.click()
    const moreViews = page.getByRole('menu', { name: 'More views' })
    await expect(moreViews).toBeVisible()
    await expect(page.getByRole('menuitem').first()).toBeFocused()
    await page.keyboard.press('ArrowDown')
    await page.keyboard.press('Enter')
    await expect(moreViews).toBeHidden()
  })

  test('switches the workspace issue list to a horizontally scrollable phone board', async ({ page, workspaceKey }) => {
    await page.goto(`/${workspaceKey}/issues/all`)
    const display = page.getByRole('button', { name: 'Display options' }).first()
    await expect(display).toBeVisible()
    await display.click()
    const boardTab = page.getByRole('tab', { name: 'Board', exact: true })
    await expect(boardTab).toBeEnabled()
    await boardTab.click()
    await page.keyboard.press('Escape')
    const board = page.getByRole('list', { name: 'Issue board' })
    await expect(board).toBeVisible()
    await expect(board).toHaveCSS('overflow-x', 'auto')
  })
})

test.describe('mobile team display options', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('opens the compact team display sheet without phone overflow', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as { teams: Array<{ id: string; key: string }> }
    const team = bootstrap.teams[0]
    const child = await request.post(`/api/workspaces/${workspaceKey}/teams`, {
      headers,
      data: { name: '[mobile] Display sub-team', key: 'SUB', parentTeamId: team.id },
    })
    expect(child.status()).toBe(201)

    await page.goto(`/${workspaceKey}/team/${team.key}/all`)
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    const panel = page.getByRole('dialog', { name: 'Display options' })
    await expect(panel).toBeVisible()
    await expect(panel.getByRole('tab', { name: 'List', exact: true })).toHaveAttribute('aria-selected', 'true')
    await expect(panel.locator('input[aria-label="Show sub-team issues"]')).toBeChecked()
    const nesting = panel.getByRole('combobox', { name: 'Nested sub-issues', exact: true })
    await expect(nesting).toContainText('Hide')
    await nesting.click()
    await page.getByRole('option', { name: 'Show matching', exact: true }).click()
    await expect(nesting).toContainText('Show matching')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`phone saved issue view ${viewport.width}`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Saved view' })

    test('matches the grouped saved-view header and first status group', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
      const team = bootstrap.teams[0]
      const created = await request.post('/api/views', { headers, data: { name: '[mobile] All issues', resource: 'issues', scope: 'workspace', view: 'all', filters: [], display: { grouping: 'status', groupOrder: 'desc', ordering: 'status', layout: 'list', properties: ['priority', 'status', 'assignee'], completedWindow: 'all', showTriageIssues: true } } })
      expect(created.status()).toBe(201)
      const view = await created.json() as { slugId: string }
      for (let index = 1; index <= 7; index += 1) {
        const response = await request.post('/api/issues', { headers, data: { title: `[mobile] In Progress issue ${index}`, teamId: team.id, stateId: 'state_progress', assigneeId: bootstrap.viewer.id } })
        expect(response.status()).toBe(201)
      }
      for (let index = 8; index <= 24; index += 1) {
        const response = await request.post('/api/issues', { headers, data: { title: `[mobile] Todo issue ${index}`, teamId: team.id, stateId: 'state_todo', assigneeId: bootstrap.viewer.id } })
        expect(response.status()).toBe(201)
      }

      await page.goto(`/${workspaceKey}/view/${view.slugId}`)
      const explorer = page.locator('[data-issue-explorer]')
      await expect(explorer.locator('[data-content-view-header]')).toHaveCSS('height', '44px')
      await expect(explorer.locator('[data-content-view-subheader]')).toHaveCSS('height', '43.5px')
      await expect(explorer.locator('[data-my-issues-group-title]').first()).toHaveText('In Progress')
      await expect(explorer.locator('[data-my-issues-group-header]').first()).toHaveCSS('height', '36px')
      await expect(explorer.locator('[data-issue-row-id]').first()).toHaveCSS('height', '44px')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

test.describe('mobile Created tab', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone Created tab is a flat list with the sub-issue parent trail', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as { viewer: { id: string }; teams: Array<{ id: string }>; states: Array<{ id: string; type: string }> }
    const teamId = bootstrap.teams[0].id
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    const create = async (title: string, extra = {}) => {
      const created = await request.post('/api/issues', { headers, data: { title, description: '', teamId, stateId, ...extra } })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    const parent = await create('[mobile] Parent issue')
    await create('[mobile] Second issue')
    const child = await create('[mobile] Child #1', { parentId: parent.id, assigneeId: bootstrap.viewer.id })
    const reordered = await request.patch(`/api/issues/${child.id}`, { headers, data: { sortOrder: 0 } })
    expect(reordered.ok()).toBe(true)

    await page.goto(`/${workspaceKey}/my-issues/created`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    await page.waitForTimeout(200)
    await page.locator('[role="dialog"][aria-label="Display options"] button[aria-label="Grouping"]').click()
    await page.waitForTimeout(200)
    await page.getByRole('option', { name: 'No grouping', exact: true }).click()
    await page.waitForTimeout(300)
    await page.keyboard.press('Escape')
    await expect(page.locator('[data-my-issues-surface] [class*="groupHeader"]').first()).toBeHidden()
    const row = page.locator('[data-my-issues-surface] a[data-issue-row-id]').first()
    expect((await row.boundingBox())?.y).toBeCloseTo(87.5, 0)
    expect((await row.boundingBox())?.height).toBe(44)
    await expect(row).toContainText('[mobile] Child #1')
    await expect(row.locator('[class*="parentTrail"]')).toContainText('[mobile] Parent issue')
    await expect(row.locator('[data-row-avatar]')).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('mobile Subscribed tab', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone Subscribed tab nests a sub-issue under its parent with an indent guide', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as {
      viewer: { id: string }
      teams: Array<{ id: string }>
      states: Array<{ id: string; type: string }>
      labels: Array<{ id: string }>
    }
    const teamId = bootstrap.teams[0].id
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    const settings = await request.patch(`/api/teams/${teamId}/settings`, { headers, data: { estimateType: 'fibonacci' } })
    expect(settings.ok()).toBe(true)
    const create = async (title: string, extra = {}) => {
      const created = await request.post('/api/issues', { headers, data: { title, description: '', teamId, stateId, ...extra } })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    const parent = await create('[mobile] Parent issue')
    const child = await create('[mobile] Nested child one', { parentId: parent.id })
    const other = await create('[mobile] Label badge issue')
    const subscribed = [bootstrap.viewer.id]
    await request.patch(`/api/issues/${parent.id}`, { headers, data: { subscriberIds: subscribed, estimate: 3, sortOrder: 0 } })
    await request.patch(`/api/issues/${child.id}`, { headers, data: { subscriberIds: subscribed, sortOrder: 1 } })
    await request.patch(`/api/issues/${other.id}`, { headers, data: { subscriberIds: subscribed, labelIds: bootstrap.labels[0] ? [bootstrap.labels[0].id] : [], sortOrder: 2 } })

    await page.goto(`/${workspaceKey}/my-issues/subscribed`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    await page.waitForTimeout(200)
    await page.locator('[role="dialog"][aria-label="Display options"] button[aria-label="Grouping"]').click()
    await page.waitForTimeout(200)
    await page.getByRole('option', { name: 'No grouping', exact: true }).click()
    await page.waitForTimeout(200)
    await page.getByRole('combobox', { name: 'Nested sub-issues', exact: true }).click()
    await page.getByRole('option', { name: 'Show all', exact: true }).click()
    await page.waitForTimeout(200)
    await page.keyboard.press('Escape')
    await expect(page.locator('[data-my-issues-surface] [class*="groupHeader"]').first()).toBeHidden()
    const surface = page.locator('[data-my-issues-surface]')
    const row = surface.locator('a[data-issue-row-id]').first()
    expect((await row.boundingBox())?.y).toBeCloseTo(87.5, 0)
    expect((await row.boundingBox())?.height).toBe(44)
    await expect(row).toContainText('[mobile] Parent issue')
    const nested = surface.locator('a[data-issue-row-id][data-nested="true"]').first()
    await expect(nested).toContainText('[mobile] Nested child one')
    expect((await nested.boundingBox())?.y).toBeCloseTo(131.5, 0)
    const guide = surface.locator('[class*="nestingGuide"]').first()
    await expect(guide).toBeVisible()
    expect((await guide.boundingBox())?.x).toBeCloseTo(16, 0)
    expect((await guide.boundingBox())?.width).toBeCloseTo(24, 0)
    await expect(row.locator('.estimate-chip__value')).toContainText('3')
    await expect(page.getByRole('button', { name: /Subscribed/ })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('mobile Activity tab', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone Activity tab groups issues by relative activity day', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as { viewer: { id: string }; teams: Array<{ id: string }>; states: Array<{ id: string; type: string }> }
    const teamId = bootstrap.teams[0].id
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    const create = async (title: string) => {
      const created = await request.post('/api/issues', { headers, data: { title, description: '', teamId, stateId, assigneeId: bootstrap.viewer.id } })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    await create('[mobile] Activity issue one')
    await create('[mobile] Activity issue two')

    await page.goto(`/${workspaceKey}/my-issues/activity`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    await page.waitForTimeout(200)
    const displayPanel = page.getByRole('dialog', { name: 'Display options' })
    await expect(displayPanel).toBeVisible()
    expect((await displayPanel.boundingBox())?.width).toBeCloseTo(301, 0)
    expect((await displayPanel.boundingBox())?.height).toBeCloseTo(478, 0)
    await expect(displayPanel.getByRole('tab', { name: 'List', exact: true })).toHaveAttribute('aria-selected', 'true')
    await expect(displayPanel.locator('input[aria-label="Show sub-issues"]')).toBeChecked()
    await expect(displayPanel.locator('input[aria-label="Show triage issues"]')).toBeChecked()
    await expect(displayPanel.locator('button[aria-label="Nested sub-issues"]')).toContainText('Show matching')
    await page.keyboard.press('Escape')
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    await page.waitForTimeout(200)
    await page.locator('[role="dialog"][aria-label="Display options"] button[aria-label="Grouping"]').click()
    await page.waitForTimeout(200)
    await page.getByRole('option', { name: 'My activity', exact: true }).click()
    await page.waitForTimeout(300)
    await page.keyboard.press('Escape')
    const surface = page.locator('[data-my-issues-surface]')
    const header = surface.locator('[class*="groupHeader"]').first()
    await expect(header).toBeVisible()
    await expect(header.locator('[class*="groupName"]')).toHaveText('Today')
    await expect(header.locator('[class*="groupCount"]')).toHaveText('2')
    await expect(header.getByRole('button', { name: 'Create new issue' })).toHaveCount(0)
    expect((await header.boundingBox())?.height).toBe(36)
    const row = surface.locator('a[data-issue-row-id]').first()
    expect((await row.boundingBox())?.y).toBeCloseTo(125.5, 0)
    expect((await row.boundingBox())?.height).toBe(44)
    await expect(row).toContainText('[mobile] Activity issue')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('desktop my issues tab strip', () => {
  test.use({ viewport: { width: 1440, height: 900 }, isMobile: false, hasTouch: false })

  test('shows the four desktop tabs without the off-screen measurement row and retains the shared view', async ({ page, workspaceKey }) => {
    await page.goto(`/${workspaceKey}/my-issues/assigned`)
    const nav = page.getByRole('navigation', { name: 'My issues views' })
    await expect(nav).toBeVisible()
    await expect(nav.getByRole('link')).toHaveCount(4)
    await expect(page.locator('[data-tab-measure]')).toHaveCount(0)
    await expect(page.locator('[class*="tabMeasure"]')).toHaveCount(0)
    const labels = await nav.getByRole('link').evaluateAll(nodes => nodes.map(node => (node.textContent ?? '').trim()))
    expect(labels).toEqual(['Assigned', 'Created', 'Subscribed', 'Activity'])
    const visibleText = await nav.evaluate(node => (node as HTMLElement).innerText.replace(/\s+/g, ' ').trim())
    expect(visibleText).toBe('Assigned Created Subscribed Activity')
    const names = await nav.getByRole('link').evaluateAll(nodes => nodes.map(node => node.getAttribute('aria-label') ?? (node.textContent ?? '').trim()))
    expect(new Set(names).size).toBe(4)
    if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/desktop-my-issues-tabs.png`, animations: 'disabled' })

    await page.goto(`/${workspaceKey}/my-issues/shared`)
    await expect(nav.getByRole('link')).toHaveCount(5)
    await expect(nav.getByRole('link', { name: /^Shared with me/ })).toHaveAttribute('aria-current', 'page')
  })
})

test.describe('mobile Assigned details panel', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('opens the right aligned details drawer over a scrim with four summary tabs', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as { viewer: { id: string }; teams: Array<{ id: string }>; states: Array<{ id: string; type: string }> }
    const teamId = bootstrap.teams[0].id
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    for (const title of ['[mobile] Assigned detail one', '[mobile] Assigned detail two']) {
      const created = await request.post('/api/issues', { headers, data: { title, description: '', teamId, stateId, assigneeId: bootstrap.viewer.id } })
      expect(created.status()).toBe(201)
    }

    await page.goto(`/${workspaceKey}/my-issues/assigned`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Open details', exact: true }).click()
    await page.waitForTimeout(500)

    const scrim = page.locator('[data-testid="my-issues-details-scrim"]')
    await expect(scrim).toBeVisible()
    expect((await scrim.boundingBox())?.y).toBeCloseTo(87.5, 0)
    const drawer = page.locator('[data-testid="my-issues-details-drawer"]')
    await expect(drawer).toBeVisible()
    const viewport = await page.evaluate(() => ({ width: innerWidth, height: innerHeight }))
    const drawerBox = await drawer.boundingBox()
    expect(drawerBox?.x).toBeCloseTo(viewport.width - 350, 0)
    expect(drawerBox?.width).toBeCloseTo(350, 0)
    const panel = page.locator('[data-testid="my-issues-details-panel"]')
    const panelBox = await panel.boundingBox()
    expect(panelBox?.x).toBeCloseTo(viewport.width - 346, 0)
    expect(panelBox?.width).toBeCloseTo(338, 0)
    expect(panelBox?.height).toBeCloseTo(viewport.height - 95.5, 0)
    await expect(panel).toHaveCSS('border-radius', '10px')
    const tabs = panel.getByRole('tab')
    await expect(tabs).toHaveCount(4)
    await expect(tabs).toHaveText(['Labels', 'Priority', 'Projects', 'Teams'])
    await expect(panel.getByRole('tabpanel')).toContainText('No labels used')

    await page.getByRole('tab', { name: 'Teams', exact: true }).click()
    await expect(page.getByRole('tab', { name: 'Teams', exact: true })).toHaveAttribute('aria-selected', 'true')
    await expect(panel.getByRole('tabpanel')).toHaveAttribute('aria-label', 'Teams summary')
    await page.getByRole('tab', { name: 'Labels', exact: true }).click()
    await expect(panel.getByRole('tabpanel')).toContainText('No labels used')

    await scrim.click({ position: { x: 10, y: 20 } })
    await expect(drawer).toBeHidden()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('mobile team issues list', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone team header, estimate-only group and nested sub-issue match the reference', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get(`/api/bootstrap`, { headers })).json() as {
      teams: Array<{ id: string; key: string }>
      states: Array<{ id: string; type: string }>
    }
    const team = bootstrap.teams[0]
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    const renamed = await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, {
      headers,
      data: { name: 'Picker Test', icon: 'StarOutline', color: '#E719A5' },
    })
    expect(renamed.ok()).toBe(true)
    const settings = await request.patch(`/api/teams/${team.id}/settings`, {
      headers,
      data: {
        estimateType: 'fibonacci',
        issueViewDefaults: {
          all: {
            layout: 'list', grouping: 'status', groupOrder: 'asc', subGrouping: 'none', ordering: 'created',
            orderCompletedByRecency: false, showSubIssues: true, showEmptyGroups: false, nestedSubIssues: true,
            hiddenGroupIds: [], properties: ['priority', 'status', 'estimate', 'assignee'],
          },
        },
      },
    })
    expect(settings.ok()).toBe(true)
    const create = async (title: string, extra = {}) => {
      const created = await request.post(`/api/issues`, {
        headers,
        data: { title, description: '', teamId: team.id, stateId, priority: 0, ...extra },
      })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    const parentA = await create('Estimate test A', { estimate: 3 })
    await create('Estimate test B', { estimate: 5 })
    await create('Nested child one', { estimate: 1, parentId: parentA.id })

    await page.goto(`/${workspaceKey}/team/${team.key}/all`)
    await expect(page.locator('main').first()).toBeVisible()
    const header = page.locator('[data-content-view-header]')
    await expect(header.getByRole('switch', { name: 'Add to favorites' })).toBeVisible()
    await expect(header.getByRole('link', { name: 'Setup team notifications' })).toBeVisible()
    await expect(header.getByRole('button', { name: 'New issue' })).toBeVisible()
    const headerGeometry = await page.evaluate(() => {
      const star = document.querySelector('[data-content-view-header] button[aria-label="Add to favorites"]')!.getBoundingClientRect()
      const bell = document.querySelector('[data-content-view-header] [aria-label="Setup team notifications"]')!.getBoundingClientRect()
      const create = document.querySelector('[data-content-view-header] .phone-create-issue')!.getBoundingClientRect()
      return { starX: star.x, starSize: star.width, bellX: bell.x, createX: create.x }
    })
    expect(headerGeometry.starX).toBeCloseTo(209.97, 0)
    expect(headerGeometry.starSize).toBe(32)
    expect(headerGeometry.bellX).toBeCloseTo(314, 0)
    expect(headerGeometry.createX).toBeCloseTo(350, 0)

    const toolbar = page.locator('[data-content-view-subheader]')
    await expect(toolbar.getByRole('button', { name: 'Open details' })).toBeVisible()
    await expect(toolbar.getByRole('button', { name: 'Display options' })).toBeVisible()
    const groupHeader = page.locator('[data-issue-explorer] [class*="groupHeader"]').first()
    await expect(groupHeader).toHaveCSS('height', '36px')
    await expect(groupHeader.locator('[class*="groupCount"]')).toBeHidden()
    await expect(groupHeader.locator('.estimate-chip__value')).toHaveText('9')
    const rows = page.locator('[data-issue-explorer] a[data-issue-row-id]')
    await expect(rows).toHaveCount(3)
    await expect(rows.nth(0)).toContainText('Estimate test B')
    await expect(rows.nth(1)).toContainText('Estimate test A')
    const nested = page.locator('[data-issue-explorer] a[data-issue-row-id][data-nested="true"]')
    await expect(nested).toContainText('Nested child one')
    expect((await nested.boundingBox())?.y).toBeCloseTo(213.5, 0)
    await expect(nested.locator('.estimate-chip')).toBeHidden()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('mobile Team issues board', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone board shows a 298px Todo column with the hidden columns column peeking in', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const bootstrap = await (await request.get(`/api/bootstrap`, { headers })).json() as {
      teams: Array<{ id: string; key: string }>
      states: Array<{ id: string; type: string }>
    }
    const team = bootstrap.teams[0]
    const stateId = bootstrap.states.find(state => state.type === 'unstarted')!.id
    const settings = await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { estimateType: 'fibonacci' } })
    expect(settings.ok()).toBe(true)
    const create = async (title: string, extra = {}) => {
      const created = await request.post(`/api/issues`, {
        headers,
        data: { title, description: '', teamId: team.id, stateId, priority: 0, ...extra },
      })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    const parent = await create('[mobile] Estimate test A', { estimate: 3 })
    await create('[mobile] Estimate test B', { estimate: 5 })
    await create('[mobile] Nested child one', { estimate: 1, parentId: parent.id })

    await page.goto(`/${workspaceKey}/team/${team.key}/all`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Display options' }).first().click()
    await page.getByRole('tab', { name: 'Board', exact: true }).click()
    const emptyColumns = page.locator('input[aria-label="Show empty columns"]')
    if (!(await emptyColumns.isChecked())) await emptyColumns.click()
    for (const name of ['Backlog', 'In Progress', 'Done', 'Canceled', 'Duplicate']) {
      await page.getByRole('button', { name: `Hide group ${name}`, exact: true }).click()
    }
    await page.keyboard.press('Escape')

    const board = page.getByRole('list', { name: 'Issue board' })
    await expect(board).toBeVisible()
    const column = board.locator('[data-board-column]').first()
    expect((await column.boundingBox())?.width).toBe(298)
    const columnHeader = column.locator('[data-board-column-header]')
    await expect(columnHeader).toHaveCSS('height', '50px')
    await expect(columnHeader).toHaveCSS('position', 'sticky')
    const card = column.locator('[data-board-card]').first()
    const cardBox = await card.boundingBox()
    expect(cardBox?.x).toBe(17)
    expect(cardBox?.width).toBe(264)
    const addIssue = await column.locator('[data-board-add-issue]').boundingBox()
    expect(addIssue?.x).toBe(18)
    expect(addIssue?.width).toBe(262)
    expect(addIssue?.height).toBe(28)
    expect((await board.locator('[data-board-hidden-header]').boundingBox())?.x).toBe(299)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

test.describe('mobile Team issues board scrolled to the hidden columns', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone board scrolls the hidden statuses column into view', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const created = await (await request.get('/api/bootstrap', { headers })).json() as { teams: Array<{ id: string; key: string }> }
    const team = created.teams[0]
    const review = await request.post(`/api/teams/${team.id}/states`, {
      headers,
      data: { name: 'In Review', type: 'started', color: '#2ECC71', position: 2.5 },
    })
    expect(review.status()).toBe(201)
    const statesResponse = await request.get(`/api/teams/${team.id}/states`, { headers })
    expect(statesResponse.ok()).toBe(true)
    const states = await statesResponse.json() as Array<{ id: string; type: string }>
    const stateId = states.find(state => state.type === 'unstarted')!.id
    const renamed = await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, {
      headers,
      data: { name: '[mobile] UI', icon: 'StarOutline', color: '#E719A5' },
    })
    expect(renamed.ok()).toBe(true)
    const settings = await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { estimateType: 'fibonacci' } })
    expect(settings.ok()).toBe(true)
    const create = async (title: string, extra = {}) => {
      const created = await request.post(`/api/issues`, {
        headers,
        data: { title, description: '', teamId: team.id, stateId, priority: 0, ...extra },
      })
      expect(created.status()).toBe(201)
      return created.json() as Promise<{ id: string }>
    }
    const parent = await create('[mobile] Estimate test A', { estimate: 3 })
    await create('[mobile] Estimate test B', { estimate: 5 })
    await create('[mobile] Nested child one', { estimate: 1, parentId: parent.id })

    await page.goto(`/${workspaceKey}/team/${team.key}/all#hidden-columns`)
    await expect(page.locator('main').first()).toBeVisible()
    await page.getByRole('button', { name: 'Display options' }).first().click()
    await page.getByRole('tab', { name: 'Board', exact: true }).click()
    const emptyColumns = page.locator('input[aria-label="Show empty columns"]')
    if (!(await emptyColumns.isChecked())) await emptyColumns.click()
    for (const name of ['Backlog', 'In Progress', 'In Review', 'Done', 'Canceled', 'Duplicate']) {
      await page.getByRole('button', { name: `Hide group ${name}`, exact: true }).click()
    }
    await page.keyboard.press('Escape')

    const board = page.getByRole('list', { name: 'Issue board' })
    await expect(board).toBeVisible()
    expect(await board.evaluate(node => node.scrollLeft)).toBe(258)
    const header = board.locator('[data-board-hidden-header-strip]')
    const headerBox = await header.boundingBox()
    expect(headerBox?.x).toBe(40)
    expect(headerBox?.width).toBe(338)
    expect(headerBox?.height).toBe(50)
    await expect(header).toHaveCSS('position', 'sticky')
    const collapse = board.locator('[data-board-hidden-header]')
    expect((await collapse.boundingBox())?.x).toBe(41)
    const rows = board.locator('[data-board-hidden-status]')
    await expect(rows).toHaveCount(6)
    const rowBox = await rows.first().boundingBox()
    expect(rowBox?.x).toBe(40)
    expect(rowBox?.width).toBe(338)
    expect(rowBox?.height).toBe(37)
    // Board columns follow the workflow, so the hidden-statuses column opens with Backlog (the reference's first row carries the Backlog glyph).
    await expect(rows.first()).toContainText('Backlog')
    const name = rows.first().locator('div > span')
    const nameBox = await name.boundingBox()
    expect(Math.abs((nameBox?.x ?? 0) - 80.5)).toBeLessThanOrEqual(1)
    await expect(name).toHaveCSS('font-size', '13px')
    await expect(name).toHaveCSS('line-height', '18.2px')
    const count = rows.first().locator('div > b')
    const countBox = await count.boundingBox()
    expect(Math.abs((countBox?.x ?? 0) - 340.07)).toBeLessThanOrEqual(1)
    expect(Math.abs((countBox?.width ?? 0) - 25.43)).toBeLessThanOrEqual(1)
    await expect(count.locator('.estimate-icon')).toBeHidden()
    await expect(count.locator('svg:not(.estimate-icon)')).toBeVisible()
    if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/phone-hidden-board.png`, animations: 'disabled' })
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})
