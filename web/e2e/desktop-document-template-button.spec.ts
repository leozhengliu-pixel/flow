import { expect } from '@playwright/test'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument, SyncChanges } from '../src/types/flow'

const kickoffTemplate = { name: 'Kickoff plan', teamId: '', title: 'Project kickoff', content: '# Goals\n\nWrite the goals here.', contentData: { type: 'doc', content: [{ type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: 'Goals' }] }, { type: 'paragraph', content: [{ type: 'text', text: 'Write the goals here.' }] }] } }

for (const profile of acceptanceProfiles) test.describe(`document template button ${profile.name}`, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('offers the templates of a new empty document as a plain Template button and applies the pick', async ({ page, request, workspaceKey }) => {
    const headers = workspaceHeaders(workspaceKey)
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const team = bootstrap.teams[0]
    for (const template of [
      kickoffTemplate,
      { name: 'Team retro', teamId: team.id, title: 'Retro', content: '# What went well', contentData: { type: 'doc', content: [{ type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: 'What went well' }] }] } },
    ]) expect((await request.post('/api/document-templates', { headers, data: template })).status()).toBe(201)
    const created = await request.post('/api/documents', { headers, data: { title: '', teamIds: [team.id] } })
    const doc = await created.json() as FlowDocument
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await expectAcceptanceAppearance(page, profile)

    const zh = profile.locale === 'zh-CN'
    const button = page.getByRole('button', { name: zh ? '模板' : 'Template', exact: true })
    await expect(button).toBeVisible()
    // A muted 28px pill in the title row: icon and label, no chevron, no border.
    const box = (await button.boundingBox())!
    expect(box.height).toBe(28)
    await expect(button).toHaveCSS('font-size', '12px')
    await expect(button).toHaveCSS('border-radius', '9999px')
    await expect(button.locator('svg')).toHaveCount(1)
    const title = (await page.getByRole('textbox', { name: /Document title|文档标题/ }).boundingBox())!
    expect(box.y).toBeGreaterThanOrEqual(title.y)
    expect(box.y + box.height).toBeLessThanOrEqual(title.y + title.height + 4)
    expect(box.x).toBeGreaterThan(title.x + 100)
    await expect(page.locator('.document-icon-row .document-template-button')).toHaveCount(0)

    // The menu is a plain list grouped by workspace and team: no search field.
    await button.click()
    const menu = page.getByRole('listbox').first()
    await expect(menu).toBeVisible()
    await expect(page.getByRole('combobox')).toHaveCount(0)
    await expect(page.getByRole('option', { name: /Kickoff plan/ })).toBeVisible()
    await expect(page.getByRole('option', { name: /Team retro/ })).toBeVisible()
    await acceptanceShot(page, 'document-template-menu', profile.name)

    // Picking one applies it: the title and body arrive and the button goes away.
    await page.getByRole('option', { name: /Kickoff plan/ }).click()
    await expect(page.getByRole('textbox', { name: /Document title|文档标题/ })).toHaveValue('Project kickoff')
    await expect(page.locator('.document-editor')).toContainText('Write the goals here.')
    await expect(button).toHaveCount(0)
  })

  test('shows no Template button when the workspace has no templates or the body has text', async ({ page, request, workspaceKey }) => {
    const headers = workspaceHeaders(workspaceKey)
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const blank = await (await request.post('/api/documents', { headers, data: { title: '', teamIds: [bootstrap.teams[0].id] } })).json() as FlowDocument
    const written = await (await request.post('/api/documents', { headers, data: { title: 'Has text', content: 'Already written.', teamIds: [bootstrap.teams[0].id] } })).json() as FlowDocument
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${blank.slugId}`)
    await expect(page.locator('.document-meta-trigger')).toBeVisible()
    await expect(page.locator('.document-template-button')).toHaveCount(0)
    expect((await request.post('/api/document-templates', { headers, data: { name: 'Plan', teamId: '', title: 'Plan', content: '# Plan' } })).status()).toBe(201)
    await page.goto(`/${workspaceKey}/document/${written.slugId}`)
    await expect(page.locator('.document-meta-trigger')).toBeVisible()
    await expect(page.locator('.document-template-button')).toHaveCount(0)
    await page.goto(`/${workspaceKey}/document/${blank.slugId}`)
    await expect(page.locator('.document-template-button')).toBeVisible()
  })
})

for (const resync of [false, true]) test(resync
  ? 'keeps the open Template menu through the startup timezone save and a resync'
  : 'keeps the open Template menu through the startup timezone settings refresh', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  expect((await request.post('/api/document-templates', { headers, data: kickoffTemplate })).status()).toBe(201)
  const created = await request.post('/api/documents', { headers, data: { title: '', teamIds: [team.id] } })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument
  const timezone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  await page.setViewportSize({ width: 1440, height: 900 })
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  expect((await request.patch('/api/account/settings', { headers, data: { timezone: timezone === 'UTC' ? 'Asia/Tokyo' : 'UTC' } })).ok()).toBe(true)

  const saveTimezone = Promise.withResolvers<void>()
  const checkHead = Promise.withResolvers<void>()
  const refreshStarted = Promise.withResolvers<void>()
  const finishRefresh = Promise.withResolvers<void>()
  const resourceSync = (name: string) => (url: URL) => url.pathname === `/api/sync/${name}` && url.searchParams.get('surface') === 'resource-window'
  const changes = resourceSync('changes')
  let changeReads = 0, manifests = 0
  let settingsPage: SyncChanges | undefined
  if (!resync) {
    // Let the stream open, but keep replay from satisfying the settings read.
    await page.addInitScript(() => {
      const replay = new Promise<void>(resolve => window.addEventListener('release-settings-replay', () => resolve(), { once: true }))
      window.EventSource = class extends EventSource {
        constructor(url: string | URL, options?: EventSourceInit) {
          super(url, options)
          if (new URL(url, location.href).pathname !== '/api/realtime/events') return
          this.addEventListener('message', event => {
            event.stopImmediatePropagation()
            void replay.then(() => this.onmessage?.(event))
          })
        }
      }
    })
  }
  await page.route(url => url.pathname === '/api/account/settings', async route => {
    if (route.request().method() === 'PATCH' && route.request().postDataJSON()?.timezone === timezone) await saveTimezone.promise
    await route.continue()
  })
  await page.route(changes, async route => {
    if (++changeReads !== 2) return route.continue()
    await checkHead.promise
    if (!resync) return route.continue()
    const response = await route.fetch()
    settingsPage = await response.json() as SyncChanges
    // The settings alone need no resync. Ask for one to replace the open page's data.
    await route.fulfill({ response, json: { ...settingsPage, resyncRequired: true, transactions: [] } })
  })
  await page.route(resourceSync('manifest'), async route => {
    if (++manifests > 1 && resync) {
      refreshStarted.resolve()
      await finishRefresh.promise
    }
    await route.continue()
  })

  const button = page.getByRole('button', { name: 'Template', exact: true })
  const menu = page.getByRole('listbox')
  try {
    const [initialResponse] = await Promise.all([
      page.waitForResponse(response => changes(new URL(response.url()))),
      page.goto(`/${workspaceKey}/document/${doc.slugId}`),
    ])
    const initial = await initialResponse.json() as SyncChanges
    expect(initial.resyncRequired).toBe(false)
    await button.click()
    await expect(menu).toBeVisible()
    const original = await button.elementHandle()

    // Let the real timezone save advance the head before SSE's catch-up read.
    const saved = page.waitForResponse(response => new URL(response.url()).pathname === '/api/account/settings' &&
      response.request().method() === 'PATCH' && response.request().postDataJSON()?.timezone === timezone)
    saveTimezone.resolve()
    expect((await saved).ok()).toBe(true)
    const checked = page.waitForResponse(response => changes(new URL(response.url())))
    const settings = resync ? undefined : page.waitForResponse(response =>
      new URL(response.url()).pathname === '/api/account/settings' && response.request().method() === 'GET')
    checkHead.resolve()
    const change = await (await checked).json() as SyncChanges
    expect(resync ? settingsPage : change).toMatchObject({ authzEpoch: initial.authzEpoch, resyncRequired: false, viewerSettingsChanged: true })
    expect(change.head).not.toBe(initial.head)
    if (settings) {
      const response = await settings
      expect(response.ok()).toBe(true)
      expect(await response.json()).toMatchObject({ timezone })
      expect(manifests).toBe(1)
      expect(await original.isVisible()).toBe(true)
      await expect(menu).toBeVisible()
      await page.evaluate(() => window.dispatchEvent(new Event('release-settings-replay')))
    } else {
      await refreshStarted.promise
      expect(await original.isVisible()).toBe(true)
      await expect(menu).toBeVisible()
      await acceptanceShot(page, 'document-template-refresh', 'desktop-en-US-light')

      const resumed = page.waitForRequest(request => {
        const url = new URL(request.url())
        return url.pathname === '/api/realtime/events' && url.searchParams.get('since') === change.head
      })
      finishRefresh.resolve()
      await resumed
    }
    expect(await original.isVisible()).toBe(true)
    await menu.getByRole('option', { name: 'Kickoff plan', exact: true }).click()
    await expect(page.getByRole('textbox', { name: 'Document title' })).toHaveValue('Project kickoff')
    await expect(page.locator('.document-editor')).toContainText('Write the goals here.')
    await expect(button).toHaveCount(0)
  } finally {
    saveTimezone.resolve()
    checkHead.resolve()
    finishRefresh.resolve()
  }
})
