import { expect } from '@playwright/test'
import { readFile } from 'node:fs/promises'
import { Doc, XmlElement, XmlText, encodeStateAsUpdate } from 'yjs'
import { test } from './workspace-fixture'

for (const { language, theme, warning, downloadLabel } of [
  {
    language: 'en-US',
    theme: 'Light',
    warning: 'Local backup is unavailable. Keep this page open or download your changes.',
    downloadLabel: 'Download local changes',
  },
  {
    language: 'zh-CN',
    theme: 'Dark',
    warning: '本地备份不可用。请保持页面打开，或下载本地修改。',
    downloadLabel: '下载本地修改',
  },
]) {
  test(`warns when local backup fails with a save pending (${language}, ${theme})`, async ({ page, request, workspaceKey }, testInfo) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const content = ['Storage failure fixture', ...Array<string>(150).fill('Fixture text '.repeat(160).trimEnd())].join('\n\n')
    const seeded = await request.post('/api/documents', { headers, data: { title: 'Storage failure', content } })
    expect(seeded.status()).toBe(201)
    const { id, slugId } = await seeded.json() as { id: string; slugId: string }
    const settings = await request.get('/api/account/settings', { headers })
    expect(settings.ok()).toBe(true)
    const { interfaceTheme, language: previousLanguage } = await settings.json()
    const handheld = testInfo.project.name.includes('mobile')
    const viewport = handheld ? { width: 390, height: 844 } : { width: 1440, height: 900 }
    const colorScheme = theme === 'Dark' ? 'dark' : 'light'
    await page.setViewportSize(viewport)
    await page.emulateMedia({ colorScheme })
    await page.addInitScript(() => {
      const add = IDBObjectStore.prototype.add
      IDBObjectStore.prototype.add = function (...args: Parameters<typeof add>) {
        if (this.transaction.db.name === 'flow-document-recovery') {
          throw new DOMException('Test quota exhausted', 'QuotaExceededError')
        }
        return add.apply(this, args)
      }
    })
    await page.routeWebSocket('**/api/realtime/socket?**', socket => { socket.onMessage(() => undefined) })
    await page.route(url => url.pathname === `/api/documents/${id}`, route => (
      route.request().method() === 'PATCH' ? route.abort() : route.continue()
    ))
    try {
      const saved = await request.patch('/api/account/settings', { headers, data: { language, interfaceTheme: theme } })
      expect(saved.ok()).toBe(true)
      await page.goto(`/${workspaceKey}/document/${slugId}`, { waitUntil: 'domcontentloaded' })
      const first = page.locator('.document-editor .ProseMirror p').first()
      await expect(first).toHaveText('Storage failure fixture')
      await expect(page.locator('html')).toHaveAttribute('lang', language === 'zh-CN' ? 'zh-CN' : 'en')
      await expect(page.locator('html')).toHaveAttribute('data-theme', colorScheme)
      await first.click()
      await page.keyboard.press(process.platform === 'darwin' ? 'Meta+ArrowRight' : 'End')
      await page.keyboard.insertText(' unsaved edit')
      await expect(first).toHaveText('Storage failure fixture unsaved edit')
      const alert = page.locator('.document-editor').getByRole('alert')
      await expect(alert.locator('span')).toHaveText(warning)
      await expect(alert).toBeInViewport({ ratio: 1 })
      expect(await alert.evaluate(element => [element, ...element.children].every(child =>
        child.scrollWidth <= child.clientWidth && child.scrollHeight <= child.clientHeight,
      ))).toBe(true)
      expect(await page.evaluate(() => !window.dispatchEvent(new Event('beforeunload', { cancelable: true })))).toBe(true)
      if (process.env.DOCUMENT_PERF_BROWSER_SHOTS) {
        await page.screenshot({
          animations: 'disabled',
          scale: 'css',
          path: `${process.env.DOCUMENT_PERF_BROWSER_SHOTS}/backup-warning-${language}-${colorScheme}-${viewport.width}x${viewport.height}.png`,
        })
      }
      const [download] = await Promise.all([
        page.waitForEvent('download'),
        alert.getByRole('button', { name: downloadLabel }).click(),
      ])
      expect(download.suggestedFilename()).toBe('description-local-changes.md')
      expect(await readFile(await download.path(), 'utf8')).toContain('Storage failure fixture unsaved edit')
      await download.delete()
    } finally {
      expect((await request.patch('/api/account/settings', { headers, data: { interfaceTheme, language: previousLanguage } })).ok()).toBe(true)
    }
  })
}

