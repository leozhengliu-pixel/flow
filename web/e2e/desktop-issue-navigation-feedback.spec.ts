import { expect, type Locator } from '@playwright/test'
import { acceptanceCrop, acceptanceProfiles, acceptanceShot, expectAcceptanceAppearance, setAcceptanceAppearance, withinBudget, workspaceBootstrap, workspaceHeaders } from './acceptance-fixture'
import { seedFixtureIssues } from './issue-list-fixture'
import { test } from './workspace-fixture'
import type { SavedView } from '../src/types/flow'

test.use({ serviceWorkers: 'block' })

const boardSelector = '[data-board-column-header]'
const editorSelector = '.title-editor[contenteditable=true]'
const layoutTabs = '[data-issue-display-menu] [role="tablist"] [role="tab"]'

for (const profile of acceptanceProfiles) test.describe(profile.name, () => {
  test.use({ viewport: profile.viewport, colorScheme: profile.colorScheme, hasTouch: profile.phone, isMobile: profile.phone })
  const activate = (target: Locator) => profile.phone ? target.tap() : target.click()

  test('shows Board within 300 ms with four populated columns', async ({ page, request, workspaceKey }) => {
    const data = await workspaceBootstrap(request, workspaceKey)
    const team = data.teams[0]
    for (const type of ['backlog', 'unstarted', 'started', 'completed']) {
      const state = data.states.find(state => state.type === type)!
      await seedFixtureIssues(request, workspaceKey, team.id, Array.from({ length: 24 }, (_, i) => i === 0 ? '\u8ba1\u5212' : `${type} issue ${i + 1}: International operations readiness and launch checklist`), { stateId: state.id, assigneeId: data.viewer.id })
    }
    await setAcceptanceAppearance(page, profile, workspaceKey)
    await page.goto(`/${workspaceKey}/team/${team.key}/all`)
    await expect(page.locator('[data-issue-row-id]').first()).toBeVisible()
    const display = page.getByRole('button', { name: /^(Display options|\u663e\u793a\u9009\u9879)$/ })
    const layout = profile.locale === 'zh-CN' ? '\u770b\u677f' : 'Board'
    await withinBudget(page, 'Open list display options', display, 'click', () => activate(display), { selector: layoutTabs, text: layout })
    const boardTab = page.getByRole('tab', { name: /^(Board|\u770b\u677f)$/ })
    await withinBudget(page, 'Select Board layout', boardTab, 'click', () => activate(boardTab), { selector: boardSelector })
    await expect(boardTab).toHaveAttribute('aria-selected', 'true')
    await acceptanceCrop(boardTab.locator('..'), `issue-board-selected-${profile.name}`)
    await page.keyboard.press('Escape')
    await expect(boardTab).toBeHidden()
    await withinBudget(page, 'Open board display options', display, 'click', () => activate(display), { selector: layoutTabs, text: layout })
    await expect(boardTab).toHaveAttribute('aria-selected', 'true')
    await page.keyboard.press('Escape')
    const board = page.getByRole('list', { name: /^(Issue board|\u4e8b\u9879\u770b\u677f)$/ })
    await expect(board).toBeVisible()
    await expect(board.locator('[data-board-card]').first()).toBeVisible()
    // Each column is individually small enough to render eagerly. The board
    // must still bound how many cards it mounts across all four columns.
    const columns = board.locator('[data-board-column]:has([data-virtualized=true])')
    await expect(columns).toHaveCount(4)
    expect(await board.locator('[data-board-card]').count()).toBeLessThan(96)
    await expectAcceptanceAppearance(page, profile)
    await acceptanceShot(page, 'issue-board', profile.name)
    for (const column of await columns.all()) {
      const scroll = column.locator('[data-virtuoso-scroller=true]')
      const firstCard = await column.locator('[data-board-card]').first().textContent()
      await scroll.evaluate(element => { element.scrollTop = element.scrollHeight })
      await expect(column.locator('[data-board-card]').first()).not.toHaveText(firstCard!)
      await column.locator('[data-board-add-issue]').scrollIntoViewIfNeeded()
      await expect(column.locator('[data-board-add-issue]')).toBeInViewport()
    }
  })

  if (profile.phone) test('opens a different issue from a phone split view within 300 ms', async ({ page, request, workspaceKey }) => {
    const data = await workspaceBootstrap(request, workspaceKey)
    const team = data.teams[0]
    const state = data.states.find(state => state.type === 'unstarted')!
    const issues = await seedFixtureIssues(request, workspaceKey, team.id, Array.from({ length: 100 }, (_, i) => `Split issue ${i + 1}`), { stateId: state.id })
    const issue = issues[1]
    const description = 'Confirm the operations checklist with each regional team.'
    expect((await request.patch(`/api/issues/${issue.id}`, { headers: workspaceHeaders(workspaceKey), data: { description } })).ok()).toBe(true)
    const created = await request.post('/api/views', { headers: workspaceHeaders(workspaceKey), data: {
      name: 'Split issue navigation', resource: 'issues', scope: 'workspace', view: 'all', filters: [],
      display: { layout: 'split', ordering: 'createdAt', orderDirection: 'asc' },
    } })
    expect(created.status()).toBe(201)
    const view = await created.json() as SavedView
    await setAcceptanceAppearance(page, profile, workspaceKey)
    const path = `/${workspaceKey}/view/${view.slugId || view.id}`
    await page.goto(path)
    const row = page.locator(`a[data-issue-row-id="${issue.id}"]`)
    const href = await row.getAttribute('href')
    await page.evaluate(id => {
      const fetch = window.fetch
      window.fetch = (...args) => {
        const input = args[0]
        const url = new URL(input instanceof Request ? input.url : input, location.href)
        if (url.pathname === `/api/issue-records/${id}`) performance.mark('split-detail-request', { detail: location.pathname })
        return fetch(...args)
      }
    }, issue.id)

    const title = row.locator('[data-row-title]')
    await withinBudget(page, 'Open issue from split view', title, 'click', () => title.tap(), { selector: editorSelector, text: issue.title })
    expect(new URL(page.url()).pathname).toBe(href)
    await expect(page.locator(editorSelector)).toHaveText(issue.title)
    expect(await page.evaluate(() => performance.getEntriesByName('split-detail-request').map(entry => (entry as PerformanceMark).detail))).toEqual([path])
    await expect(page.locator('.description-editor[contenteditable=true]')).toContainText(description)
    await expect(page.locator('.issue-comment-form [contenteditable=true]')).toBeEditable()
    await expectAcceptanceAppearance(page, profile)
    await acceptanceShot(page, 'issue-from-split-view', profile.name)
  })
})
