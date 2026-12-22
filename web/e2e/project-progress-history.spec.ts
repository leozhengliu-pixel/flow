import { expect } from '@playwright/test'
import { test as base } from './workspace-fixture'
import type { BootstrapData, Project } from '../src/types/flow'

const test = base.extend<{ progressPreferences: void }>({
  progressPreferences: [async ({ request, workspaceKey, isMobile }, run) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const settings = await request.get('/api/account/settings', { headers })
    expect(settings.ok()).toBe(true)
    const { language, interfaceTheme } = await settings.json()
    const save = (data: { language: string; interfaceTheme: string }) => request.patch('/api/account/settings', { headers, data })
    expect((await save({ language: isMobile ? 'zh-CN' : 'en-US', interfaceTheme: isMobile ? 'Dark' : 'Light' })).ok()).toBe(true)
    try {
      await run()
    } finally {
      expect((await save({ language, interfaceTheme })).ok()).toBe(true)
    }
  }, { auto: true }],
})

test('loads project progress separately and keeps the overview usable when history fails', async ({ page, request, workspaceKey, isMobile }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const bootstrap = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const teamId = bootstrap.teams[0].id
  const date = (offset: number) => new Date(Date.now() + offset * 86400_000).toISOString().slice(0, 10)
  const startDate = date(-35)
  const create = await request.post('/api/projects', { headers, data: {
    name: isMobile ? '交付' : 'Project progress history and delivery milestones',
    teamIds: [teamId], startDate, targetDate: date(21), statusId: 'ps_progress',
  } })
  expect(create.status()).toBe(201)
  const project = await create.json() as Project
  const states = await (await request.get(`/api/teams/${teamId}/states`, { headers })).json() as BootstrapData['states']
  for (const type of ['started', 'completed']) {
    const issue = await request.post('/api/issues', { headers, data: {
      title: `Progress history ${type}`, teamId, projectId: project.id, stateId: states.find(state => state.type === type)?.id,
    } })
    expect(issue.status()).toBe(201)
  }
  const path = `/api/projects/${project.id}/progress-history`
  // The server adds issue edits to the history shortly after they commit.
  await expect.poll(async () => {
    const history = await request.get(`${path}?from=${startDate}`, { headers })
    expect(history.ok()).toBe(true)
    return (await history.json()).scopeHistory.at(-1)?.scopeCount
  }).toBe(2)

  await page.setViewportSize(isMobile ? { width: 390, height: 844 } : { width: 1440, height: 900 })
  await page.emulateMedia({ colorScheme: isMobile ? 'dark' : 'light' })
  let releaseResponse!: () => void
  const ready = new Promise<void>(resolve => { releaseResponse = resolve })
  let fail = false
  await page.route(`**${path}?*`, async route => {
    await ready
    if (fail) await route.fulfill({ status: 503, json: { error: 'History unavailable' } })
    else await route.continue()
  })
  const progress = page.locator('.project-details-sidebar__progress')
  const chart = progress.getByRole('img')
  const shot = async (state: string) => {
    if (process.env.FLOW_CI_SHOTS) await progress.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/project-progress-${isMobile ? 'phone' : 'desktop'}-${state}.png`, animations: 'disabled' })
  }
  await page.goto(`/${workspaceKey}/project/${project.slugId}/overview`)
  try {
    await expect(progress.getByRole('status')).toHaveText(isMobile ? '正在加载进度历史…' : 'Loading progress history…')
    await expect(chart).toHaveCount(0)
    await shot('loading')
  } finally {
    releaseResponse()
  }
  await expect(chart).toBeVisible()
  await expect(chart.locator('path').first()).toBeVisible()
  await expect(progress.getByRole('status')).toHaveCount(0)
  await shot('ready')
  if (!isMobile) {
    await chart.hover()
    await expect(progress.locator('.project-details-sidebar__chart-tooltip')).toBeVisible()
    await shot('hover')
  }

  if (isMobile) await page.setViewportSize({ width: 375, height: 667 })
  await expect.poll(() => chart.evaluate(svg => {
    const { left, right } = svg.getBoundingClientRect()
    return Array.from(svg.querySelectorAll('text'), tick => tick.getBoundingClientRect())
      .every(tick => tick.left >= left - 1 && tick.right <= right + 1 && tick.right <= window.innerWidth)
  })).toBe(true)
  if (isMobile) await shot('ready-375')

  fail = true
  await page.reload()
  await expect(progress.getByRole('status')).toHaveText(isMobile ? '无法加载进度历史' : 'Could not load progress history')
  await expect(chart).toHaveCount(0)
  await expect(progress.getByRole('tab').last()).toBeEnabled()
  await progress.getByRole('tab').last().click()
  await expect(progress.getByRole('tab').last()).toHaveAttribute('aria-selected', 'true')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(isMobile ? 375 : 1440)
  await shot('error')

  const toggle = page.getByRole('button', { name: isMobile ? /(?:收起|展开)进度部分/ : /(?:Collapse|Expand) progress section/ })
  fail = false
  await toggle.focus()
  await page.keyboard.press('Enter')
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await page.keyboard.press('Enter')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(chart).toBeVisible()
})
