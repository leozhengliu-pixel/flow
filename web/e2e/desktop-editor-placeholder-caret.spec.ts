import { expect, type Page } from '@playwright/test'
import { test } from './workspace-fixture'
import type { BootstrapData, FlowDocument, Issue, Project } from '../src/types/flow'

// Every rich-text editor shows its empty-line hint on the same line as the caret: the placeholder's line box and the
// native caret share a vertical centre (0.5px) and the placeholder starts exactly where the caret sits. The reference does the
// same: its placeholder is a zero-height float (first line) or an absolutely placed span (hint) inside the paragraph's own line box.

type Fixture = { issue: Issue; project: Project; document: FlowDocument; commentDocument: FlowDocument; initiative: { slugId: string }; loop: { id: string }; teamKey: string; workspaceKey: string }
// Placeholder colours measured in the reference: page editors use the tertiary text pair, composers (comments, create-issue dialog, project update) their own pair.
const pagePair = { light: 'lch(64.64 1.25 282)', dark: 'lch(36.975 1.2 272)' }
const composerPair = { light: 'lch(66 1 282)', dark: 'lch(39.452 1.425 272)' }
// Composer body text: measured light 20/1/282 and, on phone emulation (dark), 90.826/1.425/272; the other dark composers share that token (inferred).
const composerText = { light: 'lch(20 1 282)', dark: 'lch(90.826 1.425 272)' }

type Surface = { name: string; selector: string; hint: boolean; colors?: { light: string; dark: string }; text?: { light: string; dark?: string }; open: (page: Page, fixture: Fixture) => Promise<void> }

const viewports = [{ name: 'desktop', width: 1440, height: 900 }, { name: 'phone', width: 390, height: 844 }]
const themes = ['light', 'dark'] as const

