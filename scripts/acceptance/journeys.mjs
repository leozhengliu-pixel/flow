import assert from 'node:assert/strict'
import { setTimeout as sleep } from 'node:timers/promises'
import { gone, route, timeout, visible } from './observe.mjs'
import { bodyTiming, fuzzDocumentBody, observeDocumentBody } from './document-body.mjs'

export const editor = page => page.locator('.document-editor .ProseMirror[contenteditable=true]').first()
export const issueRows = page => page.locator('[data-issue-row-id]').first()

export function checkSimilarIssues(rows) {
  // The other three R05 inspections tie on terms, newest update first.
  assert.deepEqual(rows, [
    'HB01-23\nInspect harbor signal relay R05-C',
    'HB01-24\nInspect harbor signal relay R05-D',
    'HB01-21\nInspect harbor signal relay R05-A',
  ])
}

export function documentCanvasFeedback(page, title) {
  const selector = '.document-page .document-title'
  return { feedback: visible(page.locator(selector)), frameFeedback: { selector, text: title } }
}
const issueTitleSelector = '[contenteditable=true][aria-label="Issue title"], [contenteditable=true][aria-label="事项标题"]'
export const issueTitle = page => page.locator(issueTitleSelector).filter({ visible: true }).first()
const documentButton = /^(New document|新建文档)$/
const docsMenu = /^(Documents|文档)$/
// Radix opens on pointerdown. Measure the visible menu item from that input.
const projectResourceMenuFeedback = { selector: '.project-overview__resource-menu [role="menuitem"]', input: 'pointerdown' }
const post = (path, status = 201) => ({ method: 'POST', path, status, unique: status === 201 })
const patch = path => ({ method: 'PATCH', path, status: 200 })
const remove = path => ({ method: 'DELETE', path, status: 204 })
const goto = (page, path) => page.goto(path, { waitUntil: 'commit', timeout })
const asText = string => new RegExp(string.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))

// The background writers' document writes invalidate the issue journal. The
// list's authorization refresh that follows shows skeleton rows and closes an
// open filter submenu on purpose (the filter menu's optionsPending reset), and
// a pointer resting on the row sends no new hover. An observer armed before
// each hover counts those refreshes, so one that starts and ends within the
// hover is not missed; after one, the pointer moves off the row and back.
export async function openFilterSubmenu({ page, act, mobile }, category, row, submenu) {
  const selector = `[data-field="${category.toLowerCase()}"]`
  for (let attempt = 0; ; attempt++) {
    const refreshes = await page.evaluateHandle(() => {
      const state = { count: 0, busy: false }
      const check = () => {
        const busy = Boolean(document.querySelector('[aria-busy="true"] > .skeleton-rows'))
        if (busy && !state.busy) state.count++
        state.busy = busy
      }
      const observer = new MutationObserver(check)
      observer.observe(document.body, { subtree: true, childList: true, attributes: true, attributeFilter: ['aria-busy'] })
      state.stop = () => observer.disconnect()
      return state
    })
    let refreshed
    try {
      await act(attempt ? `Open ${category} filter again after a list refresh` : `Open ${category} filter`, async () => {
        if (attempt && !mobile) await page.locator('[data-variant=root] [cmdk-input]').hover()
        await (mobile ? row.tap() : row.hover())
      }, () => page.waitForFunction(([state, selector]) => state.count > 0 ||
        [...document.querySelectorAll(selector)].some(element => element.checkVisibility()), [refreshes, selector], { timeout }))
      refreshed = await refreshes.evaluate(state => state.count > 0)
    } finally {
      await refreshes.evaluate(state => state.stop()).catch(() => {})
      await refreshes.dispose()
    }
    if (!refreshed) return
    await gone(page.locator('[aria-busy="true"] > .skeleton-rows').first())()
    await visible(row)()
    if (await submenu.isVisible()) return
    if (attempt === 2) throw new Error(`three list refreshes in a row closed the ${category} filter submenu`)
  }
}

