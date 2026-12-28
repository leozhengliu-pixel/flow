import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { IssueHistoryPage } from '../src/lib/api'
import type { BootstrapData, Issue } from '../src/types/flow'

test.skip(({ isMobile }) => isMobile, 'Desktop issue activity and menus')
test.use({ viewport: { width: 1440, height: 900 }, deviceScaleFactor: 2, colorScheme: 'dark', launchOptions: { args: ['--force-device-scale-factor=2'] } })

test('copies previous titles from the hover surface and copies timestamp links', async ({ page, context, request, workspaceKey: key }) => {
  const headers = { 'X-Workspace-Key': key }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const response = await request.post('/api/issues', { headers, data: { title: '[audit] Activity title copy', teamId: data.teams[0].id } })
  expect(response.status()).toBe(201)
  const issue = await response.json() as Issue
  await page.route(`**/api/issue-records/${issue.id}/history*`, route => route.fulfill({ json: { comments: [], activities: [{ id: 'title-change', type: 'issue.updated', actor: data.viewer, createdAt: issue.createdAt, metadata: { title: issue.title, titleBefore: 'Previous issue title' } }] } }))
  await page.goto(`/${key}/issue/${issue.identifier}`)
  await context.grantPermissions(['clipboard-read', 'clipboard-write'])
  await page.locator('#activity-title-change b[tabindex]').hover()
  await page.getByRole('button', { name: 'Copy previous title', exact: true }).click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe('Previous issue title')
  await expect(page.getByText('Previous title copied to clipboard', { exact: true })).toBeVisible()
  await page.keyboard.press('Escape')
  await page.locator('#activity-title-change b[tabindex]').focus()
  await page.keyboard.press('ArrowDown')
  await expect(page.getByRole('button', { name: 'Copy previous title', exact: true })).toBeFocused()
  await page.keyboard.press('Enter')
  await page.keyboard.press('Escape')
  const timestamp = page.locator('#activity-title-change .activity-time a')
  await expect(timestamp).toHaveAttribute('aria-label', /^(Sun|Mon|Tue|Wed|Thu|Fri|Sat) /)
  await timestamp.click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toBe(`${page.url().split('#')[0]}#activity-title-change`)
  await expect(page.getByText('Link to activity item copied to clipboard', { exact: true })).toBeVisible()
})

