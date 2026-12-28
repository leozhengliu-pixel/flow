import { expect, type APIRequestContext } from '@playwright/test'
import { acceptanceCrop, expectAcceptanceAppearance, setAcceptanceAppearance } from './acceptance-fixture'
import { test } from './workspace-fixture'
import { modelRecordKey, type SyncWireRecord } from '../src/lib/sync-wire'
import type { FlowDocument } from '../src/types/flow'

// Match the strict phone gate's native scale so half-pixel borders retain their width.
const nativeScaleTest = test.extend({ launchOptions: { args: ['--force-device-scale-factor=2'] } })

async function seedMetadataDocument(request: APIRequestContext, workspaceKey: string, title: string, displayName: string) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const profile = await request.patch('/api/account/profile', { headers, data: { displayName, username: 'metadata-owner' } })
  expect(profile.ok()).toBe(true)
  const response = await request.post('/api/documents', { headers, data: { title, content: '[mobile] Body' } })
  expect(response.status()).toBe(201)
  return await response.json() as FlowDocument
}

test.describe('mobile document options', () => {
  test.use({ isMobile: true, hasTouch: true, colorScheme: 'dark' })

  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    test(`document commands filter, scroll and open submenus at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey }
      const response = await request.post('/api/documents', { headers, data: { title: '[mobile] Document options', content: '[mobile] Body' } })
      expect(response.status()).toBe(201)
      const document = await response.json() as { slugId: string }
      await page.setViewportSize(viewport)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)
      const trigger = page.getByRole('button', { name: 'Document options', exact: true })
      await trigger.click()
      const menu = page.getByRole('menu', { name: 'Document options', exact: true })
      const search = menu.getByRole('textbox', { name: 'Command menu', exact: true })
      await expect(search).toBeVisible()
      await menu.evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
      const rows = menu.locator(':scope > .document-page-options-list > [data-menu-item]')
      expect(await rows.evaluateAll(items => items.map(item => item.getAttribute('data-menu-item')))).toEqual(['Move to', 'Pin to team', 'Duplicate', 'Rename…', 'New template from document', 'Favorite', 'Copy', 'Download', 'Remind me', 'Show document history', 'Delete', 'Share…'])
      const rect = await menu.boundingBox()
      expect(rect?.x).toBe(16)
      expect(rect?.width).toBe(viewport.width - 32)
      expect(rect?.height).toBe(450)
      expect(Math.abs((rect?.y ?? 0) - viewport.height * .13)).toBeLessThan(1)
      expect((await rows.first().boundingBox())?.height).toBe(46)
      expect(await page.evaluate(() => window.document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await expect(menu.getByRole('separator')).toHaveCount(2)
      await search.fill('no matching command')
      await expect(menu.getByText('No results', { exact: true })).toBeVisible()
      await search.fill('history')
      await expect(rows).toHaveCount(1)
      await expect(rows.first()).toContainText('Show document history')
      await page.keyboard.press('Escape')
      await expect(menu).not.toBeVisible()
      await trigger.click()
      await expect(search).toHaveValue('')
      await expect(rows).toHaveCount(12)
      await rows.last().scrollIntoViewIfNeeded()
      await expect(rows.last()).toBeInViewport()
      await search.fill('Share')
      await menu.getByRole('menuitem', { name: 'Share…', exact: true }).click()
      // With the share endpoint served, "Share…" opens the Share popover; without it, the older access dialog.
      const access = page.getByRole('dialog')
      await expect(access.getByText('People with access', { exact: true }).first()).toBeVisible()
      await expect(access).toBeInViewport()
      await page.keyboard.press('Escape')
      await expect(access).toHaveCount(0)
      await trigger.click()
      await search.fill('Download')
      await search.press('ArrowDown')
      await expect(menu.getByRole('menuitem', { name: 'Download', exact: true })).toBeFocused()
      await page.keyboard.press('Enter')
      await expect(page.getByRole('menuitem', { name: 'Markdown', exact: true })).toBeVisible()
      await page.keyboard.press('Escape')
      await page.keyboard.press('Escape')
    })
  }
})

test.describe('mobile document view', () => {
  test.use({ isMobile: true, hasTouch: true, colorScheme: 'dark', timezoneId: 'America/Los_Angeles' })

  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    test(`short project document retains its header and editable body at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as { teams: { id: string }[] }
      const project = await (await request.post('/api/projects', { headers, data: { name: '[mobile] Compare Test', teamIds: [bootstrap.teams[0].id] } })).json() as { id: string }
      const response = await request.post('/api/documents', { headers, data: { title: '123', content: '123123123', color: '#bec2c8', projectIds: [project.id] } })
      expect(response.status()).toBe(201)
      const document = await response.json() as { slugId: string }
      await page.setViewportSize(viewport)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)

      await expect(page.getByRole('textbox', { name: 'Document title', exact: true })).toHaveValue('123')
      await expect(page.getByRole('textbox', { name: 'Document content', exact: true })).toContainText('123123123')
      await expect(page.getByRole('link', { name: '[mobile] Compare Test' })).toBeVisible()
      await expect(page.locator('.document-meta-trigger')).toBeVisible()
      await expect(page.locator('.document-header')).toHaveCSS('padding', '0px')
      await expect(page.locator('.document-header')).toHaveCSS('gap', '12px')
      await expect(page.locator('.document-header-row')).toHaveCSS('padding', '0px 8px')
      await expect(page.locator('.document-title-actions')).toHaveCSS('gap', '6px')
      const crumbs = await page.locator('.document-breadcrumbs').evaluate(nav => {
        const parent = nav.querySelector('.document-breadcrumb-parent')!
        const separator = nav.querySelector('.document-breadcrumb-separator')!
        const current = nav.querySelector('.document-breadcrumb-current')!
        const basis = (node: Element) => {
          const clone = node.cloneNode(true) as HTMLElement
          clone.style.cssText = 'position:fixed; width:max-content; flex:none; visibility:hidden'
          node.parentElement!.append(clone)
          const width = clone.getBoundingClientRect().width
          clone.remove()
          return width
        }
        const group = parent.parentElement!
        const groupBasis = basis(group)
        const currentBasis = basis(current)
        const available = nav.getBoundingClientRect().width
        const expectedGroup = available * groupBasis / (groupBasis + currentBasis)
        return { sameGroup: separator.parentElement === group, actual: group.getBoundingClientRect().width, expected: expectedGroup }
      })
      expect(crumbs.sameGroup).toBe(true)
      expect(crumbs.actual).toBeCloseTo(crumbs.expected, 1)
      expect((await page.locator('.document-title').boundingBox())?.y).toBe(152)
      expect((await page.locator('.document-editor .flow-prosemirror').boundingBox())?.x).toBe(-2)
      for (const selector of ['.document-mobile-menu', '.document-title-actions button[role="switch"]', '.document-title-actions button[aria-label="Document options"]', '.document-header-actions button[aria-label="Copy document URL"]', '.document-header-actions button[aria-label="Change document subscribers"]']) {
        const bounds = await page.locator(selector).boundingBox()
        expect(bounds?.height).toBe(32)
      }
      expect(await page.evaluate(() => window.document.documentElement.scrollWidth <= innerWidth)).toBe(true)

      expect((await page.locator('.document-meta-trigger').boundingBox())?.height).toBe(24)
      await page.locator('.document-meta-trigger').click()
      await expect(page.locator('.document-meta-popover__row').first()).toBeVisible()
      await page.keyboard.press('Escape')
      await page.getByRole('textbox', { name: 'Document title', exact: true }).fill('[mobile] Updated title')
      await page.getByRole('textbox', { name: 'Document title', exact: true }).blur()
      await expect(page.locator('.document-breadcrumb-current')).toContainText('[mobile] Updated title')
    })
  }

  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    test(`edited-date metadata popover matches the phone sheet at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
      const ownerName = 'Skyler Anderson'
      const document = await seedMetadataDocument(request, workspaceKey, '[mobile] Metadata parity', ownerName)
      const editedAt = '2026-10-29T06:26:00Z'
      const withLastEdit = (doc: Pick<FlowDocument, 'creator'>) => ({
        ...doc,
        updatedAt: editedAt,
        updatedBy: { ...doc.creator, name: ownerName, displayName: ownerName },
        revisions: [],
      })
      // An unversioned point read resolves the slug. The batch then supplies the document detail.
      await page.route(url => url.pathname === '/api/sync/batch' && url.searchParams.get('surface') === 'resource-window', async route => {
        const response = await route.fetch()
        if (!response.ok()) return route.fulfill({ response })
        const data = await response.json() as { items: SyncWireRecord[] }
        for (const item of data.items) {
          const { kind, id } = modelRecordKey(item.key)
          if (kind === 'document' && id === document.id && item.data) item.data = withLastEdit(item.data as Pick<FlowDocument, 'creator'>)
        }
        await route.fulfill({ response, json: data })
      })
      await page.route(url => url.pathname === `/api/documents/${document.slugId}` || url.pathname === `/api/documents/${document.id}`, async route => {
        if (route.request().method() !== 'GET') return route.continue()
        const response = await route.fetch()
        if (!response.ok()) return route.fulfill({ response })
        await route.fulfill({ response, json: withLastEdit(await response.json() as FlowDocument) })
      })
      await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'dark' }, workspaceKey)
      await page.setViewportSize(viewport)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)

      await page.locator('.document-meta-trigger').click()
      const popover = page.locator('.document-meta-popover')
      await expect(popover).toBeVisible()
      await popover.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
      await expect(popover.getByRole('button', { name: /Open document history/ })).toBeVisible()
      await expect(popover.locator('.document-meta-popover__person strong')).toHaveText([ownerName, ownerName])
      const box = (await popover.boundingBox())!
      expect(box.x).toBeGreaterThanOrEqual(0)
      expect(box.width).toBeGreaterThan(0)
      expect(box.x + box.width).toBeLessThanOrEqual(viewport.width)
      const owner = (await popover.locator('.document-meta-popover__row').first().locator('.document-meta-popover__person--button').boundingBox())!
      expect(owner.x + owner.width).toBeLessThanOrEqual(box.x + box.width)
      const ownerLabel = (await popover.locator('.document-meta-popover__label').first().boundingBox())!
      const editorLabel = (await popover.locator('.document-meta-popover__label').last().boundingBox())!
      expect(ownerLabel.x).toBeCloseTo(editorLabel.x, 1)
      const ownerAvatar = (await popover.locator('.document-meta-popover__row').first().locator('[data-user-avatar]').boundingBox())!
      const editorAvatar = (await popover.locator('.document-meta-popover__row').last().locator('[data-user-avatar]').boundingBox())!
      expect(ownerAvatar.x - ownerLabel.x - ownerLabel.width).toBeCloseTo(12, 1)
      expect(editorAvatar.x - editorLabel.x - editorLabel.width).toBeCloseTo(12, 1)
      const editor = (await popover.locator('.document-meta-popover__row').last().locator('strong').boundingBox())!
      const time = popover.locator('time')
      await expect(time).toHaveAttribute('datetime', editedAt)
      await expect(time).toHaveText('Oct 28, 11:26 PM')
      expect((await time.boundingBox())!.x - editor.x - editor.width).toBeCloseTo(12, 1)
      expect(await page.evaluate(() => window.document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await acceptanceCrop(popover, `mobile-doc-edited-date-${viewport.width}`)
    })

    for (const locale of ['en-US', 'zh-CN'] as const) {
      test(`metadata contains long owner names in ${locale} at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
        const zh = locale === 'zh-CN'
        const ownerName = zh
          ? '林舟（东亚产品研究与软件工程跨团队协作项目文档维护负责人）'
          : '[mobile] A very long document owner name that must stay inside the metadata panel'
        const document = await seedMetadataDocument(request, workspaceKey, '[mobile] Long metadata', ownerName)
        await page.setViewportSize(viewport)
        await setAcceptanceAppearance(page, { locale, colorScheme: 'dark' }, workspaceKey)
        await page.goto(`/${workspaceKey}/document/${document.slugId}`)
        await expectAcceptanceAppearance(page, { locale, colorScheme: 'dark' })
        await page.locator('.document-meta-trigger').click()
        const panel = page.locator('.document-meta-popover')
        await expect(panel.locator('.document-meta-popover__label')).toHaveText(zh ? ['所有者', '最后编辑者'] : ['Owned by', 'Last edit by'])
        const ownerControl = panel.locator('.document-meta-popover__person--button').first()
        await expect(ownerControl.locator('strong')).toHaveText(ownerName)
        await panel.evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
        const box = (await panel.boundingBox())!
        expect(box.x).toBeGreaterThanOrEqual(0)
        expect(box.x + box.width).toBeLessThanOrEqual(viewport.width)
        const owner = (await ownerControl.boundingBox())!
        expect(owner.x + owner.width).toBeLessThanOrEqual(box.x + box.width)
        const gaps = await panel.locator('.document-meta-popover__row').evaluateAll(rows => rows.map(row => {
          const label = row.querySelector('.document-meta-popover__label')!.getBoundingClientRect()
          const avatar = row.querySelector('[data-user-avatar]')!.getBoundingClientRect()
          return avatar.left - label.right
        }))
        expect(gaps).toHaveLength(2)
        for (const gap of gaps) expect(gap).toBeGreaterThanOrEqual(11)
        await acceptanceCrop(panel, `mobile-doc-long-owner-${locale}-${viewport.width}`)
        await panel.getByRole('button', { name: zh ? /打开文档历史/ : /Open document history/ }).click()
        await expect(page.locator('.document-history-dialog')).toBeVisible()
      })
    }
  }
})

