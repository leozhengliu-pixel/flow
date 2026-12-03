import { expect } from '@playwright/test'
import { readFile } from 'node:fs/promises'
import { test } from './workspace-fixture'
import { seedFixtureIssues } from './issue-list-fixture'
import type { BootstrapData, Issue, Project, SavedView } from '../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })

test('issue navigation follows server cursors across pages and status groups', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const bootstrap = await request.get('/api/issue-records/bootstrap', { headers })
  expect(bootstrap.ok()).toBe(true)
  const data = await bootstrap.json() as BootstrapData
  expect(data.issueCollectionPaged).toBe(true)
  expect(data.issues).toEqual([])
  const team = data.teams[0]
  const backlog = data.states.find(state => state.type === 'backlog')!
  const started = data.states.find(state => state.type === 'started')!
  const earlier = await seedFixtureIssues(request, workspaceKey, team.id, ['First in progress', 'Second in progress', 'Third in progress'], { stateId: started.id })
  const [later] = await seedFixtureIssues(request, workspaceKey, team.id, ['In backlog'], { stateId: backlog.id })
  // Exercise the real cursor API with short pages so both boundaries are on screen.
  await page.route('**/api/issue-records?*', route => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('limit') !== '100') return route.continue()
    url.searchParams.set('limit', '2')
    return route.continue({ url: url.toString() })
  })
  await page.goto(`/${workspaceKey}/team/${team.key}/all`)
  const rows = page.locator('[data-issue-row-id]')
  await expect(rows).toHaveCount(4)
  const ids = await rows.evaluateAll(elements => elements.map(element => element.getAttribute('data-issue-row-id')))
  expect(ids.slice(0, 3).sort()).toEqual(earlier.map(issue => issue.id).sort())
  expect(ids[3]).toBe(later.id)
  await rows.nth(1).locator('[data-row-title]').click()
  const sequence = page.getByRole('group', { name: 'Issue navigation' })
  await expect(sequence).toContainText('2 / 4')
  await page.keyboard.press('j')
  await expect(sequence).toContainText('3 / 4')
  await sequence.getByRole('button', { name: 'Navigate down' }).click()
  await expect(sequence).toContainText('4 / 4')
  await expect(sequence.getByRole('button', { name: 'Navigate down' })).toBeDisabled()
  await page.keyboard.press('k')
  await expect(sequence).toContainText('3 / 4')
})

test('My issues can show unmatched relatives in the nested list', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const response = await request.get('/api/issue-records/bootstrap', { headers })
  expect(response.ok()).toBe(true)
  const data = await response.json() as BootstrapData
  const teamId = data.teams[0].id
  const stateId = data.states.find(state => state.type === 'started')!.id
  const create = async (title: string, fields: { parentId?: string; assigneeId?: string } = {}) => {
    const created = await request.post('/api/issues', { headers, data: { title, teamId, stateId, ...fields } })
    expect(created.status()).toBe(201)
    return created.json() as Promise<Issue>
  }
  const parent = await create('Unassigned parent')
  const assigned = await create('Assigned child', { parentId: parent.id, assigneeId: data.viewer.id })
  const child = await create('Unassigned grandchild', { parentId: assigned.id })
  const grandchild = await create('Unassigned leaf', { parentId: child.id })
  const outside = await create('Unrelated unassigned issue', { parentId: parent.id })

  await page.goto(`/${workspaceKey}/my-issues/assigned`)
  const row = (id: string) => page.locator(`[data-issue-row-id="${id}"]`)
  await expect(row(parent.id)).toBeVisible()
  await expect(row(assigned.id)).toHaveAttribute('data-nested', 'true')
  await expect(row(grandchild.id)).toHaveAttribute('data-nested', 'true')
  await expect(row(outside.id)).toHaveCount(0)

  await page.getByRole('button', { name: 'Display options', exact: true }).click()
  await page.getByRole('checkbox', { name: 'Nested sub-issues', exact: true }).uncheck()
  await expect(row(assigned.id)).toBeVisible()
  await expect(row(parent.id)).toHaveCount(0)
  await expect(row(grandchild.id)).toHaveCount(0)
})

test('issue row actions load the full description before copying', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const [team] = data.teams
  const description = 'Preserve the description from the full issue record.'
  const created = await request.post('/api/issues', { headers, data: { title: 'Copy source', teamId: team.id, description } })
  expect(created.status()).toBe(201)
  const issue = await created.json() as Issue
  await page.context().grantPermissions(['clipboard-read', 'clipboard-write'])
  const detailURL = (url: URL) => url.pathname === `/api/issue-records/${issue.id}`
  let releaseRead!: () => void
  const holdRead = new Promise<void>(resolve => { releaseRead = resolve })
  await page.route(detailURL, async route => {
    await holdRead
    await route.continue()
  })
  const detailRequested = page.waitForRequest(request => detailURL(new URL(request.url())))

  await page.goto(`/${workspaceKey}/team/${team.key}/all`)
  const row = page.locator(`[data-issue-row-id="${issue.id}"]`)
  await row.click({ button: 'right' })
  const copyMenu = page.getByRole('menuitem', { name: 'Copy', exact: true })
  const copyMarkdown = page.getByRole('menuitem', { name: 'Copy issue as Markdown', exact: true })
  try {
    await detailRequested
    await copyMenu.hover()
    await expect(copyMarkdown).toBeDisabled()
    if (process.env.FLOW_LIST_SHOTS) await page.screenshot({ path: `${process.env.FLOW_LIST_SHOTS}/desktop-issue-copy-pending.png`, animations: 'disabled' })
  } finally { releaseRead() }
  await expect(copyMarkdown).toBeEnabled()
  if (process.env.FLOW_LIST_SHOTS) await page.screenshot({ path: `${process.env.FLOW_LIST_SHOTS}/desktop-issue-copy-ready.png`, animations: 'disabled' })
  await copyMarkdown.click()
  await expect.poll(() => page.evaluate(() => navigator.clipboard.readText())).toContain(description)

  await row.click({ button: 'right' })
  const copied = page.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records' && response.request().method() === 'POST')
  await page.getByRole('menuitem', { name: 'Make a copy…' }).hover()
  await page.getByRole('menuitem', { name: 'Make a copy…' }).click()
  expect((await copied).status()).toBe(201)
  expect((await (await copied).json() as Issue).description).toBe(description)
})

