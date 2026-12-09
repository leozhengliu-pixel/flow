import { expect } from '@playwright/test'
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
  const uploads: number[] = []
  let completeUploads!: () => void
  const pending = new Promise<void>(resolve => { completeUploads = resolve })
  await page.route(`**${attachments}`, async route => {
    if (route.request().method() !== 'POST') return route.continue()
    const response = await route.fetch()
    uploads.push(response.status())
    await pending
    await route.fulfill({ response })
  })
  await page.goto(`/${workspaceKey}/document/${document.slugId}`)
  const editor = page.locator('.collaborative-editor .ProseMirror')
  await expect(editor).toBeEditable({ timeout: 20_000 })
  try {
    for (const [i, text] of paragraphs.entries()) {
      const paragraph = editor.getByText(text, { exact: true })
      await paragraph.click()
      const cards = await paragraph.evaluate((paragraph, { name, previous, hasCaret }) => {
        const target = paragraph.closest('.ProseMirror') as HTMLElement & { editor: Editor }
        const { editor } = target
        if (previous) {
          editor.state.doc.descendants((node, pos) => {
            if (node.type.name === 'file' && node.attrs.title === previous) editor.commands.setNodeSelection(pos)
          })
          if (editor.state.selection.toJSON().type !== 'node') throw new Error('Expected the previous card to be selected')
        }
        // Exercise both a pending selectionchange and a paste without a live caret.
        if (hasCaret) window.getSelection()?.collapse(paragraph.firstChild, 0)
        else window.getSelection()?.removeAllRanges()
        const clipboardData = new DataTransfer()
        clipboardData.items.add(new File([name], name, { type: 'application/vnd.openxmlformats-officedocument.presentationml.presentation' }))
        paragraph.dispatchEvent(new ClipboardEvent('paste', { clipboardData, bubbles: true, cancelable: true }))
        const cards: string[] = []
        editor.state.doc.descendants(node => {
          if (node.type.name === 'file') cards.push(String(node.attrs.title))
        })
        return cards
      }, { name: names[i], previous: names[i - 1], hasCaret: i < 2 })
      expect(cards).toEqual(names.slice(0, i + 1))
    }
    await expect.poll(() => uploads).toEqual([201, 201, 201])
    // An edit in another client refreshes the open document before any
    // upload response can replace its placeholder with the stored URL.
    const renamed = await request.patch(`/api/documents/${document.id}`, { headers, data: { title: 'Pasted files edited' } })
    expect(renamed.ok()).toBe(true)
    await expect(page.getByRole('textbox', { name: 'Document title' })).toHaveValue('Pasted files edited')
    await expect(editor.locator('.description-file-name')).toHaveText(names)
  } finally {
    completeUploads()
  }
  await page.locator('.document-title').focus()
  await expect(editor.locator('.description-file-node:not(.is-uploading) .description-file-name')).toHaveText(names)
  await expect.poll(async () => {
    const response = await request.get(`/api/documents/${document.id}?history=summary`, { headers })
    const saved = await response.json() as FlowDocument & { attachments: Attachment[] }
    const cards = [...saved.content.matchAll(/^::file\[[^\]]*\]\(([^)]+)\)/gm)]
    return cards.map(([, src]) => saved.attachments?.find(file => decodeURIComponent(src) === decodeURIComponent(file.url))?.title)
  }, { timeout: 20_000 }).toEqual(names)

  await page.reload()
  await expect(editor.locator('.description-file-name')).toHaveText(names, { timeout: 20_000 })
  await expect(editor.locator(':scope > p, :scope > .description-file-node .description-file-name'))
    .toHaveText([names[0], paragraphs[0], names[1], names[2], paragraphs[1], paragraphs[2]])
})
