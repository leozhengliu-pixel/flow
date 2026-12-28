import { expect, type Page } from '@playwright/test'
import { Doc, XmlElement, XmlText, encodeStateAsUpdate } from 'yjs'
import type { FlowDocument } from '../src/types/flow'
import { acceptanceShot, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'

const heading = 'Goals'
const paragraph = 'Write the goals here.'
const markdown = `# ${heading}\n\n${paragraph}`
const template = {
  name: 'Kickoff plan', teamId: '', title: 'Project kickoff', content: markdown,
  contentData: { type: 'doc', content: [
    { type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: heading }] },
    { type: 'paragraph', content: [{ type: 'text', text: paragraph }] },
  ] },
}

test.use({ deviceScaleFactor: 1 })

function encodedTemplateBody() {
  const doc = new Doc()
  try {
    const fragment = doc.getXmlFragment('prosemirror')
    const title = new XmlElement<{ level: number }>('heading')
    const body = new XmlElement('paragraph')
    // The fragment signature assumes string attributes. ProseMirror stores heading levels as numbers.
    fragment.push([title as unknown as XmlElement, body])
    title.setAttribute('level', 1)
    title.push([new XmlText(heading)])
    body.push([new XmlText(paragraph)])
    return Buffer.from(encodeStateAsUpdate(doc)).toString('base64')
  } finally {
    doc.destroy()
  }
}

function waitForCollaboration(page: Page, documentId: string) {
  const joined = Promise.withResolvers<void>()
  page.on('websocket', socket => {
    if (new URL(socket.url()).pathname !== '/api/realtime/socket') return
    socket.on('framereceived', ({ payload }) => {
      if (typeof payload !== 'string') return
      const frame = JSON.parse(payload)
      if (frame.type === 'document.sync' && frame.documentId === documentId && !frame.more) joined.resolve()
    })
  })
  return joined.promise
}

function documentEditor(page: Page) {
  return page.locator('.document-editor .ProseMirror')
}

async function expectTemplateBody(page: Page) {
  const editor = documentEditor(page)
  await expect(editor.getByRole('heading', { name: heading, level: 1, exact: true })).toHaveCount(1)
  await expect(editor.locator('p').filter({ hasText: paragraph })).toHaveCount(1)
  await expect(editor.getByRole('heading', { name: heading, exact: true })).toBeVisible()
}

const variants = [
  { label: 'with rich data and no encoded state', contentData: template.contentData, capture: true },
  { label: 'with encoded state', contentData: template.contentData, encoded: true },
  { label: 'with Markdown and empty rich data', contentData: { type: 'doc', content: [] } },
]

for (const { label, contentData, encoded, capture } of variants) {
  test(`applies a template ${label} once in both tabs`, async ({ page, context, request, workspaceKey }, testInfo) => {
    const phone = testInfo.project.name === 'mobile-chromium'
    const viewport = phone ? { width: 390, height: 844 } : { width: 1440, height: 900 }
    const profile = phone ? 'phone' : 'desktop'
    const headers = workspaceHeaders(workspaceKey)
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    const templateResponse = await request.post('/api/document-templates', {
      headers, data: { ...template, contentData, contentState: encoded ? encodedTemplateBody() : '' },
    })
    expect(templateResponse.status()).toBe(201)
    const created = await request.post('/api/documents', { headers, data: { title: '', teamIds: [team.id] } })
    expect(created.status()).toBe(201)
    const doc = await created.json() as FlowDocument
    const path = `/${workspaceKey}/document/${doc.slugId}`
    const observer = await context.newPage()
    const pages = [page, observer]
    const joined = pages.map(tab => waitForCollaboration(tab, doc.collaborationId || doc.id))
    await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' }, workspaceKey)
    for (const tab of pages) {
      await tab.setViewportSize(viewport)
      await tab.goto(path)
      await expect(documentEditor(tab)).toBeEditable()
    }
    // Let the real server register both editors before the write, so it returns the merged base.
    await Promise.all(joined)
    const original = await documentEditor(page).elementHandle()

    const choose = (target: ReturnType<Page['getByRole']>) => phone ? target.tap() : target.click()
    await choose(page.getByRole('button', { name: 'Template', exact: true }))
    const option = page.getByRole('listbox').getByRole('option', { name: template.name, exact: true })
    await expect(option).toBeVisible()
    if (capture) await acceptanceShot(page, 'template-picker', profile)

    const documentEndpoint = (url: URL) => url.pathname === `/api/documents/${doc.id}`
    const releaseRefresh = Promise.withResolvers<void>()
    await page.route(documentEndpoint, async route => {
      if (route.request().method() === 'GET') await releaseRefresh.promise
      await route.continue()
    })
    try {
      const patched = page.waitForResponse(response => response.request().method() === 'PATCH' && documentEndpoint(new URL(response.url())))
      await choose(option)
      const response = await patched
      expect(response.status()).toBe(200)
      const saved = await response.json() as FlowDocument
      expect(saved.collaborationId || saved.id).toBe(doc.collaborationId || doc.id)
      expect(saved.contentVersion).toBe((doc.contentVersion ?? 0) + 1)
      expect(saved.contentState).toBeTruthy()
      await expect(page.getByRole('textbox', { name: 'Document title' })).toHaveValue(template.title)
      await expectTemplateBody(page)
      expect(await original.evaluate(node => node.isConnected)).toBe(true)

      const refreshed = page.waitForResponse(response => response.request().method() === 'GET' && documentEndpoint(new URL(response.url())) && response.ok())
      releaseRefresh.resolve()
      expect((await (await refreshed).json() as FlowDocument).contentVersion).toBe(saved.contentVersion)
    } finally {
      releaseRefresh.resolve()
    }

    for (const tab of pages) await expectTemplateBody(tab)
    expect(await original.evaluate(node => node.isConnected)).toBe(true)
    if (capture) await acceptanceShot(page, 'template-applied', profile)
    await page.reload()
    await expectTemplateBody(page)
    if (capture) await acceptanceShot(page, 'template-reloaded', profile)
  })
}
