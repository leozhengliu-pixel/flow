import { expect, type APIRequestContext, type Page } from '@playwright/test'
import { writeFileSync } from 'node:fs'
import { test } from './workspace-fixture'
import type { BootstrapData, Cycle, Issue } from '../src/types/flow'

test.skip(({ isMobile }) => isMobile, 'Desktop cycles')
test.use({ viewport: { width: 1440, height: 900 }, colorScheme: 'light' })

const DAY = 86_400_000
const isoDay = (time: number) => new Date(time).toISOString().slice(0, 10)

type Seed = { team: BootstrapData['teams'][number]; current: Cycle; upcoming: Cycle[]; issues: Record<string, Issue>; headers: Record<string, string> }

/**
 * The cycle measured in the reference: a team with 1–5 point estimates ("Count unestimated
 * issues" on), 2 week cycles with a 2 week cooldown and 2 upcoming cycles, and these issues in
 * its current cycle. The reference reads Scope 18, Started 4 • 22%, Completed 6 • 33%, 60% of
 * capacity and "39% of 18" for the one assignee row: the canceled issue is left out, the sub-issue
 * counts next to its parent and unestimated issues count 1 point.
 */
async function seedReferenceCycle(request: APIRequestContext, workspaceKey: string, cooldownWeeks = 2): Promise<Seed> {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const team = data.teams[0]
  expect((await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { estimateType: 'flow', timezone: 'Etc/UTC' } })).ok()).toBeTruthy()
  expect((await request.patch(`/api/teams/${team.id}/cycle-settings`, { headers, data: { enabled: true, autoCreate: true, autoMigrate: true, durationWeeks: 2, cooldownWeeks, upcomingCount: 2 } })).ok()).toBeTruthy()
  const planned = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  expect(planned.cycles.filter(cycle => cycle.teamId === team.id).map(cycle => cycle.status)).toEqual(['upcoming', 'upcoming'])
  const first = planned.cycles.find(cycle => cycle.teamId === team.id && cycle.number === 1)!
  expect((await request.patch(`/api/teams/${team.id}/cycle-settings`, { headers, data: { upcomingCount: 3 } })).ok()).toBeTruthy()
  expect((await request.post(`/api/cycles/${first.id}/start`, { headers })).ok()).toBeTruthy()
  expect((await request.patch(`/api/teams/${team.id}/cycle-settings`, { headers, data: { upcomingCount: 2 } })).ok()).toBeTruthy()
  const boot = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const current = boot.cycles.find(cycle => cycle.teamId === team.id && cycle.status === 'current')!
  const upcoming = boot.cycles.filter(cycle => cycle.teamId === team.id && cycle.status === 'upcoming').sort((a, b) => a.startsAt.localeCompare(b.startsAt))
  const state = (type: string) => boot.states.find(item => item.type === type && (!item.teamId || item.teamId === team.id))!
  const issues: Record<string, Issue> = {}
  const create = async (key: string, type: string, estimate?: number, parentId?: string) => {
    const response = await request.post('/api/issues', { headers, data: { title: `[cycle] ${key}`, teamId: team.id, stateId: state(type).id, estimate, cycleId: current.id, parentId } })
    expect(response.status()).toBe(201)
    issues[key] = await response.json() as Issue
  }
  await create('todo-none', 'unstarted')
  await create('todo-1', 'unstarted', 1)
  await create('doing-3', 'started', 3)
  await create('doing-none', 'started')
  await create('done-5', 'completed', 5)
  await create('canceled-2', 'canceled', 2)
  await create('todo-4', 'unstarted', 4)
  await create('done-none', 'completed')
  await create('sub-2', 'unstarted', 2, issues['doing-3'].id)
  return { team, current, upcoming, issues, headers }
}

const box = async (page: Page, selector: string) => page.locator(selector).first().evaluate(element => {
  const rect = element.getBoundingClientRect(), style = getComputedStyle(element)
  return { x: rect.x, y: rect.y, w: rect.width, h: rect.height, fontSize: style.fontSize, fontWeight: style.fontWeight, color: style.color, background: style.backgroundColor, padding: style.padding, gap: style.gap }
})

