import { expect, test, type Locator } from '@playwright/test'
import { randomUUID } from 'node:crypto'
import { test as workspaceTest } from './workspace-fixture'

async function expectCopyToGrowRows(rows: Locator) {
  for (const row of await rows.all()) {
    const copy = row.locator('.settings-row-copy > span')
    if (!(await copy.count())) continue
    const text = await copy.textContent()
    const before = (await row.boundingBox())!.height
    await copy.evaluate(node => { node.textContent = 'Long translated settings descriptions must wrap without clipping or overlapping controls. '.repeat(8) })
    expect((await row.boundingBox())!.height).toBeGreaterThan(before)
    expect(await copy.evaluate(node => node.scrollHeight <= node.clientHeight)).toBe(true)
    await copy.evaluate((node, value) => { node.textContent = value }, text)
  }
}

for (const viewport of [{ width: 1440, height: 900 }, { width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px open-source settings`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: viewport.width < 768, hasTouch: viewport.width < 768, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Settings' })

    workspaceTest('omits paid-plan UI in both sidebars and opens settings home from an old billing URL', async ({ page, workspaceKey }) => {
      await page.goto(`/${workspaceKey}/my-issues/assigned`)
      if (viewport.width < 768) await page.locator('[data-sidebar-trigger]').first().click()
      const sidebar = page.locator('.sidebar')
      await expect(sidebar).toBeVisible()
      await expect(sidebar.getByRole('button', { name: 'Free plan' })).toHaveCount(0)
      await expect(sidebar.locator('.sidebar-help')).toBeVisible()

      await page.goto(`/${workspaceKey}/settings/billing`)
      await expect(page).toHaveURL(new RegExp(`/${workspaceKey}/settings/account/preferences$`))
      await expect(page.getByRole('heading', { name: 'Preferences', exact: true })).toBeVisible()
      if (viewport.width < 768) await page.getByRole('button', { name: 'Settings navigation', exact: true }).click()
      const settings = page.locator('.settings-sidebar')
      await expect(settings).toBeVisible()
      await expect(settings.getByRole('button', { name: 'Free plan' })).toHaveCount(0)
      await expect(settings.getByRole('link', { name: 'Billing', exact: true })).toHaveCount(0)
      await expect(settings.getByRole('button', { name: 'Billing', exact: true })).toHaveCount(0)
      await expect(settings.locator('.sidebar-help')).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })

    workspaceTest('keeps real usage and spend limits without credit-purchase controls', async ({ page, workspaceKey }) => {
      await page.route('**/api/workspace/ai-credits', route => route.fulfill({ json: { includedMicros: 5_000_000, spentMicros: 1_250_000, remainingMicros: 3_750_000 } }))
      await page.goto(`/${workspaceKey}/settings/usage`)
      await expect(page.getByTestId('workspace-credits')).toHaveText('$3.75 remaining')
      await expect(page.getByRole('button', { name: 'Add credits', exact: true })).toHaveCount(0)
      await expect(page.getByText('Automatic reload', { exact: true })).toHaveCount(0)
      await page.getByRole('button', { name: /^Spend limits/ }).click()
      await expect(page.getByRole('heading', { name: 'Spend limits', exact: true })).toBeVisible()
      await expect(page.getByRole('button', { name: 'Set limit', exact: true })).toHaveCount(3)
    })
  })
}

const API = process.env.FLOW_E2E_API_URL ?? 'http://127.0.0.1:4180'

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px API settings`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] API' })

    workspaceTest('keeps applications, documentation and key policy usable on phones', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey, 'X-Workspace-Key': workspaceKey }
      const response = await request.post('/api/oauth-applications', { headers, data: { name: '[mobile] API application', scopes: ['read'] } })
      expect(response.status()).toBe(201)
      const app = await response.json()
      const route = `/${workspaceKey}/settings/api`
      await page.goto(route)
      const root = page.locator('.settings-main[data-settings-page=api]')
      await expect(root.getByRole('heading', { name: 'API', exact: true })).toBeVisible()
      await expect(root.locator('.api-mobile-docs')).toHaveCount(3)
      await expect(root.locator('.oauth-app-list-header')).toContainText('1 OAuth application')
      await expect(root.locator('.api-webhooks-section')).toContainText('No webhooks')
      await expect(root.locator('.api-webhooks-section .settings-action')).toHaveCSS('gap', '6px')
      const policy = root.getByRole('combobox', { name: 'API key creation' })
      await expect(policy.locator('option:checked')).toHaveText('All members')
      expect((await policy.boundingBox())!.width).toBeCloseTo(viewport.width - 65.3334, 1)
      await policy.scrollIntoViewIfNeeded()
      await policy.selectOption({ label: 'All members' })
      await expect(policy.locator('option:checked')).toHaveText('All members')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await root.locator('.oauth-app-list-menu').click()
      await page.getByRole('option', { name: 'Edit application', exact: true }).click()
      await expect(page).toHaveURL(new RegExp(`/applications/${app.id}/edit$`))
      await page.goto(route)
      await root.locator('.api-webhooks-section').getByRole('button', { name: 'New', exact: true }).click()
      await expect(page).toHaveURL(/\/webhooks\/new$/)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px project statuses`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Project statuses' })

    workspaceTest('keeps status categories, counts and editing usable on phones', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json()
      const status = bootstrap.projectStatuses.find((item: { type: string }) => item.type === 'started')
      expect((await request.post('/api/projects', { headers, data: { name: '[mobile] Active project', statusId: status.id, teamIds: [bootstrap.teams[0].id] } })).ok()).toBe(true)
      await page.goto(`/${workspaceKey}/settings/project-statuses`)
      const pageRoot = page.locator('.pst-page')
      const card = pageRoot.locator('.pst-card')
      await expect(pageRoot.getByRole('heading', { name: 'Project statuses', exact: true })).toBeVisible()
      await expect(card.locator('.pst-group')).toHaveCount(5)
      await expect(card.locator('.pst-row')).toHaveCount(5)
      await expect(card.getByRole('button', { name: 'Open menu', exact: true })).toHaveCount(5)
      expect((await card.boundingBox())!.y).toBeCloseTo(155.5, 1)
      expect((await card.boundingBox())!.height).toBeCloseTo(500, 1)
      const started = card.locator('[data-status-type=started]')
      await expect(started.getByRole('link', { name: 'View projects' })).toHaveText('1 project')
      await expect(started.getByRole('link')).toHaveCSS('font-size', '12px')
      const backlog = card.locator('[data-status-type=backlog]')
      const add = backlog.getByRole('button', { name: 'Create new project status' })
      expect((await add.boundingBox())!.width).toBe(28)
      await add.click()
      await pageRoot.getByRole('textbox', { name: 'Name', exact: true }).fill('[mobile] Later')
      await pageRoot.getByRole('button', { name: 'Submit', exact: true }).click()
      await expect(backlog.locator('.pst-row')).toHaveCount(2)
      const added = backlog.locator('.pst-row', { hasText: '[mobile] Later' })
      await added.getByRole('button', { name: 'Open menu' }).click()
      await page.getByRole('menuitem', { name: 'Edit', exact: true }).click()
      await expect(pageRoot.getByRole('textbox', { name: 'Name', exact: true })).toHaveValue('[mobile] Later')
      await pageRoot.getByRole('button', { name: 'Cancel', exact: true }).click()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px integrations`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Integrations' })

    workspaceTest('renders enabled integrations and the collapsed essentials list', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      for (const provider of ['github', 'slack']) {
        const response = await request.put(`/api/integrations/${provider}`, {
          headers,
          data: { name: `[mobile] ${provider}`, config: { organization: '[mobile] workspace', signingSecret: '[mobile] secret' } },
        })
        expect(response.ok()).toBe(true)
      }
      await page.goto(`/${workspaceKey}/settings/integrations`)
      await expect(page.locator('.mobile-integrations .feature-header h1')).toHaveText('Integrations')
      await expect(page.locator('.mobile-integration-card-enabled .mobile-integration-row')).toHaveCount(2)
      await expect(page.locator('.mobile-integration-card-essentials .mobile-integration-row')).toHaveCount(3)
      await expect(page.getByRole('button', { name: /View 5 more/ })).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px team settings overview`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Team general' })

    workspaceTest('matches the compact team settings hub cards', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey, 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json()
      const team = bootstrap.teams[0]
      await request.patch(`/api/workspaces/${workspaceKey}/teams/${team.id}`, { headers, data: { name: '[mobile] Flow', key: 'FLO' } })
      await page.goto(`/${workspaceKey}/settings/teams/FLO`)
      await expect(page.locator('.team-settings-header h1')).toBeVisible()
      await expect(page.locator('.team-overview-page [data-team-overview-row=general]')).toBeVisible()
      await expect(page.locator('.team-overview-page [data-team-overview-row=project-labels]')).toBeVisible()
      await expect(page.locator('.team-overview-page .settings-section').first().locator('.settings-card')).toHaveCSS('border-radius', '10px')
      expect((await page.locator('.team-overview-page .settings-section').first().locator('.settings-card').boundingBox())?.y).toBeCloseTo(191.5, 1) // below the "Teams" crumb row
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px teams`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Teams' })

    workspaceTest('keeps the team table scrollable with working hierarchy, sorting and filters', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await request.get('/api/bootstrap', { headers })
      const initial = (await bootstrap.json()).teams[0]
      expect((await request.patch(`/api/workspaces/${workspaceKey}/teams/${initial.id}`, { headers, data: { name: '[mobile] Alpha', key: 'ALP' } })).ok()).toBe(true)
      const parentResponse = await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name: '[mobile] Parent', key: 'PAR' } })
      expect(parentResponse.status()).toBe(201)
      const parent = await parentResponse.json()
      expect((await request.post(`/api/workspaces/${workspaceKey}/teams`, { headers, data: { name: '[mobile] Child', key: 'CHD', parentTeamId: parent.id } })).status()).toBe(201)
      await page.goto(`/${workspaceKey}/settings/teams`)
      const table = page.locator('.mobile-teams-table')
      const rows = table.locator('.mobile-team-row')
      await expect(rows).toHaveCount(3)
      const downloadEvent = page.waitForEvent('download')
      await page.getByRole('button', { name: 'Export CSV', exact: true }).click()
      expect((await downloadEvent).suggestedFilename()).toBe('teams.csv')
      await expect(table.locator('.mobile-teams-group')).toHaveText('Active2')
      expect((await rows.first().boundingBox())!.y).toBeCloseTo(225.5, 1)
      expect((await rows.first().boundingBox())!.height).toBe(44)
      expect((await table.boundingBox())!.width).toBe(504)
      await expect(rows.first()).toHaveAttribute('data-team-key', 'ALP')
      await expect(table.locator('[data-team-key=CHD]')).toHaveAttribute('data-depth', '1')
      await page.getByRole('button', { name: 'Collapse team', exact: true }).click()
      await expect(rows).toHaveCount(2)
      await page.getByRole('button', { name: 'Expand team', exact: true }).click()
      await expect(rows).toHaveCount(3)
      await page.getByRole('button', { name: 'Order by Name', exact: true }).click()
      await expect(rows.first()).toHaveAttribute('data-team-key', 'PAR')
      const filter = page.getByRole('textbox', { name: 'Filter by name…', exact: true })
      await filter.fill('Child')
      await expect(rows).toHaveCount(1)
      await expect(rows.first()).toContainText('[mobile] Child')
      await filter.fill('')
      const status = page.getByRole('combobox', { name: 'Team visibility filter' })
      await status.selectOption({ label: 'Retired' })
      await expect(rows).toHaveCount(0)
      await status.selectOption({ label: 'Active' })
      await expect(rows).toHaveCount(3)
      await page.locator('.mobile-teams-scroll').evaluate(node => { node.scrollLeft = 114 })
      expect(await page.locator('.mobile-teams-scroll').evaluate(node => node.scrollLeft)).toBeGreaterThan(0)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.getByRole('button', { name: 'Create team', exact: true }).click()
      await expect(page.getByRole('heading', { name: 'Create a new team', exact: true })).toBeVisible()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px issue labels`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Issue labels' })

    workspaceTest('renders the compact label list with filter and actions', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      for (const [name, color] of [['[mobile] Bug', '#EB5757'], ['[mobile] Feature', '#BB87FC'], ['[mobile] Improvement', '#4EA7FC']]) {
        expect((await request.post('/api/labels', { headers, data: { name, color, resourceType: 'issue' } })).status()).toBe(201)
      }
      await page.goto(`/${workspaceKey}/settings/issue-labels`)
      await expect(page.locator('.domain-labels-header h1')).toHaveText('Issue labels')
      await expect(page.locator('.domain-labels-header .settings-action')).toHaveCount(2)
      await expect(page.locator('.domain-labels-search input')).toBeVisible()
      const mobileRows = page.locator('.domain-labels-row[data-testid="domain-label-row"]', { hasText: '[mobile]' })
      await expect(mobileRows).toHaveCount(3)
      await expect(mobileRows.locator('.domain-label-color i')).toHaveCount(3)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px workspace general`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Workspace general' })

    workspaceTest('stacks workspace fields and persists the fiscal month', async ({ page, workspaceKey }) => {
      await page.goto(`/${workspaceKey}/settings/workspace`)
      const card = page.locator('.settings-section:first-of-type .settings-card')
      await expect(page.getByRole('heading', { name: 'Workspace', exact: true })).toBeVisible()
      await expect(page.locator('.workspace-logo-initials')).toHaveText('MW')
      expect((await card.boundingBox())?.y).toBeCloseTo(115.5, 1)
      expect((await card.boundingBox())!.height).toBeGreaterThan(0)
      const name = page.getByRole('textbox', { name: 'Name', exact: true })
      expect((await name.boundingBox())?.width).toBeCloseTo(256, 1)
      const month = page.getByRole('combobox', { name: 'First month of the fiscal year' })
      await expect(month.locator('option:checked')).toHaveText('January')
      await expect(month.locator('..').locator('svg')).toHaveAttribute('viewBox', '0 0 9 5')
      const onboarding = page.locator('.settings-section:nth-of-type(3) .settings-row')
      for (const value of [onboarding.nth(0).locator('.personal-row-link-meta'), onboarding.nth(1).locator('.workspace-announcements-open')]) {
        await expect(value).toHaveCSS('color', 'lch(90.826 1.425 272)')
        await expect(value).toHaveCSS('opacity', '0.6')
      }
      await expect(page.getByText('United States', { exact: true })).toBeVisible()
      await expectCopyToGrowRows(page.locator('.settings-card > .settings-row'))
      await page.getByRole('button', { name: 'Edit URL', exact: true }).click()
      await expect(page.getByRole('textbox', { name: 'URL', exact: true })).toBeFocused()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/workspace-general-${viewport.width}.png`, scale: 'css', animations: 'disabled' })
      await month.selectOption({ label: 'April' })
      await expect(month.locator('option:checked')).toHaveText('April')
      await page.reload()
      await expect(month.locator('option:checked')).toHaveText('April')
      await page.getByRole('button', { name: 'Configure announcements' }).click()
      await expect(page.getByRole('dialog')).toBeVisible()
      await page.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(page.getByRole('dialog')).toBeHidden()
      await page.getByRole('button', { name: /Welcome message/ }).click()
      await expect(page.getByRole('heading', { name: 'Welcome message', level: 1, exact: true })).toBeVisible()
      await expect(page.getByText('Configure a message that new users will receive when they join the workspace', { exact: true })).toBeVisible()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px workspace members`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Members' })

    workspaceTest('keeps grouped members and search, filter, invite and selection usable', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey, 'X-Workspace-Key': workspaceKey }
      const bootstrap = await (await request.get('/api/bootstrap', { headers })).json()
      const tokenResponse = await request.post('/api/scim/tokens', { headers, data: { name: '[mobile] Members seed' } })
      expect(tokenResponse.status()).toBe(201)
      const token = await tokenResponse.json()
      const people: string[] = []
      for (let index = 0; index < 4; index++) {
        const response = await request.post(`/scim/v2/${workspaceKey}/Users`, {
          headers: { Authorization: `Bearer ${token.secret}` },
          data: { userName: `${workspaceKey}-${index}@example.test`, displayName: `[mobile] Person ${index}`, name: { formatted: `[mobile] Person ${index}` }, emails: [{ value: `${workspaceKey}-${index}@example.test`, primary: true }], active: true },
        })
        expect(response.status()).toBe(201)
        const person = await response.json()
        people.push(person.id)
      }
      const appResponse = await request.post('/api/oauth-applications', { headers, data: { name: '[mobile] Application', scopes: ['read'] } })
      expect(appResponse.status()).toBe(201)
      const application = await appResponse.json()
      expect((await request.post('/api/application-installations', {
        headers, data: { clientId: application.clientId, teamIds: [bootstrap.teams[0].id], scopes: ['read'], active: true },
      })).ok()).toBe(true)
      for (const id of people.slice(1)) {
        const response = await request.post(`/api/workspaces/${workspaceKey}/members/${id}/suspend`, { headers })
        expect(response.ok(), await response.text()).toBe(true)
      }
      expect((await request.patch(`/api/workspaces/${workspaceKey}/members/${bootstrap.viewer.id}`, {
        headers, data: { displayName: '[mobile] Admin', email: `${workspaceKey}@example.test` },
      })).ok()).toBe(true)

      await page.goto(`/${workspaceKey}/settings/members`)
      const directory = page.locator('.settings-workspace-members')
      await expect(directory.locator('.settings-members-group')).toHaveText(['Active2', 'Application2', 'Inactive3'])
      expect((await directory.getByRole('textbox', { name: 'Search by name or email' }).boundingBox())?.height).toBe(36)
      expect((await directory.locator('[data-member-group=active]').boundingBox())?.y).toBeCloseTo(191.5, 1)
      const download = page.waitForEvent('download')
      await directory.getByRole('button', { name: 'Export CSV', exact: true }).click()
      expect((await download).suggestedFilename()).toMatch(/\.csv$/)
      await expect(directory.getByRole('button', { name: 'Order by Role', exact: true })).toBeVisible()
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await directory.getByRole('textbox', { name: 'Search by name or email' }).fill('Nobody matches')
      await expect(directory.getByText('No matching members', { exact: true })).toBeVisible()
      await directory.getByRole('button', { name: 'Clear filter' }).click()
      await directory.getByRole('combobox', { name: 'Member filter' }).selectOption('Admins')
      await expect(directory.locator('[data-member-row=active]')).toHaveCount(1)
      await directory.getByRole('checkbox').check()
      await expect(directory.getByRole('toolbar', { name: 'Selected members' })).toBeVisible()
      await directory.getByRole('button', { name: 'Clear selected' }).click()
      await directory.getByRole('button', { name: 'Invite', exact: true }).click()
      await expect(page.getByRole('dialog')).toBeVisible()
      await page.keyboard.press('Escape')
      await expect(page.getByRole('dialog')).toBeHidden()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px account notifications`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Account notifications' })

    workspaceTest('shows the priority control and opens supported notification channels', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Flow-Workspace': workspaceKey, 'X-Workspace-Key': workspaceKey }
      const response = await request.get('/api/notification-preferences', { headers })
      expect(response.ok()).toBe(true)
      const preferences = await response.json()
      expect((await request.patch('/api/notification-preferences', { headers, data: { ...preferences, desktop: { ...preferences.desktop, enabled: false }, email: { ...preferences.email, enabled: true } } })).ok()).toBe(true)
      await page.goto(`/${workspaceKey}/settings/account/notifications`)
      const priority = page.getByRole('checkbox', { name: 'Priority inbox', exact: true })
      await expect(priority).toBeVisible()
      await expect(priority).not.toBeChecked()
      const inboxCard = page.locator('.personal-section:first-of-type > .settings-card')
      expect((await inboxCard.boundingBox())?.y).toBeCloseTo(192.5, 1)
      expect((await inboxCard.boundingBox())!.height).toBeGreaterThan(0)
      await expectCopyToGrowRows(inboxCard.locator('.settings-row'))
      const channels = page.locator('.personal-channel')
      await expect(channels).toHaveCount(4)
      await expect(channels.nth(0)).toContainText('Disabled')
      await expect(channels.nth(2)).toContainText('Enabled for all notifications')
      await expect(page.getByRole('button', { name: 'Mobile', exact: true })).toBeDisabled()
      await expect(channels.nth(0).locator('.personal-channel-icon')).toHaveCSS('width', '32px')
      await expect(channels.nth(0).locator('.personal-channel-status')).toBeVisible()
      expect((await channels.nth(0).boundingBox())!.y).toBeGreaterThan((await inboxCard.boundingBox())!.y + (await inboxCard.boundingBox())!.height)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await page.getByRole('link', { name: 'Desktop', exact: true }).click()
      await expect(page.getByRole('checkbox', { name: 'Enable desktop notifications' })).not.toBeChecked()
      await page.getByRole('main').getByRole('button', { name: 'Notifications', exact: true }).click()
      await page.getByRole('link', { name: 'Email', exact: true }).click()
      await expect(page.getByRole('checkbox', { name: 'Enable email notifications' })).toBeChecked()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px account profile`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Account profile' })

    workspaceTest('stacks profile fields and preserves editing and workspace access', async ({ page, request, workspaceKey }) => {
      const headers = { 'X-Workspace-Key': workspaceKey }
      const bootstrap = await request.get('/api/bootstrap', { headers })
      const { viewer } = await bootstrap.json() as { viewer: { id: string } }
      expect((await request.patch('/api/account/profile', { headers, data: { displayName: '[mobile] Profile User', username: 'mobile-profile', jobTitle: '' } })).ok()).toBe(true)
      expect((await request.patch(`/api/workspaces/${workspaceKey}/members/${viewer.id}`, { headers, data: { displayName: '[mobile] Profile User', email: 'mobile-profile@example.test' } })).ok()).toBe(true)

      await page.goto(`/${workspaceKey}/settings/account/profile`)
      const card = page.locator('.personal-section:first-of-type > .settings-card')
      await expect(page.locator('.personal-avatar')).toBeVisible()
      await expect(page.locator('.personal-avatar')).toHaveText('PU')
      await expect(page.locator('.personal-static')).toHaveText('mobile-profile@example.test')
      expect((await card.boundingBox())!.height).toBeGreaterThan(0)
      await expectCopyToGrowRows(card.locator('.settings-row'))
      expect((await page.getByRole('textbox', { name: 'Full name', exact: true }).boundingBox())?.width).toBeCloseTo(viewport.width - 65.3333, 1)
      await expect(page.getByRole('textbox', { name: 'Title', exact: true })).toHaveValue('')
      expect((await page.getByRole('heading', { name: 'Workspace access' }).boundingBox())!.y).toBeGreaterThan((await card.boundingBox())!.y + (await card.boundingBox())!.height)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/profile-${viewport.width}.png`, scale: 'css', animations: 'disabled' })

      await page.getByRole('textbox', { name: 'Title', exact: true }).fill('Engineer')
      const saved = page.waitForResponse(response =>
        response.request().method() === 'PATCH' && new URL(response.url()).pathname === '/api/account/profile')
      await page.getByRole('button', { name: 'Update', exact: true }).click()
      expect((await saved).ok()).toBe(true)
      await page.reload()
      await expect(page.getByRole('textbox', { name: 'Title', exact: true })).toHaveValue('Engineer')
      await page.getByRole('button', { name: 'Leave workspace', exact: true }).click()
      await expect(page.getByRole('dialog')).toBeVisible()
      await page.getByRole('button', { name: 'Cancel', exact: true }).click()
      await expect(page.getByRole('dialog')).toBeHidden()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`${viewport.width}px settings navigation drawer`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark' })

    test('phone drawer shows the settings sections and the pinned footer', async ({ page, request }) => {
      const requestedKey = `settings-${randomUUID()}`
      const created = await request.post(`${API}/api/workspaces`, {
        data: { name: 'Mobile settings navigation', urlKey: requestedKey, region: 'us', tutorial: false },
      })
      expect(created.status()).toBe(201)
      const { workspace: { urlKey: workspaceKey } } = await created.json() as { workspace: { urlKey: string } }

      await page.goto(`/${workspaceKey}/settings/account/preferences`)
      await expect(page.locator('.bottom-agent')).toBeHidden()
      await page.locator('.settings-mobile-menu').click()

      const drawer = page.locator('.settings-sidebar.open')
      const box = await drawer.boundingBox()
      expect(box).toMatchObject({ x: 0, y: 0, width: 330 })
      expect(box?.height).toBe(viewport.height)
      await expect(drawer).toHaveCSS('background-color', 'lch(5.52 0.4 272)')
      await expect(drawer).toHaveCSS('border-radius', '0px 12px 12px 0px')

      await expect(page.locator('.settings-sidebar-scrim.open')).toHaveCSS('background-color', 'lch(0 0 0 / 0.4)')
      expect((await page.locator('.settings-back').boundingBox())?.height).toBe(32)
      expect((await page.locator('.settings-back').boundingBox())?.y).toBeCloseTo(14.25, 1)
      expect((await page.locator('.settings-search input').boundingBox())?.width).toBe(306)
      expect(await page.locator('.settings-search input').evaluate(input => getComputedStyle(input, '::placeholder').color)).toBe('lch(61.803 1.2 272)')
      await expect(page.locator('.settings-search input')).toHaveCSS('border-color', 'lch(22.193 1.93 272)')
      await expect(page.locator('.settings-search input')).toHaveCSS('border-style', 'solid')
      await expect(page.locator('.bottom-agent')).toBeHidden()

      const sections = page.locator('.settings-sidebar nav section h2 > span')
      await expect(sections.nth(0)).toHaveText('Personal')
      await expect(sections.nth(1)).toHaveText('Issues')
      await expect(sections.nth(2)).toHaveText('Projects')
      await expect(sections.nth(3)).toHaveText('Features')
      expect((await sections.nth(0).boundingBox())?.y).toBeCloseTo(113.5, 1)
      await expect(page.locator('.settings-sidebar nav')).toHaveCSS('padding-top', '26px')
      await expect(page.locator('.settings-sidebar nav button[aria-current="page"]')).toContainText('Preferences')
      expect((await page.locator('.settings-sidebar nav button[aria-current="page"]').boundingBox())?.width).toBe(306)
      expect((await page.locator('.settings-sidebar nav button[aria-current="page"]').boundingBox())?.height).toBe(28)

      const footer = page.locator('.settings-sidebar-footer')
      const footerBox = await footer.boundingBox()
      expect(footerBox).toMatchObject({ x: 0, width: 330, height: 52 })
      expect(footerBox?.y).toBe(viewport.height - 52)
      expect((await page.locator('.settings-sidebar-footer .sidebar-help').boundingBox())?.width).toBe(32)
      await expect(page.locator('.settings-sidebar-footer .sidebar-help > svg')).toHaveCSS('color', 'lch(61.803 1.2 272)')
      await expect(page.getByRole('button', { name: 'Free plan' })).toHaveCount(0)
      await expect(page.locator('.settings-sidebar').getByRole('button', { name: 'Billing', exact: true })).toHaveCount(0)

      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/settings-nav-${viewport.width}.png`, scale: 'css', animations: 'disabled' })
      await page.locator('.settings-sidebar-scrim.open').click({ position: { x: viewport.width - 12, y: 100 } })
      await expect(drawer).not.toBeVisible()
      await expect(page.locator('.bottom-agent')).toBeHidden()
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  workspaceTest.describe(`${viewport.width}px account preferences`, () => {
    workspaceTest.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark', workspaceNamePrefix: '[mobile] Account preferences' })

    workspaceTest('matches the compact preferences groups', async ({ page, workspaceKey }) => {
      await page.goto(`/${workspaceKey}/settings/account/preferences`)
      await expect(page.locator('.bottom-agent')).toBeHidden()
      await expect(page.locator('.settings-mobile-header')).toHaveCSS('height', '43.5px')
      expect((await page.locator('.personal-page-header h1').boundingBox())?.x).toBeCloseTo(38, 1)
      expect((await page.locator('.personal-section:first-of-type > .settings-card').boundingBox())?.x).toBeCloseTo(22, 1)
      const language = page.getByRole('combobox', { name: 'Language', exact: true })
      await expect(language).toBeVisible()
      await expect(page.getByRole('combobox', { name: 'Default home view' }).locator('option:checked')).toHaveText('Flow Agent (default)')
      await expect(page.getByRole('checkbox', { name: 'Convert text emoticons into emojis' })).toBeChecked()
      await expect(page.locator('.personal-section:nth-of-type(2) .personal-action')).toHaveCSS('height', '36px')
      const animationDescription = page.locator('.personal-section:nth-of-type(2) .settings-row').last().locator('.settings-row-copy > span')
      expect(await animationDescription.evaluate(node => {
        const range = document.createRange()
        range.selectNodeContents(node)
        return range.getClientRects().length
      })).toBe(viewport.width === 375 ? 3 : 2)
      await expect(page.locator('.personal-section:nth-of-type(2) .personal-action')).toHaveCSS('margin-right', '-6px')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await expectCopyToGrowRows(page.locator('.personal-section:nth-of-type(-n+2) .settings-row'))
      await language.selectOption({ label: '简体中文' })
      const chineseLanguage = page.locator('.personal-language-section select')
      await expect(chineseLanguage.locator('option:checked')).toHaveText('简体中文')
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      await chineseLanguage.selectOption({ label: 'English' })
    })
  })
}

for (const viewport of [{ width: 390, height: 844 }, { width: 375, height: 667 }]) {
  test.describe(`${viewport.width}px settings navigation drawer scrolled to the end`, () => {
    test.use({ viewport, deviceScaleFactor: 3, isMobile: true, hasTouch: true, colorScheme: 'dark' })

    test('shows integrations, administration and the nested team tree', async ({ page, request }) => {
      const requestedKey = `settings-${randomUUID()}`
      const created = await request.post(`${API}/api/workspaces`, {
        data: { name: 'Mobile settings navigation lower', urlKey: requestedKey, region: 'us', tutorial: false },
      })
      expect(created.status()).toBe(201)
      const { workspace: { urlKey: workspaceKey } } = await created.json() as { workspace: { urlKey: string } }
      const headers = { 'X-Workspace-Key': workspaceKey }
      const parent = await request.post(`${API}/api/workspaces/${workspaceKey}/teams`, {
        data: { name: '[mobile] Picker Test', key: 'PICK', color: '#F55DA8', icon: 'StarOutline' },
        headers,
      })
      expect(parent.status()).toBe(201)
      const parentTeam = await parent.json() as { id: string }
      const child = await request.post(`${API}/api/workspaces/${workspaceKey}/teams`, {
        data: { name: '[mobile] Invite Test', key: 'INV', color: '#EB5757', icon: 'StarOutline', parentTeamId: parentTeam.id },
        headers,
      })
      expect(child.status()).toBe(201)
      expect((await request.put(`${API}/api/integrations/gitlab`, { data: { name: 'GitLab', config: { mode: 'oauth' } }, headers })).ok()).toBe(true)

      await page.goto(`/${workspaceKey}/settings/account/preferences`)
      await page.locator('.settings-mobile-menu').click()
      await page.waitForTimeout(400)
      await page.locator('.settings-sidebar nav').evaluate(nav => { nav.scrollTop = nav.scrollHeight })

      const sections = page.locator('.settings-sidebar nav section h2 > span')
      await expect(page.locator('.settings-sidebar nav')).toHaveCSS('padding-top', '26px')
      await expect(sections.filter({ hasText: 'Integrations' })).toHaveCount(1)
      await expect(sections.filter({ hasText: 'Administration' })).toHaveCount(1)
      await expect(sections.filter({ hasText: 'Your teams' })).toHaveCount(1)

      const admin = page.locator('.settings-sidebar nav section:nth-of-type(6)')
      await expect(admin.getByRole('button', { name: 'MCP connectors' })).toBeVisible()
      await expect(admin.getByRole('button', { name: 'Workspace' })).toBeVisible()
      await expect(admin.getByRole('button', { name: 'Usage & limits' })).toBeVisible()

      const teams = page.locator('.settings-sidebar nav section:nth-of-type(7)')
      await expect(teams.getByRole('button', { name: '[mobile] Picker Test' })).toBeVisible()
      const childButton = teams.getByRole('button', { name: '[mobile] Invite Test' })
      await expect(childButton).toBeVisible()
      await expect(childButton).toHaveAttribute('data-depth', '1')
      expect(await childButton.evaluate(node => getComputedStyle(node, '::before').borderLeftWidth)).toBe('1px')
      expect(await teams.getByRole('button', { name: '[mobile] Picker Test' }).evaluate(node => getComputedStyle(node, '::after').height)).toBe('6px')

      const createButton = teams.getByRole('button', { name: 'Create a team' })
      const footerBox = await page.locator('.settings-sidebar-footer').boundingBox()
      expect((await createButton.boundingBox())!.y + (await createButton.boundingBox())!.height).toBeLessThanOrEqual(footerBox!.y)
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
      if (process.env.FLOW_MOBILE_SHOTS) await page.screenshot({ path: `${process.env.FLOW_MOBILE_SHOTS}/settings-nav-lower-${viewport.width}.png`, scale: 'css', animations: 'disabled' })
    })
  })
}

workspaceTest.describe('Members directory refresh', () => {
  workspaceTest.use({ viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, timezoneId: 'Pacific/Auckland' })

  workspaceTest('keeps a focused search through the first time zone save', async ({ page, workspaceKey }) => {
    let save!: () => void, connect!: () => void
    const typed = new Promise<void>(resolve => { save = resolve })
    const saved = new Promise<void>(resolve => { connect = resolve })
    let manifests = 0
    page.on('request', request => {
      const url = new URL(request.url())
      if (url.pathname === '/api/sync/manifest' && url.searchParams.get('surface') === 'resource-window') manifests++
    })
    // Hold the server's replay so only catch-up can cause the first settings read.
    await page.addInitScript(() => {
      const replay = new Promise<void>(resolve => window.addEventListener('release-settings-replay', () => resolve(), { once: true }))
      window.EventSource = class extends EventSource {
        constructor(url: string | URL, options?: EventSourceInit) {
          super(url, options)
          if (new URL(url, location.href).pathname !== '/api/realtime/events') return
          this.addEventListener('message', event => {
            event.stopImmediatePropagation()
            void replay.then(() => this.onmessage?.(event))
          })
        }
      }
    })
    // Let the real time zone write commit between typing and stream catch-up.
    await page.route(url => url.pathname === '/api/account/settings', async route => {
      if (route.request().method() === 'PATCH' && route.request().postDataJSON().timezone) await typed
      await route.continue()
    })
    await page.route(url => url.pathname === '/api/realtime/events', async route => {
      await saved
      await route.continue()
    })
    try {
      await page.goto(`/${workspaceKey}/settings/members`, { waitUntil: 'domcontentloaded' })
      const input = page.getByRole('textbox', { name: 'Search by name or email' })
      await input.fill('Directory')
      const write = page.waitForResponse(response => new URL(response.url()).pathname === '/api/account/settings' &&
        response.request().method() === 'PATCH' && response.request().postDataJSON().timezone === 'Pacific/Auckland')
      save()
      expect((await write).ok()).toBe(true)
      await expect(input).toBeFocused()
      const changes = page.waitForResponse(response => {
        const url = new URL(response.url())
        return response.ok() && url.pathname === '/api/sync/changes' && url.searchParams.get('surface') === 'resource-window'
      })
      const settingsRead = () => page.waitForResponse(response => response.ok() &&
        new URL(response.url()).pathname === '/api/account/settings' && response.request().method() === 'GET')
      const caughtUp = settingsRead()
      connect()
      const pageChanges = await (await changes).json()
      expect(pageChanges).toMatchObject({ resyncRequired: false, viewerSettingsChanged: true })
      expect(await (await caughtUp).json()).toMatchObject({ timezone: 'Pacific/Auckland' })
      await expect(input).toBeFocused()
      await expect(input).toHaveValue('Directory')
      const replayed = settingsRead()
      await page.evaluate(() => window.dispatchEvent(new Event('release-settings-replay')))
      expect(await (await replayed).json()).toMatchObject({ timezone: 'Pacific/Auckland' })
      expect(manifests).toBe(1)
      await expect(input).toBeFocused()
      await expect(input).toHaveValue('Directory')
    } finally {
      save()
      connect()
    }
  })
})
