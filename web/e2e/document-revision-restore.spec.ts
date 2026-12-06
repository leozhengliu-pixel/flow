import { expect, type Page } from '@playwright/test'
import { Doc, XmlElement, XmlText, encodeStateAsUpdate } from 'yjs'
import type { DocumentRevision, FlowDocument } from '../src/types/flow'
import { acceptanceShot, setAcceptanceAppearance, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'

const currentBody = 'This paragraph was added in the current version.'
const restoredHeading = 'Goals'
const restoredParagraph = 'Write the goals here.'
const restoredBody = `# ${restoredHeading}\n\n${restoredParagraph}`

test.use({ deviceScaleFactor: 1 })

function watchCollaborationJoins(page: Page) {
  const joined = new Set<string>()
  page.on('websocket', socket => {
    if (new URL(socket.url()).pathname !== '/api/realtime/socket') return
    socket.on('framereceived', ({ payload }) => {
      if (typeof payload !== 'string') return
      const frame = JSON.parse(payload)
      if (frame.type === 'document.sync' && !frame.more) joined.add(frame.documentId)
    })
  })
  return joined
}

function documentEditor(page: Page) {
  return page.locator('.document-editor .ProseMirror')
}

async function expectRestoredBody(page: Page) {
  const editor = documentEditor(page)
  await expect(editor.locator('h1')).toHaveText([restoredHeading])
  await expect(editor.locator('p').filter({ hasText: restoredParagraph })).toHaveCount(1)
  await expect(editor).not.toContainText(currentBody)
}

test('restores a document with saved Yjs state in both tabs', async ({ page, context, request, workspaceKey }, testInfo) => {
  const phone = testInfo.project.name === 'mobile-chromium'
  const viewport = phone ? { width: 390, height: 844 } : { width: 1440, height: 900 }
  const profile = phone ? 'phone' : 'desktop'
  const headers = workspaceHeaders(workspaceKey)
  const title = 'Kickoff plan'
  const ydoc = new Doc()
  const paragraph = new XmlElement('paragraph')
  ydoc.getXmlFragment('prosemirror').push([paragraph])
  paragraph.push([new XmlText(currentBody)])
  const contentState = Buffer.from(encodeStateAsUpdate(ydoc)).toString('base64')
  ydoc.destroy()
  const created = await request.post('/api/documents', {
    headers,
    data: {
      title, content: currentBody, contentState,
      contentData: { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text: currentBody }] }] },
    },
  })
  expect(created.status()).toBe(201)
  const doc = await created.json() as FlowDocument
  const oldGeneration = doc.collaborationId || doc.id
  expect(doc.contentState).toBe(contentState)
  const imported = await request.post(`/api/workspace/documents/${doc.id}/revisions/import`, {
    headers,
    data: { title, content: restoredBody, createdAt: new Date(Date.parse(doc.updatedAt) - 60_000).toISOString() },
  })
  expect(imported.status()).toBe(201)
  const { revision } = await imported.json() as { revision: DocumentRevision }

  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
  const observer = await context.newPage()
  const tabs = [page, observer].map(tab => ({ tab, joined: watchCollaborationJoins(tab) }))
  const path = `/${workspaceKey}/document/${doc.slugId}`
  for (const { tab, joined } of tabs) {
    await tab.setViewportSize(viewport)
    await tab.goto(path)
    await expect(documentEditor(tab)).toBeEditable()
    await expect(documentEditor(tab).locator('p')).toHaveText([currentBody])
    await expect.poll(() => joined.has(oldGeneration)).toBe(true)
  }
  const openedAt = await Promise.all(tabs.map(({ tab }) => tab.evaluate(() => performance.timeOrigin)))
  await acceptanceShot(page, 'revision-before-restore', profile)

  const choose = (target: ReturnType<Page['getByRole']>) => phone ? target.tap() : target.click()
  await choose(page.locator('.document-meta-trigger'))
  await choose(page.getByRole('button', { name: /Open document history/ }))
  const history = page.locator('.document-history-dialog')
  const restore = history.getByRole('button', { name: 'Restore version', exact: true })
  await expect(restore).toBeDisabled()
  if (phone) {
    await history.getByRole('combobox', { name: 'Select document version' }).selectOption(revision.id)
  } else {
    await history.getByRole('option').filter({ hasNotText: 'Current' }).click()
  }
  await expect(history.locator('.document-history-doc')).toContainText(restoredParagraph)
  await expect(restore).toBeEnabled()

  // The restoring tab can render the new generation while its detail refresh is pending.
  const documentRead = (url: URL) => [`/api/documents/${doc.id}`, `/api/documents/${doc.slugId}`].includes(url.pathname)
  const refresh = Promise.withResolvers<void>()
  let refreshStarted = false
  await page.route(documentRead, async route => {
    if (route.request().method() === 'GET') {
      refreshStarted = true
      await refresh.promise
    }
    await route.continue()
  })
  let generation: string
  try {
    const [response] = await Promise.all([
      page.waitForResponse(response => response.request().method() === 'POST' &&
        new URL(response.url()).pathname === `/api/documents/${doc.id}/restore/${revision.id}`),
      choose(restore),
    ])
    expect(response.status()).toBe(200)
    const restored = await response.json() as FlowDocument
    expect(restored.content).toBe(restoredBody)
    expect(restored.contentState).toBeFalsy()
    expect(restored.contentVersion).toBe((doc.contentVersion ?? 0) + 1)
    generation = restored.collaborationId || restored.id
    expect(generation).not.toBe(oldGeneration)
    await expect(history).toBeHidden()
    await expect.poll(() => refreshStarted).toBe(true)
    await expectRestoredBody(page)
    await expect(documentEditor(page)).toBeEditable()
    await acceptanceShot(page, 'revision-restored', profile)

    const refreshed = page.waitForResponse(response => response.request().method() === 'GET' &&
      documentRead(new URL(response.url())) && response.ok())
    refresh.resolve()
    const loaded = await (await refreshed).json() as FlowDocument
    expect(loaded.collaborationId).toBe(generation)
  } finally {
    refresh.resolve()
  }

  for (const { tab, joined } of tabs) {
    await expect.poll(() => joined.has(generation)).toBe(true)
    await expectRestoredBody(tab)
    await expect(documentEditor(tab)).toBeEditable()
  }
  expect(await Promise.all(tabs.map(({ tab }) => tab.evaluate(() => performance.timeOrigin)))).toEqual(openedAt)
  await acceptanceShot(observer, 'revision-restored-second-tab', profile)

  for (const { tab, joined } of tabs) {
    joined.clear()
    await tab.reload()
    await expect.poll(() => joined.has(generation)).toBe(true)
    await expectRestoredBody(tab)
  }
  await acceptanceShot(page, 'revision-reloaded', profile)
  await acceptanceShot(observer, 'revision-reloaded-second-tab', profile)
})