nativeScaleTest.describe('mobile document subscribers', () => {
  nativeScaleTest.use({ isMobile: true, hasTouch: true, colorScheme: 'dark', deviceScaleFactor: 3, userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1' })

  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    nativeScaleTest(`subscriber sheet fills the phone surface at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const response = await request.post('/api/documents', { headers, data: { title: '[mobile] Subscribers', content: '[mobile] Body', subscriberIds: ['usr_local'] } })
      expect(response.status()).toBe(201)
      const document = await response.json() as { slugId: string }
      await page.setViewportSize(viewport)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)

      await page.getByRole('button', { name: 'Change document subscribers', exact: true }).click()
      const popover = page.locator('.document-subscribers')
      await expect(popover).toBeVisible()
      await popover.evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
      await expect(popover).toHaveCSS('border-left-width', '0.5px')
      const box = await popover.boundingBox()
      expect(box?.x).toBe(16)
      expect(box?.width).toBe(viewport.width - 32)
      expect(box?.height).toBe(306)
      expect(Math.abs((box?.y ?? 0) - viewport.height * .13)).toBeLessThanOrEqual(1)
      await expect(page.getByTestId('document-subscriber-chip')).toHaveText('Document ⋅ [mobile] Subscribers')
      await expect(page.locator('.document-subscribers__filter')).toBeVisible()
      await expect(page.locator('.document-subscribers__row[data-subscribed="true"]')).toHaveCount(1)
      expect(await page.evaluate(() => window.document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.keyboard.press('Escape')
      const longTitle = '[mobile] A document title that is much too long to fit in the subscriber chip'
      const title = page.getByRole('textbox', { name: 'Document title', exact: true })
      await title.fill(longTitle)
      await title.blur()
      await page.getByRole('button', { name: 'Change document subscribers', exact: true }).click()
      const chip = page.getByTestId('document-subscriber-chip')
      await expect(chip).toHaveText(`Document ⋅ ${longTitle}`)
      await expect(chip).toHaveCSS('text-overflow', 'ellipsis')
      await popover.evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
      const chipBox = (await chip.boundingBox())!
      expect(chipBox.x).toBe(30.5)
      expect(chipBox.x + chipBox.width).toBe(viewport.width - 29.5)
    })
  }
})

test.describe('mobile document history', () => {
  test.use({ isMobile: true, hasTouch: true, colorScheme: 'dark' })

  for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
    test(`current version history sheet matches the phone layout at ${viewport.width}px`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const response = await request.post('/api/documents', { headers, data: { title: '123', content: '123123123' } })
      expect(response.status()).toBe(201)
      const document = await response.json() as { id: string; slugId: string; updatedAt: string }
      const createdAt = new Date(Date.parse(document.updatedAt) - 60_000).toISOString()
      const imported = await request.post(`/api/workspace/documents/${document.id}/revisions/import`, {
        headers,
        data: { title: '123', content: '123123123', createdAt },
      })
      expect(imported.status()).toBe(201)

      await page.setViewportSize(viewport)
      await page.goto(`/${workspaceKey}/document/${document.slugId}`)
      await page.locator('.document-meta-trigger').click()
      await page.getByRole('button', { name: /Open document history/ }).click()
      await expect(page.locator('.document-history-dialog')).toBeVisible()
      await page.locator('.document-history-dialog').evaluate(element => Promise.all(element.getAnimations({ subtree: true }).map(animation => animation.finished)))
      await expect(page.locator('.document-history-date-select')).toContainText('Current')
      const selectBox = (await page.locator('.document-history-date-select').boundingBox())!
      const panelBox = (await page.locator('.document-history-panel').boundingBox())!
      expect(selectBox.width).toBeLessThan(panelBox.width - 32)
      expect(selectBox.x - panelBox.x).toBeGreaterThanOrEqual(8)
      expect(selectBox.x - panelBox.x).toBeLessThanOrEqual(9)
      await expect(page.locator('.document-history-restore')).toHaveCSS('padding', '0px 8px')
      await expect(page.getByRole('toolbar', { name: 'Version actions' })).toHaveCSS('height', '40px')
      await expect(page.locator('.document-history-doc p')).toHaveText('123123123')
      await expect(page.getByRole('button', { name: 'Restore version' })).toBeDisabled()
      expect((await page.locator('.document-history-shell-panel').boundingBox())?.width).toBeGreaterThan(viewport.width - 64)
      expect(await page.evaluate(() => window.document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  }
})

function advancedFilterParam() {
  const filters = [{ id: 'advanced_ref', field: 'advanced', fieldLabel: 'Advanced filter', operator: 'is', value: '', valueLabel: '', values: [], tree: { id: 'advanced_ref-root', conjunction: 'and', items: [] } }]
  return Buffer.from(JSON.stringify(filters), 'utf8').toString('base64').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
}

async function seedTeamDocuments(request: APIRequestContext, workspaceKey: string, label: string) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const response = await request.get('/api/bootstrap', { headers })
  expect(response.ok()).toBeTruthy()
  const bootstrap = await response.json() as { teams: { id: string; key: string }[] }
  const team = bootstrap.teams[0]
  expect((await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, { data: { name: label }, headers })).ok()).toBe(true)
  expect((await request.patch('/api/workspace/preferences', { data: { featureFlags: { loops: false } }, headers })).ok()).toBe(true)
  const projectResponse = await request.post('/api/projects', { data: { name: '[mobile] Compare Test', teamIds: [team.id] }, headers })
  expect(projectResponse.status()).toBe(201)
  const project = await projectResponse.json() as { id: string }
  for (const document of [{ teamIds: [team.id] }, { teamIds: [team.id], projectIds: [project.id] }, { teamIds: [team.id], projectIds: [project.id] }]) {
    expect((await request.post('/api/documents', { data: { title: '[mobile] New document', ...document }, headers })).status()).toBe(201)
  }
  return team
}

test.describe('mobile documents list', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('phone Documents tab rows show group headers, checkboxes, document icons and titles', async ({ page, request, workspaceKey }, testInfo) => {
    const team = await seedTeamDocuments(request, workspaceKey, '[mobile] Docs')

    await page.goto(`/${workspaceKey}/team/${team.key}/documents?doc-filter=${advancedFilterParam()}`)
    await expect(page.locator('.team-home-topbar')).toHaveCSS('height', '44px')
    await expect(page.locator('.team-home-band')).toHaveCSS('height', '43.5px')
    await expect(page.locator('.team-home-band')).toHaveCSS('gap', '6px')
    await expect(page.locator('.team-home-tabs a').first()).toHaveCSS('padding', '0px 10px')
    await expect(page.locator('.team-home-tabs a[aria-current="page"]')).toContainText('Documents')
    const activeTab = page.locator('.team-home-tabs a[aria-current="page"]')
    const opensMenu = await activeTab.getAttribute('aria-haspopup') === 'menu'
    await activeTab.click()
    if (opensMenu) {
      const menu = page.getByRole('menu', { name: 'Team views' })
      await expect(menu.getByRole('menuitem', { name: 'Documents', exact: true })).toBeVisible()
      await expect(menu.getByRole('menuitem', { name: 'Members', exact: true })).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(menu).toBeHidden()
    } else await expect(page.getByRole('menu', { name: 'Team views' })).toHaveCount(0)
    expect((await page.locator('.team-documents-new').boundingBox())?.width).toBe(32)
    await expect(page.locator('.team-documents-filter-bar [data-advanced-chip]')).toContainText('Advanced filter')
    await expect(page.locator('.team-documents-filter-bar > div:last-child > button')).toContainText('Clear')

    const groups = page.locator('.team-docs-group')
    expect(await groups.count()).toBe(2)
    expect((await groups.first().boundingBox())?.height).toBe(36)
    await expect(groups.first()).toContainText('Team documents')
    await expect(groups.first().locator('small')).toHaveText('1')
    await expect(groups.nth(1)).toContainText('[mobile] Compare Test')
    await expect(groups.nth(1).locator('small')).toHaveText('2')

    const rows = page.locator('.team-docs-row')
    expect(await rows.count()).toBe(3)
    expect((await rows.first().boundingBox())?.height).toBe(48)
    expect((await rows.first().boundingBox())?.width).toBe(390)
    await expect(rows.first().locator('.team-docs-title strong')).toHaveText('[mobile] New document')
    expect((await rows.first().locator('.team-docs-check span').boundingBox())?.width).toBe(14)
    const icon = rows.first().locator('.team-docs-title > svg')
    expect((await icon.boundingBox())?.width).toBe(16)
    await expect(icon).toHaveCSS('color', 'rgb(255, 255, 255)')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/documents-${testInfo.project.name}.png`, scale: 'css', animations: 'disabled' })
  })
})

