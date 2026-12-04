import { test, expect } from './issue-list-fixture'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceHeaders } from './acceptance-fixture'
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
      data: { name: 'Acceptance split queue', resource: 'issues', scope: 'workspace', view: 'all', filters: [], display: { layout: 'split', ordering: 'createdAt', orderDirection: 'asc' } },
    })
    expect(created.status()).toBe(201)
    const view = await created.json() as SavedView
    const path = `/${workspaceKey}/view/${view.slugId || view.id}`
    await page.goto(issueList.route)
    await expect(page.locator('[data-issue-row-id]').first()).toBeVisible()

    const errors: Error[] = []
    page.on('pageerror', error => errors.push(error))
    const detail = page.waitForResponse(response => response.ok() && response.request().method() === 'GET' &&
      [`/api/issue-records/${issue.id}`, `/api/issue-records/${issue.identifier}`].includes(new URL(response.url()).pathname))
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
    await detail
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
      await expect(page.locator('.title-editor')).toHaveText(issueList.issues[1].title)
      await expect(page).toHaveURL(path)
    }
  })
})
