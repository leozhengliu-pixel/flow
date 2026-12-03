import { expect } from '@playwright/test'
import { workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument } from '../src/types/flow'

// No route mocks: the document page against the real API (updatedBy, GET/PATCH /documents/{id}/access, GET /document-templates).
test.use({ viewport: { width: 1440, height: 900 }, colorScheme: 'light' })

test('the meta line, Share popover and template list work against the real API', async ({ page, request, workspaceKey }) => {
  const headers = workspaceHeaders(workspaceKey)
  const bootstrap = await workspaceBootstrap(request, workspaceKey)
  const team = bootstrap.teams[0]
  const viewer = bootstrap.viewer

  // Last edit: the create and edit responses carry updatedBy with the contract's fields.
  const created = await request.post('/api/documents', { headers, data: { title: 'Real API check', content: 'Body text.', teamIds: [team.id] } })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument & { updatedBy?: { id: string; name: string; displayName?: string } }
  expect(doc.updatedBy).toMatchObject({ id: viewer.id })
  expect(typeof doc.updatedBy?.name).toBe('string')
  const edited = await request.patch(`/api/documents/${doc.id}`, { headers, data: { title: 'Real API check edited' } })
  expect(edited.status()).toBe(200)
  expect((await edited.json()).updatedBy).toMatchObject({ id: viewer.id })

  // Access: the documented shape.
  const accessResponse = await request.get(`/api/documents/${doc.id}/access`, { headers })
  expect(accessResponse.status()).toBe(200)
  const access = await accessResponse.json()
  expect(Object.keys(access).sort()).toEqual(expect.arrayContaining(['canManage', 'canRestrict', 'documentId', 'level', 'path', 'permissions', 'teamIds', 'viewerRole']))
  expect(access).toMatchObject({ documentId: doc.id, level: 'team', viewerRole: 'owner', canManage: true, canRestrict: true, teamIds: [team.id] })
  expect(access.permissions.length).toBeGreaterThan(0)
  for (const grant of access.permissions) expect(Object.keys(grant)).toEqual(expect.arrayContaining(['id', 'documentId', 'subjectType', 'subjectId', 'role']))

  // Templates: the compact picker array.
  const templates = await request.get(`/api/document-templates?teamId=${team.id}`, { headers })
  expect(templates.status()).toBe(200)
  expect(Array.isArray(await templates.json())).toBe(true)

  await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
  const trigger = page.locator('.document-meta-trigger')
  await expect(trigger).toBeVisible()
  await expect(trigger).toContainText(/Updated|更新于/)
  await expect(trigger.locator('[data-user-avatar]')).toHaveCount(1)
  await trigger.click()
  const popover = page.locator('.document-meta-popover')
  await expect(popover).toContainText(viewer.displayName || viewer.name)
  await page.keyboard.press('Escape')

  // Share: the button shows because the endpoint answers, and a role change goes through PATCH.
  const share = page.getByRole('button', { name: 'Share', exact: true })
  await expect(share).toBeVisible()
  await share.click()
  const dialog = page.getByRole('dialog', { name: 'Share' })
  const select = dialog.getByRole('combobox', { name: /Everyone in/ }).first()
  await expect(select).toContainText('Edit')
  await select.click()
  await page.getByRole('option', { name: 'View', exact: true }).click()
  await expect(select).toContainText('View')
  await expect.poll(async () => (await (await request.get(`/api/documents/${doc.id}/access`, { headers })).json()).role).toBe('viewer')
  await page.reload()
  await share.click()
  await expect(select).toContainText('View')

  // Private changes general access without removing the filing team.
  await dialog.getByRole('button', { name: /^Move document, currently in / }).click()
  const privateAccess = page.getByRole('menuitem', { name: /^Private/ })
  await expect(privateAccess).toBeEnabled()
  await privateAccess.click()
  const privateLocation = dialog.getByRole('button', { name: 'Move document, currently in Private' })
  await expect(privateLocation).toBeVisible()
  const saved = await request.get(`/api/documents/${doc.id}/access`, { headers })
  expect(await saved.json()).toMatchObject({ level: 'restricted', teamIds: [team.id] })

  await page.reload()
  await share.click()
  await expect(select).toHaveCount(0)
  await privateLocation.click()
  await expect(privateAccess).toBeDisabled()
})
