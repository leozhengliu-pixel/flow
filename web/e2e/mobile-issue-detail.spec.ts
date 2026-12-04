import { expect, type Locator, type Page } from '@playwright/test'
import { test } from './workspace-fixture'
import { mkdirSync, writeFileSync } from 'node:fs'

const userAgent = 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Mobile/15E148 Safari/604.1'
test.use({ viewport: { width: 390, height: 844 }, deviceScaleFactor: 3, isMobile: true, hasTouch: true, userAgent, colorScheme: 'dark' })
const shots = process.env.FLOW_MOBILE_SHOTS
let workspaceKey: string
let parent: { id: string; identifier: string }
let child: { id: string; identifier: string }
let related: { id: string; identifier: string }

test.beforeEach(async ({ request, workspaceKey: key }) => {
  workspaceKey = key
  const headers = { 'X-Workspace-Key': workspaceKey }
  const bootstrap = await request.get('/api/bootstrap', { headers })
  const data = await bootstrap.json()
  const teamId = data.teams[0].id
  const stateId = data.states.find((state: { type: string }) => state.type === 'unstarted').id
  const create = async (title: string, extra = {}) => {
    const response = await request.post('/api/issues', { headers, data: { title, description: '', teamId, stateId, ...extra } })
    expect(response.status()).toBe(201)
    return response.json()
  }
  parent = await create('[mobile] A blocker')
  child = await create('[mobile] D duplicate', { parentId: parent.id })
  related = await create('[mobile] B blocked')
  const relation = await request.post(`/api/issues/${parent.id}/relations`, { headers, data: { type: 'blocks', relatedIssueId: related.id } })
  expect(relation.ok()).toBe(true)
  const other = await create('[mobile] C related')
  const otherRelation = await request.post(`/api/issues/${parent.id}/relations`, { headers, data: { type: 'related', relatedIssueId: other.id } })
  expect(otherRelation.ok()).toBe(true)
  if (shots) { mkdirSync(shots, { recursive: true }); writeFileSync(`${shots}/fixture.json`, JSON.stringify({ workspaceKey, parent, child, related }, null, 2)) }
})

async function openIssue(page: Page, identifier = parent.identifier) {
  await page.goto(`/${workspaceKey}/issue/${identifier}`)
  await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toBeVisible()
  await page.evaluate(async () => {
    await document.fonts.ready
    await new Promise(requestAnimationFrame)
    await new Promise(requestAnimationFrame)
  })
  await expect(page.locator('html')).toHaveAttribute('data-theme','dark')
}

async function noOverflow(page: Page) {
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  expect(await page.locator('.issue-scroll').evaluate(element => element.scrollWidth <= element.clientWidth)).toBe(true)
}

async function waitForMenuAnimation(menu: Locator) {
  await expect(menu).toBeVisible()
  await menu.evaluate(async element => {
    await Promise.all(element.getAnimations().map(animation => animation.finished))
    await new Promise(requestAnimationFrame)
  })
}

test('phone work actions stay available in issue options without widening the copy strip', async ({ page }) => {
  await openIssue(page)
  await expect(page.locator('.issue-command-buttons > button')).toHaveCount(3)
  await expect(page.locator('.issue-work-control')).toHaveCount(0)
  await page.getByRole('button', { name: 'Issue options', exact: true }).click()
  await page.getByRole('option', { name: 'Work on issue', exact: true }).click()
  const work = page.locator('.issue-options-submenu[data-menu="Work on issue"]')
  await expect(work.getByRole('option', { name: 'Copy as prompt', exact: true })).toBeVisible()
  await work.getByRole('option', { name: 'Configure coding tools…', exact: true }).click()
  await expect(page).toHaveURL(/settings\/account\/code-and-reviews\/coding-tools$/)
})

test('long project names stay inside phone issue properties', async ({ page, request }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/bootstrap', { headers })).json()
  const project = await request.post('/api/projects', { headers, data: { name: '[mobile] \u56fd\u9645\u5316 Very long project name that must truncate within the phone property picker', teamIds: [data.teams[0].id] } })
  expect(project.status()).toBe(201)
  expect((await request.patch(`/api/issues/${parent.id}`, { headers, data: { projectId: (await project.json()).id } })).ok()).toBe(true)
  for (const width of [390, 375]) {
    await page.setViewportSize({ width, height: 844 })
    await openIssue(page)
    const picker = page.locator('.issue-mobile-properties .issue-project-trigger')
    const box = (await picker.boundingBox())!
    expect(box.x + box.width).toBeLessThanOrEqual(width)
    await expect(picker.locator('> span')).toHaveCSS('text-overflow', 'ellipsis')
    await noOverflow(page)
  }
})