test('fits compact project labels, hides redundant child history, and uses plain issue links', async ({ page, request, workspaceKey: key }) => {
  const headers = { 'X-Workspace-Key': key }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const create = async (title: string, parentId?: string) => {
    const res = await request.post('/api/issues', { headers, data: { title, parentId, teamId: data.teams[0].id } })
    expect(res.status()).toBe(201)
    return res.json() as Promise<Issue>
  }
  const issue = await create('[audit] Desktop specimen')
  const child = await create('[audit] Nested specimen')
  expect((await request.post(`/api/issues/${issue.id}/relations`, { headers, data: { type: 'parent_of', relatedIssueId: child.id } })).status()).toBe(201)
  const related = await create('[audit] Relation target')
  expect((await request.post(`/api/issues/${issue.id}/relations`, { headers, data: { type: 'related', relatedIssueId: related.id } })).status()).toBe(201)
  expect((await request.post('/api/projects', { headers, data: { name: 'Project name fits', teamIds: [issue.team.id] } })).status()).toBe(201)
  await create('[audit] Desktop specimen follow-up')
  await page.goto(`/${key}/issue/${issue.identifier}`)
  const activity = page.locator('.issue-activity-timeline')
  await expect(activity).not.toContainText('parent of')
  const link = activity.getByRole('link', { name: `${related.identifier} ${related.title}`, exact: true })
  await expect(link).toHaveClass('activity-relation-link')
  await expect(link.locator('b')).toHaveText(related.identifier)
  await expect(link).toHaveCSS('font-size', '12px')
  await expect(link).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  await expect(page.locator('.document-actions svg').first()).toHaveCSS('width', '14px')
  await expect(page.locator('.issue-document')).toHaveCSS('padding-bottom', '0px')
  await expect(page.locator('.issue-properties')).toHaveCSS('padding-left', '0px')
  await expect(page.locator('.issue-properties > h3')).toHaveCSS('margin-left', '4px')
  await expect(page.locator('.issue-relation-section').first()).toHaveCSS('margin-left', '4px')
  const composer = page.locator('.issue-document > .composer')
  expect((await composer.boundingBox())!.x).toBeCloseTo((await page.locator('.title-editor').boundingBox())!.x - 8, 1)
  expect((await composer.boundingBox())!.height).toBe(83)
  await expect(page.locator('.title-editor p')).toHaveCSS('letter-spacing', '-0.16px')
  await expect(page.locator('.issue-command-buttons')).toHaveCSS('width', '158.5px')
  await expect(page.locator('.subscriber-avatars')).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  await page.locator('.issue-properties .issue-project-trigger').click()
  const menu = page.getByRole('dialog', { name: 'Change Project' })
  await expect.poll(async () => Math.round((await menu.boundingBox())!.width)).toBe(186)
  await expect(menu).toHaveCSS('text-rendering', 'geometricprecision')
  await expect(menu.locator('.property-command-create span')).toHaveCSS('text-rendering', 'geometricprecision')
  for (const selector of ['.property-command-create span', '.property-command-label']) {
    for (const element of await menu.locator(selector).all()) {
      expect(await element.evaluate(el => el.scrollWidth <= el.clientWidth)).toBeTruthy()
    }
  }
  await menu.getByRole('option', { name: 'Project name fits', exact: true }).click()
  await expect(page.locator('.issue-properties .issue-project-trigger')).toContainText('Project name fits')
  await expect(page.getByRole('region', { name: 'Similar issues', exact: true })).toHaveCount(0)
  await page.goto(`/${key}/issue/${child.identifier}`)
  await expect(page.locator('.issue-parent-context')).toBeVisible()
  await expect(page.locator('.issue-parent-context > a > strong')).toHaveCSS('font-weight', '450')
  await expect(page.locator('.issue-parent-context > a')).toHaveCSS('gap', '4px')
  await expect(page.locator('.issue-parent-context > a > span')).toHaveCSS('font-weight', '500')
  await expect(page.locator('.issue-parent-context > a > span')).toHaveCSS('color', 'lch(100 0 272)')
  await expect(page.locator('.issue-empty-sub-issue-action > svg')).toHaveCSS('width', '14px')
  await expect(page.getByRole('region', { name: 'Similar issues', exact: true })).toHaveCount(0)
})

