import { randomUUID } from 'node:crypto'
import { expect, type Locator, type Page } from '@playwright/test'
import type { AccountBootstrap } from '../src/types/flow'
import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, withinBudget, workspaceBootstrap, workspaceHeaders, workspaceRead } from './acceptance-fixture'
import { createReview } from './review-findings-fixture'
import { createFixtureWorkspace, test } from './workspace-fixture'

// Let Playwright intercept the API requests this spec holds open in the production preview.
test.use({ serviceWorkers: 'block' })

async function holdRequest(page: Page, path: RegExp, method: string, reject: boolean | number = false) {
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  const matchesPath = (url: URL) => path.test(url.pathname)
  await page.route(matchesPath, async route => {
    if (route.request().method() !== method) return route.continue()
    await held
    if (reject) await route.fulfill({ status: typeof reject === 'number' ? reject : 422, json: { error: 'Fixture rejected the write' } })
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

  test('shows the Reviews shell while workspace bootstrap is pending', async ({ page, request, workspaceKey }) => {
    await createReview(request, workspaceKey)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const bootstrap = await holdRequest(page, /^\/api\/(issue-records\/)?bootstrap$/, 'GET')
    try {
      await page.goto(`/${workspaceKey}/reviews`)
      const shell = page.locator('.reviews-list-pane[aria-busy="true"]')
      await expect(shell.getByRole('heading')).toHaveText(/^(Reviews|评审|代码评审)$/)
      await expect(shell.locator('.skeleton-rows')).toBeVisible()
      await expect(page.locator('.review-list-row')).toHaveCount(0)
      await crop(shell, 'reviews-bootstrap-pending')
      expect((await bootstrap.finish()).ok()).toBe(true)
      await expect(shell).toHaveCount(0)
      await expect(page.locator('.reviews-tabs')).toBeVisible()
      await expectAcceptanceAppearance(page, profile)
    } finally { bootstrap.release() }
  })

  test('gives immediate bulk label feedback and restores a refused row', async ({ page, request, workspaceKey }) => {
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const names = ['QA', '\u4fdd\u7559 International customer feedback and launch readiness']
    const labels = []
    for (const name of names) {
      const result = await request.post('/api/labels', { headers: workspaceHeaders(workspaceKey), data: { name, resourceType: 'issue' } })
      expect(result.status()).toBe(201)
      labels.push(await result.json() as { id: string })
    }
    await page.goto(`/${workspaceKey}/settings/labels`)
    await expectAcceptanceAppearance(page, profile)
    const row = (name: string) => page.getByTestId('domain-label-row').filter({ has: page.getByText(name, { exact: true }) })
    for (const name of names) {
      const checkbox = row(name).getByRole('checkbox')
      await checkbox.check()
      await expect(checkbox).toBeChecked()
    }
    const bulk = page.locator('.domain-label-bulk')
    const actions = bulk.getByRole('button', { name: /^(Actions|操作)$/ })
    await expect(bulk.locator('strong')).toHaveText('2')
    await actions.hover()
    await page.keyboard.press('Tab')
    await actions.focus()
    await expect(actions.and(page.locator(':focus-visible'))).toHaveCount(1)
    await activate(actions)
    const remove = page.getByRole(profile.phone ? 'option' : 'menuitem', { name: /^(Delete labels…|删除标签…)$/ })
    await expect(remove).toBeVisible()
    await crop(page.getByRole(profile.phone ? 'dialog' : 'menu').filter({ has: remove }), 'bulk-label-actions')
    const accepted = await holdRequest(page, new RegExp(`^/api/labels/${labels[0].id}$`), 'DELETE')
    const refused = await holdRequest(page, new RegExp(`^/api/labels/${labels[1].id}$`), 'DELETE', 403)
    try {
      await withinBudget(page, 'Confirm bulk label deletion', remove, 'click', () => activate(remove), { selector: '.domain-label-bulk', hidden: true })
      await expect(row(names[0])).toHaveCount(0)
      await expect(row(names[1])).toHaveCount(0)
      await crop(page.locator('.domain-labels-page'), 'bulk-label-pending')
      expect((await refused.finish()).status()).toBe(403)
      await expect(row(names[1])).toBeVisible()
      await expect(page.locator('[data-flow-toast][data-kind="error"]')).toContainText('Fixture rejected the write')
      await crop(row(names[1]), 'bulk-label-refused')
      expect((await accepted.finish()).status()).toBe(204)
      await expect(row(names[0])).toHaveCount(0)
      await expect(row(names[1])).toBeVisible()
    } finally { accepted.release(); refused.release() }
  })

  test('opens the editor from the team document create response', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/team/${team.key}/documents`
    await page.goto(path)
    const create = page.getByRole('button', { name: /^(New document|新建文档)$/ }).first()
    const title = page.locator('.document-page .document-title')
    const accepted = await holdRequest(page, /^\/api\/documents$/, 'POST')
    try {
      // A sync reset can replace the directory button before Playwright clicks it.
      await withinBudget(page, 'Create team document', create, 'click', () => activate(create), { selector: '.document-page .document-title' }, '.team-documents-new')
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
    const refused = await holdRequest(page, /^\/api\/documents$/, 'POST', true)
    try {
      await activate(create)
      await expect(title).toBeVisible()
      expect((await refused.finish()).status()).toBe(422)
      await expect(title).toBeHidden()
      await expect(create).toBeEnabled()
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { refused.release() }
  })

  test('shows the project document canvas before create settles', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    const projectName = profile.locale === 'zh-CN' ? '\u89c4\u5212' : 'International product launch and operations readiness'
    const created = await request.post('/api/projects', { headers: workspaceHeaders(workspaceKey), data: { name: projectName, teamIds: [team.id] } })
    expect(created.status()).toBe(201)
    const project = await created.json() as { id: string; slugId: string }
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/project/${encodeURIComponent(project.slugId)}/overview`
    const add = page.getByRole('button', { name: /Add document or link|添加文档或链接/ })
    const create = page.getByRole('menuitem', { name: /Create new document|创建新文档|新建文档/ })
    const selector = '.document-page .document-title'
    const title = page.locator(selector)
    const breadcrumb = page.locator('.document-breadcrumbs').getByRole('link', { name: projectName })
    await page.goto(path)
    const details = page.getByRole('button', { name: /Close project details|关闭项目详情/ })
    await expect(page.locator('.project-overview__resources')).toBeVisible()
    if (profile.phone && await details.isVisible()) await details.tap()

    const refused = await holdRequest(page, /^\/api\/documents$/, 'POST', true)
    try {
      await activate(add)
      await withinBudget(page, 'Create project document (rejected)', create, 'click', () => activate(create), { selector })
      await expect(title).not.toBeEditable()
      await expect(breadcrumb).toBeVisible()
      await expect(page.locator('[data-flow-toast]')).toHaveCount(0)
      await shot(page, 'feedback-project-document-pending')
      await crop(page.locator('.document-header'), 'feedback-project-document-breadcrumb')
      expect((await refused.finish()).status()).toBe(422)
      await expect(title).toBeHidden()
      await expect(add).toBeEnabled()
      await expect(page).toHaveURL(new RegExp(`${path}$`))
      await dismissWriteError(page)
    } finally { refused.release() }

    const accepted = await holdRequest(page, /^\/api\/documents$/, 'POST')
    try {
      await activate(add)
      await withinBudget(page, 'Create project document', create, 'click', () => activate(create), { selector })
      await expect(title).not.toBeEditable()
      const response = await accepted.finish()
      expect(response.status()).toBe(201)
      const document = await response.json() as { id: string; projectIds: string[] }
      expect(document.projectIds).toEqual([project.id])
      await expect(page).toHaveURL(/\/document\//)
      await expect(title).toBeEditable()
      await expect(page.locator(`.collaborative-editor[data-document-id="${document.id}"] .ProseMirror`)).toBeEditable()
      await expectAcceptanceAppearance(page, profile)
      await shot(page, 'feedback-project-document-editor')
      await activate(breadcrumb)
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { accepted.release() }

    const left = await holdRequest(page, /^\/api\/documents$/, 'POST')
    try {
      await activate(add)
      await activate(create)
      await activate(breadcrumb)
      await expect(title).toBeHidden()
      await activate(add)
      await expect(create).toBeDisabled()
      expect((await left.finish()).status()).toBe(201)
      await expect(create).toBeEnabled()
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { left.release() }
  })

  test('opens a search result canvas while its document is read', async ({ page, request, workspaceKey }) => {
    const name = profile.locale === 'zh-CN' ? '\u624b\u518c' : 'International operations readiness and launch checklist'
    const content = 'This body came from the document detail response.'
    const created = await request.post('/api/documents', { headers: workspaceHeaders(workspaceKey), data: { title: name, content } })
    expect(created.status()).toBe(201)
    const document = await created.json() as { id: string; slugId: string }
    // Exercise a search hit outside the loaded directory. Search and the point read still use the fixture API.
    await page.route(workspaceRead, async route => {
      const response = await route.fetch()
      if (!response.ok()) return route.fulfill({ response })
      const payload = await response.json()
      const snapshot = payload.bootstrap ?? payload
      if (Array.isArray(snapshot.documents)) snapshot.documents = snapshot.documents.filter((item: { id: string }) => item.id !== document.id)
      await route.fulfill({ response, json: payload })
    })
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/search`
    const readPath = new RegExp(`^/api/documents/(?:${document.id}|${encodeURIComponent(document.slugId)})$`)
    const search = page.locator('.workspace-search-field input')
    const result = page.locator('.workspace-search-results a').filter({ has: page.getByText(name, { exact: true }) })
    const selector = '.document-page .document-title'
    const title = page.locator(selector)
    async function findDocument() {
      await page.goto(path)
      await search.fill(name)
      await search.press('Enter')
      await expect(result).toBeVisible()
    }

    await findDocument()
    const refused = await holdRequest(page, readPath, 'GET', 404)
    try {
      await withinBudget(page, 'Open document from search (rejected)', result, 'click', () => activate(result), { selector, text: name })
      await expect(title).toHaveValue(name)
      await expect(title).not.toBeEditable()
      await expect(page.locator('.document-editor .ProseMirror')).toHaveCount(0)
      await expect(page.locator('[data-flow-toast]')).toHaveCount(0)
      await shot(page, 'feedback-search-document-pending')
      const response = await refused.finish()
      expect(new URL(response.url()).searchParams.get('history')).toBe('summary')
      expect(response.status()).toBe(404)
      await expect(title).toBeHidden()
      await expect(page.getByText(/Document not found|找不到文档|未找到文档/)).toBeVisible()
    } finally { refused.release() }

    await findDocument()
    const accepted = await holdRequest(page, readPath, 'GET')
    try {
      await withinBudget(page, 'Open document from search', result, 'click', () => activate(result), { selector, text: name })
      await expect(title).not.toBeEditable()
      const response = await accepted.finish()
      expect(new URL(response.url()).searchParams.get('history')).toBe('summary')
      expect(response.status()).toBe(200)
      await expect(title).toBeEditable()
      await expect(page.locator(`.collaborative-editor[data-document-id="${document.id}"] .ProseMirror`)).toHaveText(content)
      await expectAcceptanceAppearance(page, profile)
      await shot(page, 'feedback-search-document-editor')
    } finally { accepted.release() }
  })

  test('opens and submits the composer, then commits the title on Enter and blur', async ({ page, request, workspaceKey }) => {
    const { teams: [team] } = await workspaceBootstrap(request, workspaceKey)
    const projectName = profile.locale === 'zh-CN' ? '\u516c\u6d4b' : 'International launch readiness and partner coordination'
    const createdProject = await request.post('/api/projects', { headers: workspaceHeaders(workspaceKey), data: { name: projectName, teamIds: [team.id] } })
    expect(createdProject.status()).toBe(201)
    const project = await createdProject.json() as { id: string }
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
    const picker = dialog.getByRole('combobox', { name: /^(Change project|更改项目|修改项目)$/ })
    await picker.hover()
    await page.keyboard.press('Tab')
    await picker.focus()
    await expect(picker.and(page.locator(':focus-visible'))).toHaveCount(1)
    await activate(picker)
    await activate(page.getByRole('option', { name: projectName, exact: true }))
    await expect(picker).toContainText(projectName)
    await shot(page, 'feedback-issue-composer')
    const issueCollection = /^\/api\/(issue-records|issues)$/
    const creating = dialog.getByRole('button', { name: /^(Creating…|正在创建…)$/ })
    const feedback = { selector: `${composer} button[type="submit"]:disabled`, text: profile.locale === 'zh-CN' ? '正在创建…' : 'Creating…' }
    const refused = await holdRequest(page, issueCollection, 'POST', true)
    try {
      await withinBudget(page, 'Submit issue composer (rejected)', submit, 'click', () => activate(submit), feedback)
      await expect(creating).toBeDisabled()
      await expect(title).toHaveText(draft)
      await expect(body).toHaveText(description)
      await crop(creating, 'issue-creating')
      expect((await refused.finish()).status()).toBe(422)
      await expect(submit).toBeEnabled()
      await expect(title).toHaveText(draft)
      await expect(body).toHaveText(description)
      await expect(picker).toContainText(projectName)
      await expect(page).toHaveURL(new RegExp(`${path}$`))
    } finally { refused.release() }

    const created = await holdRequest(page, issueCollection, 'POST')
    const issue = await (async () => {
      try {
        await withinBudget(page, 'Submit issue composer', submit, 'click', () => activate(submit), feedback)
        await expect(creating).toBeDisabled()
        const reply = await created.finish()
        expect(reply.status()).toBe(201)
        return await reply.json() as { id: string; identifier: string; project?: { id: string } }
      } finally { created.release() }
    })()
    expect(issue.project?.id).toBe(project.id)
    await expect(page).toHaveURL(new RegExp(`/issue/${issue.identifier}(?:/|$)`))
    const issueTitle = page.locator(`.issue-view ${titleField}`).first()
    const breadcrumb = page.locator('.issue-breadcrumb')
    await expect(dialog).toBeHidden()
    await dismissWriteError(page)
    const renamed = 'Launch readiness follow-up and review with the extended team'
    await issueTitle.fill(renamed)
    const editPath = new RegExp(`^/api/(issue-records|issues)/${issue.id}$`)
    const accepted = await holdRequest(page, editPath, 'PATCH')
    try {
      await withinBudget(page, 'Commit title with Enter', issueTitle, 'keydown', () => issueTitle.press('Enter'), { selector: '.issue-breadcrumb', text: renamed })
      expect((await accepted.finish()).ok()).toBe(true)
      await expect(breadcrumb).toContainText(renamed)
      await shot(page, 'feedback-issue-breadcrumb')
    } finally { accepted.release() }

    const attempted = 'Title that fails to save'
    await issueTitle.fill(attempted)
    const rejected = await holdRequest(page, editPath, 'PATCH', true)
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
      const write = await holdRequest(page, resourcePath, 'PATCH', reject)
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
    // Auth-disabled tests share an account. Time the picker with this case's memberships.
    await page.route('**/api/account/bootstrap', async route => {
      const response = await route.fetch()
      if (!response.ok()) return route.fulfill({ response })
      const account = await response.json() as AccountBootstrap
      account.workspaces = account.workspaces.filter(({ workspace }) =>
        workspace.urlKey === workspaceKey || workspace.urlKey === alternate.urlKey,
      )
      await route.fulfill({ response, json: account })
    })
    await page.goto(`/${workspaceKey}/issues/all`)
    const addFilter = page.locator('[data-filter-menu-trigger]:visible').first()
    for (const [category, name] of [['Assignee', viewer.displayName], ['Team', team.name]]) {
      const categorySelector = `[data-variant=root] [data-value="${category}"]`
      await withinBudget(page, `Open filters for ${category}`, addFilter, 'click', () => activate(addFilter), { selector: categorySelector })
      const row = page.locator(`${categorySelector}[aria-disabled=false]`).first()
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
    const refused = await holdRequest(page, writePath, 'POST', true)
    try {
      await withinBudget(page, 'Save view (rejected)', submit, 'click', () => activate(submit), feedback)
      await expect(name).toBeHidden()
      await expect(page.locator(feedback.selector).filter({ hasText: draft }).first()).toBeVisible()
      expect((await refused.finish()).status()).toBe(422)
      await expect(name).toHaveValue(draft)
    } finally { refused.release() }
    await dismissWriteError(page)

    const accepted = await holdRequest(page, writePath, 'POST')
    try {
      await withinBudget(page, 'Save view', submit, 'click', () => activate(submit), feedback)
      expect((await accepted.finish()).status()).toBe(201)
      await expect(page).toHaveURL(/\/view\//)
      await expect(page.locator(feedback.selector).filter({ hasText: draft }).first()).toBeVisible()
      await shot(page, 'feedback-saved-view')
    } finally { accepted.release() }
  })
})
