/// <reference types="node" />
import { expect, type Locator } from '@playwright/test'
import { test as base } from './workspace-fixture'

type Workspace = {
  teams: { id: string; key: string }[]
  states: { id: string; type: string }[]
  viewer: { id: string }
}

const test = base.extend<{ workspace: Workspace; issue: { id: string; identifier: string; title: string } }>({
  workspace: async ({ request, workspaceKey }, provide) => {
    const response = await request.get('/api/bootstrap', { headers: { 'X-Workspace-Key': workspaceKey } })
    expect(response.ok()).toBe(true)
    await provide(await response.json())
  },
  issue: async ({ request, workspaceKey, workspace }, provide) => {
    const { teams: [team], states, viewer } = workspace
    const response = await request.post('/api/issues', {
      headers: { 'X-Workspace-Key': workspaceKey },
      data: {
        title: 'Keyboard navigation', teamId: team.id, assigneeId: viewer.id,
        stateId: states.find(state => state.type === 'unstarted')!.id, priority: 2,
      },
    })
    expect(response.status()).toBe(201)
    await provide(await response.json())
  },
  page: async ({ page, isMobile }, provide) => {
    await page.setViewportSize(isMobile ? { width: 390, height: 844 } : { width: 1440, height: 900 })
    const errors: string[] = []
    page.on('pageerror', error => errors.push(error.message))
    page.on('console', message => {
      if (message.type() === 'error') errors.push(`${message.text()} (${message.location().url})`)
    })
    await provide(page)
    expect(errors).toEqual([])
  },
})

// Give every trigger a fresh document. Send the key to the actual focus owner
// so a trigger replaced or blurred during first focus cannot silently refocus.
async function firstInput(
  path: string,
  trigger: Locator,
  key: 'Enter' | 'Space' | 'ArrowDown' | 'Shift+F10',
  surface: Locator,
  viaRow?: Locator,
) {
  const page = trigger.page()
  const failure = page.getByText(/Something went wrong/i)
  await test.step(`${path} — ${key} on ${trigger}`, async () => {
    await page.goto(path)
    await expect(viaRow ?? trigger).toBeVisible()
    await expect(surface).toHaveCount(0)
    if (viaRow) {
      // Row focus reveals View actions. Owner precedes it on desktop.
      await viaRow.focus()
      await page.keyboard.press('Tab')
      if (await viaRow.getByRole('button', { name: /^Owner:/ }).isVisible()) await page.keyboard.press('Tab')
    } else {
      await trigger.focus()
    }
    await expect(failure).toHaveCount(0)
    await expect(trigger).toBeFocused()
    await expect(surface).toHaveCount(0)
    await page.keyboard.press(key)
    await expect(surface).toHaveCount(1)
    await expect(surface).toBeVisible()
    await page.keyboard.press('Escape')
    await expect(surface).toBeHidden()
    await expect(trigger).toBeFocused()
    await expect(failure).toHaveCount(0)
  })
}

test('first keyboard input on My issues, team issues and the board', async ({ page, workspaceKey, workspace, issue }) => {
  const teamPath = `/${workspaceKey}/team/${workspace.teams[0].key}`
  const display = page.getByRole('button', { name: 'Display options', exact: true })
  const panel = page.getByRole('dialog', { name: 'Display options', exact: true })
  await firstInput(`/${workspaceKey}/my-issues/assigned`, display, 'Enter', panel)
  await firstInput(`${teamPath}/all`, page.getByRole('button', { name: 'Add filter', exact: true }), 'Space',
    page.getByRole('dialog').filter({ has: page.getByRole('option', { name: 'Status', exact: true }) }))
  await firstInput(`${teamPath}/all`, page.locator(`[data-issue-row-id="${issue.id}"]`), 'Shift+F10',
    page.getByRole('menu').filter({ has: page.getByRole('menuitem', { name: /^Status/ }) }))
  await firstInput(`${teamPath}/board`, display, 'Space',
    panel.filter({ has: page.getByRole('tab', { name: 'Board', selected: true }) }))
  const card = page.locator('[data-board-card]').filter({ hasText: issue.title })
  await firstInput(`${teamPath}/board`, card.getByRole('combobox', { name: /priority/i }), 'ArrowDown',
    page.locator('.property-command-surface').filter({ has: page.getByRole('option', { name: /^High/ }) }))
})

test('first keyboard input on Projects, Views and Inbox', async ({ page, request, workspaceKey, workspace, isMobile }) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const project = await request.post('/api/projects', { headers, data: { name: 'Keyboard project', teamIds: [workspace.teams[0].id] } })
  expect(project.status()).toBe(201)
  const view = await request.post('/api/views', { headers, data: { name: 'Keyboard view', resource: 'issues', scope: 'personal', view: 'all', filters: [] } })
  expect(view.status()).toBe(201)

  const projects = `/${workspaceKey}/projects/all`
  await firstInput(projects, page.getByRole('button', { name: 'Display options', exact: true }), 'Enter',
    page.getByRole('dialog', { name: 'Display options', exact: true }))
  // Phone rows hide the actions button. The row context menu is covered in mobile-submenus.
  if (!isMobile) {
    await firstInput(projects, page.getByRole('button', { name: 'Project actions for Keyboard project' }), 'Space',
      page.getByRole('menu', { name: 'Project actions' }))
  }

  const inbox = `/${workspaceKey}/inbox`
  const controls = page.locator('.flow-inbox__header-controls')
  await firstInput(inbox, controls.getByRole('button', { name: 'Display options' }), 'ArrowDown',
    page.getByRole('menu').filter({ has: page.getByRole('checkbox', { name: 'Enable priority inbox' }) }))
  await firstInput(inbox, controls.getByRole('button', { name: 'Add filter' }), 'Enter',
    page.getByRole('dialog', { name: 'Add filter', exact: true }))

  const row = page.getByTestId('views-row').filter({ hasText: 'Keyboard view' })
  await firstInput(`/${workspaceKey}/views/issues`, row.getByRole('button', { name: 'View actions' }), 'Enter',
    page.getByRole('menu').filter({ has: page.getByRole('menuitem', { name: /^Edit/ }) }), row)
})

test('first keyboard input on document options, issue properties and New issue', async ({ page, request, workspaceKey, issue }) => {
  const created = await request.post('/api/documents', { headers: { 'X-Workspace-Key': workspaceKey }, data: { title: 'Keyboard document', content: 'Body' } })
  expect(created.status()).toBe(201)
  const { slugId } = await created.json() as { slugId: string }
  await firstInput(`/${workspaceKey}/document/${slugId}`, page.getByRole('button', { name: 'Document options', exact: true }), 'ArrowDown',
    page.getByRole('menu', { name: 'Document options', exact: true }))

  const properties = page.locator('.issue-properties, .issue-mobile-properties')
  for (const [property, key, name] of [
    ['status', 'ArrowDown', /^Change status$/i],
    ['priority', 'Enter', /^Change priority$/i],
    ['assignee', 'Space', /^(Change assignee|Assign to)$/i],
  ] as const) {
    const trigger = properties.getByRole('combobox', { name: new RegExp(`^Change ${property}`) })
    await firstInput(`/${workspaceKey}/issue/${issue.identifier}`, trigger, key,
      page.getByRole('dialog', { name }).filter({ has: page.locator('[role=option][aria-checked=true]') }))
  }
  const compose = page.locator('[data-my-issues-surface]').getByRole('button', { name: 'New issue', exact: true })
  await firstInput(`/${workspaceKey}/my-issues/assigned`, compose, 'Enter', page.getByRole('dialog', { name: 'New issue', exact: true }))
})
