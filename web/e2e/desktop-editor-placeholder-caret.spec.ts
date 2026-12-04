import { expect, type Page } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, Document, Issue, Project } from '../src/types/flow'

// Every rich-text editor shows its empty-line hint on the same line as the caret: the placeholder's line box and the
// native caret share a vertical centre (0.5px) and the placeholder starts exactly where the caret sits. The reference does the
// same: its placeholder is a zero-height float (first line) or an absolutely placed span (hint) inside the paragraph's own line box.

type Fixture = { issue: Issue; project: Project; document: Document; initiative: { slugId: string }; workspaceKey: string }
// Placeholder colours measured in the reference: page editors use the tertiary text pair, composers (comments, create-issue dialog, project update) their own pair.
const pagePair = { light: 'lch(64.64 1.25 282)', dark: 'lch(36.975 1.2 272)' }
const composerPair = { light: 'lch(66 1 282)', dark: 'lch(39.452 1.425 272)' }

type Surface = { name: string; selector: string; hint: boolean; colors?: { light: string; dark: string }; open: (page: Page, fixture: Fixture) => Promise<void> }

const viewports = [{ name: 'desktop', width: 1440, height: 900 }, { name: 'phone', width: 390, height: 844 }]
const themes = ['light', 'dark'] as const

const surfaces: Surface[] = [
  { name: 'issue description', selector: '.issue-view .ProseMirror[aria-label="Issue description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/issue/${f.issue.identifier}`) } },
  { name: 'issue comment composer', selector: '.issue-view .comment-prosemirror', hint: false, colors: composerPair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/issue/${f.issue.identifier}`) } },
  { name: 'project description', selector: '.ProseMirror[aria-label="Project description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/project/${f.project.slugId}/overview`) } },
  { name: 'document body', selector: '.document-editor .ProseMirror, .document-editor.ProseMirror', hint: true, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/document/${f.document.slugId}`) } },
  { name: 'create issue description', selector: '[role="dialog"] .ProseMirror[aria-label="Issue description"]', hint: true, colors: composerPair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/my-issues/assigned`); await page.getByRole('button', { name: /^(Create new issue|New issue)$/ }).first().click() } },
  { name: 'create issue title', selector: '[role="dialog"] .ProseMirror[aria-label="Issue title"], [role="dialog"] .title-editor .ProseMirror', hint: false, colors: composerPair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/my-issues/assigned`); await page.getByRole('button', { name: /^(Create new issue|New issue)$/ }).first().click() } },
  { name: 'project update composer', selector: '.project-activity .ProseMirror', hint: false, colors: composerPair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/project/${f.project.slugId}/activity`) } },
  { name: 'initiative description', selector: '.ProseMirror[aria-label="Initiative description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/initiative/${f.initiative.slugId}/overview`) } },
]

async function measureLine(page: Page, editor: string, paragraphOf: 'first' | 'last') {
  return page.evaluate(({ selector, which }) => {
    const root = document.querySelector(selector) as HTMLElement | null
    if (!root) throw new Error(`missing editor ${selector}`)
    const paragraph = (which === 'first' ? root.firstElementChild : root.lastElementChild) as HTMLElement
    const box = paragraph.getBoundingClientRect()
    const style = getComputedStyle(paragraph)
    const before = getComputedStyle(paragraph, '::before')
    const br = paragraph.querySelector('br')
    if (!br) throw new Error('empty paragraph has no trailing break')
    const range = document.createRange()
    range.selectNode(br)
    const caret = range.getBoundingClientRect()
    const hint = paragraph.querySelector('.description-empty-hint') as HTMLElement | null
    if (hint) {
      const text = document.createRange()
      text.selectNodeContents((hint.querySelector(':scope > span') ?? hint).firstChild!)
      const textBox = text.getBoundingClientRect()
      const kbd = hint.querySelector('kbd')!.getBoundingClientRect()
      return { caretY: caret.top + caret.height / 2, caretX: caret.left, placeholderY: textBox.top + textBox.height / 2, kbdY: kbd.top + kbd.height / 2, placeholderX: textBox.left, sameFont: true, color: null }
    }
    // The ::before text has no DOM rect, so replay it as a real node carrying the pseudo-element's computed style, and hide the pseudo meanwhile.
    const probe = document.createElement('span')
    for (const name of Array.from(before)) probe.style.setProperty(name, before.getPropertyValue(name))
    probe.textContent = 'Mg'
    const hide = document.createElement('style')
    hide.textContent = `${selector.split(',')[0]} > :first-child::before { content: none !important; }`
    document.head.append(hide)
    paragraph.prepend(probe)
    const probeRange = document.createRange()
    probeRange.selectNodeContents(probe)
    const probeBox = probeRange.getBoundingClientRect()
    const measured = {
      caretY: caret.top + caret.height / 2,
      caretX: caret.left,
      placeholderY: probeBox.top + probeBox.height / 2,
      kbdY: null,
      placeholderX: probeBox.left,
      sameFont: before.fontSize === style.fontSize && before.lineHeight === style.lineHeight,
      color: before.color,
      detail: { p: [box.x, box.y, box.width, box.height], pad: style.padding, fs: style.fontSize, lh: style.lineHeight, br: [caret.x, caret.y, caret.width, caret.height], probe: [probeBox.x, probeBox.y, probeBox.width, probeBox.height] },
    }
    probe.remove()
    hide.remove()
    return measured
  }, { selector: editor, which: paragraphOf })
}

function expectSameLine(m: Awaited<ReturnType<typeof measureLine>>) {
  test.info().annotations.push({ type: 'measure', description: JSON.stringify(m) })
  expect(Math.abs(m.caretY - m.placeholderY), JSON.stringify(m)).toBeLessThanOrEqual(0.5)
  expect(Math.abs(m.caretX - m.placeholderX), JSON.stringify(m)).toBeLessThanOrEqual(0.5)
  expect(m.sameFont).toBe(true)
}

for (const theme of themes) for (const viewport of viewports) test.describe(`${theme} ${viewport.name}`, () => {
  test.use({ colorScheme: theme, viewport: { width: viewport.width, height: viewport.height } })

  for (const surface of surfaces) {
    test(`${surface.name}: placeholder shares the caret line`, async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
      const issue = await (await request.post('/api/issues', { headers, data: { title: 'Caret line', teamId: data.teams[0].id } })).json() as Issue
      const project = await (await request.post('/api/projects', { headers, data: { name: 'Caret line project', teamIds: [data.teams[0].id] } })).json() as Project
      const document = await (await request.post('/api/documents', { headers, data: { title: 'Caret line document', content: '' } })).json() as Document
      const initiative = await (await request.post('/api/initiatives', { headers, data: { name: 'Caret line initiative', status: 'active' } })).json() as { slugId: string }
      await surface.open(page, { issue, project, document, initiative, workspaceKey })
      const editor = page.locator(surface.selector).first()
      await editor.waitFor()
      await page.evaluate(() => document.fonts.ready)
      await editor.focus()
      await expect(editor).toBeFocused()
      const first = await measureLine(page, surface.selector, 'first')
      expectSameLine(first)
      if (surface.colors) expect(first.color).toBe(surface.colors[theme])

      // After a line of text, Enter shows the "Type / for commands…" hint on the new empty line.
      if (!surface.hint) return
      await page.keyboard.type('Flow parity')
      await page.keyboard.press('Enter')
      await expect(page.locator(`${surface.selector} .description-empty-hint`)).toBeAttached()
      expectSameLine(await measureLine(page, surface.selector, 'last'))
    })
  }
})
