import { randomUUID } from 'node:crypto'
import { expect } from '@playwright/test'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { readLocalRow } from './local-store/fixture'
import { createFixtureWorkspace, test } from './workspace-fixture'
import type { FlowDocument } from '../src/types/flow'

test('keeps the Team Issues document when a background import fails', async ({ page, request, workspaceKey }) => {
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  const path = `/${workspaceKey}/team/${team.key}/all`
  const documents: string[] = []
  page.on('request', request => {
    if (request.isNavigationRequest() && request.frame() === page.mainFrame()) documents.push(new URL(request.url()).pathname)
  })

  await page.goto(path, { waitUntil: 'commit' })
  await page.locator('.workspace-menu-trigger:visible').click()
  const switcher = page.locator('[data-workspace-switch-trigger]')
  await expect(switcher).toBeVisible()

  const dispatched = await page.evaluate(() => {
    const payload = new TypeError('Failed to fetch dynamically imported module: /assets/detail-pane.js')
    return window.dispatchEvent(Object.assign(new Event('vite:preloadError', { cancelable: true }), { payload }))
  })
  expect(dispatched, 'the failed preload must reject to its caller').toBe(true)
  await expect(switcher).toBeVisible()
  expect(documents).toEqual([path])
})

test('keeps the workspace menu open during a verified team Issues rebuild', async ({ page, request, workspaceKey }) => {
  const { workspace, viewer, teams: [team], states } = await workspaceBootstrap(request, workspaceKey)
  const next = await createFixtureWorkspace(request, 'Field Office', `browser-${randomUUID()}`)
  const headers = workspaceHeaders(workspaceKey)
  const destination = await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name: 'Destination', key: 'DST' } })
  expect(destination.status()).toBe(201)
  const { id: teamId } = await destination.json()
  const stateId = states.find(state => !state.teamId && state.type === 'unstarted')!.id
  const issue = await request.post('/api/issue-records', { headers, data: { title: 'Move during workspace switch', teamId: team.id, stateId } })
  expect(issue.status()).toBe(201)
  const { id: issueId, title } = await issue.json()
  const timezone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', pulseSchedule: 'never', timezone } })).ok()).toBe(true)
  await page.addInitScript(({ workspaceKey, viewerId, timezone }) => {
    sessionStorage.setItem(`flow.timezone-saved:${workspaceKey}:${viewerId}`, timezone)
  }, { workspaceKey, viewerId: viewer.id, timezone })
  await page.goto(`/${workspaceKey}/team/${team.key}/all`)
  await expect(page.getByText(title, { exact: true })).toBeVisible()
  await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })

  const trigger = page.locator('.workspace-menu-trigger:visible')
  const originalTrigger = await trigger.elementHandle()
  await trigger.click()
  const switcher = page.locator('[data-workspace-switch-trigger]')
  await expect(switcher).toBeVisible()

  const replacementStarted = Promise.withResolvers<void>()
  const releaseReplacement = Promise.withResolvers<void>()
  await page.route(url => url.pathname === '/api/sync/records' && url.searchParams.get('mode') === 'issues' && url.searchParams.get('workspaceId') === workspace.id, async route => {
    replacementStarted.resolve()
    await releaseReplacement.promise
    await route.continue()
  })
  try {
    expect((await request.patch(`/api/issues/${issueId}`, { headers, data: { teamId, stateId } })).ok()).toBe(true)
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await replacementStarted.promise
    await expect(page.locator('[data-issue-row-id]')).toHaveCount(0)
    expect(await originalTrigger.evaluate(element => element.isConnected)).toBe(true)
    await expect(switcher).toBeVisible()
    await switcher.press('ArrowRight')
    await page.getByText(`Field Office ${next.urlKey.slice(-8)}`, { exact: true }).click()
    await expect(page).toHaveURL(new RegExp(`/${next.urlKey}/`))
    await expect(trigger).toContainText('Field Office')
  } finally {
    releaseReplacement.resolve()
  }
})

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('uses the owning workspace for team resource reads during a switch', async ({ page, request, workspaceKey }) => {
    const current = await workspaceBootstrap(request, workspaceKey)
    const team = current.teams[0]
    const next = await createFixtureWorkspace(request, 'Field Office', `browser-${randomUUID()}`)
    const nextTeam = (await workspaceBootstrap(request, next.urlKey)).teams[0]
    const headers = workspaceHeaders(workspaceKey)
    const document = await request.post('/api/documents', { headers, data: { title: 'Release handbook', teamIds: [team.id] } })
    expect(document.status()).toBe(201)
    const saved = await document.json() as FlowDocument
    const oldResources = `/api/teams/${team.id}/resources`
    const newResources = `/api/teams/${nextTeam.id}/resources`
    expect((await request.post(oldResources, { headers, data: { resourceType: 'document', resourceId: saved.id, title: saved.title } })).status()).toBe(201)

    await setAcceptanceAppearance(page, profile, workspaceKey, next.urlKey)
    const reads: Array<{ path: string; workspace?: string }> = []
    page.on('request', request => {
      const path = new URL(request.url()).pathname
      if (request.method() === 'GET' && (path === oldResources || path === newResources)) {
        reads.push({ path, workspace: request.headers()['x-workspace-key'] })
      }
    })
    let releaseDelete!: () => void
    const holdDelete = new Promise<void>(resolve => { releaseDelete = resolve })
    const deletePath = `/api/documents/${saved.id}`
    await page.route(url => url.pathname === deletePath, async route => {
      if (route.request().method() !== 'DELETE') return route.continue()
      const deleted = await route.fetch()
      await holdDelete
      await route.fulfill({ response: deleted })
    })
    try {
      await page.goto(`/${workspaceKey}/team/${team.key}/overview`)
      const row = page.getByRole('link', { name: saved.title, exact: true })
      await row.click({ button: 'right' })
      await page.getByRole('menuitem', { name: /^(Delete|删除)$/ }).click()
      const sent = page.waitForRequest(request => new URL(request.url()).pathname === deletePath && request.method() === 'DELETE')
      await page.getByRole('button', { name: /^(Delete|删除)$/ }).click()
      await sent

      if (profile.phone) await page.locator('[data-sidebar-trigger]').tap()
      await page.locator('.workspace-menu-trigger').click()
      const switcher = page.getByRole(profile.phone ? 'option' : 'menuitem', { name: /^(Switch workspace|切换工作区)/ })
      if (profile.phone) await switcher.tap()
      else await switcher.press('ArrowRight')
      await page.getByText(`Field Office ${next.urlKey.slice(-8)}`, { exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/${next.urlKey}/`))
      const oldReadCount = reads.filter(read => read.path === oldResources).length
      const completed = page.waitForResponse(response => new URL(response.url()).pathname === deletePath && response.request().method() === 'DELETE')
      releaseDelete()
      expect((await completed).ok()).toBe(true)
      await expect.poll(() => reads.filter(read => read.path === oldResources).length).toBeGreaterThan(oldReadCount)
      expect(reads.filter(read => read.path === oldResources).map(read => read.workspace)).not.toContain(next.urlKey)

      await page.goto(`/${next.urlKey}/team/${nextTeam.key}/overview`)
      await expect(page.getByRole('heading', { name: profile.locale === 'zh-CN' ? '团队资源' : 'Team resources', exact: true })).toBeVisible()
      await expect.poll(() => reads.some(read => read.path === newResources)).toBe(true)
      expect(reads.filter(read => read.workspace !== (read.path === oldResources ? workspaceKey : next.urlKey))).toEqual([])
      await expectAcceptanceAppearance(page, profile)
      await acceptanceShot(page, 'workspace-switch', profile.name)
    } finally {
      releaseDelete()
    }
  })
})