test.describe('mobile documents selection', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('selecting a document shows the floating bulk action pill', async ({ page, request, workspaceKey }, testInfo) => {
    const team = await seedTeamDocuments(request, workspaceKey, '[mobile] Docs selected')

    await page.goto(`/${workspaceKey}/team/${team.key}/documents?doc-filter=${advancedFilterParam()}`)
    const row = page.locator('.team-docs-row').nth(1)
    await row.locator('input[aria-label="Select document"]').check()
    await expect(row).toHaveAttribute('data-selected', 'true')
    await expect(row.locator('.team-docs-check span')).toHaveCSS('width', '14px')

    const bar = page.locator('.team-docs-selection-bar')
    await expect(bar).toHaveCSS('height', '48px')
    const pill = page.locator('.team-docs-selection')
    expect((await pill.boundingBox())?.height).toBe(48)
    await expect(pill.locator('> span')).toHaveText('1 selected')
    const actions = page.locator('.team-docs-selection-actions')
    expect((await actions.boundingBox())?.height).toBe(32)
    await expect(actions).toContainText('Actions')
    const intrinsicWidth = await actions.evaluate(button => {
      const style = getComputedStyle(button)
      const children = Array.from(button.children).filter(child => getComputedStyle(child).display !== 'none')
      return children.reduce((width, child) => width + child.getBoundingClientRect().width, 0)
        + parseFloat(style.columnGap) * (children.length - 1)
        + parseFloat(style.paddingLeft) + parseFloat(style.paddingRight)
        + parseFloat(style.borderLeftWidth) + parseFloat(style.borderRightWidth)
    })
    expect((await actions.boundingBox())!.width).toBeCloseTo(intrinsicWidth, 1)
    await expect(page.locator('.team-docs-selection-agent')).toBeHidden()
    expect((await page.locator('.team-docs-selection-clear').boundingBox())?.width).toBe(32)
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/documents-selected-${testInfo.project.name}.png`, scale: 'css', animations: 'disabled' })

    await actions.click()
    await page.getByRole('option', { name: 'Ask agent', exact: true }).click()
    await expect(page.locator('[data-agent-panel]')).toBeVisible()
    await page.getByRole('button', { name: 'Close chat', exact: true }).click()
    await page.locator('.team-docs-selection-clear').click()
    await expect(page.locator('.team-docs-selection')).toHaveCount(0)
    await expect(row).toHaveAttribute('data-selected', 'false')
  })
})

test.describe('mobile documents tab menu', () => {
  test.use({ viewport: { width: 375, height: 667 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('Documents and Members stay reachable when the resource tabs fit or overflow', async ({ page, request, workspaceKey }) => {
    const team = await seedTeamDocuments(request, workspaceKey, '[mobile] Docs tabs')

    await page.goto(`/${workspaceKey}/team/${team.key}/documents?doc-filter=${advancedFilterParam()}`)
    const nav = page.locator('.team-home-tabs')
    await expect(nav).toBeVisible()
    await expect(nav.locator('[data-team-tab-active]')).toContainText('Documents')
    await nav.locator('[data-team-tab-active]').click()
    await expect(page.getByRole('menu', { name: 'Team views' }).getByRole('menuitem')).toHaveText(['Documents', 'Members'])
    await page.keyboard.press('Escape')
    await page.setViewportSize({ width: 390, height: 844 })
    await expect(nav.locator('[aria-current="page"], [data-team-tab-active]')).toContainText('Documents')
    // The toolbar and font metrics determine where the tabs fit, not a fixed
    // phone breakpoint. Exercise the expanded state with ample phone width.
    await page.setViewportSize({ width: 600, height: 844 })
    await expect(nav.locator('[data-team-tab-active]')).toHaveCount(0)
    await expect(nav.getByRole('link')).toHaveText(['Overview', 'Documents', 'Members'])
    await page.setViewportSize({ width: 375, height: 667 })
    await expect(nav.locator('[data-team-tab-active]')).toContainText('Documents')
    const members = nav.getByRole('link', { name: 'Members', exact: true })
    if (await members.count()) await members.click()
    else {
      const trigger = nav.locator('[data-team-tab-active], button.team-home-tabs-overflow-pill').first()
      await trigger.click()
      const menu = page.getByRole('menu', { name: 'Team views' })
      await expect(menu).toBeVisible()
      await expect(menu.getByRole('menuitem', { name: 'Members', exact: true })).not.toHaveAttribute('data-active', 'true')
      await menu.getByRole('menuitem', { name: 'Members', exact: true }).click()
    }
    await expect(page).toHaveURL(new RegExp(`/${team.key}/members$`))
    await expect(nav.locator('[aria-current="page"], [data-team-tab-active]')).toContainText('Members')
    await nav.getByRole('link', { name: 'Overview', exact: true }).click()
    await expect(nav.getByRole('link')).toHaveText(['Overview', 'Documents', 'Members'])
    const headers = { 'X-Workspace-Key': workspaceKey }
    expect((await request.patch('/api/workspace/preferences', { data: { featureFlags: { loops: true } }, headers })).ok()).toBe(true)
    await page.goto(`/${workspaceKey}/team/${team.key}/documents`)
    for (const width of [375, 390, 405]) {
      await page.setViewportSize({ width, height: 844 })
      await expect(nav.locator('[data-team-tab-active]')).toContainText('Documents')
    }
    await page.setViewportSize({ width: 430, height: 844 })
    await expect(nav.locator('button.team-home-tabs-overflow-pill')).toContainText('2 more')
    await expect(nav.locator('button.team-home-tabs-overflow-pill svg')).toBeVisible()
    await page.goto(`/${workspaceKey}/settings/account/preferences`)
    await page.getByRole('combobox', { name: 'Language', exact: true }).selectOption({ label: '简体中文' })
    await expect(page.locator('.personal-language-section select option:checked')).toHaveText('简体中文')
    await page.goto(`/${workspaceKey}/team/${team.key}/documents`)
    for (const width of [320, 375, 390, 430]) {
      await page.setViewportSize({ width, height: 844 })
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await expect(nav.locator('[aria-current="page"], [data-team-tab-active]')).toContainText('文档')
    }
    await page.goto(`/${workspaceKey}/settings/account/preferences`)
    await page.locator('.personal-language-section select').selectOption({ label: 'English' })
  })
})

nativeScaleTest.describe('mobile documents filter menu', () => {
  nativeScaleTest.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark', deviceScaleFactor: 3, userAgent: 'Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1' })

  nativeScaleTest('the round filter button opens the full-width filter command menu', async ({ page, request, workspaceKey }, testInfo) => {
    const team = await seedTeamDocuments(request, workspaceKey, '[mobile] Docs filter')

    await page.goto(`/${workspaceKey}/team/${team.key}/documents?doc-filter=${advancedFilterParam()}`)
    await page.locator('.team-documents-toolbar button[aria-label="Add filter"]').click()

    const menu = page.locator('[data-radix-popper-content-wrapper] > [data-layout="documents"]')
    await expect(menu).toBeVisible()
    await menu.evaluate(element => Promise.all(element.getAnimations().map(animation => animation.finished)))
    await expect(menu).toHaveCSS('border-left-width', '0.5px')
    const box = await menu.boundingBox()
    expect(box?.x).toBe(16)
    expect(box?.width).toBe(358)
    expect(Math.abs((box?.y ?? 0) - 110)).toBeLessThanOrEqual(1)
    expect(Math.abs((box?.height ?? 0) - 312)).toBeLessThanOrEqual(1)

    const search = menu.locator('input')
    await expect(search).toHaveAttribute('placeholder', 'Add Filter…')
    expect((await search.boundingBox())?.height).toBe(40)
    expect((await search.boundingBox())?.x).toBe(22.5)

    const rows = menu.locator('[cmdk-item]')
    expect(await rows.count()).toBe(5)
    for (const [index, label] of ['Advanced filter', 'Creator', 'Owner', 'Project', 'Dates'].entries()) {
      await expect(rows.nth(index)).toContainText(label)
      expect((await rows.nth(index).boundingBox())?.height).toBe(46)
    }
    expect((await rows.first().locator('span').nth(1).boundingBox())?.x).toBe(58.5)

    const separators = menu.locator('[cmdk-separator]')
    const listBox = (await menu.locator('[cmdk-list]').boundingBox())!
    expect(await separators.count()).toBe(2)
    for (let index = 0; index < 2; index++) {
      await expect(separators.nth(index)).toBeVisible()
      const separatorBox = (await separators.nth(index).boundingBox())!
      expect(separatorBox.x).toBeCloseTo(listBox.x, 1)
      expect(separatorBox.width).toBeCloseTo(listBox.width, 1)
    }

    const trigger = page.locator('.team-documents-toolbar button[aria-label="Add filter"]')
    await expect(trigger).toHaveAttribute('aria-expanded', 'true')
    await expect(trigger).toHaveCSS('background-color', 'lch(18.634 1.075 272)')
    await expect(trigger.locator('svg')).toHaveCSS('color', 'lch(100 0 272)')

    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/documents-filter-${testInfo.project.name}.png`, scale: 'css', animations: 'disabled' })
  })
})