export async function runJourneys({ page, context, seed, meter, probe, prefix, mobile, bodyMetrics, resourceSample, resourceSamples }) {
  const { run, step } = meter
  const root = `/${seed.workspace}`
  const team = seed.teams[0]
  const teamBase = `${root}/team/${team.key}`
  const docs = `${teamBase}/documents`
  const issues = `${teamBase}/all`
  const overview = `${teamBase}/overview`
  const project = `${root}/project/${seed.projectSlug}/overview`
  const button = (name, scope = page) => scope.getByRole('button', { name }).filter({ visible: true }).first()
  const link = (href, scope = page) => scope.locator(`a[href="${href}"]:visible`).first()
  const option = name => page.getByRole('option', { name }).filter({ visible: true }).first()
  const menu = name => page.getByRole('menuitem', { name }).filter({ visible: true }).first()
  const field = name => page.getByRole('textbox', { name }).filter({ visible: true }).first()
  const views = page.locator('.team-home-tabs')
  const resourceRow = title => page.locator('.team-resource-row').filter({ hasText: title }).first()
  const promisedNotice = page.locator('[data-flow-toast], [role="status"]').filter({ hasText: /saving|confirm|创建|保存|确认/i }).first()
  const body = observeDocumentBody(page)
  const click = (name, target, done, extra = {}) => step(name, { click: target, done, ...extra })
  const open = (name, path, target) => step(name, { act: () => goto(page, path), done: visible(target), navigation: true })
  const act = (name, action, done, extra) => step(name, { act: action, done, ...extra })
  const read = async (path) => (await probe('GET', path)).json()
  const findOne = async (path, candidate, select = data => data.nodes ?? data.items ?? data) => {
    const rows = select(await read(path))
    assert.ok(Array.isArray(rows), 'duplicate check requires a collection response')
    assert.equal(rows.filter(candidate).length, 1, 'expected exactly one persisted entity')
  }
  const missing = locator => async () => {
    await locator.waitFor({ state: 'detached', timeout })
    assert.equal(await locator.count(), 0)
  }
  async function closeMobileProjectDetails() {
    const closeDetails = button(/Close project details|关闭项目详情/)
    if (mobile && await closeDetails.isVisible()) {
      await click('Close project details', closeDetails, gone(page.locator('.project-details-sidebar').first()))
    }
  }
  async function openProjectResources(name, add) {
    await open(name, project, add)
    await closeMobileProjectDetails()
  }
  async function twoTabs(path, check) {
    const second = await context.newPage()
    try {
      await goto(second, path)
      await check(second)
      await page.reload({ waitUntil: 'commit', timeout })
      await check(page)
    } finally { await second.close() }
  }

  await run('team-pages', async () => {
    await open('Open team Issues', issues, issueRows(page))
    const home = page.locator(`a[href="${overview}"]:visible`).first()
    const homeReady = visible(page.getByRole('heading', { name: /Team resources|团队资源/ }))
    if (await home.isVisible()) await click('Open team Home from the sidebar', home, homeReady)
    else await open('Open team Overview', overview, page.getByRole('heading', { name: /Team resources|团队资源/ }))
    async function teamTab(name, href, title, done) {
      const direct = link(href, views)
      if (await direct.isVisible()) await click(name, direct, done)
      else {
        const overflow = views.locator('[aria-haspopup=menu], button.team-home-tabs-overflow-pill').filter({ visible: true }).first()
        await click('Open team tabs menu', overflow, visible(menu(title)))
        await click(name, menu(title), done)
      }
    }
    await teamTab('Select Documents tab', docs, docsMenu, visible(button(documentButton)))
    await teamTab('Select Overview tab', overview, /^(Overview|概览)$/, homeReady)
  })

  const fuzzDurationMs = Number(process.env.ACCEPTANCE_BODY_FUZZ_MS ?? 0)
  for (const parent of ['team', 'project']) await run(`${parent}-document`, async () => {
    const trigger = parent === 'team' ? button(documentButton) : button(/Add document or link|添加文档或链接/)
    if (parent === 'team') await open('Open team Documents', docs, trigger)
    else {
      await openProjectResources('Open project Overview', trigger)
      await click('Open Add document or link menu', trigger, visible(menu(/Create new document|创建新文档|新建文档/)), { frameFeedback: projectResourceMenuFeedback })
    }
    const create = parent === 'team' ? trigger : menu(/Create new document|创建新文档|新建文档/)
    const created = await click('Create document and open the editor', create, visible(editor(page)), {
      write: post('/api/documents'),
      ...documentCanvasFeedback(page),
    })
    const documentPath = new URL(page.url()).pathname
    assert.match(documentPath, /\/document\//)
    assert.equal((parent === 'team' ? created.teamIds : created.projectIds).includes(parent === 'team' ? team.id : seed.project), true)
    await poll(() => body.joins.has(created.id))
    const usesDeltas = body.joins.get(created.id)
    const { apiMiB, apiCPUPercent } = await resourceSample()
    const apiWithOneEditor = { apiMiB, apiCPUPercent }
    const line = `${prefix} ${parent} autosave checkpoint.`
    await editor(page).click()
    const typedAt = performance.now()
    body.typed()
    await page.keyboard.insertText(line)
    const breadcrumb = page.locator('.document-breadcrumbs')
    const leave = parent === 'team' ? breadcrumb.getByRole('link', { name: docsMenu }).first() : breadcrumb.getByRole('link', { name: seed.projectName }).first()
    const leavePath = await leave.getAttribute('href', { timeout })
    const done = route(page, url => url.pathname === leavePath)
    const leaving = performance.now()
    const saved = usesDeltas ? undefined : page.waitForResponse(response =>
      response.request().method() === 'PATCH' && new URL(response.url()).pathname === `/api/documents/${created.id}`,
    ).then(response => ({ ms: performance.now() - typedAt, bytes: response.request().postDataBuffer()?.length })).catch(() => null)
    await click('Leave through the breadcrumb immediately after typing', leave, done, usesDeltas ? {} : {
      write: patch(`/api/documents/${created.id}`), feedback: visible(promisedNotice),
    })
    const navigationMs = performance.now() - leaving
    if (usesDeltas) {
      await poll(() => body.samples.some(sample => sample.documentId === created.id))
      bodyMetrics.push({ parent, transport: 'websocket', navigationMs, apiWithOneEditor, ...bodyTiming(body.samples.filter(sample => sample.documentId === created.id)) })
    } else {
      bodyMetrics.push({ parent, transport: 'patch', navigationMs, apiWithOneEditor, save: await saved })
    }
    await poll(async () => (await read(`/api/documents/${created.id}?history=summary`)).content?.includes(line))
    await goto(page, documentPath)
    await twoTabs(documentPath, tab => visible(editor(tab).getByText(line, { exact: true }))())
    await findOne(`/api/documents?q=${encodeURIComponent(line)}`, item => item.id === created.id || item.content?.includes(line))
    if (usesDeltas && !mobile && parent === 'team' && fuzzDurationMs > 0) {
      const fuzz = {}
      bodyMetrics.push(fuzz)
      await fuzzDocumentBody({ page, context, path: documentPath, id: created.id, editor, read, poll, durationMs: fuzzDurationMs,
        firstObserver: body, apiWithOneEditor, resourceSamples, result: fuzz })
    }
  }, { trace: mobile || parent !== 'team' || !(fuzzDurationMs > 0) })

  await run('team-resource-link', async () => {
    const add = button(/Add resources|添加资源/)
    await open('Open team Overview', overview, add)
    const newLink = menu(/New link|新建链接/)
    await click('Open team resources menu', add, visible(newLink))
    const dialog = page.getByRole('dialog', { name: /Add link to team|向团队添加链接|添加链接/ }).first()
    await click('Choose New link', newLink, visible(dialog))
    const title = `${prefix} team handbook`
    const url = `https://handbook.example.test/${prefix.toLowerCase()}/team`
    await dialog.getByLabel(/^(URL|网址)$/).fill(url)
    await dialog.getByRole('textbox').nth(1).fill(title)
    const row = page.locator(`a.team-resource-row[href="${url}"]`)
    const path = `/api/teams/${team.id}/resources`
    const pinned = await click('Add and pin the link', button(/^(Add link|添加链接)$/, dialog), visible(row), { write: post(path), feedback: gone(dialog) })
    await findOne(path, entry => entry.url === url, data => data.resources)
    await twoTabs(overview, tab => visible(tab.locator(`a.team-resource-row[href="${url}"]`))())
    await click('Open the pinned link context menu', row, visible(menu(/^(Unpin|取消固定)$/)), {
      button: 'right', frameFeedback: { selector: '[role=menuitem][data-menu-item="Unpin"]', input: 'contextmenu' },
    })
    await click('Unpin the team link', menu(/^(Unpin|取消固定)$/), gone(row), { write: remove(`${path}/${pinned.id}`) })
    await twoTabs(overview, async tab => {
      await visible(tab.getByRole('heading', { name: /Team resources|团队资源/ }))()
      assert.equal(await tab.locator(`a.team-resource-row[href="${url}"]`).count(), 0)
    })
  })

  await run('team-resource-document', async () => {
    const add = button(/Add resources|添加资源/)
    const name = seed.pinDocumentTitle
    await open('Open team Overview', overview, add)
    const existing = menu(/Existing documents|现有文档|已有文档/)
    await click('Open team resources menu', add, visible(existing))
    const search = page.locator('.team-resource-existing-search input')
    await act('Open existing document picker', () => existing.press('ArrowRight'), visible(search))
    await search.fill(name)
    const choice = page.getByRole('menuitemcheckbox', { name }).first()
    const path = `/api/teams/${team.id}/resources`
    const pinned = await click('Pin an existing document', choice, () => page.waitForFunction(text => {
      return [...document.querySelectorAll('[role="menuitemcheckbox"][aria-checked=true]')].some(item => item.textContent.trim() === text)
    }, name, { timeout }), { write: post(path) })
    await page.keyboard.press('Escape')
    await page.keyboard.press('Escape')
    await findOne(path, item => item.resourceId === pinned.resourceId, data => data.resources)
    await twoTabs(overview, tab => visible(tab.locator('.team-resource-row').filter({ hasText: name }).first())())
    await click('Reopen team resources menu', add, visible(existing))
    await act('Reopen existing document picker', () => existing.press('ArrowRight'), visible(search))
    await search.fill(name)
    await click('Unpin the existing document', choice, gone(resourceRow(name)), { write: remove(`${path}/${pinned.id}`) })
    await twoTabs(overview, async tab => {
      await visible(tab.getByRole('heading', { name: /Team resources|团队资源/ }))()
      await missing(tab.locator('.team-resource-row').filter({ hasText: name }))()
    })
  })

  await run('project-resource-link', async () => {
    const add = button(/Add document or link|添加文档或链接/)
    const addLink = menu(/Add a link|添加链接/)
    await openProjectResources('Open project Overview', add)
    await click('Open project resources menu', add, visible(addLink), { frameFeedback: projectResourceMenuFeedback })
    const dialog = page.getByRole('dialog', { name: /Add link to project|向项目添加链接|添加链接/ }).first()
    await click('Choose Add a link', addLink, visible(dialog))
    const url = `https://handbook.example.test/${prefix.toLowerCase()}/project`
    const title = `${prefix} project handbook`
    await dialog.getByLabel(/^(URL|网址)$/).fill(url)
    await dialog.getByRole('textbox').nth(1).fill(title)
    const linkSelector = `.project-overview__resource a[href="${url}"]`
    const linkRow = page.locator(linkSelector)
    const resources = `/api/projects/${seed.project}/resources`
    const resource = await click('Save the project link', button(/^(Add link|Add|添加链接|添加)$/, dialog), visible(linkRow), {
      write: post(resources), feedback: gone(dialog),
      frameFeedback: { selector: linkSelector, hidden: '.project-detail-page__form-dialog[role="dialog"]' },
    })
    const resourceMenu = linkRow.locator('..').locator('button').first()
    const pinLabel = /Pin to team|固定到团队/
    const pinTo = menu(pinLabel)
    const selectedTeam = checked => page.getByRole('menuitemcheckbox', { name: asText(seed.teamNames[0]), checked }).first()
    const teamFeedback = checked => ({
      selector: '.project-resource-submenu [role="menuitemcheckbox"]' + (checked === undefined ? '' : `[aria-checked="${checked}"]`),
      text: seed.teamNames[0],
    })
    async function openPinMenu() {
      await click('Open the project link menu', resourceMenu, visible(pinTo), {
        frameFeedback: { input: 'pointerdown', selector: '.project-resource-action-menu[data-kind="link"] [role="menuitem"]', text: pinLabel },
      })
      await act('Open Pin to team submenu', () => pinTo.press('ArrowRight'), visible(selectedTeam()), {
        frameFeedback: { key: 'ArrowRight', ...teamFeedback() },
      })
    }
    const togglePin = (name, checked) => click(name, selectedTeam(!checked), visible(selectedTeam(checked)), {
      write: patch(`${resources}/${resource.id}`), frameFeedback: teamFeedback(checked),
    })
    await openPinMenu()
    const pinned = await togglePin('Pin project link to the team', true)
    assert.ok(pinned.pinnedTeamIds.includes(team.id))
    await page.keyboard.press('Escape')
    await page.keyboard.press('Escape')
    const teamLink = tab => visible(tab.locator(`a.team-resource-row[href="${url}"]`))()
    let pinFailure
    try {
      await open('Open team Overview and verify the pinned project link', overview, page.locator(`a.team-resource-row[href="${url}"]`))
      await twoTabs(overview, teamLink)
    } catch (error) {
      const { resources: teamResources } = await read(`/api/teams/${team.id}/resources`)
      pinFailure = teamResources.some(item => item.url === url) ? error :
        new Error('project pin was acknowledged but is absent from Team resources API and page')
    }
    await goto(page, project)
    const second = await context.newPage()
    try {
      await goto(second, project)
      await visible(second.locator(`.project-overview__resource a[href="${url}"]`))()
    } finally { await second.close() }
    await openPinMenu()
    const unpinned = await togglePin('Unpin project link from the team', false)
    assert.ok(!unpinned.pinnedTeamIds?.includes(team.id))
    if (pinFailure) throw pinFailure
    const { resources: teamResources } = await read(`/api/teams/${team.id}/resources`)
    assert.ok(!teamResources.some(item => item.url === url), 'unpinned project link is still in Team resources')
    await goto(page, overview)
    await twoTabs(overview, async tab => {
      await visible(tab.getByRole('heading', { name: /Team resources|团队资源/ }))()
      await missing(tab.locator(`a.team-resource-row[href="${url}"]`))()
    })
  })

  let createdIssue
  await run('issue-create', async () => {
    await open('Open team Issues', issues, issueRows(page))
    const title = issueTitle(page)
    const create = page.locator('[data-board-add-issue]:visible, [data-team-add-issue]:visible').first()
    if (mobile && await create.isVisible()) await click('Open issue composer', create, visible(title))
    else await act('Open issue composer with C', () => page.keyboard.press('c'), visible(title), {
      frameFeedback: { key: 'c', selector: issueTitleSelector },
    })
    const name = `${prefix} issue`
    await title.fill(name)
    const dialog = page.getByRole('dialog').filter({ has: title }).first()
    const submit = button(/^(Create issue|创建事项)$/, dialog)
    createdIssue = await click('Submit issue', submit, gone(dialog), {
      write: post(/^\/api\/(issue-records|issues)$/),
      frameFeedback: { hidden: `[role="dialog"]:has(${issueTitleSelector})` },
    })
    assert.equal(createdIssue.title, name)
    assert.equal(createdIssue.team.id, team.id)
    await findOne(`/api/issue-records?teamId=${team.id}&limit=25&q=${encodeURIComponent(name)}`, issue => issue.title === name)
    const path = `${root}/issue/${createdIssue.identifier}`
    await goto(page, path)
    await twoTabs(path, tab => visible(issueTitle(tab))())
  })

  const issuePath = () => `${root}/issue/${(createdIssue ?? seed.issue).identifier}`
  const issueAPI = () => new RegExp(`^/api/(issue-records|issues)/${(createdIssue ?? seed.issue).id}$`)
  await run('issue-edit', async () => {
    const title = issueTitle(page)
    await open('Open the issue', issuePath(), title)
    const newTitle = `${prefix} issue edited`
    const second = await context.newPage()
    try {
      await goto(second, issuePath())
      const otherTitle = issueTitle(second)
      await visible(otherTitle)()
      await title.fill(newTitle)
      await act('Commit the edited title', () => title.press('Enter'), visible(page.locator('.issue-breadcrumb').getByText(newTitle)), { write: patch(issueAPI()) })
      await visible(otherTitle.filter({ hasText: newTitle }))()
    } finally { await second.close() }
    await page.reload({ waitUntil: 'commit', timeout })
    await visible(title.filter({ hasText: newTitle }))()
  })

  await run('issue-properties', async () => {
    await open('Open issue detail', issuePath(), issueTitle(page))
    const detail = page.locator('.issue-view:visible').first()
    const labelName = /Add labels|Change labels|添加标签|更改标签|^Labels$|^标签$/
    const labelPicker = tab => tab.locator('.issue-view:visible').getByRole('button', { name: labelName }).filter({ visible: true }).first()
    const checkedLabel = tab => tab.getByRole('option', { name: asText(seed.label) }).and(tab.locator('[aria-checked=true]')).filter({ visible: true }).first()
    const change = async (name, trigger, choice, selected, check) => {
      await click(`Open ${name} picker`, trigger, visible(choice))
      const updated = await click(`Change ${name}`, choice, selected, { write: patch(issueAPI()) })
      assert.ok(check(updated), `saved issue did not contain changed ${name}`)
    }
    const combo = name => detail.locator('[role=combobox]:visible, button:visible').filter({ hasText: name }).first()
    const trigger = name => detail.getByRole('combobox', { name }).or(detail.getByRole('button', { name })).filter({ visible: true }).first()
    const done = /^(Done|已完成|完成)(?:\s|$)/
    await change('status', trigger(/Change status|更改状态/), option(done), visible(combo(done)), issue => issue.state?.type === 'completed')
    const assignee = mobile ? detail.locator('.issue-mobile-assignee button:visible').first() : trigger(/Change assignee|更改经办人|更改负责人/)
    await change('assignee', assignee, option(/Acceptance Owner/), visible(combo(/Acceptance Owner/)), issue => issue.assignee?.id === seed.ownerId)
    const projectPicker = detail.locator('.issue-project-trigger:visible').first()
    await change('project', projectPicker, option(asText(seed.projectName)),
      visible(projectPicker.filter({ hasText: seed.projectName })), issue => issue.project?.id === seed.project)
    await change('labels', mobile ? labelPicker(page) : trigger(labelName), option(asText(seed.label)),
      visible(checkedLabel(page)), issue => issue.labels?.some(label => label.id === seed.labelId))
    const item = createdIssue ?? seed.issue
    await twoTabs(issuePath(), async tab => {
      if (mobile) {
        await labelPicker(tab).tap({ timeout })
        await visible(checkedLabel(tab))()
        await tab.keyboard.press('Escape')
      } else await visible(tab.locator('.issue-view').getByText(seed.label, { exact: true }).filter({ visible: true }).first())()
    })
    const saved = await read(`/api/issue-records/${item.id}`)
    assert.ok(saved.assignee?.id === seed.ownerId && saved.project?.id === seed.project && saved.state?.type === 'completed' && saved.labels?.some(label => label.id === seed.labelId))
  })

  await run('issue-move', async () => {
    await open('Open issue detail', issuePath(), issueTitle(page))
    if (mobile) {
      const choice = option(/^(Team|团队)$/)
      await click('Open issue options', button(/^(Issue options|事项选项)$/), visible(choice), {
        frameFeedback: { selector: '.issue-options-popover [data-submenu="team"]', input: 'pointerdown' },
      })
      await click('Open the Team picker', choice, visible(option(asText(seed.teamNames[1]))))
    } else {
      const teamPicker = page.getByRole('combobox', { name: /^(Change team|更改团队)$/ }).filter({ visible: true }).first()
      await click('Open the Team picker', teamPicker, visible(option(asText(seed.teamNames[1]))))
    }
    const target = seed.teams[1]
    const teamName = asText(seed.teamNames[1]).source
    const moved = await click('Move to the second team', option(asText(seed.teamNames[1])), route(page, new RegExp(`/issue/${target.key}-`)), {
      write: patch(issueAPI()),
      frameFeedback: {
        selector: '[data-issue-team-move-pending], [data-flow-toast]:is([data-kind="loading"], [data-kind="success"]) .flow-toast__title',
        text: new RegExp(`^(Moving to ${teamName}…|正在移至 ${teamName}…|Moved to ${teamName}|已移至 ${teamName})$`),
      },
    })
    assert.equal(moved.team.id, target.id)
    await twoTabs(`${root}/issue/${moved.identifier}`, tab => visible(tab.locator('.issue-breadcrumb-current').filter({ hasText: moved.identifier }))())
  })

  await run('issue-layouts-and-filters', async () => {
    await open('Open issue list', issues, issueRows(page))
    const display = button(/^(Display|Display options|显示|显示选项)$/)
    const board = '[data-board-add-issue], [role="list"][aria-label="Issue board"], [role="list"][aria-label="事项看板"]'
    const layouts = page.locator('[data-issue-display-menu] [role="tablist"]')
    for (const [name, target, result] of [
      ['Board', /^(Board|看板)$/, board],
      ['List', /^(List|列表)$/, '[data-issue-row-id]'],
    ]) {
      const choice = layouts.getByRole('tab', { name: target })
      await click('Open Display options', display, visible(choice), {
        frameFeedback: { selector: '[data-issue-display-menu] [role="tablist"] [role="tab"]', text: target },
      })
      await click(`Select ${name} layout`, choice, visible(page.locator(result).filter({ visible: true }).first()), {
        frameFeedback: { selector: result },
        // With the card limit, six desktop Board samples were 29-39 ms. The
        // 306 ms sample coincided with a store rebuild. Repeat once from List.
        ...(name === 'Board' && { restoreForFeedbackRetry: async () => {
          const select = target => mobile ? target.tap({ timeout }) : target.click({ timeout })
          const list = layouts.getByRole('tab', { name: /^(List|列表)$/ })
          if (!await list.isVisible()) await select(display)
          await select(list)
          await gone(page.locator(board).filter({ visible: true }).first())()
          await visible(issueRows(page))()
          if (!await choice.isVisible()) await select(display)
        } }),
      })
      await page.keyboard.press('Escape')
    }
    await open('Open workspace Issues for the cross-team filters', `${root}/issues/all`, issueRows(page))
    const addFilter = page.locator('[data-filter-menu-trigger]:visible').first()
    for (const [category, name] of [['Assignee', 'Acceptance Owner'], ['Team', seed.teamNames[0]]]) {
      const categorySelector = `[data-variant=root] [data-value="${category}"]`
      await click('Open filter menu', addFilter, visible(page.locator(categorySelector).first()), {
        frameFeedback: { selector: categorySelector },
      })
      const categoryRow = page.locator(`${categorySelector}[aria-disabled=false]`).first()
      await visible(categoryRow)()
      const submenu = page.locator(`[data-field="${category.toLowerCase()}"]:visible`).first()
      await openFilterSubmenu({ page, act, mobile }, category, categoryRow, submenu)
      const person = submenu.getByRole('option', { name: asText(name) }).first()
      const chipSelector = '[data-filter-chip]'
      const chip = page.locator(chipSelector).filter({ hasText: asText(name) }).first()
      await click(`Select an option in ${category}`, person, visible(chip), { frameFeedback: { selector: chipSelector, text: name } })
      await gone(submenu)()
      await page.keyboard.press('Escape')
      await page.keyboard.press('Escape')
    }
  })

  await run('split-view-and-keyboard', async () => {
    const detail = page.locator('.issue-breadcrumb-current').filter({ visible: true }).first()
    await open('Open the seeded split view', `${root}/view/seed-view-000`, issueRows(page))
    if (!mobile) {
      await step('Render the selected issue in the right pane', { act: () => Promise.resolve(), done: visible(detail) })
      const before = await detail.getAttribute('href')
      const selected = `.issue-breadcrumb-current:not([href="${before}"])`
      await act('Select the next issue with ArrowDown', () => page.keyboard.press('ArrowDown'), visible(page.locator(`${selected}:visible`).first()), {
        frameFeedback: { key: 'ArrowDown', selector: selected },
      })
    } else {
      const unselected = page.locator('a[data-issue-row-id]:not([aria-current=true], [data-active=true])').first()
      const href = await unselected.getAttribute('href', { timeout })
      assert.ok(href, 'the issue row has a destination')
      await click('Open a different issue from split view on the phone', unselected.locator('[data-row-title]'), async () => {
        await route(page, url => url.pathname === href)()
        await visible(issueTitle(page))()
      }, { frameFeedback: { selector: issueTitleSelector, path: href } })
    }
  })

  await run('search-and-my-issues', async () => {
    const search = page.locator('.workspace-search-page input, input[aria-label*="Search issues"], input[placeholder*="搜索"]').filter({ visible: true }).first()
    await open('Open workspace search', `${root}/search`, search)
    const resultTitle = '.workspace-search-results [data-result-index] .workspace-search-result-copy strong'
    const exactTitle = new RegExp(`^${asText(seed.documentTitle).source}$`)
    const hit = page.locator(resultTitle).filter({ hasText: exactTitle, visible: true }).first()
    await search.fill(seed.documentTitle)
    await act('Press Enter to search for a seeded document', () => search.press('Enter'), visible(hit), {
      frameFeedback: { key: 'Enter', selector: resultTitle, text: exactTitle },
    })
    await click('Open matching document', hit, visible(editor(page)), documentCanvasFeedback(page, seed.documentTitle))
    await open('Open My issues', `${root}/my-issues/assigned`, page.locator('[data-my-issues-surface]').first())
  })

  await run('inbox-notification', async () => {
    const notification = page.locator('[data-notification-id] .flow-inbox-row').filter({ visible: true }).first()
    const title = '.flow-inbox-detail .title-editor'
    await open('Open Inbox with seeded notifications', `${root}/inbox`, notification)
    await click('Open the first notification', notification, visible(page.locator(title).filter({ visible: true }).first()), { frameFeedback: { selector: title } })
  })

  let createdProject
  await run('project-create', async () => {
    const create = button(/^(Add (a )?project|New project|Create project|添加项目|新建项目|创建项目)$/)
    await open('Open team Projects', `${teamBase}/projects`, create)
    const name = field(/Project name|项目名称/)
    await click('Open new project dialog', create, visible(name))
    await name.fill(`${prefix} project`)
    const dialog = page.getByRole('dialog').filter({ has: name }).first()
    createdProject = await click('Create project', button(/^(Create project|创建项目)$/, dialog), gone(dialog), { write: post('/api/projects'), feedback: visible(promisedNotice) })
    const path = `${root}/project/${createdProject.slugId}/overview`
    await goto(page, path)
    await twoTabs(path, tab => visible(tab.getByText(createdProject.name, { exact: true }).filter({ visible: true }).first())())
  })

  await run('project-progress-chart', async () => {
    const progress = page.locator('.project-details-sidebar__progress').first()
    const chart = progress.getByRole('img').first()
    const openDetails = button(/Open project details|打开项目详情/)
    await open('Open seeded project', project, page.locator('.project-detail-page__workspace').first())
    if (await openDetails.isVisible()) await click('Open project details', openDetails, visible(chart))
    else await step('Render the progress history chart', { act: () => Promise.resolve(), done: visible(chart) })
    const grouping = progress.getByRole('tab').last()
    if (await grouping.isVisible()) await click('Group progress by label', grouping, async () => assert.equal(await grouping.getAttribute('aria-selected'), 'true'))
  })

  await run('project-update', async () => {
    const p = createdProject ?? { id: seed.project, slugId: seed.projectSlug, name: seed.projectName }
    const activity = `${root}/project/${p.slugId}/activity`
    const composer = page.locator('.project-activity__editor .ProseMirror').filter({ visible: true }).first()
    await open('Open project Activity', activity, composer)
    await closeMobileProjectDetails()
    const updateTab = page.getByRole('tab', { name: /^(Update|更新)$/ }).first()
    await click('Select Update composer', updateTab, visible(page.locator('.project-activity__composer[data-mode="update"]')))
    const body = `${prefix} progress update.`
    await composer.fill(body)
    const timeline = page.locator('.project-activity__update').filter({ hasText: body }).first()
    const path = `/api/projects/${p.id}/updates`
    const update = await click('Post progress update', button(/^(Post update|发布更新)$/), visible(timeline), {
      write: post(path),
      frameFeedback: {
        selector: '.project-activity__composer[data-mode="update"] .is-submit:disabled, .project-activity__update .project-activity__rich',
        text: new RegExp(`^(Posting…|正在发布…|${asText(body).source})$`),
      },
    })
    await click('Open the update menu', button(/Open update menu|打开更新菜单/, timeline), visible(menu(/^(Edit|编辑)$/)), {
      frameFeedback: { selector: '.project-detail-page__menu [role="menuitem"]:first-child', input: 'pointerdown' },
    })
    const editField = field(/Edit project update|编辑项目更新/)
    await click('Edit the progress update', menu(/^(Edit|编辑)$/), visible(editField))
    const replacement = `${body} Follow-up saved.`
    await editField.fill(replacement)
    const atRisk = button(/^(At risk|有风险|存在风险)$/)
    await click('Set project update health to At risk', atRisk, visible(atRisk.and(page.locator('.is-active'))))
    const edited = await click('Save the edited project update', button(/^(Save update|保存更新)$/), visible(page.locator('.project-activity__update').filter({ hasText: replacement }).first()), { write: patch(`${path}/${update.id}`) })
    assert.equal(edited.health, 'atRisk')
    await findOne(path, item => item.body?.includes(replacement))
    await twoTabs(activity, tab => visible(tab.locator('.project-activity__update').filter({ hasText: replacement }).first())())
  })

  await run('saved-view', async () => {
    const create = page.getByTestId('views-directory').locator('header button[aria-label]:not([data-sidebar-trigger])').filter({ visible: true }).last()
    await open('Open views', `${root}/views/issues`, create)
    const nameSelector = 'input[aria-label="View name"], input[aria-label="视图名称"]'
    const name = page.locator(nameSelector).filter({ visible: true }).first()
    await click('Create an issue view', create, visible(name), { frameFeedback: { selector: nameSelector } })
    const viewName = `${prefix} queue`
    await name.fill(viewName)
    const viewHeading = '[data-new-content-view-header-title]'
    const saved = await click('Save the view', button(/^(Save|保存|Create view|创建视图)$/), route(page, /\/view\//), {
      write: post('/api/views'), feedback: visible(page.locator(viewHeading).getByText(viewName, { exact: true })),
      frameFeedback: { selector: `${viewHeading} [data-i18n-ignore]`, text: viewName },
    })
    const path = new URL(page.url()).pathname
    await twoTabs(path, tab => visible(tab.getByText(saved.name, { exact: true }).filter({ visible: true }).first())())
  })

  for (const [kind, path, name] of [
    ['labels', 'issue-labels', seed.label], ['teams', 'teams', seed.teamNames[0]],
    ['users', 'members', 'Acceptance Owner'], ['workflow-states', `teams/${team.key}/statuses`, /^(Done|已完成|完成)$/],
  ]) await run(`directory-${kind}`, async () => {
    await open(`Open ${kind} directory in Settings`, `${root}/settings/${path}`, page.getByText(name, { exact: typeof name === 'string' }).filter({ visible: true }).last())
  })

  await run('workspace-switch-and-settings', async () => {
    await open('Open team Overview', overview, page.getByRole('heading', { name: /Team resources|团队资源/ }))
    // Enter Issues through the mounted desktop app before arming the menu observer.
    if (!mobile) {
      const teamIssues = link(issues, page.locator('.sidebar'))
      await click('Open team Issues from the sidebar', teamIssues, visible(issueRows(page)), { navigation: true })
    }
    const menuButton = page.locator('.workspace-menu-trigger:visible').first()
    if (mobile) await click('Open workspace sidebar', button(/Open (workspace )?sidebar|打开(工作区)?侧边栏/), visible(menuButton))
    const switchSelector = '[data-workspace-switch-trigger]'
    const switcher = mobile ? option(/^(Switch workspace|切换工作区)$/) : page.locator(switchSelector).first()
    await click('Open workspace menu', menuButton, visible(switcher), mobile ? {} : {
      frameFeedback: { selector: switchSelector, input: 'pointerdown' },
    })
    const alternate = page.getByText('Field Office', { exact: true }).filter({ visible: true }).first()
    await step('Open workspace picker', {
      ...(mobile ? { click: switcher } : { hover: switcher }),
      done: visible(alternate),
      frameFeedback: { selector: '.workspace-option-name', text: /^Field Office$/, input: mobile ? 'click' : 'pointerover' },
    })
    await click('Switch to Field Office', alternate, route(page, new RegExp(`/${seed.alternate}(?:/|$)`)))
    await open('Open personal profile settings', `/${seed.alternate}/settings/account/profile`, page.getByText(/^(Profile|个人资料)$/).filter({ visible: true }).last())
    await open('Open workspace settings', `${root}/settings/workspace`, page.getByText('Harbor Works', { exact: true }).filter({ visible: true }).first())
  })
}

export async function poll(check, limit = timeout) {
  const until = Date.now() + limit
  for (;;) {
    const value = await check()
    if (value) return value
    if (Date.now() >= until) throw new Error('expected state did not arrive before deadline')
    await sleep(100)
  }
}
