import { expect } from '@playwright/test'
import { workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument, Project } from '../src/types/flow'

// No route mocks: the paged workspace data leaves project descriptions and
// document bodies out, and the pages read them from the record reads.
test.use({ viewport: { width: 1440, height: 900 }, colorScheme: 'light' })

const filler = Array.from({ length: 60 }, (_, index) => `Paragraph ${index + 1} of the long body.`).join('\n\n')

test('a project overview and a document open with bodies the workspace data left out', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const bootstrap = await workspaceBootstrap(request, workspaceKey)
  const teamIds = [bootstrap.teams[0].id]
  const description = `Overview opening line\n\n${filler}\n\nOverview closing line`
  const createdProject = await request.post('/api/projects', { headers, data: { name: 'Body on demand', summary: '', description, teamIds } })
  expect(createdProject.status()).toBe(201)
  const project = await createdProject.json() as Project
  const createdDocument = await request.post('/api/documents', { headers, data: { title: 'Body on demand doc', content: `Document opening line\n\n${filler}\n\nDocument closing line`, teamIds } })
  expect(createdDocument.status()).toBe(201)
  const doc = await createdDocument.json() as FlowDocument

  const workspaceReads: string[] = []
  const projectReads: string[] = []
  page.on('response', response => {
    const url = new URL(response.url())
    if (url.pathname === '/api/issue-records/bootstrap' && response.ok()) workspaceReads.push(url.search)
    if (url.pathname === `/api/projects/${project.id}` && response.request().method() === 'GET') projectReads.push(url.pathname)
  })
  const pagedBodies = page.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records/bootstrap' && response.ok())
    .then(async response => await response.text())

  await page.goto(`/${workspaceKey}/project/${project.slugId}`)
  const body = await pagedBodies
  expect(body).not.toContain('Overview closing line')
  expect(body).not.toContain('Document closing line')
  const overview = page.locator('#project-overview-description')
  await expect(overview).toContainText('Overview opening line')
  await expect(overview).toContainText('Overview closing line')
  expect(projectReads.length).toBeGreaterThan(0)

  // The document opens from the paged data with its whole body.
  await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
  await expect(page.locator('.ProseMirror').first()).toContainText('Document opening line')
  await expect(page.locator('.ProseMirror').first()).toContainText('Document closing line')

  // An edit made elsewhere reaches the open overview.
  await page.goto(`/${workspaceKey}/project/${project.slugId}`)
  await expect(overview).toContainText('Overview closing line')
  const patched = await request.patch(`/api/projects/${project.id}`, { headers, data: { description: `${description}\n\nAdded by another session` } })
  expect(patched.status()).toBe(200)
  await expect(overview).toContainText('Added by another session', { timeout: 15_000 })
  expect(workspaceReads.length).toBeGreaterThan(0)
})
