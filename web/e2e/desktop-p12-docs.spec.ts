import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, FlowDocument } from '../src/types/flow'
import { modelRecordKey, type SyncWireRecord } from '../src/lib/sync-wire'

test.use({ viewport: { width: 1440, height: 900 }, colorScheme: 'dark', timezoneId: 'America/Los_Angeles' })
test.skip(({ isMobile }) => isMobile, 'Desktop document audit')

test('document list aligns its metadata and opens intrinsic metadata and subscriber controls', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const boot = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const created = await request.post('/api/documents', { headers, data: { title: '[audit] Plain document', content: 'A paragraph for the desktop audit.', teamIds: [boot.teams[0].id] } })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument
  await page.goto(`/${workspaceKey}/team/${boot.teams[0].key}/documents`)
  await expect(page.getByRole('button', { name: /Create document in/ }).first()).toBeVisible()
  const row = page.locator(`[data-document-id="${doc.id}"]`)
  await expect(row).toBeVisible()
  // Compare each heading with its own data column, not a platform-specific viewport coordinate.
  for (const [label, selector] of [['Created', '.team-docs-date.is-created'], ['Last edited', '.team-docs-date:not(.is-created)']] as const) {
    const heading = page.getByRole('button', { name: `Order by ${label}`, exact: true })
    const value = row.locator(selector)
    await expect(heading).toBeInViewport()
    await expect(value).toBeInViewport()
    await expect.poll(async () => Math.abs((await heading.locator('.team-docs-heading-label').boundingBox())!.x - (await value.boundingBox())!.x)).toBeLessThanOrEqual(1)
  }
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/docs-list.png`, animations: 'disabled' })
  await row.getByText(doc.title, { exact: true }).click()
  await expect(page).toHaveURL(`/${workspaceKey}/document/${doc.slugId}`)
  await page.locator('.document-meta-trigger').click()
  const metadata = page.locator('.document-meta-popover')
  await expect(metadata).toHaveCSS('min-width', '0px')
  await metadata.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
  const shortWidth = (await metadata.boundingBox())!.width
  await page.keyboard.press('Escape')
  // Reproduce the reference owner name, rather than fitting the panel to its sampled width.
  const owner = { ...doc.creator, name: 'Skyler Anderson', displayName: 'Skyler Anderson' }
  const edited = (item: FlowDocument): FlowDocument => ({ ...item, creator: owner, updatedBy: owner, updatedAt: '2026-10-29T06:26:00Z', revisions: [] })
  await page.route(url => url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'resource-window', async route => {
    const response = await route.fetch()
    if (!response.ok()) return route.fulfill({ response })
    const data = await response.json() as { core: Pick<BootstrapData, 'viewer' | 'users'> }
    data.core.viewer = owner
    data.core.users = [...(data.core.users ?? []).filter(user => user.id !== owner.id), owner]
    await route.fulfill({ response, json: data })
  })
  await page.route(url => url.pathname === '/api/sync/batch' && url.searchParams.get('surface') === 'resource-window', async route => {
    const response = await route.fetch()
    if (!response.ok()) return route.fulfill({ response })
    const data = await response.json() as { items: SyncWireRecord[] }
    for (const item of data.items) {
      const { kind, id } = modelRecordKey(item.key)
      if (kind === 'document' && id === doc.id && item.data) item.data = edited(item.data as FlowDocument)
    }
    await route.fulfill({ response, json: data })
  })
  for (const [path, param] of [['/api/sync/records', 'kind'], ['/api/resource-windows/members', 'collection']] as const) {
    await page.route(url => url.pathname === path && url.searchParams.get(param) === 'users', async route => {
      if (route.request().headers()['x-workspace-key'] !== workspaceKey) return route.continue()
      const response = await route.fetch()
      if (!response.ok()) return route.fulfill({ response })
      const data = await response.json() as { items: SyncWireRecord[]; hasMore: boolean }
      for (const item of data.items) {
        if (modelRecordKey(item.key).id === owner.id) item.data = owner
      }
      if (!data.hasMore) data.items.push({
        key: { kind: 'users', id: 'audit-other' },
        version: '1',
        data: { ...boot.viewer, id: 'audit-other', name: 'zheng liu', displayName: 'zheng liu', app: true, active: true },
      })
      await route.fulfill({ response, json: data })
    })
  }
  await page.route(url => url.pathname === `/api/documents/${doc.slugId}` || url.pathname === `/api/documents/${doc.id}`, async route => {
    if (route.request().method() !== 'GET') return route.continue()
    const response = await route.fetch()
    await route.fulfill(response.ok() ? { response, json: edited(await response.json()) } : { response })
  })
  await page.reload()
  await page.locator('.document-meta-trigger').click()
  await expect(metadata).toBeVisible()
  await expect(metadata.locator('.document-meta-popover__row').first()).toContainText(owner.displayName)
  await metadata.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
  expect((await metadata.boundingBox())!.width).toBeGreaterThan(shortWidth)
  const avatarGaps = await metadata.locator('.document-meta-popover__row').evaluateAll(rows => rows.map(row => {
    const label = row.querySelector('.document-meta-popover__label')!.getBoundingClientRect()
    const avatar = row.querySelector('[data-user-avatar]')!.getBoundingClientRect()
    return avatar.left - label.right
  }))
  for (const gap of avatarGaps) expect(gap).toBeCloseTo(12, 1)
  // The popover holds the owner and the last edit only: 12px side padding, 28px rows 4px apart.
  await expect(metadata.locator('.document-meta-popover__row')).toHaveCount(2)
  await expect(metadata.locator('.document-meta-popover__row').first()).toHaveCSS('height', '28px')
  await expect(metadata).toHaveCSS('padding', '6px 12px')
  await page.waitForTimeout(500)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/docs-metadata.png`, animations: 'disabled' })
  await page.keyboard.press('Escape')
  await page.getByRole('button', { name: 'Change document subscribers' }).click()
  const search = page.getByRole('textbox', { name: 'Change subscribers…', exact: true })
  await expect(search).toBeVisible()
  await page.locator('.document-subscribers').evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
  expect((await page.locator('.document-subscribers').boundingBox())!.y).toBe(48)
  await expect(search).toHaveCSS('padding', '10px 0px 9px')
  const otherSubscriber = page.getByRole('checkbox', { name: 'zheng liu', exact: true })
  const agentBadge = otherSubscriber.getByText('Agent', { exact: true })
  await expect(agentBadge).toBeVisible()
  await expect(agentBadge).toHaveCSS('line-height', '16px')
  await expect(agentBadge).toHaveCSS('height', '16px')
  await expect(page.locator('.document-subscribers__row').first()).toHaveCSS('height', '32px')
  // The shortcut hint is three bordered keycaps, and the first row sits under a 6px list inset.
  await expect(page.locator('.document-subscribers__keys kbd')).toHaveCount(3)
  await expect(page.locator('.document-subscribers__keys kbd').first()).toHaveCSS('border-top-style', 'solid')
  await expect(page.locator('.document-subscribers__list')).toHaveCSS('padding-top', '6px')
  await expect(page.locator('.document-subscribers__row .document-meta-avatar').first()).toHaveCSS('width', '16px')
  await expect(page.getByText('Other users', { exact: true })).toBeVisible()
  await search.fill('zheng')
  await expect(otherSubscriber).toBeVisible()
  await expect(page.getByRole('checkbox', { name: 'Skyler Anderson', exact: true })).toHaveCount(0)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/docs-subscribers.png`, animations: 'disabled' })
})

test('document insert and inline comments fit the same article without reflow', async ({ page, request, workspaceKey }) => {
  const response = await request.post('/api/documents', { headers: { 'X-Workspace-Key': workspaceKey }, data: { title: '[audit] Comments', content: 'Select this paragraph to discuss the release.' } })
  expect(response.status()).toBe(201)
  const doc = await response.json() as FlowDocument
  await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
  const editor = page.getByRole('textbox', { name: 'Document content', exact: true })
  await expect(editor).toContainText('Select this paragraph')
  const before = (await page.locator('.document-title').boundingBox())!.x
  await editor.locator('p').first().click({ clickCount: 3 })
  await expect(page.getByRole('button', { name: 'Create issue from selection', exact: true })).toBeVisible()
  const divider = (await page.locator('.selection-toolbar-separator').boundingBox())!
  const createIssue = (await page.getByRole('button', { name: 'Create issue from selection', exact: true }).boundingBox())!
  expect(divider.x).toBeLessThan(createIssue.x)
  await page.getByRole('button', { name: 'Comment', exact: true }).click()
  const composer = page.locator('.document-thread-card.is-draft')
  await expect(composer).toBeVisible()
  expect((await page.locator('.document-title').boundingBox())!.x).toBe(before)
  expect((await composer.boundingBox())!.x + (await composer.boundingBox())!.width).toBeLessThanOrEqual(1440)
  await composer.getByRole('textbox').fill('A contained desktop comment.')
  await composer.getByRole('button', { name: 'Submit comment', exact: true }).click()
  await expect(page.locator('.document-thread-card:not(.is-draft)').getByText('A contained desktop comment.')).toBeVisible()
  const thread = page.locator('.document-thread-card:not(.is-draft)').first()
  expect((await thread.boundingBox())!.x + (await thread.boundingBox())!.width).toBeLessThanOrEqual(1440)
  await page.waitForTimeout(500)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/docs-comment.png`, animations: 'disabled' })
  await editor.click()
  await page.keyboard.press('ControlOrMeta+End')
  await page.keyboard.press('Enter')
  await page.keyboard.type('/')
  const menu = page.getByRole('listbox', { name: 'Insert block', exact: true })
  await expect(menu).toBeVisible()
  await expect(menu.getByRole('option')).toHaveCount(13)
  await expect(menu.getByRole('option', { name: /Heading 4|Callout/ })).toHaveCount(0)
  await expect(menu).toHaveCSS('max-height', '482.5px')
  await page.keyboard.press('Escape')
})