test('label insights and saved-view export keep the issue scope across pages', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const labelResponse = await request.post('/api/labels', { headers, data: { name: 'Export scope', resourceType: 'issue' } })
  expect(labelResponse.status()).toBe(201)
  const label = await labelResponse.json() as { id: string; name: string }
  const teamId = data.teams[0].id
  for (const [title, labelIds] of [['Inside scope one', [label.id]], ['Inside scope two', [label.id]], ['Outside scope', []]] as const) {
    const response = await request.post('/api/issues', { headers, data: { title, teamId, labelIds } })
    expect(response.status()).toBe(201)
  }
  await page.goto(`/${workspaceKey}/issue-label/${encodeURIComponent(label.name)}`)
  await expect(page.locator('[data-issue-row-id]')).toHaveCount(2)
  await page.getByRole('button', { name: /^open insights$/i }).click()
  await expect(page.getByRole('complementary', { name: 'View insights' }).locator('[aria-live="polite"]')).toHaveText('2 issues')

  const viewResponse = await request.post('/api/views', {
    headers,
    data: {
      name: 'Export scoped records', resource: 'issues', scope: 'personal', view: 'all',
      filters: [{ id: 'scoped-label', field: 'labels', fieldLabel: 'Labels', operator: 'is', value: label.id, valueLabel: label.name }],
      display: { grouping: 'none' },
    },
  })
  expect(viewResponse.status()).toBe(201)
  const view = await viewResponse.json() as SavedView
  let exportPages = 0
  await page.route('**/api/issue-records?*', route => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('limit') !== '250') return route.continue()
    exportPages++
    url.searchParams.set('limit', '1')
    return route.continue({ url: url.toString() })
  })
  await page.goto(`/${workspaceKey}/view/${view.slugId || view.id}`)
  await expect(page.locator('[data-issue-row-id]')).toHaveCount(2)
  await page.getByRole('button', { name: 'Issue view options', exact: true }).first().click()
  const download = page.waitForEvent('download')
  await page.getByRole('menuitem', { name: 'Export issues as CSV…', exact: true }).click()
  const csv = await readFile((await (await download).path())!, 'utf8')
  expect(csv).toContain('Inside scope one')
  expect(csv).toContain('Inside scope two')
  expect(csv).not.toContain('Outside scope')
  expect(exportPages).toBe(2)
})

test('project insights and deletion count all project issues on a fresh load', async ({ page, request, workspaceKey }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const data = await (await request.get('/api/issue-records/bootstrap', { headers })).json() as BootstrapData
  const teamId = data.teams[0].id
  const projectResponse = await request.post('/api/projects', { headers, data: { name: 'Paged project', teamIds: [teamId] } })
  expect(projectResponse.status()).toBe(201)
  const project = await projectResponse.json() as Project
  for (const [title, projectId] of [['Project issue one', project.id], ['Project issue two', project.id], ['Outside project', undefined]] as const) {
    const response = await request.post('/api/issues', { headers, data: { title, teamId, projectId } })
    expect(response.status()).toBe(201)
  }
  let insightPages = 0
  await page.route('**/api/issue-records?*', route => {
    const url = new URL(route.request().url())
    if (url.searchParams.get('projectId') !== project.id || url.searchParams.get('limit') !== '250') return route.continue()
    insightPages++
    url.searchParams.set('limit', '1')
    return route.continue({ url: url.toString() })
  })

  await page.goto(`/${workspaceKey}/project/${project.slugId}/overview`)
  await page.getByRole('button', { name: 'Open project insights', exact: true }).click()
  const insights = page.getByRole('complementary', { name: 'Project insights', exact: true })
  await expect(insights.locator('header strong')).toHaveText('2')
  expect(insightPages).toBe(2)
  const segment = insights.getByRole('button', { name: 'Segment', exact: true })
  await expect(segment).toHaveText('No segment')
  expect(await segment.evaluate(button => button.scrollWidth <= button.clientWidth && button.scrollHeight <= button.clientHeight)).toBe(true)
  if (process.env.FLOW_CI_SHOTS) await page.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/desktop-project-insights.png`, animations: 'disabled' })
  await segment.click()
  await page.getByRole('menuitem', { name: 'Priority', exact: true }).click()
  await expect(insights.getByRole('img', { name: 'Issues sliced by Status' }).getByLabel('No priority: 2')).toBeVisible()
  await page.getByRole('button', { name: 'Project actions', exact: true }).click()
  await page.getByRole('menuitem', { name: 'Delete', exact: true }).click()
  const dialog = page.getByRole('dialog')
  await expect(dialog).toContainText('All of its 2 issues will be archived and unassociated from the project.')
  if (process.env.FLOW_CI_SHOTS) await dialog.screenshot({ path: `${process.env.FLOW_CI_SHOTS}/desktop-project-delete.png`, animations: 'disabled' })
  await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
  await expect(dialog).toHaveCount(0)
})
