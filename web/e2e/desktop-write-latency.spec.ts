import { expect, type Page } from '@playwright/test'
import { acceptanceCrop, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument, Issue, Project, Team } from '../src/types/flow'

const collection = /^\/api\/(issue-records|issues)$/

test('loads all sidebar triage badges together without blocking a write', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [firstTeam] } = await workspaceBootstrap(request, workspaceKey)
  const teams = [firstTeam]
  for (const [key, name] of [['AB', 'AB'], ['LONG', 'Release Readiness and Operations'], ['OPS', 'Operations']]) {
    const created = await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name, key } })
    expect(created.status()).toBe(201)
    teams.push(await created.json() as Team)
  }
  const triageTeams = teams.slice(1)
  for (const team of triageTeams) {
    expect((await request.patch(`/api/teams/${team.id}/settings`, { headers, data: { triageEnabled: true } })).ok()).toBe(true)
  }
  const team = triageTeams[0]
  const state = await request.post(`/api/teams/${team.id}/states`, { headers, data: { name: 'Incoming', type: 'backlog' } })
  expect(state.status()).toBe(201)
  const { id: stateId } = await state.json() as { id: string }
  const created = await request.post('/api/issue-records', { headers, data: { title: 'Ready for triage', teamId: team.id, stateId } })
  expect(created.status()).toBe(201)

  const release = Promise.withResolvers<void>()
  const counts: URL[] = []
  const countRequest = (url: URL) => url.pathname === '/api/issue-records/groups' && url.searchParams.get('groupBy') === 'team'
  page.on('request', req => {
    const url = new URL(req.url())
    if (countRequest(url) || (url.pathname === '/api/issue-records' && url.searchParams.get('limit') === '1' && url.searchParams.get('includeTotal') === 'true')) counts.push(url)
  })
  await page.route(countRequest, async route => {
    await release.promise
    await route.continue()
  })
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  const grouped = page.waitForRequest(req => countRequest(new URL(req.url())))
  void grouped.catch(() => undefined)
  await page.goto(`/${workspaceKey}/team/${firstTeam.key}/overview`)
  try {
    await grouped
    expect(counts).toHaveLength(1)
    expect(counts[0].searchParams.get('teamId')?.split(',').sort()).toEqual(triageTeams.map(item => item.id).sort())
    await page.getByRole('button', { name: 'Create new issue', exact: true }).click()
    const dialog = page.locator('[role="dialog"]:has(.title-editor)')
    await dialog.locator('.title-editor[contenteditable=true]').fill('Create while counts are pending')
    const committed = page.waitForResponse(response => response.request().method() === 'POST' && collection.test(new URL(response.url()).pathname))
    await dialog.getByRole('button', { name: 'Create issue', exact: true }).click()
    expect((await committed).status()).toBe(201)
    await expect(page.locator('.issue-breadcrumb')).toContainText('Create while counts are pending')
    expect(counts.every(countRequest)).toBe(true)
  } finally {
    release.resolve()
  }
  const triage = page.locator(`a[href="/${workspaceKey}/team/${team.key}/triage"]`)
  await expect(triage.locator('.nav-count')).toHaveText('1')
  await acceptanceCrop(triage, 'grouped-triage-count')
})

