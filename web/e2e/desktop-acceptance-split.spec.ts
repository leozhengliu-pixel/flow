import { test, expect } from './issue-list-fixture'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceHeaders, workspaceRead } from './acceptance-fixture'
import type { SavedView } from '../src/types/flow'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('opens a saved split view after a warm reopen', async ({ page, request, workspaceKey, issueList }) => {
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const headers = workspaceHeaders(workspaceKey)
    const issue = issueList.issues[0]
    const description = 'The preview loads the issue body from the server.'
    expect((await request.patch(`/api/issues/${issue.id}`, { headers, data: { description } })).ok()).toBe(true)
    const created = await request.post('/api/views', {
      headers,
      data: { name: 'Acceptance split queue', resource: 'issues', scope: 'workspace', view: 'all', filters: [], display: { layout: 'split', ordering: 'createdAt' } },
    })
    expect(created.status()).toBe(201)
    const view = await created.json() as SavedView
    const path = `/${workspaceKey}/view/${view.slugId || view.id}`
    const cacheKey = `flow:navigation:${issueList.data.viewer.id}:${workspaceKey}`
    await page.goto(issueList.route)
    await expect(page.locator('[data-issue-row-id]').first()).toBeVisible()
    await expect.poll(() => page.evaluate(key => Boolean(localStorage.getItem(key)), cacheKey)).toBe(true)
    await page.addInitScript(({ key, issues, view, workspace }) => {
      const cached = JSON.parse(localStorage.getItem(key)!)
      // A retained startup record from before paged loading can carry issue summaries.
      cached.data.issues = issues.map(issue => ({ ...issue, description: undefined, isSummary: true, needsDetailRefresh: true }))
      cached.data.savedViews = [view]
      cached.data.issueCollectionPaged = false
      cached.data.resourceDetailsOmitted = false
      localStorage.setItem(key, JSON.stringify(cached))
      localStorage.setItem(`${workspace}:issue-explorer:workspace:details`, 'false')
    }, { key: cacheKey, issues: issueList.issues, view, workspace: workspaceKey })

    const errors: Error[] = []
    page.on('pageerror', error => errors.push(error))
    let release!: () => void
    const held = new Promise<void>(resolve => { release = resolve })
    await page.route(workspaceRead, async route => { await held; await route.continue() })
    try {
      await page.goto(path)
      const row = page.locator(`[data-issue-row-id="${issue.id}"]`)
      await expect(row).toBeVisible()
      if (profile.phone) {
        await row.locator('[data-row-title]').tap()
        await expect(page).toHaveURL(new RegExp(`/issue/${issue.identifier}(?:[/-]|$)`))
      } else {
        await expect(page.locator('.title-editor')).toBeVisible()
        await row.click()
        await expect(page).toHaveURL(path)
      }
      await expect(page.locator('.title-editor')).toHaveText(issue.title)
      await expect(page.locator('.description-editor')).toContainText(description)
      expect(errors).toEqual([])
      await expectAcceptanceAppearance(page, profile)
      await acceptanceShot(page, 'split', profile.name)
      if (profile.phone) {
        await page.goBack()
        await expect(page).toHaveURL(path)
        await expect(row).toBeVisible()
      } else {
        await page.keyboard.press('ArrowDown')
        await expect(page.locator('.title-editor')).not.toHaveText(issue.title)
        await expect(page.locator('.title-editor')).toBeVisible()
        await expect(page).toHaveURL(path)
      }
    } finally {
      release()
    }
  })
})
