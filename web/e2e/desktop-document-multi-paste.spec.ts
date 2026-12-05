import { expect, type Response } from '@playwright/test'
import type { Editor } from '@tiptap/core'
import { test } from './workspace-fixture'
import type { Attachment, FlowDocument } from '../src/types/flow'

test('keeps all file cards from consecutive pastes in a collaborative document', async ({ page, request, workspaceKey }) => {
  test.setTimeout(60_000)
  const headers = { 'X-Workspace-Key': workspaceKey }
  const paragraphs = ['First paragraph', 'Second paragraph', 'Third paragraph']
  const response = await request.post('/api/documents', { headers, data: { title: 'Pasted files', content: paragraphs.join('\n\n') } })
  expect(response.status()).toBe(201)
  const document = await response.json() as FlowDocument
  const attachments = `/api/documents/${document.id}/attachments`
  const names = ['第一.pptx', 'second.pptx', 'A longer third attachment.pptx']
  const uploads: Response[] = []
  page.on('response', response => {
    if (response.url().endsWith(attachments) && response.request().method() === 'POST') uploads.push(response)
  })
  await page.goto(`/${workspaceKey}/document/${document.slugId}`)
  const editor = page.locator('.collaborative-editor .ProseMirror')
  await expect(editor).toBeEditable({ timeout: 20_000 })
  for (const [i, text] of paragraphs.entries()) {
    const paragraph = editor.getByText(text, { exact: true })
    await paragraph.click()
    await paragraph.evaluate((paragraph, { name, previous }) => {
      if (previous) {
        const target = paragraph.closest('.ProseMirror') as HTMLElement & { editor: Editor }
        const { editor } = target
        editor.state.doc.descendants((node, pos) => {
          if (node.type.name === 'file' && node.attrs.title === previous) editor.commands.setNodeSelection(pos)
        })
        if (editor.state.selection.toJSON().type !== 'node') throw new Error('Expected the previous card to be selected')
      }
      // Paste before the browser's queued selectionchange updates ProseMirror.
      window.getSelection()?.collapse(paragraph.firstChild, 0)
      const clipboardData = new DataTransfer()
      clipboardData.items.add(new File([name], name, { type: 'application/vnd.openxmlformats-officedocument.presentationml.presentation' }))
      paragraph.dispatchEvent(new ClipboardEvent('paste', { clipboardData, bubbles: true, cancelable: true }))
    }, { name: names[i], previous: names[i - 1] })
  }
  await expect.poll(() => uploads.map(response => response.status())).toEqual([201, 201, 201])
  await page.locator('.document-title').focus()
  await expect.poll(async () => {
    const response = await request.get(`/api/documents/${document.id}?history=summary`, { headers })
    const saved = await response.json() as FlowDocument & { attachments: Attachment[] }
    const cards = [...saved.content.matchAll(/^::file\[[^\]]*\]\(([^)]+)\)/gm)]
    return names.map(name => {
      const attachment = saved.attachments?.find(file => file.title === name)
      return !!attachment && cards.some(([, src]) => decodeURIComponent(src) === decodeURIComponent(attachment.url))
    })
  }, { timeout: 20_000 }).toEqual([true, true, true])

  await page.reload()
  await expect(editor.locator('.description-file-name')).toHaveText(names, { timeout: 20_000 })
  await expect(editor.locator(':scope > p, :scope > .description-file-node .description-file-name'))
    .toHaveText(paragraphs.flatMap((text, i) => [names[i], text]))
})