test.describe('mobile documents display options', () => {
  test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, colorScheme: 'dark' })

  test('the rightmost toolbar button opens the compact display popover', async ({ page, request, workspaceKey }, testInfo) => {
    const team = await seedTeamDocuments(request, workspaceKey, '[mobile] Docs display')

    await page.goto(`/${workspaceKey}/team/${team.key}/documents?doc-filter=${advancedFilterParam()}`)
    const trigger = page.locator('.team-documents-toolbar button[aria-label="Display options"]')
    await trigger.click()

    const popover = page.locator('[data-list-display]')
    await expect(popover).toBeVisible()
    await popover.evaluate(async element => {
      await document.fonts.ready
      await Promise.all(element.getAnimations().map(animation => animation.finished))
      await new Promise(requestAnimationFrame)
    })
    const box = await popover.boundingBox()
    await expect(popover).toHaveCSS('width', '301px')
    expect(box?.height).toBeCloseTo(246, 2)
    expect(Math.abs((box?.x ?? 0) - 81)).toBeLessThanOrEqual(1)
    expect(Math.abs((box?.y ?? 0) - 85.67)).toBeLessThanOrEqual(1)
    await expect(popover).toHaveCSS('border-radius', '8px')

    const rows = popover.locator('section').first().locator('> div')
    expect(await rows.count()).toBe(4)
    for (let index = 0; index < 4; index++) expect((await rows.nth(index).boundingBox())?.height).toBeCloseTo(36, 2)

    const grouping = popover.locator('section').first().locator('[role="combobox"]')
    expect(await grouping.count()).toBe(2)
    for (let index = 0; index < 2; index++) {
      expect((await grouping.nth(index).boundingBox())?.width).toBe(102)
      expect((await grouping.nth(index).boundingBox())?.height).toBe(28)
    }
    expect((await popover.locator('[data-sort-direction]').boundingBox())?.width).toBe(28)

    const toggles = popover.locator('section').first().locator('input[type="checkbox"]')
    expect(await toggles.count()).toBe(2)
    for (let index = 0; index < 2; index++) {
      expect((await toggles.nth(index).boundingBox())?.width).toBe(22)
      expect((await toggles.nth(index).boundingBox())?.height).toBe(14)
    }

    const chips = popover.locator('section').nth(1).locator('button')
    expect(await chips.count()).toBe(3)
    for (let index = 0; index < 3; index++) expect((await chips.nth(index).boundingBox())?.height).toBe(28)
    await expect(chips.first()).toHaveCSS('background-color', 'lch(25.834 1.525 272)')

    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/documents-display-${testInfo.project.name}.png`, scale: 'css', animations: 'disabled' })
  })
})
