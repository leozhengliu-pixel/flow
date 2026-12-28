import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, withinBudget, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { test } from './workspace-fixture'
import { expect, type Request } from '@playwright/test'
import type { Project } from '../src/types/flow'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  test('keeps Activity controls reachable when opening a project', async ({ page, request, workspaceKey }) => {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const created = await request.post('/api/projects', { headers: workspaceHeaders(workspaceKey), data: { name: 'Project activity', teamIds: [bootstrap.teams[0].id] } })
    expect(created.status()).toBe(201)
    const project = await created.json() as Project
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/project/${project.slugId}/activity`)
    const update = page.getByRole('tab', { name: /^(Update|更新)$/ })
    const composer = page.locator('.project-activity__composer')
    await expect(composer).toBeVisible({ timeout: 15_000 })
    if (profile.name === 'desktop-en-US-light') {
      await acceptanceCrop(composer, 'activity-resting')
      await update.hover()
      await acceptanceCrop(composer, 'activity-hover')
      await update.press('Tab')
      await expect(composer.locator(':focus-visible')).toHaveCount(1)
      await acceptanceCrop(composer, 'activity-focus-visible')
    }
    await update.click({ timeout: 5000 })
    await expect(update).toHaveAttribute('aria-selected', 'true')
    await expect(page.getByRole('button', { name: /^(Post update|发布更新)$/ })).toBeDisabled()
    await expectAcceptanceAppearance(page, profile)
    await acceptanceShot(page, 'activity', profile.name)
    if (profile.phone) {
      const toggle = page.getByRole('button', { name: /^(Open|Close) project details$|^[打开关闭]{2}项目详情$/ })
      await toggle.click()
      await expect(page.locator('.project-details-sidebar')).toBeVisible()
      if (profile.name === 'phone-zh-CN-dark') await acceptanceCrop(page.locator('.project-details-sidebar'), 'activity-details-open')
      await toggle.click()
      await update.click({ trial: true })
    }
  })

  test('edits an acknowledged update after an older Activity read returns', async ({ page, request, workspaceKey }) => {
    const bootstrap = await workspaceBootstrap(request, workspaceKey)
    const headers = workspaceHeaders(workspaceKey)
    const created = await request.post('/api/projects', { headers, data: { name: 'Project status', teamIds: [bootstrap.teams[0].id] } })
    expect(created.status()).toBe(201)
    const project = await created.json() as Project
    const path = `/${workspaceKey}/project/${project.slugId}/activity`
    const updates = `/api/projects/${project.id}/updates`
    await setAcceptanceAppearance(page, profile, workspaceKey)
    let release!: () => void
    const held = new Promise<void>(resolve => { release = resolve })
    let releasePost!: () => void
    const postHeld = new Promise<void>(resolve => { releasePost = resolve })
    // Simulate an old reply that still arrives after the initial realtime sync cancels its read.
    const lateReply = await page.addInitScript(path => {
      const fetch = window.fetch
      window.fetch = (input, init) => {
        if (input !== path || (init?.method ?? 'GET') !== 'GET') return fetch(input, init)
        window.fetch = fetch
        return fetch(input, { ...init, signal: null })
      }
    }, updates)
    let heldRead: Request | undefined
    let snapshotCaptured = false
    await page.route(url => url.pathname === updates, async route => {
      if (route.request().method() === 'POST') {
        await postHeld
        return route.continue()
      }
      if (route.request().method() !== 'GET' || heldRead) return route.continue()
      heldRead = route.request()
      const stale = await route.fetch()
      snapshotCaptured = true
      await held
      await route.fulfill({ response: stale })
    })
    try {
      await page.goto(path)
      // This case isolates the read/write ordering even on builds with the phone overlay regression.
      await expect(page.locator('.project-activity__composer')).toBeVisible({ timeout: 15_000 })
      const close = page.getByRole('button', { name: /Close project details|关闭项目详情/ })
      if (profile.phone && await close.count()) await close.click()
      await page.getByRole('tab', { name: /^(Update|更新)$/ }).click()
      await expect.poll(() => snapshotCaptured).toBe(true)
      await lateReply.dispose()
      const body = 'Delivered the first milestone.'
      await page.locator('.project-activity__editor .ProseMirror').fill(body)
      const posted = page.waitForResponse(response => new URL(response.url()).pathname === updates && response.request().method() === 'POST')
      const submit = page.getByRole('button', { name: /^(Post update|发布更新)$/ })
      await withinBudget(page, 'Show project update posting', submit, 'click', () => submit.click(), {
        selector: '.project-activity__composer .is-submit:disabled', text: profile.locale === 'zh-CN' ? '正在发布…' : 'Posting…',
      })
      releasePost()
      expect((await posted).status()).toBe(201)
      const entry = page.locator('.project-activity__update').filter({ hasText: body })
      await entry.getByRole('button', { name: /Open update menu|打开更新菜单/ }).click()
      const edit = page.getByRole('menuitem', { name: /^(Edit|编辑)$/ })
      await expect(edit).toBeVisible()
      const old = page.waitForResponse(response => response.request() === heldRead)
      release()
      expect(await (await old).json()).toEqual([])
      await edit.click({ timeout: 4000 })
      const input = page.locator('.project-activity__edit-body [contenteditable], .project-activity__edit-body[contenteditable]').first()
      await expect(input).toHaveText(body)
      await expectAcceptanceAppearance(page, profile)
      await acceptanceShot(page, 'activity-edit', profile.name)
      const revised = 'Delivered the first milestone and scheduled the next review.'
      await input.fill(revised)
      await page.getByRole('button', { name: /^(Save update|保存更新)$/ }).click()
      const revisedEntry = page.locator('.project-activity__update').filter({ hasText: revised })
      await expect(revisedEntry).toBeVisible()
      if (profile.name === 'phone-zh-CN-dark') await acceptanceCrop(revisedEntry, 'activity-saved')
      await page.reload()
      await expect(page.locator('.project-activity__update').filter({ hasText: revised })).toBeVisible()
    } finally {
      releasePost()
      release()
    }
  })
})
