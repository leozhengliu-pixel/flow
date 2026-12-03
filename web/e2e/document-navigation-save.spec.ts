import { expect, type APIRequestContext, type Page } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, FlowDocument } from '../src/types/flow'

test.use({ viewport: { width: 1440, height: 900 } })
test.skip(({ isMobile }) => isMobile, 'Desktop breadcrumb')

async function seedDocument(request: APIRequestContext, workspaceKey: string) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const boot = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const team = boot.teams[0]
  const created = await request.post('/api/documents', { headers, data: { title: 'Navigation save', content: 'Saved body', teamIds: [team.id] } })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument
  return {
    headers, id: doc.id,
    documentPath: `/${workspaceKey}/document/${doc.slugId}`,
    documentsPath: `/${workspaceKey}/team/${team.key}/documents`,
  }
}

async function editDocument(page: Page, path: string) {
  await page.goto(path, { waitUntil: 'domcontentloaded' })
  const body = page.locator('.document-editor .ProseMirror')
  await expect(body).toHaveText('Saved body')
  await body.click()
  await page.keyboard.press('End')
  await page.keyboard.insertText(' typed')
  await expect(body).toHaveText('Saved body typed')
}

test('navigates before the server receives the last edit and persists it afterward', async ({ page, request, workspaceKey }) => {
  const { documentPath, documentsPath, id, headers } = await seedDocument(request, workspaceKey)
  let patches = 0
  page.on('request', req => { if (req.method() === 'PATCH' && new URL(req.url()).pathname === `/api/documents/${id}`) patches++ })
  let forward: (() => void) | undefined
  await page.routeWebSocket('**/api/realtime/socket?**', socket => {
    const server = socket.connectToServer()
    socket.onMessage(message => {
      if (Buffer.isBuffer(message) && message[0] === 1) forward = () => server.send(message)
      else server.send(message)
    })
  })
  await editDocument(page, documentPath)
  const start = Date.now()
  await page.getByRole('navigation', { name: 'Document breadcrumb' }).getByRole('link', { name: 'Documents' }).click()
  await expect(page).toHaveURL(new RegExp(`${documentsPath}$`))
  expect(Date.now() - start).toBeLessThan(1500)
  await expect.poll(() => forward).toBeDefined()
  forward!()
  await expect.poll(async () => {
    const result = await request.get(`/api/documents/${id}?history=summary`, { headers })
    return (await result.json()).content
  }).toBe('Saved body typed')
  expect(patches).toBe(0)
})

test('replays offline edits after leaving the document and reconnecting', async ({ page, request, workspaceKey }) => {
  const { documentPath, documentsPath, id, headers } = await seedDocument(request, workspaceKey)
  let offline = true
  await page.routeWebSocket('**/api/realtime/socket?**', socket => {
    if (offline) socket.close({ code: 1013 })
    else socket.connectToServer()
  })
  await editDocument(page, documentPath)
  await expect(page.locator('.document-editor').getByRole('alert')).toContainText('Saving…')
  await page.getByRole('navigation', { name: 'Document breadcrumb' }).getByRole('link', { name: 'Documents' }).click()
  await expect(page).toHaveURL(new RegExp(`${documentsPath}$`))
  offline = false
  await page.goto(documentPath)
  await expect(page.locator('.document-editor .ProseMirror')).toHaveText('Saved body typed')
  await expect.poll(async () => {
    const result = await request.get(`/api/documents/${id}?history=summary`, { headers })
    return (await result.json()).content
  }).toBe('Saved body typed')
  await expect(page.locator('.document-editor').getByRole('alert')).toHaveCount(0)
})