test('recovers large edits made behind a stalled save after reload', async ({ page, request, workspaceKey }, testInfo) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const body = 'Reload recovery fixture'
  const content = [body, ...Array<string>(150).fill('Fixture text '.repeat(160).trimEnd())].join('\n\n')
  const seeded = await request.post('/api/documents', { headers, data: { title: 'Reload recovery', content } })
  expect(seeded.status()).toBe(201)
  const { id, slugId } = await seeded.json() as { id: string; slugId: string }
  // The browser is the only holder of the new Yjs updates until the reload.
  await page.routeWebSocket('**/api/realtime/socket?**', socket => { socket.onMessage(() => undefined) })
  let requests = 0
  let hold = true
  let release!: () => void
  const stalled = new Promise<void>(resolve => { release = resolve })
  await page.route(url => url.pathname === `/api/documents/${id}`, async route => {
    if (route.request().method() !== 'PATCH' || !hold) return route.continue()
    requests++
    await stalled
    await route.abort().catch(() => undefined)
  })
  const route = `/${workspaceKey}/document/${slugId}`
  const editor = page.locator('.document-editor .ProseMirror')
  const first = editor.locator('p').first()
  await page.goto(route, { waitUntil: 'domcontentloaded' })
  await expect(first).toHaveText(body)
  try {
    await first.click()
    await page.keyboard.press('End')
    await page.keyboard.insertText(' first')
    await expect.poll(() => requests).toBe(1)
    await page.keyboard.insertText(' and second')
    await expect(first).toHaveText(`${body} first and second`)
    expect(await page.evaluate(() => !window.dispatchEvent(new Event('beforeunload', { cancelable: true })))).toBe(true)
    page.on('dialog', dialog => dialog.accept())
    await page.reload({ waitUntil: 'domcontentloaded' })
    await expect(first).toHaveText(`${body} first and second`)
    release()
    hold = false
    await page.bringToFront()
    await expect.poll(async () => {
      const read = await request.get(`/api/documents/${id}?history=summary`, { headers })
      return (await read.json()).content.split('\n', 1)[0]
    }).toBe(`${body} first and second`)
    await expect(page.locator('.issue-description-save-error')).toHaveCount(0)
    if (process.env.DOCUMENT_PERF_BROWSER_SHOTS) {
      await page.screenshot({ scale: 'css', path: `${process.env.DOCUMENT_PERF_BROWSER_SHOTS}/${testInfo.project.name}-document-recovered.png` })
    }
  } finally {
    release()
  }
})