test('enabling cycles shows Upcoming and Planned before any cycle is current', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const team = data.teams[0]
  await page.goto(`/${workspaceKey}/settings/teams/${team.key}/cycles`)
  const enable = page.getByRole('checkbox', { name: 'Enable cycles', exact: true })
  await expect(enable).not.toBeChecked()
  const saved = page.waitForResponse(response => response.request().method() === 'PATCH' && response.url().endsWith(`/api/teams/${team.id}/cycle-settings`))
  await enable.click()
  expect((await saved).ok()).toBeTruthy()
  await page.goto(`/${workspaceKey}/team/${team.key}/cycles`)
  const first = page.getByTestId('cycle-timeline-1')
  await expect(first.locator('.cycle-timeline-status')).toHaveText('Upcoming')
  await expect(page.getByTestId('cycle-timeline-2').locator('.cycle-timeline-status')).toHaveText('Planned')
  await expect(page.locator('[data-current="true"]')).toHaveCount(0)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/cycle-first-upcoming.png`, animations: 'disabled' })
})

test('reads the cycle figures as the reference does: canceled issues out, sub-issues and unestimated issues in', async ({ page, request, workspaceKey }) => {
  const { team, current, upcoming } = await seedReferenceCycle(request, workspaceKey)
  await page.goto(`/${workspaceKey}/team/${team.key}/cycles`)
  const card = page.getByTestId(`cycle-timeline-${current.number}`)
  const legend = card.locator('.cycle-timeline-metric')
  await expect(card.locator('.cycle-timeline-status')).toHaveText('Current')
  await expect(card.locator('.cycle-timeline-metric strong').first()).not.toHaveText('-')
  if (process.env.FLOW_CYCLE_MEASURE) {
    await page.waitForTimeout(1_000)
    const measured: Record<string, unknown> = {}
    for (const [name, selector] of Object.entries({
      row: `[data-testid="cycle-timeline-${current.number}"]`, icon: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-icon`,
      title: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-title`, status: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-status`,
      ring: `[data-testid="cycle-timeline-${current.number}"] .cycle-capacity-ring`, capacityValue: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-capacity b`,
      capacityLabel: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-capacity em`, scopeValue: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-scope b`,
      scopeLabel: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-scope em`, date: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-date`,
      chart: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-chart`, legend: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-metrics`,
      legendScope: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-metric.is-scope`, legendStarted: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-metric.is-started`,
      legendLabel: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-metric-label`, legendValue: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-metric strong`,
      legendPercent: `[data-testid="cycle-timeline-${current.number}"] .cycle-timeline-percent`, cooldown: '.flow-cycle-cooldown', cooldownText: '.flow-cycle-cooldown span',
      breadcrumbTeam: '.cycle-team-breadcrumb__label span', breadcrumbTitle: '.flow-cycles-header h1',
      sidebarCycles: 'nav a[href$="/cycles"]', sidebarCurrent: 'nav a[href$="/cycle/current"], nav a[href*="/cycle/"][href$="current"]',
    })) {
      if (await page.locator(selector).count()) measured[name] = await box(page, selector)
    }
    measured.text = { scope: await card.locator('.cycle-timeline-scope').textContent(), capacity: await card.locator('.cycle-timeline-capacity').textContent(), legend: await card.locator('.cycle-timeline-metric').allTextContents() }
    writeFileSync(process.env.FLOW_CYCLE_MEASURE, JSON.stringify(measured, null, 2))
  }
  await expect(card.locator('.cycle-timeline-scope')).toHaveText('18 scope')
  await expect(card.locator('.cycle-timeline-capacity')).toHaveText('60% of capacity')
  await expect(card.locator('.cycle-timeline-metric')).toHaveText(['Scope18', 'Started4•22%', 'Completed6•33%'])
  // Geometry measured in the reference at 1440×900: a cooldown row is 48px from the cycle above to
  // the cycle below; the scope icon is centred on the 70px heading row; the legend's Started and
  // Completed rows carry a 1px rule on top; a planned cycle's icon is only the dotted ring.
  const cooldown = page.locator('.flow-cycle-cooldown').first()
  const cooldownBox = (await cooldown.boundingBox())!
  expect(cooldownBox.height).toBe(48)
  const below = (await cooldown.locator('xpath=following-sibling::*[1]').boundingBox())!
  expect(below.y - cooldownBox.y).toBe(48)
  const cardBox = (await card.boundingBox())!
  const scopeIcon = (await card.locator('.cycle-timeline-scope svg').boundingBox())!
  expect(scopeIcon.y - cardBox.y).toBe(28)
  await expect(legend.first()).toHaveCSS('border-top-width', '0px')
  await expect(legend.nth(1)).toHaveCSS('border-top-width', '1px')
  await expect(legend.nth(2)).toHaveCSS('border-top-width', '1px')
  expect((await legend.evaluateAll(items => items.map(item => item.getBoundingClientRect().height)))).toEqual([43.5, 44.5, 44.5])
  await expect(page.getByTestId(`cycle-timeline-${upcoming[1].number}`).locator('.cycle-timeline-icon circle')).toHaveCount(1)
  await expect(page.getByTestId(`cycle-timeline-${upcoming[0].number}`).locator('.cycle-timeline-icon circle')).toHaveCount(2)
  await page.goto(`/${workspaceKey}/team/${team.key}/cycle/${current.number}`)
  const panel = page.locator('.cycle-details-card')
  await expect(panel.locator('.cycle-panel-progress .cycle-stat')).toHaveText(['Scope18', 'Started4•22%', 'Completed6•33%'])
  await expect(panel.locator('.cycle-breakdown-done').first()).toHaveText('39% of')
  await expect(panel.locator('.cycle-planning-value').first()).toHaveText('18')
})

/**
 * Rollover without anyone loading the workspace. The fixture's current cycle is dated to have
 * ended yesterday (the server's clock is real, so the cycle's dates move instead of the clock) and
 * the next cycle starts today. The server's background sweep
 * completes the ended cycle, makes the next one current and moves the unfinished issues into it,
 * while the completed and canceled issues stay behind.
 */
test('rolls an ended cycle over in the background: the next cycle becomes current with the unfinished issues', async ({ page, request, workspaceKey }) => {
  test.setTimeout(150_000)
  const now = Date.now()
  const { team, current, upcoming, issues, headers } = await seedReferenceCycle(request, workspaceKey, 0)
  const next = upcoming[0]
  const patch = async (cycle: Cycle, data: Record<string, unknown>) => expect((await request.patch(`/api/cycles/${cycle.id}`, { headers, data })).ok()).toBeTruthy()
  await patch(current, { status: 'completed' })
  await patch(current, { startsAt: isoDay(now - 14 * DAY), endsAt: isoDay(now - DAY) })
  await patch(next, { startsAt: isoDay(now) })
  await patch(current, { status: 'current' })
  // Only the delivery sweep advances the cycle; the app's bootstrap simply reads its status.
  const status = async (id: string) => ((await (await request.get('/api/issue-records/bootstrap', { headers })).json()) as BootstrapData).cycles.find(cycle => cycle.id === id)?.status
  await expect.poll(() => status(current.id), { timeout: 130_000, intervals: [5_000] }).toBe('completed')
  expect(await status(next.id)).toBe('current')
  await page.goto(`/${workspaceKey}/team/${team.key}/cycles`)
  await expect(page.getByTestId(`cycle-timeline-${next.number}`).locator('.cycle-timeline-status')).toHaveText('Current', { timeout: 30_000 })
  await expect(page.getByTestId(`cycle-timeline-${current.number}`).locator('.cycle-timeline-status')).toHaveText('Completed')
  await expect(page.locator('[data-current="true"]')).toHaveCount(1)
  const cycleOf = async (key: string) => ((await (await request.get(`/api/issue-records/${issues[key].id}`, { headers })).json()) as Issue).cycleId
  for (const key of ['todo-none', 'todo-1', 'doing-3', 'doing-none', 'todo-4', 'sub-2']) expect(await cycleOf(key), key).toBe(next.id)
  for (const key of ['done-5', 'done-none', 'canceled-2']) expect(await cycleOf(key), key).toBe(current.id)
})
