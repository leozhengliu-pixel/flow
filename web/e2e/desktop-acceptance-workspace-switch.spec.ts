import { randomUUID } from 'node:crypto'
import { expect } from '@playwright/test'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { createFixtureWorkspace, test } from './workspace-fixture'
import type { FlowDocument } from '../src/types/flow'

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
