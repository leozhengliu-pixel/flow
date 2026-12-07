import { expect } from '@playwright/test'
import { acceptanceCrop } from './acceptance-fixture'
import { readLocalRow } from './local-store/fixture'
import { test } from './workspace-fixture'
import type { BootstrapData } from '../src/types/flow'

test.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, serviceWorkers: 'block' })

test('opens the workspace issue filter while a new authorization epoch rebuilds the list', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const { workspace, viewer, teams: [team], states } = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const state = states.find(state => !state.teamId && state.type === 'unstarted')!
  const targetResponse = await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name: 'Filter move destination', key: 'DST' } })
  expect(targetResponse.status()).toBe(201)
  const target = await targetResponse.json() as { id: string }
  const created = await request.post('/api/issue-records', { headers, data: { title: 'Issue before team move', teamId: team.id, stateId: state.id } })
  expect(created.status()).toBe(201)
  const issue = await created.json() as { id: string; title: string }
  const timezone = await page.evaluate(() => Intl.DateTimeFormat().resolvedOptions().timeZone)
  expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', pulseSchedule: 'never', timezone } })).ok()).toBe(true)
  await page.addInitScript(({ workspaceKey, viewerId, timezone }) => {
    sessionStorage.setItem(`flow.timezone-saved:${workspaceKey}:${viewerId}`, timezone)
  }, { workspaceKey, viewerId: viewer.id, timezone })
  await page.goto(`/${workspaceKey}/issues/all`)
  await expect(page.getByText(issue.title, { exact: true })).toBeVisible()
  let authzEpoch: string | undefined
  await expect.poll(async () => {
    const checkpoint = await readLocalRow(page, 'workspace', '_meta', workspace.id) as { authzEpoch: string; resume?: { schema: number } } | undefined
    if (checkpoint?.resume?.schema === 2) authzEpoch = checkpoint.authzEpoch
    return authzEpoch
  }).toBeTruthy()
  const trigger = page.locator('[data-filter-menu-trigger]:visible')
  const originalTrigger = await trigger.elementHandle()
  const replacementStarted = Promise.withResolvers<void>()
  const releaseReplacement = Promise.withResolvers<void>()
  await page.route(url => url.pathname === '/api/sync/records' && url.searchParams.get('mode') === 'issues', async route => {
    replacementStarted.resolve()
    await releaseReplacement.promise
    await route.continue()
  })
  const change = page.waitForResponse(async response => {
    const url = new URL(response.url())
    if (url.pathname !== '/api/sync/changes' || url.searchParams.get('mode') !== 'issues' || !response.ok()) return false
    const answer = await response.json() as { authzEpoch: string; resyncRequired: boolean }
    return answer.resyncRequired && answer.authzEpoch !== authzEpoch
  })
  void change.catch(() => undefined)
  const updatedTitle = 'Issue in the destination team'
  const field = '[data-variant="root"] [data-value="Team"]'

  try {
    expect((await request.patch(`/api/issues/${issue.id}`, { headers, data: { title: updatedTitle, teamId: target.id, stateId: state.id } })).ok()).toBe(true)
    await page.evaluate(() => window.dispatchEvent(new Event('focus')))
    await change
    await replacementStarted.promise
    await expect(page.getByText(issue.title, { exact: true })).toHaveCount(0)
    expect(await originalTrigger.evaluate(element => element.isConnected)).toBe(true)
    await originalTrigger.evaluate((element, selector) => {
      element.addEventListener('pointerdown', event => {
        const observeFrame = () => {
          const row = document.querySelector(selector)
          if (row?.checkVisibility({ opacityProperty: true, visibilityProperty: true })) {
            performance.measure('issue-filter-feedback', { start: event.timeStamp })
          } else if (performance.now() - event.timeStamp < 300) requestAnimationFrame(observeFrame)
        }
        requestAnimationFrame(observeFrame)
      }, { capture: true, once: true })
    }, field)
    await originalTrigger.tap({ timeout: 300 })
    const feedback = await page.waitForFunction(() => performance.getEntriesByName('issue-filter-feedback')[0]?.duration, undefined, { timeout: 300 })
    const feedbackMs = await feedback.jsonValue()
    expect(feedbackMs).toBeLessThan(300)
    expect(await page.locator(field).getAttribute('aria-disabled')).toBe('true')
    test.info().annotations.push({ type: 'filter feedback', description: `${feedbackMs?.toFixed(1)} ms` })
    await acceptanceCrop(page.locator('[data-variant="root"]'), 'workspace-issue-filter-refreshing')
  } finally {
    releaseReplacement.resolve()
  }

  await expect(page.getByText(updatedTitle, { exact: true })).toBeVisible()
  await expect(page.locator(field)).toHaveAttribute('aria-disabled', 'false')
  expect(await originalTrigger.evaluate(element => element.isConnected)).toBe(true)
  await page.locator(field).tap()
  await page.getByRole('option', { name: 'Filter move destination' }).tap()
  await expect(page.getByText(updatedTitle, { exact: true })).toBeVisible()
})
