import { expect, type Locator } from '@playwright/test'
import type { FlowDocument, Issue, Project } from '../src/types/flow'
import { issuePath, projectPath } from '../src/lib/app-routes'
import { setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'

const heading = 'Goals'
const paragraph = 'Write the goals here.'
const markdown = `# ${heading}\n\n${paragraph}`

test.use({ viewport: { width: 1440, height: 900 } })
test.beforeEach(async ({ page, workspaceKey }) => {
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
})

async function expectDescription(editor: Locator) {
  await expect(editor.getByRole('heading', { name: heading, exact: true })).toHaveCount(1)
  await expect(editor.locator('p').filter({ hasText: paragraph })).toHaveCount(1)
}

test('creates a team document from a template with a single body', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  const template = await request.post('/api/document-templates', {
    headers, data: { name: 'Document kickoff', teamId: '', title: 'Kickoff notes', content: markdown },
  })
  expect(template.status()).toBe(201)
  const blank = await request.post('/api/documents', { headers, data: { title: '', teamIds: [team.id] } })
  expect(blank.status()).toBe(201)
  await page.goto(`/${workspaceKey}/document/${(await blank.json() as FlowDocument).slugId}`)
  await expect(page.getByRole('button', { name: 'Template', exact: true })).toBeVisible()
  await page.keyboard.press('ControlOrMeta+k')
  const search = page.getByRole('combobox', { name: 'Command menu', exact: true })
  const dialog = page.getByRole('dialog').filter({ has: search })
  await search.fill('Create new document from template')
  await dialog.getByRole('option', { name: /^Create new document from template/ }).click()
  await dialog.getByRole('option', { name: 'Document kickoff' }).click()
  const created = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/documents')
  await dialog.getByRole('option', { name: team.name, exact: true }).click()
  const response = await created
  expect(response.status()).toBe(201)
  const doc = await response.json() as FlowDocument
  expect(doc.contentState).toBeFalsy()
  await expect(page).toHaveURL(`/${workspaceKey}/document/${doc.slugId}`)
  const editor = page.getByRole('textbox', { name: 'Document content', exact: true })
  await expectDescription(editor)
  await page.reload()
  await expectDescription(editor)
})

test('creates an issue with one copy of its template description', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  const template = await request.post('/api/issue-templates', {
    headers, data: { name: 'Issue kickoff', title: 'Plan the kickoff', body: markdown },
  })
  expect(template.status()).toBe(201)
  await page.goto(`/${workspaceKey}/team/${team.key}/all`)
  const header = page.locator('[data-content-view-header]')
  await header.getByRole('button', { name: 'New issue', exact: true }).click()
  const dialog = page.getByRole('dialog').filter({ has: page.getByRole('heading', { name: 'New issue', exact: true }) })
  await dialog.getByRole('combobox', { name: 'Choose a template', exact: true }).click()
  await page.getByRole('option', { name: 'Issue kickoff', exact: true }).click()
  await expectDescription(dialog.getByRole('textbox', { name: 'Issue description', exact: true }))
  const created = page.waitForResponse(response => response.request().method() === 'POST' && /^\/api\/(issue-records|issues)$/.test(new URL(response.url()).pathname))
  await dialog.getByRole('button', { name: 'Create issue', exact: true }).click()
  const response = await created
  expect(response.status()).toBe(201)
  const issue = await response.json() as Issue
  expect(issue.documentContent?.contentState).toBeTruthy()
  await page.goto(issuePath(workspaceKey, issue))
  await expectDescription(page.getByRole('textbox', { name: 'Issue description', exact: true }))
})

test('creates a project with one copy of its template description', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
  const template = await request.post('/api/project-templates', {
    headers, data: { name: 'Project kickoff', projectName: 'Kickoff project', teamIds: [team.id], description: markdown },
  })
  expect(template.status()).toBe(201)
  await page.goto(`/${workspaceKey}/projects/all?create=1`)
  const dialog = page.getByRole('dialog', { name: 'Create project', exact: true })
  await dialog.getByRole('combobox', { name: 'Apply project template', exact: true }).click()
  await page.getByRole('option', { name: 'Project kickoff', exact: true }).click()
  await expect(dialog.getByRole('textbox', { name: 'Project name', exact: true })).toHaveValue('Kickoff project')
  const created = page.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/api/projects')
  await dialog.getByRole('button', { name: 'Create project', exact: true }).click()
  const response = await created
  expect(response.status()).toBe(201)
  await page.goto(projectPath(workspaceKey, await response.json() as Project))
  await expectDescription(page.getByRole('textbox', { name: 'Project description', exact: true }))
})