test('serializes document autosaves and reopens the last acknowledged edit', async ({ page, request, workspaceKey }, testInfo) => {
  const measureOpenOnly = process.env.DOCUMENT_PERF_BROWSER_OPEN_ONLY === 'true'
  test.setTimeout(measureOpenOnly ? 180_000 : 60_000)
  const headers = { 'X-Workspace-Key': workspaceKey }
  const ydoc = new Doc()
  const fragment = ydoc.getXmlFragment('prosemirror')
  const firstLine = 'Autosave test body'
  const lastLine = 'End of the autosave fixture'
  const configuredSize = Number(process.env.DOCUMENT_PERF_BROWSER_BYTES ?? 300_000)
  const lines = [firstLine, ...Array.from({ length: Math.ceil(configuredSize / 2048) }, () => 'Fixture text for the document editor. '.repeat(56).trimEnd()), lastLine]
  const contentData = {
    type: 'doc',
    content: lines.map(text => {
      const paragraph = new XmlElement('paragraph')
      const node = new XmlText()
      fragment.push([paragraph])
      paragraph.push([node])
      node.insert(0, text)
      return { type: 'paragraph', content: [{ type: 'text', text }] }
    }),
  }
  const content = lines.join('\n\n')
  const seeded = await request.post('/api/documents', {
    headers, data: { title: 'Autosave test', content, contentData, contentState: Buffer.from(encodeStateAsUpdate(ydoc)).toString('base64') },
    timeout: measureOpenOnly ? 120_000 : undefined,
  })
  ydoc.destroy()
  expect(seeded.status()).toBe(201)
  const { id, slugId } = await seeded.json() as { id: string; slugId: string }
  const route = `/${workspaceKey}/document/${slugId}`
  const handheld = testInfo.project.name.includes('mobile')
  await page.setViewportSize(handheld ? { width: 390, height: 844 } : { width: 1440, height: 900 })
  await page.emulateMedia({ colorScheme: handheld ? 'dark' : 'light' })
  const settings = await request.get('/api/account/settings', { headers })
  expect(settings.ok()).toBe(true)
  const { interfaceTheme, language } = await settings.json()

  const requests: Array<{ checkpoint: boolean; bytes: number }> = []
  let joinedAt: number | undefined
  let joins = 0
  let checkpointJoin = false
  page.on('websocket', socket => {
    if (!socket.url().includes('/api/realtime/socket')) return
    socket.on('framereceived', ({ payload }) => {
      if (typeof payload !== 'string') return
      const frame = JSON.parse(payload)
      if (frame.type === 'document.sync' && frame.documentId === id && !frame.more) {
        joinedAt ??= performance.now()
        joins++
        checkpointJoin = frame.checkpoints === true && frame.reusedBase === true
      }
    })
  })
  let releaseFirst!: () => void
  const held = new Promise<void>(resolve => { releaseFirst = resolve })
  await page.route(url => url.pathname === `/api/documents/${id}` || url.pathname === `/api/documents/${id}/checkpoint`, async pending => {
    const request = pending.request()
    if (request.method() === 'PATCH') {
      const checkpoint = new URL(request.url()).pathname.endsWith('/checkpoint')
      requests.push({ checkpoint, bytes: request.postDataBuffer()?.length ?? 0 })
      if (requests.length === 1) await held
    }
    return pending.continue()
  })
  try {
    const saved = await request.patch('/api/account/settings', { headers, data: {
      language: handheld ? 'zh-CN' : 'en-US',
      interfaceTheme: handheld ? 'Dark' : 'Light',
    } })
    expect(saved.ok()).toBe(true)
    await page.goto(`/${workspaceKey}/my-issues/assigned`, { waitUntil: 'networkidle' })
    const start = performance.now()
    await page.goto(route, { waitUntil: 'domcontentloaded' })
    const editor = page.locator('.document-editor .ProseMirror')
    const first = editor.locator('p').first()
    await expect(editor).toBeEditable()
    await expect(first).toHaveText(firstLine)
    await expect(first).toBeInViewport()
    await expect.poll(() => first.evaluate(element => element.checkVisibility({ contentVisibilityAuto: true }))).toBe(true)
    const openMs = Math.round(performance.now() - start)
    if (measureOpenOnly) {
      await expect.poll(() => joinedAt, { timeout: 5_000 }).toBeDefined().catch(() => undefined)
      const joinedMs = joinedAt === undefined ? 'No sync frame within 5 s of editor open' : Math.round(joinedAt - start)
      const result = { openMs, joinedMs, markdownBytes: Buffer.byteLength(content) }
      console.log(JSON.stringify(result))
      await testInfo.attach('document-open', { body: JSON.stringify(result), contentType: 'application/json' })
      return
    }
    await expect.poll(() => joinedAt).toBeDefined()
    if (process.env.DOCUMENT_PERF_BROWSER_CHECKPOINTS === 'true') expect(checkpointJoin).toBe(true)
    const joinedMs = Math.round(joinedAt! - start)
    await expect(editor).toHaveAttribute('aria-readonly', 'false')
    await expect(page.locator('html')).toHaveAttribute('lang', handheld ? 'zh-CN' : 'en')
    await expect(page.locator('html')).toHaveAttribute('data-theme', handheld ? 'dark' : 'light')
    const type = async (text: string) => {
      await page.keyboard.insertText(text)
      await expect(editor.locator('p').first()).toContainText(text)
    }
    const startOfBody = async () => {
      await first.click()
      await page.keyboard.press(process.platform === 'darwin' ? 'Meta+ArrowUp' : 'Control+Home')
    }
    await startOfBody()
    await type('First ')
    await expect.poll(() => requests.length).toBe(1)
    await type('Second ')
    await type('Third ')
    const expected = await first.innerText()
    for (const word of ['First', 'Second', 'Third']) expect(expected).toContain(word)
    // The debounce expires while the initial request is held.
    await page.waitForTimeout(800)
    expect(requests).toHaveLength(1)
    releaseFirst()
    await expect.poll(() => requests.length).toBe(2)
    if (process.env.DOCUMENT_PERF_BROWSER_CHECKPOINTS === 'true') {
      expect(requests.every(item => item.checkpoint && item.bytes < 64_000)).toBe(true)
    } else if (process.env.DOCUMENT_PERF_BROWSER_CHECKPOINTS === 'false') {
      expect(requests.every(item => !item.checkpoint)).toBe(true)
    }
    await expect.poll(async () => {
      const read = await request.get(`/api/documents/${id}?history=summary&checkpoint=latest`, { headers })
      return read.ok() ? (await read.json()).content.split('\n', 1)[0] : read.status()
    }).toBe(expected)
    const previousJoins = joins
    await page.reload({ waitUntil: 'domcontentloaded' })
    await expect(editor.locator('p').first()).toHaveText(expected)
    await expect.poll(() => joins).toBeGreaterThan(previousJoins)
    await testInfo.attach('document-open', { body: JSON.stringify({ openMs, joinedMs, markdownBytes: content.length, route, requests }), contentType: 'application/json' })
    await startOfBody()
    await type('Reopened ')
    const reopened = await first.innerText()
    await expect.poll(async () => {
      const read = await request.get(`/api/documents/${id}?history=summary&checkpoint=latest`, { headers })
      return read.ok() ? (await read.json()).content.split('\n', 1)[0] : read.status()
    }).toBe(reopened)
    await startOfBody()
    await type('Before leaving ')
    const finalLine = await first.innerText()
    if (handheld) {
      await page.locator('.document-mobile-menu').click()
      await page.locator(`a[href="/${workspaceKey}/my-issues/assigned"]`).first().click()
    } else {
      await page.locator('.document-breadcrumb-parent').click()
    }
    await expect(page).not.toHaveURL(new RegExp(`${route}$`))
    await page.goBack()
    await expect(page).toHaveURL(new RegExp(`${route}$`))
    await expect(first).toHaveText(finalLine)
    for (const paragraph of [editor.getByText(lastLine, { exact: true }), first]) {
      await expect(async () => {
        await paragraph.scrollIntoViewIfNeeded({ timeout: 1000 })
        await expect(paragraph).toBeInViewport({ timeout: 1000 })
        expect(await paragraph.evaluate(element => element.checkVisibility({ contentVisibilityAuto: true }))).toBe(true)
      }).toPass({ timeout: 10_000 })
    }
    await expect(page.locator('.issue-description-save-error')).toHaveCount(0)
    if (process.env.DOCUMENT_PERF_BROWSER_SHOTS) {
      await page.screenshot({ scale: 'css', path: `${process.env.DOCUMENT_PERF_BROWSER_SHOTS}/${handheld ? 'mobile' : 'desktop'}-document-reopened.png` })
    }
  } finally {
    releaseFirst()
    expect((await request.patch('/api/account/settings', { headers, data: { interfaceTheme, language } })).ok()).toBe(true)
  }
})