test('expands event groups without losing comments and posts a reply with desktop targets', async ({ page, request, workspaceKey: key }) => {
  const headers = { 'X-Workspace-Key': key }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const issue = await (await request.post('/api/issues', { headers, data: { title: '[audit] Comment specimen', teamId: data.teams[0].id } })).json() as Issue
  expect((await request.post(`/api/issues/${issue.id}/comments`, { headers, data: { body: '[audit] Root comment' } })).status()).toBe(201)
  for (const change of [{ priority: 1 }, { assigneeId: data.viewer.id }, { title: '[audit] Updated comment specimen' }]) {
    expect((await request.patch(`/api/issues/${issue.id}`, { headers, data: change })).ok()).toBeTruthy()
  }
  const historyPath = `/api/issue-records/${issue.id}/history`
  const initialHistory = await request.get(historyPath, { headers })
  expect(initialHistory.ok()).toBe(true)
  const history = await initialHistory.json() as IssueHistoryPage
  const created = Date.parse(issue.createdAt)
  history.activities = [
    { id: 'created', type: 'issue.created', actor: data.viewer, createdAt: issue.createdAt, metadata: {} },
    { id: 'status-one', type: 'issue.updated', actor: data.viewer, createdAt: new Date(created + 60_000).toISOString(), metadata: { stateBefore: 'Todo', state: 'In Progress', stateType: 'started' } },
    { id: 'status-two', type: 'issue.updated', actor: data.viewer, createdAt: new Date(created + 120_000).toISOString(), metadata: { stateBefore: 'In Progress', state: 'Done', stateType: 'completed' } },
  ]
  const historyRoute = `**${historyPath}*`
  await page.route(historyRoute, route => route.fulfill({ json: history }))
  await page.goto(`/${key}/issue/${issue.identifier}`)
  const toggle = page.locator('.activity-family-header')
  await expect(toggle).toContainText('moved to In Progress, then to Done')
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(page.locator('.timeline-item.event')).toHaveCount(2)
  await toggle.click({ position: { x: 10, y: 10 } })
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(page.locator('.timeline-item.event')).toHaveCount(4)
  await toggle.click({ position: { x: 10, y: 10 } })
  await expect(page.locator('.timeline-item.event')).toHaveCount(2)
  const card = page.locator('.comment-card').first()
  await expect(page.locator('.activity-event-icon .avatar').first()).toHaveCSS('font-weight', '400')
  await expect(card.locator(':scope > header > .avatar')).toHaveCSS('font-weight', '400')
  await expect(card.locator(':scope > header > .avatar')).toHaveCSS('font-size', '9px')
  await card.hover()
  for (const button of await card.locator('.comment-card__actions button').all()) {
    await expect(button).toHaveCSS('width', '28px')
    await expect(button).toHaveCSS('height', '28px')
    await expect(button).toHaveCSS('padding', '0px 2px')
    await expect(button).toHaveCSS('border-radius', '9999px')
  }
  const reply = page.locator('.comment-thread__reply')
  await expect(reply).toHaveCSS('font-size', '15px')
  await expect(reply).toHaveCSS('font-weight', '450')
  await expect(reply.locator('.comment-thread__reply-send')).toHaveCSS('background-color', 'lch(13.861 1.139 272)')
  expect((await page.locator('.comment-thread').boundingBox())!.height).toBe(127.5)
  expect((await page.locator('.timeline-item.event').first().boundingBox())!.height).toBe(28.796875)
  await expect(page.locator('.timeline-item.event').first().locator('.activity-row')).toHaveCSS('margin', '-3px -4px')
  // The viewer is the assignee: assignees are subscribed automatically, so the toggle is disabled and dimmed.
  await expect(page.locator('.issue-subscribe-toggle')).toBeDisabled()
  await expect(page.locator('.issue-subscribe-toggle')).toHaveCSS('opacity', '0.6')
  await expect(page.locator('.issue-subscribe-toggle')).toHaveAttribute('title', 'Assignees are subscribed automatically')
  // Idle composers keep the tool ink on the buttons and draw the icons lighter (attach) and muted (send).
  const composer = page.locator('.issue-document > .composer')
  const idleColors = async (expected: { time: string; tool: string; attach: string; send: string }) => {
    await expect(page.locator('.comment-thread .comment-card > header > a').first()).toHaveCSS('color', expected.time)
    for (const scope of [reply, composer]) {
      await expect(scope.getByRole('button', { name: 'Attach images, files, or videos' })).toHaveCSS('color', expected.tool)
      await expect(scope.getByRole('button', { name: 'Attach images, files, or videos' }).locator('svg')).toHaveCSS('color', expected.attach)
      await expect(scope.getByRole('button', { name: 'Submit comment' })).toHaveCSS('color', expected.tool)
      await expect(scope.getByRole('button', { name: 'Submit comment' }).locator('svg')).toHaveCSS('color', expected.send)
    }
  }
  await idleColors({ time: 'lch(63.304 1.425 272)', tool: 'lch(90.826 1.425 272)', attach: 'lch(39.452 1.425 272)', send: 'lch(63.304 1.425 272)' })
  await page.emulateMedia({ colorScheme: 'light' })
  await expect(page.locator('html')).toHaveAttribute('data-theme', 'light')
  await idleColors({ time: 'lch(40 1 282)', tool: 'lch(20 1 282)', attach: 'lch(66 1 282)', send: 'lch(40 1 282)' })
  await expect(page.locator('.issue-subscribe-toggle')).toHaveCSS('color', 'lch(39.176 1.25 282)')
  await page.emulateMedia({ colorScheme: 'dark' })
  await expect(reply.locator('span').last()).toHaveCSS('letter-spacing', '-0.1px')
  // After posting, realtime refreshes history with the saved reply.
  await page.unroute(historyRoute)
  await reply.click()
  await page.getByRole('textbox', { name: 'Leave a reply…' }).fill('[audit] Posted reply')
  const posted = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === `/api/issue-records/${issue.id}/comments`)
  await page.locator('.comment-thread__composer').getByRole('button', { name: 'Submit comment' }).click()
  expect((await posted).status()).toBe(201)
  await expect(page.locator('.comment-reply')).toContainText('[audit] Posted reply')
})

