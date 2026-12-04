import { randomUUID } from 'node:crypto'
import { expect, type Locator, type Page } from '@playwright/test'
import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { createFixtureWorkspace, test } from './workspace-fixture'

type Feedback = { selector: string; text?: string; hidden?: boolean }

async function withinBudget(page: Page, label: string, trigger: Locator, event: 'click' | 'pointerover' | 'keydown' | 'blur', act: () => Promise<unknown>, feedback: Feedback) {
  await expect(trigger).toBeVisible()
  await trigger.evaluate((element, { event, feedback, label }) => {
    element.addEventListener(event, input => {
      const start = input.timeStamp
      const observeFrame = () => {
        const shown = Array.from(document.querySelectorAll(feedback.selector)).some(target => {
          if (feedback.text && !target.textContent?.includes(feedback.text)) return false
          const rect = target.getBoundingClientRect()
          return rect.width > 0 && rect.height > 0 && rect.bottom > 0 && rect.top < innerHeight &&
            rect.right > 0 && rect.left < innerWidth && target.checkVisibility({ opacityProperty: true, visibilityProperty: true })
        })
        if (shown !== Boolean(feedback.hidden)) performance.measure(label, { start })
        else if (performance.now() - start < 3000) requestAnimationFrame(observeFrame)
      }
      requestAnimationFrame(observeFrame)
    }, { capture: true, once: true })
  }, { event, feedback, label })
  await act()
  const measured = await page.waitForFunction(name => performance.getEntriesByName(name)[0]?.duration, label, { timeout: 3500 })
  const ms = await measured.jsonValue()
  test.info().annotations.push({ type: 'visible feedback', description: `${label}: ${Math.round(ms)} ms` })
  expect(ms, label).toBeLessThan(300)
}

async function holdWrite(page: Page, path: RegExp, method: string, reject = false) {
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  const matchesPath = (url: URL) => path.test(url.pathname)
  await page.route(matchesPath, async route => {
    if (route.request().method() !== method) return route.continue()
    await held
    if (reject) await route.fulfill({ status: 422, json: { error: 'Fixture rejected the write' } })
    else await route.continue()
  })
  const response = page.waitForResponse(reply => matchesPath(new URL(reply.url())) && reply.request().method() === method)
  void response.catch(() => undefined)
  const finish = async () => {
    release()
    const reply = await response
    await page.unroute(matchesPath)
    return reply
  }
  return { finish, release }
}

async function dismissWriteError(page: Page) {
  const toast = page.locator('[data-flow-toast][data-kind="error"]').filter({ hasText: 'Fixture rejected the write' })
  if (!(await toast.isVisible())) return
  await toast.locator('.flow-toast__close').click()
  await expect(toast).toBeHidden()
}