test('phone status picker opens on the current status', async ({ page }) => {
  await openIssue(page)
  await page.locator('.issue-mobile-properties .core-property-trigger').first().click()
  await expect(page.locator('.property-command-surface [role=option][aria-checked=true]')).toHaveAttribute('aria-selected', 'true')
  await noOverflow(page)
})

async function geometry(page: Page) {
  return page.evaluate(() => Object.fromEntries(['.issue-header','.title-editor','.issue-mobile-properties','.issue-description-root .description-editor','.document-actions','.flow-sub-issues','.detail-sub-issue-row','.activity-heading','.composer'].map(selector => {
    const element = document.querySelector(selector)!
    const rect = element.getBoundingClientRect(), style = getComputedStyle(element)
    return [selector, { x: rect.x, y: rect.y, width: rect.width, height: rect.height, fontSize: style.fontSize, lineHeight: style.lineHeight, padding: style.padding, gap: style.gap, color: style.color, background: style.backgroundColor, radius: style.borderRadius }]
  })))
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test(`issue geometry and navigation at ${viewport.width}`, async ({ page }) => {
    await page.setViewportSize(viewport)
    await openIssue(page)
    const values = await geometry(page)
    expect(values['.issue-header'].height).toBe(44)
    expect(values['.title-editor'].x).toBe(14)
    expect(values['.title-editor'].y).toBeCloseTo(89.75, 0)
    expect(values['.title-editor'].width).toBe(viewport.width - 28)
    expect(values['.title-editor'].fontSize).toBe('24px')
    expect(values['.issue-mobile-properties'].gap).toBe('6px')
    expect(values['.issue-mobile-properties'].height).toBe(viewport.width===390?62:28)
    expect(values['.issue-mobile-properties'].y).toBeCloseTo(145.75, 0)
    const status = page.locator('.issue-mobile-properties .core-property-trigger').first()
    await expect(status).toHaveCSS('height', '28px')
    await expect(status).toHaveCSS('padding', '0px 8px 0px 6px')
    await expect(status).toHaveCSS('box-shadow', 'none')
    expect((await page.locator('.issue-breadcrumb-current').boundingBox())?.x).toBe(48)
    expect(values['.issue-header'].gap).toBe('0px')
    expect(values['.issue-description-root .description-editor'].radius).toBe('0px')
    // Text metrics vary across browser platforms; the chip must size to its contents without clipping.
    expect(await status.evaluate(element => element.scrollWidth <= element.clientWidth)).toBe(true)
    expect(values['.issue-description-root .description-editor'].y).toBeCloseTo(viewport.width===390?229.75:195.75, 0)
    expect(values['.issue-description-root .description-editor'].padding).toBe('10px 14px 16px')
    expect(values['.detail-sub-issue-row'].height).toBe(36)
    expect(values['.detail-sub-issue-row'].padding).toBe('0px')
    const subRow = page.locator('.detail-sub-issue-row').first()
    const selection = subRow.getByRole('checkbox', { name: 'Select issue', exact: true })
    await expect(selection).toHaveCSS('opacity', '0')
    await selection.click()
    await expect(selection).toHaveAttribute('aria-checked', 'true')
    await expect(subRow).toHaveAttribute('data-selected', 'true')
    await selection.click()
    await expect(subRow).toHaveAttribute('data-selected', 'false')
    const subHeader = page.locator('.flow-sub-issues > header')
    await expect(subHeader).toHaveCSS('position', 'sticky')
    await expect(subHeader).toHaveCSS('background-color', 'lch(5.52 0.4 272)')
    await expect(subHeader).toHaveCSS('padding', '0px 8px 4px 0px')
    await expect(page.locator('.sub-issues-collapse > span')).toHaveCSS('font-size', '12px')
    await expect(page.locator('.detail-sub-title')).toHaveCSS('line-height', 'normal')
    const subBox = (await subHeader.boundingBox())!
    const displayBox = (await page.locator('.sub-issues-display').boundingBox())!
    const createBox = (await page.locator('.sub-issues-create').boundingBox())!
    expect(displayBox.width).toBe(32)
    expect(createBox.x - (displayBox.x + displayBox.width)).toBeCloseTo(6, 0)
    expect(displayBox.y).toBeCloseTo(subBox.y - 2, 0)
    expect(values['.flow-sub-issues'].y).toBeCloseTo(viewport.width===390?335.75:301.75, 0)
    expect(values['.composer'].x).toBe(6)
    expect(values['.composer'].width).toBe(viewport.width - 12)
    await expect(page.locator('.issue-comment-form .composer')).toHaveJSProperty('clientHeight', 86)
    const toolsBox = (await page.locator('.issue-comment-form .composer-tools').boundingBox())!
    const toolbarBox = (await page.locator('.issue-comment-form .composer-toolbar').boundingBox())!
    expect(toolbarBox.height).toBe(toolsBox.height + 2)
    await expect(page.locator('.issue-properties-rail')).toBeHidden()
    await expect(page.getByRole('button', { name: 'Copy issue URL', exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Copy issue ID', exact: true })).toBeVisible()
    await expect(page.getByRole('button', { name: 'Copy branch name', exact: true })).toBeVisible()
    await noOverflow(page)
    if (shots) {
      writeFileSync(`${shots}/geometry-${viewport.width}.json`, JSON.stringify(values, null, 2))
      await page.screenshot({ path: `${shots}/flow-parent-${viewport.width}.png`, scale: 'css' })
    }
    await page.getByRole('button', { name: 'Collapse sub-issues section' }).click()
    await expect(page.locator('.detail-sub-issue-row')).toHaveCount(0)
    await page.getByRole('button', { name: 'Expand sub-issues section' }).click()
    await page.locator('.detail-sub-issue-row').click()
    await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toHaveText('[mobile] D duplicate')
    await page.locator('.issue-parent-context a').click()
    await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toHaveText('[mobile] A blocker')
    await page.getByRole('button', { name: 'Open related issue', exact: true }).click()
    const relations = page.getByRole('dialog', { name: 'Related issues', exact: true })
    await expect(relations).toBeVisible()
    await relations.evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
    expect((await relations.boundingBox())?.x).toBeCloseTo(16, 0)
    expect((await relations.boundingBox())?.y).toBeCloseTo(viewport.height*0.130332, 0)
    expect((await relations.boundingBox())?.width).toBeCloseTo(viewport.width-32, 0)
    await expect(relations.getByRole('link')).toHaveCount(2)
    if (shots) await page.screenshot({ path: `${shots}/flow-relations-${viewport.width}.png`, scale: 'css' })
    await relations.getByRole('link').first().click()
    await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toHaveText('[mobile] B blocked')
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test(`activity stream and empty composer at ${viewport.width}`, async ({ page }) => {
    await page.setViewportSize(viewport)
    await openIssue(page)
    const events = page.locator('.timeline-item.event')
    await expect(events).toHaveCount(3)
    await expect(page.locator('.comment-card')).toHaveCount(0)
    await expect(events.nth(1).locator('.activity-relation-link')).toContainText('[mobile] B blocked')
    await expect(events.nth(1)).toContainText('marked this issue as blocking')
    await expect(events.nth(2).locator('.activity-relation-link')).toContainText('[mobile] C related')
    await expect(events.nth(1).locator('[data-action-glyph=blocking]')).toBeVisible()
    await expect(events.nth(2).locator('[data-action-glyph=related]')).toBeVisible()
    const subscribers = page.getByRole('button', { name: 'Change subscribers', exact: true })
    expect((await subscribers.boundingBox())?.width).toBe(36)
    expect((await subscribers.boundingBox())?.height).toBe(36)
    const form = page.locator('.issue-comment-form')
    const card = form.locator('.composer')
    expect((await card.boundingBox())?.x).toBe(6)
    await expect(card).toHaveJSProperty('clientHeight', 86)
    await expect(form.getByRole('textbox')).toBeEmpty()
    await expect(form.getByRole('button', { name: 'Submit comment', exact: true })).toBeDisabled()
    await expect(form.locator('.composer-send svg')).toHaveAttribute('viewBox', '0 0 16 16')
    await expect(form.locator('.composer-tools svg')).toHaveAttribute('viewBox', '0 0 16 16')
    await expect(events.first().locator('.activity-row')).toHaveCSS('line-height', '16.8px')
    await expect(events.first().locator('.activity-row')).toHaveCSS('padding', '4px')
    await expect(events.first().locator('.activity-row')).toHaveCSS('margin', '-3px -4px')
    const initialsOffset = await events.first().locator('.activity-event-icon .avatar').evaluate(avatar => {
      const circle = avatar.getBoundingClientRect()
      const range = document.createRange()
      range.selectNodeContents(avatar)
      const initials = range.getBoundingClientRect()
      return initials.x + initials.width / 2 - circle.x - circle.width / 2
    })
    expect(initialsOffset).toBeCloseTo(0, 1)
    const link = (await events.nth(1).locator('.activity-relation-link').boundingBox())!
    const time = (await events.nth(1).locator('.activity-time time').boundingBox())!
    expect(time.y).toBeCloseTo(link.y, 1)
    expect((await events.nth(1).locator('.activity-dot').boundingBox())?.width).toBe(12)
    const placeholderColor = await form.locator('p.is-editor-empty').evaluate(element => getComputedStyle(element, '::before').color)
    // Re-measured in the reference on a phone: the composer placeholder computes to lch(39.452 1.425 272) (the same colour the old rgb(94 95 97) approximated).
    expect(placeholderColor).toBe('lch(39.452 1.425 272)')
    const connector = await page.locator('.activity-history-block').first().evaluate(element => getComputedStyle(element, '::before').backgroundColor)
    expect(connector).toBe('lch(27.12 1.48 272)')
    expect(await events.last().evaluate(element => getComputedStyle(element, '::before').content)).toBe('none')
    await noOverflow(page)
    if (shots) await page.screenshot({ path: `${shots}/flow-activity-${viewport.width}.png`, scale: 'css' })
    await expect(page.locator('.issue-subscribe-toggle')).toHaveCSS('opacity', '1')
    // The activity heading's toggle is named by its visible label (the inbox detail's icon button owns "Unsubscribe from issue").
    const toggle = page.locator('.issue-subscribe-toggle')
    await expect(toggle).toHaveText('Unsubscribe')
    await toggle.click()
    await expect(toggle).toHaveText('Subscribe')
    await toggle.click()
    await expect(toggle).toHaveText('Unsubscribe')
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test(`comment card spans the activity column with a two-line reply row at ${viewport.width}`, async ({ page, request }) => {
    const comment = await request.post(`/api/issues/${parent.id}/comments`, { headers: { 'X-Workspace-Key': workspaceKey }, data: { body: '[mobile] comment' } })
    expect(comment.ok()).toBe(true)
    await page.setViewportSize(viewport)
    await openIssue(page)
    const box = async (locator: Locator) => (await locator.boundingBox())!
    const card = page.locator('.comment-thread')
    const rows = page.locator('.timeline-item.event')
    // History rows keep a 10px end inset inside the 14px page gutter; the card spans the column plus 8px each side.
    expect((await box(card)).x).toBe(6)
    expect((await box(card)).width).toBe(viewport.width - 12)
    expect((await box(rows.first())).width).toBe(viewport.width - 37.5)
    expect((await box(rows.first().locator('.activity-row'))).width).toBe(viewport.width - 65.5)
    const header = await box(card.locator('.comment-card > header'))
    expect(header.height).toBe(18)
    const actions = card.locator('.comment-card__actions button')
    expect((await box(actions.first())).y).toBeCloseTo(header.y - 7, 3)
    expect((await box(card.locator('.comment-body p'))).y).toBeCloseTo(header.y + 26, 3)
    const reply = card.locator('.comment-thread__reply')
    const placeholder = await box(reply.locator('.comment-thread__reply-open'))
    const avatar = await box(reply.locator('.avatar'))
    const attach = await box(reply.locator('.comment-thread__reply-tool'))
    const send = await box(reply.locator('.comment-thread__reply-send'))
    const row = await box(reply)
    expect(avatar.y).toBeCloseTo(placeholder.y + 3, 3)
    expect(placeholder.x).toBeCloseTo(avatar.x + 27, 3)
    expect([attach.width, attach.height, send.width, send.height]).toEqual([28, 28, 24, 24])
    expect(attach.y).toBeCloseTo(placeholder.y + 32, 3)
    expect(send.y).toBeCloseTo(attach.y + 2, 3)
    expect(send.x + send.width).toBeCloseTo(row.x + row.width - 18, 3)
    expect(attach.x + attach.width).toBeCloseTo(send.x - 12, 3)
    expect(row.y + row.height).toBeCloseTo(attach.y + attach.height + 11, 3)
    await noOverflow(page)
  })
}

test('issue actions are touch-sized and nested actions can return', async ({ page }) => {
  await openIssue(page)
  await page.getByRole('button', { name: 'Issue options', exact: true }).click()
  const menu = page.locator('.issue-options-popover')
  await waitForMenuAnimation(menu)
  await expect.poll(async () => (await menu.boundingBox())?.y).toBeCloseTo(110, 0)
  await expect.poll(async () => (await menu.boundingBox())?.width).toBeCloseTo(358, 0)
  const box = await menu.boundingBox()
  expect(box?.x).toBe(16)
  expect(box?.width).toBe(358)
  expect(box?.height).toBe(450)
  const rows = menu.locator('[cmdk-item]')
  await expect(rows.first()).toHaveCSS('height', '46px')
  await expect(rows.first()).toContainText('Team')
  await expect(rows.nth(1)).toContainText('Due date')
  await expect(rows.nth(2)).toContainText('Add link…')
  await expect(rows.nth(3)).toContainText('Add customer request…')
  await expect(rows.nth(4)).toContainText('Add document…')
  await expect(rows.nth(5)).toContainText('Create related')
  await expect(rows.nth(6)).toContainText('Mark as')
  await expect(menu.locator('.issue-options-chevron:visible')).toHaveCount(0)
  const filter = menu.locator('input[cmdk-input]')
  await expect(filter).toHaveCSS('font-size', '13px')
  await expect(filter).toHaveCSS('font-weight', '400')
  await expect(filter).toHaveCSS('padding', '11px 12px')
  await expect(filter).toHaveCSS('border-radius', '12px')
  const filterBox = (await filter.boundingBox())!
  expect(filterBox.x).toBe(22.5)
  expect(filterBox.y).toBe(116.5)
  expect(filterBox.width).toBe(346)
  expect(filterBox.height).toBe(40)
  await expect(menu.locator('.issue-options-list-surface')).toBeVisible()
  const separator = menu.locator('.issue-options-separator-line').first()
  expect((await separator.boundingBox())?.width).toBeCloseTo(358, 0)
  await expect(separator).toHaveCSS('background-color', 'rgba(0, 0, 0, 0)')
  if (shots) await page.screenshot({ path: `${shots}/flow-options-390.png`, scale: 'css' })
  await menu.getByRole('option', { name: 'Create related', exact: true }).click()
  const nested = page.locator('.issue-options-submenu')
  await expect(nested).toBeVisible()
  await nested.getByRole('button', { name: 'Back', exact: true }).click()
  await expect(menu).toBeVisible()
  await menu.getByRole('option', { name: 'Due date', exact: true }).click()
  await expect(page.locator('.issue-options-due-date')).toBeVisible()
  const dueLabel = page.locator('.issue-options-due-date').getByRole('option', { name: /^Tomorrow/ }).locator('span').first()
  await expect(dueLabel).toHaveCSS('font-size', '13px')
  await expect(dueLabel).toHaveCSS('font-weight', '450')
  await page.locator('.issue-options-due-date').getByRole('option', { name: /^Tomorrow/ }).click()
  const dueTrigger = page.locator('.issue-mobile-properties .issue-due-date-trigger')
  await expect(dueTrigger).toBeVisible()
  await expect(dueTrigger).toHaveCSS('font-size', '12px')
  await expect(dueTrigger).toHaveCSS('background-color', 'lch(10.149 0.689 272)')
  await expect(dueTrigger).toHaveCSS('padding', '0px 8px 0px 6px')
  // The chip opens the shared phone sheet under the header (not a popover anchored to the chip), like the property pickers.
  await dueTrigger.click()
  const dueSheet = page.locator('.phone-menu-surface')
  await waitForMenuAnimation(dueSheet)
  const viewportWidth = page.viewportSize()!.width
  await expect.poll(async () => (await dueSheet.boundingBox())!.x, { message: 'the sheet settles 16px from the left edge' }).toBeCloseTo(16, 0)
  expect((await dueSheet.boundingBox())!.width).toBeCloseTo(viewportWidth - 32, 0)
  const dueRow = dueSheet.getByRole('option', { name: /^Tomorrow/ })
  await expect(dueRow).toHaveCSS('height', '46px')
  await expect(dueRow).toHaveCSS('font-size', '13px')
  await expect(dueRow).toHaveCSS('font-weight', '450')
  await page.keyboard.press('Escape')
  await expect(dueSheet).toHaveCount(0)
  // A property sheet names the issue in its heading chip and lists 13px/450 rows.
  await page.locator('.issue-mobile-properties button[aria-label^="Change status"]').click()
  const sheet = page.locator('.phone-menu-surface')
  await waitForMenuAnimation(sheet)
  await expect(sheet.locator('.phone-menu-context')).toContainText(parent.identifier)
  const sheetRow = sheet.getByRole('option').first()
  await expect(sheetRow).toHaveCSS('font-size', '13px')
  await expect(sheetRow).toHaveCSS('font-weight', '450')
  await expect.poll(async () => (await sheetRow.boundingBox())?.width).toBeCloseTo(viewportWidth - 44, 0)
  await page.keyboard.press('Escape')
  await noOverflow(page)
})

test('comment composer and attachment remain usable on a small phone', async ({ page, request }) => {
  await page.setViewportSize({ width: 375, height: 667 })
  const upload = await request.post(`/api/issues/${child.id}/attachments`, { headers: { 'X-Workspace-Key': workspaceKey }, multipart: { embed: '0', file: { name: '[mobile] notes.txt', mimeType: 'text/plain', buffer: Buffer.from('[mobile] Issue detail attachment') } } })
  expect(upload.ok()).toBe(true)
  await openIssue(page, child.identifier)
  // A finished upload lists in Resources, like the design reference; the attachment grid only holds uploads in progress.
  await expect(page.locator('.res-row').filter({ hasText: '[mobile] notes.txt' })).toHaveCount(1)
  const composer = page.locator('.issue-comment-form > .composer')
  await composer.scrollIntoViewIfNeeded()
  await composer.getByRole('textbox').fill('[mobile] A phone-sized comment with a long token: ' + 'x'.repeat(100))
  await composer.getByRole('button', { name: 'Submit comment', exact: true }).click()
  await expect(page.locator('.comment-body').filter({ hasText: '[mobile] A phone-sized comment' })).toBeVisible()
  await expect(page.locator('.comment-card__actions')).toHaveCSS('opacity', '1')
  await noOverflow(page)
  if (shots) await page.screenshot({ path: `${shots}/flow-comments-375.png`, scale: 'css' })
})

test('phone title and description edits persist', async ({ page, request }) => {
  await openIssue(page, child.identifier)
  await page.getByRole('textbox', { name: 'Issue title', exact: true }).fill('[mobile] Edited phone title')
  await page.getByRole('textbox', { name: 'Issue description', exact: true }).fill('[mobile] Description edited on a phone')
  await page.getByRole('textbox', { name: 'Issue title', exact: true }).click()
  await expect.poll(async () => {
    const response = await request.get(`/api/issue-records/${child.id}`, { headers: { 'X-Workspace-Key': workspaceKey } })
    const issue = await response.json()
    return { title: issue.title, description: issue.description }
  }).toEqual({ title: '[mobile] Edited phone title', description: '\\[mobile\\] Description edited on a phone' })
  await page.reload()
  await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toHaveText('[mobile] Edited phone title')
  await expect(page.getByRole('textbox', { name: 'Issue description', exact: true })).toHaveText('[mobile] Description edited on a phone')
  await noOverflow(page)
})

test('desktop keeps the properties rail and floating work controls', async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  await openIssue(page)
  await expect(page.locator('.issue-mobile-properties')).toBeHidden()
  await expect(page.locator('.issue-properties-rail')).toBeVisible()
  await expect(page.locator('.issue-work-control')).toBeVisible()
  expect((await page.locator('.issue-header').boundingBox())?.height).toBe(44)
  await noOverflow(page)
})
