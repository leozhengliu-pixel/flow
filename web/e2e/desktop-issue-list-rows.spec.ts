import { test, expect } from './issue-list-fixture'
import type { BootstrapData, SavedView } from '../src/types/flow'

test.skip(({ isMobile }) => isMobile, 'Desktop issue list metrics')
test.use({ viewport: { width: 1440, height: 900 }, colorScheme: 'dark' })

test('first status hover and Escape share the pending history preview', async ({ page, issueList }) => {
  const issue = issueList.issues[0]
  const history = Promise.withResolvers<void>()
  let reads = 0
  await page.route(`**/api/issue-records/${issue.id}/history`, async route => {
    reads++
    await history.promise
    await route.fulfill({ json: { comments: [], activities: [{
      id: 'change', type: 'issue.updated', actor: issueList.data.viewer,
      createdAt: new Date(Date.parse(issue.createdAt) + 1).toISOString(),
      metadata: { stateBefore: 'Awaiting review', state: issue.state.name, stateId: issue.state.id },
    }] } })
  })
  await page.goto(issueList.route)
  const status = page.locator(`[data-issue-row-id="${issue.id}"]`).getByLabel(/Current status is/)
  const preview = page.locator('.property-rich-hover > .status-hover-preview')
  try {
    await status.hover()
    await expect(preview).toBeVisible()
    await expect.poll(() => reads).toBe(1)
    await status.click()
    const search = page.getByPlaceholder('Change status...')
    await expect(search).toBeFocused()
    await expect(preview).toBeHidden()
    await search.press('Escape')
    await expect(status).toBeFocused()
    await expect(preview).toBeVisible()
  } finally {
    history.resolve()
  }
  await expect(preview).toContainText('Awaiting review')
  expect(reads).toBe(1)
})

test('keeps compact rows, a dim disclosure and nested elbow connectors', async ({ page, request, workspaceKey, issueList }) => {
  const child = issueList.issues[1]
  const headers = { 'X-Workspace-Key': workspaceKey }
  const enabled = await request.patch(`/api/teams/${issueList.data.teams[0].id}/cycle-settings`, { headers, data: { enabled: true, autoCreate: true } })
  expect(enabled.ok()).toBeTruthy()
  const bootstrap = await request.get('/api/bootstrap', { headers })
  const cycle = ((await bootstrap.json()) as BootstrapData).cycles[0]
  expect(cycle).toBeTruthy()
  const assigned = await request.patch(`/api/issues/${issueList.issues[0].id}`, { headers, data: { cycleId: cycle.id } })
  expect(assigned.ok()).toBeTruthy()
  const response = await request.patch(`/api/issues/${child.id}`, {
    headers: { 'X-Workspace-Key': workspaceKey },
    data: { parentId: issueList.issues[0].id },
  })
  expect(response.ok()).toBeTruthy()
  await page.goto(issueList.route)
  const parentRow = page.locator(`[data-issue-row-id="${issueList.issues[0].id}"]`)
  await expect(parentRow).toBeVisible()
  await expect(parentRow.locator('[class*="identifier"]')).toHaveCSS('letter-spacing', '-0.26px')
  const gap = await parentRow.evaluate(row => {
    const title = row.querySelector('[data-row-title]')!.getBoundingClientRect()
    const status = row.querySelector('[class*="statusTrigger"] svg')!.getBoundingClientRect()
    return title.x - status.right
  })
  expect(gap).toBe(9)
  const collapse = page.getByRole('button', { name: 'Collapse group', exact: true }).first()
  await expect(collapse).toHaveCSS('opacity', '1')
  await expect(collapse).toHaveCSS('width', '20px')
  await expect(collapse).toHaveCSS('height', '20px')
  await expect(collapse).toHaveCSS('padding', '2px')
  const group = page.locator('[data-my-issues-group-header]').first()
  await expect(group).toHaveCSS('gap', '8px')
  await expect(group.locator('[class*="groupState"]')).toHaveCSS('width', '14px')
  await expect(parentRow.locator('[data-row-title]')).toHaveCSS('color', 'lch(100 0 272)')
  await collapse.click()
  await expect(parentRow).not.toBeVisible()
  await page.getByRole('button', { name: 'Expand group', exact: true }).first().click()
  await page.getByRole('button', { name: 'Display options', exact: true }).click()
  const cycleProperty = page.getByRole('button', { name: 'Cycle', exact: true })
  if (await cycleProperty.getAttribute('aria-pressed') !== 'true') await cycleProperty.click()
  await page.getByRole('combobox', { name: 'Nested sub-issues', exact: true }).click()
  await page.getByRole('option', { name: 'Show matching', exact: true }).click()
  await page.keyboard.press('Escape')
  const childRow = page.locator(`[data-issue-row-id="${child.id}"]`)
  await expect(childRow).toHaveAttribute('data-nested', 'true')
  await expect(childRow.locator('[class*="nestingBranch"]')).toHaveCount(1)
  const parentTitle = await parentRow.locator('[data-row-title]').boundingBox()
  const childTitle = await childRow.locator('[data-row-title]').boundingBox()
  expect(childTitle!.x - parentTitle!.x).toBe(24)
  await expect(parentRow.getByRole('button', { name: '0 of 1 sub-issues completed', exact: true })).toBeVisible()
  await expect(parentRow.locator('[class*="cycleChip"]')).toHaveCSS('border-radius', '48px')
  await expect(parentRow.locator('[class*="cycleChip"]')).toHaveCSS('height', '24px')
  if (process.env.FLOW_LIST_SHOTS) {
    await page.waitForTimeout(300)
    await page.mouse.move(0, 0)
    await page.screenshot({ path: `${process.env.FLOW_LIST_SHOTS}/desktop-cycle-nesting.png`, animations: 'disabled' })
  }
})

