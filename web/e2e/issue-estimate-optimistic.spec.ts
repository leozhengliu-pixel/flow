import { expect } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, Issue } from '../src/types/flow'

test('keeps the pending estimate through a retry and restores it after a rejected edit', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US' } })).ok()).toBe(true)
  const { teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const settings = await request.patch(`/api/teams/${team.id}/settings`, {
    headers, data: { estimateType: 'fibonacci', estimateAllowZero: true },
  })
  expect(settings.ok()).toBe(true)
  const created = await request.post('/api/issue-records', {
    headers, data: { title: 'Estimate feedback', teamId: team.id, estimate: 1 },
  })
  expect(created.status()).toBe(201)
  const issue = await created.json() as Issue
  const path = `/api/issue-records/${issue.id}`
  const matchesIssue = (url: URL) => url.pathname === path
  const isPatch = (item: { method(): string; url(): string }) => item.method() === 'PATCH' && matchesIssue(new URL(item.url()))
  const pageErrors: string[] = []
  page.on('pageerror', error => pageErrors.push(error.message))

  await page.goto(`/${workspaceKey}/issue/${issue.identifier}`)
  const estimate = page.locator('.estimate-picker:visible').getByRole('combobox')
  await expect(estimate).toHaveText('1 Point')

  let version = issue.version
  for (const edit of [
    { from: '1 Point', option: '0 Points', display: '0 Points', value: 0, status: 200 },
    { from: '0 Points', option: 'No estimate', display: 'Set estimate', value: -1, status: 422 },
  ]) {
    const { promise: held, resolve: release } = Promise.withResolvers<void>()
    const patches: string[] = []
    await page.route(matchesIssue, async route => {
      if (route.request().method() !== 'PATCH') return route.fallback()
      patches.push(route.request().postData() ?? '')
      await held
      if (edit.status === 422) return route.fulfill({ status: 422, json: { error: 'Estimate rejected' } })
      if (patches.length === 1) return route.fulfill({ status: 503, headers: { 'Retry-After': '1' }, json: { code: 'access_changed', error: 'Try again' } })
      await route.continue()
    })
    try {
      await estimate.click()
      await expect(page.getByRole('option', { name: edit.from, exact: true })).toHaveAttribute('aria-checked', 'true')
      const started = page.waitForRequest(isPatch)
      await page.getByRole('option', { name: edit.option, exact: true }).click()
      expect((await started).postDataJSON()).toMatchObject({ estimate: edit.value, expectedVersion: version })
      await expect(estimate).toHaveAttribute('aria-expanded', 'false')
      await expect(estimate).toHaveText(edit.display)

      const finished = page.waitForResponse(response => isPatch(response.request()) && response.status() !== 503)
      const refused = edit.status === 200
        ? page.waitForResponse(response => isPatch(response.request()) && response.status() === 503)
        : undefined
      release()
      if (refused) {
        await refused
        await expect(estimate).toHaveText(edit.display)
      }
      const response = await finished
      expect(response.status()).toBe(edit.status)
      if (response.ok()) {
        expect(patches).toEqual([patches[0], patches[0]])
        const committed = await response.json() as Issue
        expect(committed).toMatchObject({ estimate: 0, version: version + 1 })
        version = committed.version
      } else {
        await expect(page.getByText('Could not update issue', { exact: true })).toBeVisible()
      }
      await expect(estimate).toHaveText('0 Points')
    } finally {
      release()
      await page.unroute(matchesIssue)
    }
  }

  await page.reload()
  await expect(estimate).toHaveText('0 Points')
  expect(pageErrors).toEqual([])
})
