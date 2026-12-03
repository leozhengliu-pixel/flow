import { expect } from '@playwright/test'
import { acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import type { FlowDocument } from '../src/types/flow'

for (const profile of acceptanceProfiles) test.describe(`document template button ${profile.name}`, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('offers the templates of a new empty document as a plain Template button and applies the pick', async ({ page, request, workspaceKey }) => {
    const headers = workspaceHeaders(workspaceKey)
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const team = bootstrap.teams[0]
    for (const template of [
      { name: 'Kickoff plan', teamId: '', title: 'Project kickoff', content: '# Goals\n\nWrite the goals here.', contentData: { type: 'doc', content: [{ type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: 'Goals' }] }, { type: 'paragraph', content: [{ type: 'text', text: 'Write the goals here.' }] }] } },
      { name: 'Team retro', teamId: team.id, title: 'Retro', content: '# What went well', contentData: { type: 'doc', content: [{ type: 'heading', attrs: { level: 1 }, content: [{ type: 'text', text: 'What went well' }] }] } },
    ]) expect((await request.post('/api/document-templates', { headers, data: template })).status()).toBe(201)
    const created = await request.post('/api/documents', { headers, data: { title: '', teamIds: [team.id] } })
    const doc = await created.json() as FlowDocument
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${doc.slugId}`)
    await expectAcceptanceAppearance(page, profile)

    const zh = profile.locale === 'zh-CN'
    const button = page.getByRole('button', { name: zh ? '模板' : 'Template', exact: true })
    await expect(button).toBeVisible()
    // A muted 28px pill in the title row: icon and label, no chevron, no border.
    const box = (await button.boundingBox())!
    expect(box.height).toBe(28)
    await expect(button).toHaveCSS('font-size', '12px')
    await expect(button).toHaveCSS('border-radius', '9999px')
    await expect(button.locator('svg')).toHaveCount(1)
    const title = (await page.getByRole('textbox', { name: /Document title|文档标题/ }).boundingBox())!
    expect(box.y).toBeGreaterThanOrEqual(title.y)
    expect(box.y + box.height).toBeLessThanOrEqual(title.y + title.height + 4)
    expect(box.x).toBeGreaterThan(title.x + 100)
    await expect(page.locator('.document-icon-row .document-template-button')).toHaveCount(0)

    // The menu is a plain list grouped by workspace and team: no search field.
    await button.click()
    const menu = page.getByRole('listbox').first()
    await expect(menu).toBeVisible()
    await expect(page.getByRole('combobox')).toHaveCount(0)
    await expect(page.getByRole('option', { name: /Kickoff plan/ })).toBeVisible()
    await expect(page.getByRole('option', { name: /Team retro/ })).toBeVisible()
    await acceptanceShot(page, 'document-template-menu', profile.name)

    // Picking one applies it: the title and body arrive and the button goes away.
    await page.getByRole('option', { name: /Kickoff plan/ }).click()
    await expect(page.getByRole('textbox', { name: /Document title|文档标题/ })).toHaveValue('Project kickoff')
    await expect(page.locator('.document-editor')).toContainText('Write the goals here.')
    await expect(button).toHaveCount(0)
  })

  test('shows no Template button when the workspace has no templates or the body has text', async ({ page, request, workspaceKey }) => {
    const headers = workspaceHeaders(workspaceKey)
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const blank = await (await request.post('/api/documents', { headers, data: { title: '', teamIds: [bootstrap.teams[0].id] } })).json() as FlowDocument
    const written = await (await request.post('/api/documents', { headers, data: { title: 'Has text', content: 'Already written.', teamIds: [bootstrap.teams[0].id] } })).json() as FlowDocument
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/document/${blank.slugId}`)
    await expect(page.locator('.document-meta-trigger')).toBeVisible()
    await expect(page.locator('.document-template-button')).toHaveCount(0)
    expect((await request.post('/api/document-templates', { headers, data: { name: 'Plan', teamId: '', title: 'Plan', content: '# Plan' } })).status()).toBe(201)
    await page.goto(`/${workspaceKey}/document/${written.slugId}`)
    await expect(page.locator('.document-meta-trigger')).toBeVisible()
    await expect(page.locator('.document-template-button')).toHaveCount(0)
    await page.goto(`/${workspaceKey}/document/${blank.slugId}`)
    await expect(page.locator('.document-template-button')).toBeVisible()
  })
})