test('keeps the Insights command styled beside the desktop My issues tools', async ({ page, workspaceKey, issueList }) => {
  await page.goto(`/${workspaceKey}/my-issues/created`)
  await expect(page.locator('[data-issue-row-id]').first()).toBeVisible()
  const header = page.locator('[data-content-view-header]')
  await expect(header).toHaveCSS('padding', '0px')
  await expect(header.locator('[data-header-row]')).toHaveCSS('padding', '0px 8px')
  await expect(page.locator('[data-content-view-subheader]')).toHaveCSS('gap', '6px')
  const insights = page.getByRole('button', { name: 'Open insights', exact: true })
  await expect(insights).toHaveCSS('width', '28px')
  await expect(insights).toHaveCSS('height', '28px')
  const filter = page.getByRole('button', { name: 'Add filter', exact: true })
  // The tools run Filter, Display options, Insights, Details, 6px apart.
  const display = page.getByRole('button', { name: 'Display options', exact: true })
  const boxes = await Promise.all([filter.boundingBox(), display.boundingBox(), insights.boundingBox()])
  expect(boxes[1]!.x - boxes[0]!.x - boxes[0]!.width).toBe(6)
  expect(boxes[2]!.x - boxes[1]!.x - boxes[1]!.width).toBe(6)
  if (process.env.FLOW_LIST_SHOTS) await page.screenshot({ path: `${process.env.FLOW_LIST_SHOTS}/desktop-my-issues.png`, animations: 'disabled' })
  await insights.click()
  await expect(page.getByRole('button', { name: 'Close insights', exact: true })).toBeVisible()
  expect(issueList.issues).toHaveLength(3)
})

test('creates a filtered view from Save and persists a Teams breakdown filter', async ({ page, request, workspaceKey, issueList }) => {
  await page.goto(issueList.route)
  await page.getByRole('button', { name: 'Add filter', exact: true }).click()
  await page.getByRole('option', { name: 'Status', exact: true }).click()
  const state = issueList.data.states.find(state => state.type === 'unstarted')!
  await page.getByRole('option', { name: new RegExp(`^${state.name}`) }).click()
  await page.keyboard.press('Escape')
  const bar = page.getByLabel('Applied filters', { exact: true })
  await expect(bar).toHaveCSS('border-radius', '8px')
  await expect(bar.locator('[data-filter-chip]')).toHaveCSS('height', '24px')
  const save = bar.getByRole('button', { name: 'Create new view', exact: true })
  await expect(save).toHaveText('Save')
  await save.click()
  await page.getByRole('textbox', { name: 'View name', exact: true }).fill('[audit] Desktop queue')
  await page.getByRole('button', { name: /^Save to / }).click()
  await page.getByRole('menuitemradio', { name: 'Personal', exact: true }).click()
  const created = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/views')
  await page.getByRole('button', { name: 'Create view', exact: true }).click()
  const response = await created
  expect(response.ok()).toBeTruthy()
  const view = await response.json() as SavedView
  await expect(page).toHaveURL(new RegExp(`/view/${view.slugId || view.id}$`))
  expect(view.filters).toContainEqual(expect.objectContaining({ field: 'status' }))
  const panel = page.getByRole('complementary', { name: 'View sidebar' })
  await panel.getByRole('tab', { name: 'Teams', exact: true }).click()
  await panel.getByRole('tabpanel', { name: 'Teams', exact: true }).getByRole('button').first().click()
  await expect(page.getByRole('button', { name: 'Team values', exact: true })).toBeVisible()
  await page.locator('[data-saved-view-band-commands]').getByRole('button', { name: 'Save view options', exact: true }).click()
  const patched = page.waitForResponse(response => response.request().method() === 'PATCH' && new URL(response.url()).pathname === `/api/views/${view.id}`)
  await page.getByRole('menuitem', { name: /Save to this view/ }).click()
  const update = await patched
  expect(update.ok()).toBeTruthy()
  expect(((await update.json()) as SavedView).filters).toContainEqual(expect.objectContaining({ field: 'team' }))
  await page.reload()
  await expect(panel).toBeVisible()
  await expect(page.locator('[data-saved-view-band-commands]')).toHaveCount(0)
  const bootstrap = await request.get('/api/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
  expect(bootstrap.ok()).toBeTruthy()
  expect(((await bootstrap.json()) as BootstrapData).savedViews.find(item => item.id === view.id)?.filters).toContainEqual(expect.objectContaining({ field: 'team' }))
})