test('opens every action submenu and applies desktop date and reminder presets', async ({ page, request, workspaceKey: key }) => {
  const headers = { 'X-Workspace-Key': key }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const issue = await (await request.post('/api/issues', { headers, data: { title: '[audit] Menu specimen', teamId: data.teams[0].id } })).json() as Issue
  const target = await (await request.post('/api/issues', { headers, data: { title: '[audit] Remove target', teamId: data.teams[0].id } })).json() as Issue
  expect((await request.post(`/api/issues/${issue.id}/relations`, { headers, data: { type: 'related', relatedIssueId: target.id } })).status()).toBe(201)
  await page.goto(`/${key}/issue/${issue.identifier}`)
  // "In 3 hours" stops at 18:00 and "This evening" at 17:00, so the list length follows the clock.
  const hour = new Date().getHours(), threeHoursOffered = hour < 15, eveningOffered = hour < 17
  const trigger = page.getByRole('button', { name: 'Issue options', exact: true })
  await trigger.click()
  await expect(trigger).toHaveCSS('background-color', 'rgb(45, 45, 47)')
  await expect(page.locator('.issue-options-popover [data-submenu="release"]')).toHaveCount(0)
  for (const [key, label, count] of [['create', 'Create related', 5], ['mark', 'Mark as', 6], ['remove', 'Remove', 1], ['copy', 'Copy', 8], ['convert', 'Convert to', 3], ['remind', 'Remind me', 5 + Number(threeHoursOffered) + Number(eveningOffered)]] as const) {
    const parent = page.locator(`.issue-options-popover [data-submenu="${key}"]`)
    await parent.hover()
    const menu = page.getByRole('dialog', { name: label, exact: true })
    await expect(menu).toBeVisible()
    await expect(menu.locator('[cmdk-item]')).toHaveCount(count)
    if (key === 'mark') for (const word of await menu.locator('.issue-options-then').all()) await expect(word).toHaveCSS('line-height', '12.1px')
    for (const label of await menu.locator('.issue-options-label').all()) expect(await label.evaluate(el => el.scrollWidth <= el.clientWidth)).toBeTruthy()
    const root = (await page.locator('.issue-options-popover').boundingBox())!
    const box = (await menu.boundingBox())!
    expect(Math.abs(box.x - (root.x + root.width - 2))).toBeLessThanOrEqual(1)
    expect(Math.abs(box.y - ((await parent.boundingBox())!.y - (key === 'remind' ? 43 : 6.5)))).toBeLessThanOrEqual(1)
  }
  const remind = page.getByRole('dialog', { name: 'Remind me', exact: true })
  const reminderRequest = page.waitForRequest(req => req.method() === 'POST' && req.url().includes('/reminders'))
  await remind.getByRole('option', { name: threeHoursOffered ? /^In 3 hours/ : /^Tomorrow/ }).click()
  const reminder = await reminderRequest
  if (threeHoursOffered) expect(Math.abs(Date.parse(reminder.postDataJSON().remindAt) - Date.now() - 3 * 60 * 60 * 1000)).toBeLessThan(10_000)
  await trigger.click()
  await page.locator('.issue-options-popover [data-submenu="due"]').hover()
  const dates = page.locator('.issue-options-due-date')
  await expect(dates.locator('.due-date-command')).toHaveCSS('min-width', '207px')
  await expect(dates.locator('.due-date-shortcut')).toBeHidden()
  await expect(dates.getByRole('option', { name: /^End of this week/ })).toBeVisible()
  const update = page.waitForResponse(res => res.request().method() === 'PATCH' && res.url().endsWith(`/api/issue-records/${issue.id}`))
  await dates.getByRole('option', { name: /^End of this week/ }).click()
  expect((await update).ok()).toBeTruthy()
  const saved = await (await request.get(`/api/issue-records/${issue.id}`, { headers })).json() as Issue
  expect(saved.dueDate).toMatch(/^\d{4}-\d{2}-\d{2}$/)
})

test('printing comments omits empty reply prompts and leaves them on screen', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const issue = await (await request.post('/api/issues', { headers, data: { teamId: data.teams[0].id, title: 'Print comments' } })).json() as Issue
  const comment = await request.post(`/api/issues/${issue.id}/comments`, { headers, data: { body: 'Discussion' } })
  expect(comment.ok()).toBe(true)
  await page.goto(`/${workspaceKey}/issue/${issue.identifier}`)
  const reply = page.locator('.comment-thread__reply').first()
  await expect(reply).toBeVisible()
  await page.emulateMedia({ media: 'print' })
  await expect(reply).toBeHidden()
  await expect(page.locator('.comment-thread').first()).toBeVisible()
  await page.emulateMedia({ media: 'screen' })
  await expect(reply).toBeVisible()
})