test('the same non-owner role and one-version history omit inapplicable controls', async ({ page, request, workspaceKey }) => {
  const response = await request.post('/api/documents', { headers: { 'X-Workspace-Key': workspaceKey }, data: { title: '[audit] History', content: 'The current document version.' } })
  expect(response.status()).toBe(201)
  const doc = await response.json() as FlowDocument
  const creator = { ...doc.creator, id: 'audit-author', name: 'Skyler Anderson', displayName: 'Skyler Anderson' }
  const revisions = [{ id: 'audit-current', documentId: doc.id, title: doc.title, content: doc.content, createdAt: doc.updatedAt, author: creator }]
  const edited = (item: FlowDocument) => ({ ...item, creator, revisions, permissions: [{ id: 'audit-edit', documentId: doc.id, subjectType: 'user', subjectId: doc.creator.id, role: 'editor', createdAt: doc.createdAt }] })
  await page.route(url => url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'resource-window', async route => {
    const response = await route.fetch()
    if (!response.ok()) return route.fulfill({ response })
    const data = await response.json() as { core: Pick<BootstrapData, 'viewerRole' | 'users'> }
    data.core.viewerRole = 'member'
    data.core.users = [...(data.core.users ?? []), creator]
    await route.fulfill({ response, json: data })
  })
  await page.route(url => url.pathname === `/api/documents/${doc.slugId}` || url.pathname === `/api/documents/${doc.id}`, async route => {
    const response = await route.fetch()
    await route.fulfill(response.ok() ? { response, json: edited(await response.json()) } : { response })
  })
  await page.route(url => url.pathname === '/api/sync/batch' && url.searchParams.get('surface') === 'resource-window', async route => {
    const response = await route.fetch()
    if (!response.ok()) return route.fulfill({ response })
    const data = await response.json() as { items: SyncWireRecord[] }
    for (const item of data.items) {
      const { kind, id } = modelRecordKey(item.key)
      if (kind === 'document' && id === doc.id && item.data) item.data = edited(item.data as FlowDocument)
    }
    await route.fulfill({ response, json: data })
  })
  await page.route(url => url.pathname === `/api/documents/${doc.id}/history`, route => route.fulfill({ json: { nodes: revisions } }))
  await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
  await page.getByRole('button', { name: 'Document options', exact: true }).click()
  const menu = page.getByRole('menu', { name: 'Document options', exact: true })
  await expect(menu.getByRole('menuitem', { name: 'People with access', exact: true })).toHaveCount(0)
  await menu.getByRole('menuitem', { name: 'Show document history', exact: true }).click()
  const history = page.getByRole('dialog', { name: /History for/ })
  await expect(history).toBeVisible()
  await expect(history.getByRole('button', { name: 'Restore version', exact: true })).toBeDisabled()
  await expect(history.getByRole('checkbox', { name: 'Highlight changes', exact: true })).toHaveCount(0)
  await expect(history.getByRole('button', { name: 'Next change', exact: true })).toHaveCount(0)
  await expect(history.locator('.document-history-date')).toBeVisible()
  await expect(history.locator('.document-history-version-author')).toHaveCSS('gap', '8px')
  await expect(history.locator('.document-history-scroll')).toHaveCSS('padding', '52px 16px 84px 24px')
  await page.waitForTimeout(500)
  const box = (await history.boundingBox())!
  expect(Math.abs(box.x - 210)).toBeLessThanOrEqual(1)
  expect(Math.abs(box.height - 721)).toBeLessThanOrEqual(1)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/docs-history.png`, animations: 'disabled' })
})

test('the selected text moves to a new document from ⌘K, not from the selection toolbar', async ({ page, request, workspaceKey }) => {
  const response = await request.post('/api/documents', { headers: { 'X-Workspace-Key': workspaceKey }, data: { title: '[audit] Move selection', content: 'Keep this paragraph.\n\nMove this paragraph away.' } })
  expect(response.status()).toBe(201)
  const doc = await response.json() as FlowDocument
  await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
  const editor = page.getByRole('textbox', { name: 'Document content', exact: true })
  await expect(editor).toContainText('Move this paragraph away.')
  // The toolbar stays as the reference has it.
  await editor.locator('p').nth(1).click({ clickCount: 3 })
  await expect(page.getByRole('button', { name: 'Create issue from selection', exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Move selection to new document', exact: true })).toHaveCount(0)
  // The palette lists the command only for a selection, and acts on the selection made before it opened.
  // ⌘K inside the focused editor is the link shortcut, so the palette opens once focus has left the text (the selection stays).
  await page.locator('main > header').click({ position: { x: 900, y: 20 } })
  await page.keyboard.press('ControlOrMeta+k')
  const option = page.getByRole('option', { name: /Move selection to new document/ })
  await expect(option).toBeVisible()
  await option.click()
  await expect(page).not.toHaveURL(new RegExp(doc.slugId))
  await expect(page.getByRole('textbox', { name: 'Document content', exact: true })).toContainText('Move this paragraph away.')
  await page.goBack()
  await expect(editor).toContainText('Keep this paragraph.')
  await expect(editor).not.toContainText('Move this paragraph away.')
  // Without a selection the command is not offered.
  await editor.locator('p').first().click()
  await page.locator('main > header').click({ position: { x: 900, y: 20 } })
  await page.keyboard.press('ControlOrMeta+k')
  await expect(page.getByRole('option', { name: /Duplicate/ }).first()).toBeVisible()
  await expect(page.getByRole('option', { name: /Move selection to new document/ })).toHaveCount(0)
})