test('applies a document create and an issue title commit across two tabs', async ({ context, page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  const documentsPath = `/${workspaceKey}/team/${team.key}/documents`
  const observer = await context.newPage()
  const create = (tab: Page) => tab.getByRole('button', { name: /^(New document|Create document)$/ }).first()
  await observer.goto(documentsPath)
  await expect(create(observer)).toBeVisible()
  await page.goto(documentsPath)
  const documentResponse = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/documents')
  await create(page).click()
  const committed = await documentResponse
  expect(committed.status()).toBe(201)
  const document = await committed.json() as FlowDocument
  const documentPath = `/${workspaceKey}/document/${document.slugId}`
  await expect(page).toHaveURL(documentPath)
  await expect(page.locator('.document-title')).toBeEditable()
  await expect(observer.locator(`a[href="${documentPath}"]`).first()).toBeVisible()
  await expect(observer).toHaveURL(documentsPath)

  const created = await request.post('/api/issue-records', { headers, data: { title: 'Before edit', teamId: team.id } })
  expect(created.status()).toBe(201)
  const issue = await created.json() as Issue
  const issuePath = `/${workspaceKey}/issue/${issue.identifier}`
  const breadcrumb = (tab: Page) => tab.locator('.issue-breadcrumb')
  await observer.goto(issuePath)
  await expect(breadcrumb(observer)).toContainText(issue.title)
  await page.goto(issuePath)
  await expect(breadcrumb(page)).toContainText(issue.title)
  const title = page.locator('[contenteditable=true][aria-label="Issue title"]').first()
  await title.fill('Committed in the other tab')
  const patch = page.waitForResponse(response => response.request().method() === 'PATCH' && new URL(response.url()).pathname === `/api/issue-records/${issue.id}`)
  await title.press('Enter')
  const updated = await patch
  expect(updated.ok()).toBe(true)
  expect((await updated.json() as Issue).version).toBeGreaterThan(issue.version)
  await expect(breadcrumb(observer)).toContainText('Committed in the other tab')

  const stale = await request.patch(`/api/issue-records/${issue.id}`, { headers, data: { title: 'Stale edit', expectedVersion: issue.version } })
  expect(stale.status()).toBe(409)
  await expect(breadcrumb(page)).toContainText('Committed in the other tab')
  await expect(breadcrumb(observer)).toContainText('Committed in the other tab')

  const release = Promise.withResolvers<void>()
  await page.route(url => url.pathname === `/api/issue-records/${issue.id}`, async route => {
    if (route.request().method() !== 'PATCH') return route.continue()
    await release.promise
    await route.fulfill({ status: 422, json: { error: 'Fixture rejected the write' } })
  })
  const refused = page.waitForResponse(response => response.request().method() === 'PATCH' && response.status() === 422)
  void refused.catch(() => undefined)
  try {
    await title.fill('Title that fails to save')
    await title.press('Enter')
    await expect(breadcrumb(page)).toContainText('Title that fails to save')
  } finally {
    release.resolve()
  }
  await refused
  await expect(breadcrumb(page)).toContainText('Committed in the other tab')
  await expect(breadcrumb(observer)).toContainText('Committed in the other tab')
})

test('shows a newly linked document in another tab on the project overview', async ({ context, page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  const created = await request.post('/api/projects', { headers, data: { name: 'Project with documents', teamIds: [team.id] } })
  expect(created.status()).toBe(201)
  const project = await created.json() as Project
  const overviewPath = `/${workspaceKey}/project/${project.slugId}/overview`
  const observer = await context.newPage()
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  const add = (tab: Page) => tab.getByRole('button', { name: /Add document or link/ })
  await observer.goto(overviewPath)
  await expect(add(observer)).toBeVisible()
  await page.goto(overviewPath)
  await add(page).click()

  const documentResponse = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/documents')
  await page.getByRole('menuitem', { name: /Create new document/ }).click()
  const committed = await documentResponse
  expect(committed.status()).toBe(201)
  const document = await committed.json() as FlowDocument
  expect(document.projectIds).toContain(project.id)
  const documentPath = `/${workspaceKey}/document/${document.slugId}`
  await expect(page).toHaveURL(documentPath)
  await expect(page.locator('.document-title')).toBeEditable()
  await expect(observer.locator(`.project-overview__resources a[href="${documentPath}"]`)).toBeVisible()
  await expect(observer).toHaveURL(overviewPath)
})

test('confirms a new project without reading back empty dependencies', async ({ page, request, workspaceKey }) => {
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  await page.goto(`/${workspaceKey}/team/${team.key}/documents`)
  await expect(page.getByRole('button', { name: 'New document', exact: true }).first()).toBeVisible()
  const name = 'Launch readiness'
  const dialog = page.getByRole('dialog', { name: 'Create project', exact: true })
  const refresh = Promise.withResolvers<void>()
  const manifest = (surface: string) => (url: URL) => url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === surface
  await page.route(manifest('resource-window'), async route => {
    await refresh.promise
    await route.continue()
  })
  await page.route(manifest('projects-page'), async route => {
    await refresh.promise
    await route.continue()
  })
  // Hold the sequence clock while the server advances the directory head.
  await page.clock.setFixedTime(new Date())
  try {
    await page.keyboard.press('n')
    const document = await request.post('/api/documents', { headers: workspaceHeaders(workspaceKey), data: { title: 'Directory refresh', teamIds: [team.id] } })
    expect(document.status()).toBe(201)
    await expect(page.locator('.flow-startup')).toBeVisible()
    await page.keyboard.press('p')
    await expect(page).toHaveURL(`/${workspaceKey}/projects/all?create=1`)
    await expect(dialog).toBeHidden()
  } finally {
    refresh.resolve()
  }
  await dialog.getByRole('textbox', { name: 'Project name', exact: true }).fill(name)
  const relations: string[] = []
  page.on('request', req => {
    const path = new URL(req.url()).pathname
    if (req.method() === 'GET' && /^\/api\/projects\/[^/]+\/relations$/.test(path)) relations.push(path)
  })
  const release = Promise.withResolvers<void>()
  await page.route(url => url.pathname === '/api/projects', async route => {
    if (route.request().method() === 'POST') await release.promise
    await route.continue()
  })
  const submit = dialog.getByRole('button', { name: 'Create project', exact: true })
  const toast = page.locator('[data-flow-toast][data-kind="success"]').filter({ hasText: name })
  const committed = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/projects')
  void committed.catch(() => undefined)
  try {
    await submit.click()
    const creating = dialog.getByRole('button', { name: 'Creating\u2026', exact: true })
    await expect(creating).toBeDisabled()
    await expect(toast).toBeHidden()
    await acceptanceCrop(creating, 'project-create-submitting')
  } finally {
    release.resolve()
  }
  const response = await committed
  expect(response.status()).toBe(201)
  const project = await response.json() as Project
  expect(project.name).toBe(name)
  await expect(toast).toBeVisible()
  await acceptanceCrop(toast, 'project-create-committed')
  await expect(page).toHaveURL(url => url.pathname === `/${workspaceKey}/projects/all` && !url.searchParams.has('create'))
  await expect(dialog).toBeHidden()
  expect(relations).not.toContain(`/api/projects/${project.id}/relations`)
})