const composer = '[role="dialog"]:has(.title-editor)'
const titleField = '.title-editor[contenteditable=true]'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })

  const activate = (trigger: Locator) => profile.phone ? trigger.tap() : trigger.click()
  const capture = ['desktop-en-US-light', 'phone-zh-CN-dark', 'phone-375-zh-CN-dark'].includes(profile.name)
  const shot = async (page: Page, name: string) => {
    if (capture) await acceptanceShot(page, name, profile.name)
  }
  const crop = async (region: Locator, name: string) => {
    if (capture) await acceptanceCrop(region, `${name}-${profile.name}`)
  }

  test('opens the editor from the team document create response', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/team/${team.key}/documents`
    await page.goto(path)
    const create = page.getByRole('button', { name: /^(New document|新建文档)$/ }).first()
    const title = page.locator('.document-page .document-title')
    const accepted = await holdWrite(page, /^\/api\/documents$/, 'POST')
    try {
      await withinBudget(page, 'Create team document', create, 'click', () => activate(create), { selector: '.document-page .document-title' })
      await expect(title).not.toBeEditable()
      await shot(page, 'feedback-document-pending')
      const response = await accepted.finish()
      expect(response.status()).toBe(201)
      const document = await response.json() as { id: string; teamIds: string[] }
      expect(document.teamIds).toContain(team.id)
      await expect(page).toHaveURL(/\/document\//)
      await expect(title).toBeEditable()
      await expect(page.locator(`.collaborative-editor[data-document-id="${document.id}"] .ProseMirror`)).toBeEditable()
      await expectAcceptanceAppearance(page, profile)
      await shot(page, 'feedback-document-editor')
    } finally { accepted.release() }

    await page.goto(path)
    const refused = await holdWrite(page, /^\/api\/documents$/, 'POST', true)
    try {
      await activate(create)
      await expect(title).toBeVisible()
      expect((await refused.finish()).status()).toBe(422)
      await expect(title).toBeHidden()
      await expect(create).toBeEnabled()
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { refused.release() }
  })

  test('opens and submits the composer, then commits the title on Enter and blur', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/team/${team.key}/all`
    await page.goto(path)
    await expect(page.locator('[data-issue-explorer]')).toBeVisible()
    const create = page.locator('.phone-create-issue:visible').first()
    const opensByTap = profile.phone && await create.isVisible()
    await withinBudget(page, 'Open issue composer', opensByTap ? create : page.locator('body'), opensByTap ? 'click' : 'keydown',
      () => opensByTap ? create.tap() : page.keyboard.press('c'), { selector: `${composer} ${titleField}` })
    const dialog = page.locator(composer)
    const title = dialog.locator(titleField)
    const submit = dialog.getByRole('button', { name: /^(Create issue|创建事项)$/ })
    const draft = profile.locale === 'zh-CN' ? '事项' : 'A short issue'
    const body = dialog.locator('.description-editor[contenteditable=true]')
    await title.fill(draft)
    await title.press('Enter')
    await expect(body).toBeFocused()
    const description = 'Follow-up details'
    await body.fill(description)
    await shot(page, 'feedback-issue-composer')
    const issueCollection = /^\/api\/(issue-records|issues)$/
    const refused = await holdWrite(page, issueCollection, 'POST', true)
    try {
      await withinBudget(page, 'Submit issue composer (rejected)', submit, 'click', () => activate(submit), { selector: composer, hidden: true })
      expect((await refused.finish()).status()).toBe(422)
      await expect(title).toHaveText(draft)
      await expect(body).toHaveText(description)
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { refused.release() }

    const created = await holdWrite(page, issueCollection, 'POST')
    const issue = await (async () => {
      try {
        await withinBudget(page, 'Submit issue composer', submit, 'click', () => activate(submit), { selector: composer, hidden: true })
        const reply = await created.finish()
        expect(reply.status()).toBe(201)
        return await reply.json() as { id: string; identifier: string }
      } finally { created.release() }
    })()
    await expect(page).toHaveURL(new RegExp(`/issue/${issue.identifier}(?:/|$)`))
    const issueTitle = page.locator(`.issue-view ${titleField}`).first()
    const breadcrumb = page.locator('.issue-breadcrumb')
    await expect(dialog).toBeHidden()
    await dismissWriteError(page)
    const renamed = 'Launch readiness follow-up and review with the extended team'
    await issueTitle.fill(renamed)
    const editPath = new RegExp(`^/api/(issue-records|issues)/${issue.id}$`)
    const accepted = await holdWrite(page, editPath, 'PATCH')
    try {
      await withinBudget(page, 'Commit title with Enter', issueTitle, 'keydown', () => issueTitle.press('Enter'), { selector: '.issue-breadcrumb', text: renamed })
      expect((await accepted.finish()).ok()).toBe(true)
      await expect(breadcrumb).toContainText(renamed)
      await shot(page, 'feedback-issue-breadcrumb')
    } finally { accepted.release() }

    const attempted = 'Title that fails to save'
    await issueTitle.fill(attempted)
    const rejected = await holdWrite(page, editPath, 'PATCH', true)
    try {
      await withinBudget(page, 'Commit title on blur', issueTitle, 'blur', () => issueTitle.press('Tab'), { selector: '.issue-breadcrumb', text: attempted })
      expect((await rejected.finish()).status()).toBe(422)
      await expect(breadcrumb).toContainText(renamed)
    } finally { rejected.release() }
  })

  test('optimistically toggles project link pins and rolls back a rejected unpin', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    const headers = workspaceHeaders(workspaceKey)
    const created = await request.post('/api/projects', { headers, data: { name: 'Project resources', teamIds: [team.id] } })
    expect(created.status()).toBe(201)
    const project = await created.json() as { id: string; slugId: string }
    const linked = await request.post(`/api/projects/${project.id}/resources`, { headers, data: { type: 'link', title: '手册', url: 'https://example.test/handbook' } })
    expect(linked.status()).toBe(201)
    const resource = await linked.json() as { id: string }
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/project/${project.slugId}/overview`)
    if (profile.phone) {
      const details = page.getByRole('button', { name: /Close project details|关闭项目详情/ })
      await expect(page.locator('.project-overview__resources')).toBeVisible()
      if (await details.isVisible()) await details.tap()
    }
    await activate(page.getByRole('button', { name: '手册 actions' }))
    await page.getByRole('menuitem', { name: /Pin to team|固定到团队/ }).press('ArrowRight')
    const pin = page.getByRole('menuitemcheckbox').filter({ hasText: team.name })
    const resourcePath = new RegExp(`^/api/projects/${project.id}/resources/${resource.id}$`)
    for (const { checked, reject, label } of [
      { checked: true, reject: false, label: 'Pin project link' },
      { checked: false, reject: true, label: 'Unpin project link (rejected)' },
      { checked: false, reject: false, label: 'Unpin project link' },
    ]) {
      await expect(pin).toHaveAttribute('aria-checked', String(!checked))
      const write = await holdWrite(page, resourcePath, 'PATCH', reject)
      try {
        await withinBudget(page, label, pin, 'click', () => activate(pin), { selector: `[role="menuitemcheckbox"][aria-checked="${checked}"]`, text: team.name })
        await expect(pin).toHaveAttribute('aria-disabled', 'true')
        if (checked) await shot(page, 'feedback-project-pin')
        expect((await write.finish()).status()).toBe(reject ? 422 : 200)
        await expect(pin).toBeEnabled()
        await expect(pin).toHaveAttribute('aria-checked', String(reject ? !checked : checked))
      } finally { write.release() }
    }
  })

  test('opens both filter submenus and the workspace picker', async ({ page, request, workspaceKey }) => {
    const person = profile.locale === 'zh-CN' ? '\u6797\u821f' : 'Alexandria Catherine Montgomery Wellington'
    expect((await request.patch('/api/account/profile', {
      headers: workspaceHeaders(workspaceKey), data: { displayName: person, username: 'feedback-reviewer' },
    })).ok()).toBe(true)
    const { teams: [team], viewer } = await workspaceBootstrap(request, workspaceKey)
    const alternate = await createFixtureWorkspace(request, 'Field Office 办公', `browser-${randomUUID()}`)
    const alternateName = `Field Office 办公 ${alternate.urlKey.slice(-8)}`
    await setAcceptanceAppearance(page, profile, workspaceKey, alternate.urlKey)
    await page.goto(`/${workspaceKey}/issues/all`)
    const addFilter = page.locator('[data-filter-menu-trigger]:visible').first()
    for (const [category, name] of [['Assignee', viewer.displayName], ['Team', team.name]]) {
      await activate(addFilter)
      const row = page.locator(`[data-variant=root] [data-value="${category}"]`).first()
      const submenu = `[data-field="${category.toLowerCase()}"]`
      const choice = page.locator(submenu).getByRole('option', { name, exact: true }).first()
      await withinBudget(page, `Open ${category} filter`, row, profile.phone ? 'click' : 'pointerover', () => profile.phone ? row.tap() : row.hover(), { selector: `${submenu} [role="option"]`, text: name })
      await shot(page, `feedback-filter-${category.toLowerCase()}`)
      await activate(choice)
      const chip = page.locator('[data-filter-chip]').filter({ hasText: name }).first()
      await expect(chip).toBeVisible()
      await expect(page.locator(submenu)).toBeHidden()
      if (category === 'Assignee') await crop(chip, 'assignee-chip')
    }

    if (profile.phone) await page.locator('[data-sidebar-trigger]:visible').first().tap()
    await activate(page.locator('.workspace-menu-trigger:visible').first())
    const switcher = profile.phone ? page.getByRole('option', { name: /^(Switch workspace|切换工作区)$/ }) : page.locator('[data-workspace-switch-trigger]')
    const alternateRow = page.getByText(alternateName, { exact: true }).filter({ visible: true }).first()
    await withinBudget(page, 'Open workspace picker', switcher, profile.phone ? 'click' : 'pointerover', () => profile.phone ? switcher.tap() : switcher.hover(), { selector: '.workspace-option-name', text: alternateName })
    await shot(page, 'feedback-workspace-picker')
    await activate(alternateRow)
    await expect(page).toHaveURL(new RegExp(`/${alternate.urlKey}/`))
  })

  test('shows the named view while saving and restores its editor on failure', async ({ page, workspaceKey }) => {
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/views/issues`)
    const create = page.getByTestId('views-directory').locator('header button[aria-label]:not([data-sidebar-trigger])').filter({ visible: true }).last()
    await activate(create)
    const name = page.getByRole('textbox', { name: /^(View name|视图名称)$/ })
    const draft = '交付 A long view name for the release readiness and coordination queue'
    await name.fill(draft)
    const submit = page.getByRole('button', { name: /^(Save|保存|Create view|创建视图)$/ })
    const feedback = { selector: '[data-new-content-view-header-title] [data-i18n-ignore]', text: draft }
    const writePath = /^\/api\/views$/
    const refused = await holdWrite(page, writePath, 'POST', true)
    try {
      await withinBudget(page, 'Save view (rejected)', submit, 'click', () => activate(submit), feedback)
      await expect(name).toBeHidden()
      await expect(page.locator(feedback.selector).filter({ hasText: draft }).first()).toBeVisible()
      expect((await refused.finish()).status()).toBe(422)
      await expect(name).toHaveValue(draft)
    } finally { refused.release() }
    await dismissWriteError(page)

    const accepted = await holdWrite(page, writePath, 'POST')
    try {
      await withinBudget(page, 'Save view', submit, 'click', () => activate(submit), feedback)
      expect((await accepted.finish()).status()).toBe(201)
      await expect(page).toHaveURL(/\/view\//)
      await expect(page.locator(feedback.selector).filter({ hasText: draft }).first()).toBeVisible()
      await shot(page, 'feedback-saved-view')
    } finally { accepted.release() }
  })
})