const surfaces: Surface[] = [
  { name: 'issue description', selector: '.issue-view .ProseMirror[aria-label="Issue description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/issue/${f.issue.identifier}`) } },
  { name: 'issue comment composer', selector: '.issue-view .comment-prosemirror', hint: false, colors: composerPair, text: composerText, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/issue/${f.issue.identifier}`) } },
  { name: 'project description', selector: '.ProseMirror[aria-label="Project description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/project/${f.project.slugId}/overview`) } },
  { name: 'document body', selector: '.document-editor .ProseMirror, .document-editor.ProseMirror', hint: true, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/document/${f.document.slugId}`) } },
  { name: 'create issue description', selector: '[role="dialog"] .ProseMirror[aria-label="Issue description"]', hint: true, colors: composerPair, text: composerText, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/my-issues/assigned`); await page.getByRole('button', { name: /^(Create new issue|New issue)$/ }).first().click() } },
  { name: 'create issue title', selector: '[role="dialog"] .ProseMirror[aria-label="Issue title"], [role="dialog"] .title-editor .ProseMirror', hint: false, colors: composerPair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/my-issues/assigned`); await page.getByRole('button', { name: /^(Create new issue|New issue)$/ }).first().click() } },
  { name: 'project update composer', selector: '.project-activity .ProseMirror', hint: false, colors: composerPair, text: composerText, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/project/${f.project.slugId}/activity`); await page.getByRole('tab', { name: 'Update', exact: true }).click() } },
  { name: 'initiative description', selector: '.ProseMirror[aria-label="Initiative description"]', hint: true, colors: pagePair, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/initiative/${f.initiative.slugId}/overview`) } },
  { name: 'issue reply composer', selector: '.issue-activity-timeline .comment-thread .comment-prosemirror', hint: false, colors: composerPair, text: composerText, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/issue/${f.issue.identifier}`); const idle = page.locator('[data-reply-idle]').first(); await idle.waitFor(); await idle.click() } },
  { name: 'loop instructions', selector: '.loops-instructions-prosemirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/loops/new?draftId=${f.loop.id}`) } },
  { name: 'issue template description', selector: '.tpl-issue-description .ProseMirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/settings/teams/${f.teamKey}/templates/issue/new`) } },
  { name: 'project template description', selector: '.pt-editor .ProseMirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/settings/teams/${f.teamKey}/templates/project/new`) } },
  { name: 'recurring issue description', selector: '.ProseMirror[aria-label="Issue description"]', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/settings/teams/${f.teamKey}/recurring-issues/new`) } },
  { name: 'agent skill instructions', selector: '.ProseMirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/settings/skill/new`) } },
  { name: 'document inline thread', selector: '.document-thread-draft .comment-prosemirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/document/${f.commentDocument.slugId}`); await page.locator('.document-editor .ProseMirror p').first().click({ clickCount: 3 }); await page.getByRole('button', { name: 'Comment', exact: true }).click() } },
  { name: 'pulse composer', selector: '.pulse-composer-editor .ProseMirror, .ProseMirror.pulse-composer-editor', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/pulse/all`); await page.getByRole('button', { name: 'New update', exact: true }).first().click() } },
  { name: 'pulse comment', selector: '.pulse-post-comments .ProseMirror', hint: false, open: async (page, f) => { await page.goto(`/${f.workspaceKey}/pulse/all`); await page.locator('.pulse-post-card').first().getByRole('button', { name: /Leave a comment/ }).click() } },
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
      return { caretY: caret.top + caret.height / 2, caretX: caret.left, placeholderY: textBox.top + textBox.height / 2, kbdY: kbd.top + kbd.height / 2, placeholderX: textBox.left, sameFont: true, color: null, textColor: null }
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
      textColor: style.color,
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
      const emptyDocument = await (await request.post('/api/documents', { headers, data: { title: 'Caret line document', content: '' } })).json() as FlowDocument
      const loop = await (await request.post('/api/loops', { headers, data: { name: 'Caret line loop', level: 'workspace', status: 'draft', triggerType: 'schedule', triggerConfig: { interval: 1, unit: 'day', time: '23:00' } } })).json() as { id: string }
      expect((await request.post(`/api/issues/${issue.id}/comments`, { headers, data: { body: 'First comment' } })).ok()).toBe(true)
      const commentDocument = await (await request.post('/api/documents', { headers, data: { title: 'Caret line thread document', content: 'Selected text' } })).json() as FlowDocument
      const pulseInitiative = await (await request.post('/api/initiatives', { headers, data: { name: 'Caret line pulse', status: 'active' } })).json() as { id: string }
      if (surface.name === 'pulse comment') expect((await request.post(`/api/initiatives/${pulseInitiative.id}/updates`, { headers, data: { body: 'Weekly status', health: 'onTrack' } })).ok()).toBe(true)
      const initiative = await (await request.post('/api/initiatives', { headers, data: { name: 'Caret line initiative', status: 'active' } })).json() as { slugId: string }
      await surface.open(page, { issue, project, document: emptyDocument, commentDocument, initiative, loop, teamKey: data.teams[0].key, workspaceKey })
      const editor = page.locator(surface.selector).first()
      await editor.waitFor()
      await page.evaluate(() => document.fonts.ready)
      await editor.focus()
      await expect(editor).toBeFocused()
      const first = await measureLine(page, surface.selector, 'first')
      expectSameLine(first)
      if (surface.colors) expect(first.color).toBe(surface.colors[theme])
      const wantText = surface.text?.[theme]
      if (wantText) expect(first.textColor).toBe(wantText)

      // After a line of text, Enter shows the "Type / for commands…" hint on the new empty line.
      if (!surface.hint) return
      await page.keyboard.type('Flow parity')
      await page.keyboard.press('Enter')
      await expect(page.locator(`${surface.selector} .description-empty-hint`)).toBeAttached()
      expectSameLine(await measureLine(page, surface.selector, 'last'))
    })
  }
})

// Reference geometry for the phone issue description (390×844): editor x -2 / w 394 with 14px side padding, so the paragraph sits at x 12, w 366.
test.describe('phone issue description geometry', () => {
  test.use({ colorScheme: 'light', viewport: { width: 390, height: 844 } })
  test('matches the reference box', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const data = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
    const issue = await (await request.post('/api/issues', { headers, data: { title: 'Phone geometry', teamId: data.teams[0].id } })).json() as Issue
    await page.goto(`/${workspaceKey}/issue/${issue.identifier}`)
    const editor = page.locator('.issue-view .ProseMirror[aria-label="Issue description"]')
    await editor.waitFor()
    const box = await editor.boundingBox()
    const paragraph = await editor.locator('p').first().boundingBox()
    expect([box!.x, box!.width, paragraph!.x, paragraph!.width, paragraph!.height]).toEqual([-2, 394, 12, 366, 24])
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
})

// The initiative summary is a plain input in Flow: 15px/23px, ink text and the tertiary placeholder, like the reference's summary line.
test.describe('initiative summary line', () => {
  test.use({ colorScheme: 'light', viewport: { width: 1440, height: 900 } })
  test('matches the reference type and colours', async ({ page, request, workspaceKey }) => {
    const headers = { 'X-Workspace-Key': workspaceKey }
    const initiative = await (await request.post('/api/initiatives', { headers, data: { name: 'Summary line', status: 'active' } })).json() as { slugId: string }
    await page.goto(`/${workspaceKey}/initiative/${initiative.slugId}/overview`)
    const summary = page.locator('[aria-label="Initiative summary"]').first()
    await summary.waitFor()
    await expect(summary).toHaveCSS('font-size', '15px')
    await expect(summary).toHaveCSS('line-height', '23px')
    await expect(summary).toHaveCSS('height', '23px')
    await expect(summary).toHaveCSS('color', 'lch(19.588 1.25 282)')
  })
})
