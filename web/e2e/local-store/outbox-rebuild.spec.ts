import { expect, type Response } from '@playwright/test'
import { acceptanceCrop, setAcceptanceAppearance, withinBudget } from '../acceptance-fixture'
import { readLocalRow, test } from './fixture'
import { localStoreOwnerName } from '../../src/lib/local-store-notice'
import type { BootstrapData, Issue, Team } from '../../src/types/flow'

test.use({ workspaceNamePrefix: 'Outbox rebuild' })

test('saves a queued label after a document is created under the same grant', async ({ context, page, request, workspaceKey }) => {
  if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
    await context.addCookies((await request.storageState()).cookies)
  }
  const headers = { 'X-Workspace-Key': workspaceKey }
  expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', pulseSchedule: 'never', timezone: 'UTC' } })).ok()).toBe(true)
  const { workspace, teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json()
  const title = 'Issue edited during document creation'
  const issue = await request.post('/api/issue-records', { headers, data: { teamId: team.id, title } })
  expect(issue.status()).toBe(201)
  const { id, version } = await issue.json()
  const name = 'Label saved with the outstanding grant'
  const label = await request.post('/api/labels', { headers, data: { name, color: '#676f88' } })
  expect(label.status()).toBe(201)
  const { id: labelId } = await label.json()

  await page.goto(`/${workspaceKey}/team/${team.key.toLowerCase()}/all`)
  await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })
  await page.getByText(title, { exact: true }).first().click()
  await page.getByRole('button', { name: 'Add labels', exact: true }).click()
  const option = page.getByRole('option', { name, exact: true })
  const path = `/api/issue-records/${id}`
  let documentStatus: number | undefined
  await page.route(url => url.pathname === path, async route => {
    try {
      if (route.request().method() === 'PATCH' && documentStatus === undefined) {
        // The outbox has sent its epoch. Commit the document before that PATCH reaches the server.
        const document = await request.post('/api/documents', { headers, data: { title: 'Created during label save', teamIds: [team.id] } })
        documentStatus = document.status()
      }
    } finally { await route.continue() }
  })
  const [saved] = await Promise.all([
    page.waitForResponse(response => new URL(response.url()).pathname === path && response.request().method() === 'PATCH'),
    option.click(),
  ])
  expect(documentStatus).toBe(201)
  expect(saved.request().headers()['x-flow-local-authz-epoch']).toMatch(/:\d+$/)
  expect(saved.status()).toBe(200)
  const mutation = saved.request().headers()['x-flow-local-mutation']
  expect(mutation).toMatch(/^[0-9a-f-]{36}$/)
  expect(await saved.json()).toMatchObject({ labels: [{ id: labelId }], version: version + 1 })
  await expect.poll(() => readLocalRow(page, mutation, '_outbox', workspace.id)).toMatchObject({ outcome: { ok: true } })
  await expect(option).toHaveAttribute('aria-checked', 'true')
})

test('shows team move progress and confirms the new identifier in a second tab', async ({ context, page, request, workspaceKey }) => {
  if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
    await context.addCookies((await request.storageState()).cookies)
  }
  const headers = { 'X-Workspace-Key': workspaceKey }
  expect((await request.patch('/api/account/settings', { headers, data: { language: 'en-US', pulseSchedule: 'never', timezone: 'UTC' } })).ok()).toBe(true)
  const { workspace, viewer, teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json() as BootstrapData
  const destination = await request.post(`/api/workspaces/${workspaceKey}/teams`, {
    headers, data: { name: 'International Platform Operations', key: 'OPS' },
  })
  expect(destination.status()).toBe(201)
  const target = await destination.json() as Team
  const created = await request.post('/api/issue-records', { headers, data: { teamId: team.id, title: 'Move issue from a second tab' } })
  expect(created.status()).toBe(201)
  const issue = await created.json() as Issue
  const list = `/${workspaceKey}/team/${team.key.toLowerCase()}/all`
  await page.goto(list)
  await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })
  const lock = localStoreOwnerName({ viewerId: viewer.id, workspaceId: workspace.id, workspaceKey })
  // Hold the owner lock while the other tab starts so the move cannot depend on an outbox receipt.
  await page.goto('/favicon.svg')
  await page.evaluate(name => new Promise<void>((resolve, reject) => {
    void navigator.locks.request(name, { signal: AbortSignal.timeout(5000) }, () => {
      resolve()
      return new Promise(() => {})
    }).catch(reject)
  }), lock)

  const second = await context.newPage()
  await second.setViewportSize({ width: 1440, height: 900 })
  await setAcceptanceAppearance(second, { locale: 'en-US', colorScheme: 'light' })
  await second.goto(list)
  await expect.poll(() => second.evaluate(async name => (await navigator.locks.query()).pending?.some(lock => lock.name === name), lock)).toBe(true)
  await second.getByText(issue.title, { exact: true }).click()
  const trigger = second.locator('.issue-properties').getByRole('combobox', { name: 'Change team', exact: true })
  await acceptanceCrop(trigger, 'desktop-team-resting')
  await trigger.hover()
  await acceptanceCrop(trigger, 'desktop-team-hover')
  await second.keyboard.press('Tab')
  await trigger.focus()
  await expect(trigger).toBeFocused()
  await acceptanceCrop(trigger, 'desktop-team-focus')
  await trigger.click()
  const picker = second.getByRole('dialog', { name: 'Change Team', exact: true })
  const option = picker.getByRole('option', { name: `${target.name} ${target.key}`, exact: true })
  await expect(picker.getByRole('option', { name: `${team.name} ${team.key}` })).toHaveAttribute('aria-checked', 'true')
  await acceptanceCrop(picker, 'desktop-team-open')
  await expect(second).toHaveURL(new RegExp(`/issue/${issue.identifier}(?:/|$)`))
  const beforeMove = second.url()
  const path = `/api/issue-records/${issue.id}`
  let release!: () => void
  const held = new Promise<void>(resolve => { release = resolve })
  const sent = second.waitForRequest(req => req.method() === 'PATCH' && new URL(req.url()).pathname === path)
  const saved = second.waitForResponse(response => response.request().method() === 'PATCH' && new URL(response.url()).pathname === path)
  await second.route(url => url.pathname === path, async route => {
    if (route.request().method() === 'PATCH') await held
    await route.continue()
  })
  try {
    await withinBudget(second, 'Show the desktop team move in progress', option, 'click', () => option.click(), {
      selector: '[data-flow-toast][data-kind="loading"] .flow-toast__title', text: `Moving to ${target.name}`,
    })
    const move = await sent
    expect(move.postDataJSON()).toMatchObject({ teamId: target.id, expectedVersion: issue.version })
    expect(move.headers()['x-flow-local-mutation']).toBeUndefined()
    await expect(trigger).toBeDisabled()
    await expect(second).toHaveURL(beforeMove)
    await expect(second.getByText(`Moved to ${target.name}`, { exact: true })).toHaveCount(0)
    await acceptanceCrop(second.locator('[data-flow-toast][data-kind="loading"]'), 'desktop-team-pending')
    await acceptanceCrop(trigger, 'desktop-team-disabled')
  } finally { release() }
  const response = await saved
  expect(response.status()).toBe(200)
  const moved = await response.json() as Issue
  expect(moved).toMatchObject({ team: { id: target.id }, version: issue.version + 1 })
  expect(moved.identifier).toMatch(/^OPS-\d+$/)
  await expect(second.getByText(`Moved to ${target.name}`, { exact: true })).toBeVisible()
  await expect(second).toHaveURL(new RegExp(`/issue/${moved.identifier}(?:/|$)`))
  await expect(trigger).toBeEnabled()
  await expect(trigger).toHaveText(target.name)

  await page.setViewportSize({ width: 1440, height: 900 })
  await setAcceptanceAppearance(page, { locale: 'en-US', colorScheme: 'light' })
  await page.goto(`/${workspaceKey}/issue/${moved.identifier}`)
  const reopened = page.locator('.issue-properties').getByRole('combobox', { name: 'Change team', exact: true })
  await expect(reopened).toHaveText(target.name)
  await acceptanceCrop(reopened, 'desktop-team-selected')
})

test('saves a label while the authorized issue baseline is unavailable', async ({ context, page, request, workspaceKey }) => {
  if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
    await context.addCookies((await request.storageState()).cookies)
  }
  const headers = { 'X-Workspace-Key': workspaceKey }
  const settings = { language: 'en-US', pulseSchedule: 'never', timezone: 'UTC' }
  expect((await request.patch('/api/account/settings', { headers, data: settings })).ok()).toBe(true)
  const { workspace, viewer, teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json()
  const title = 'Issue open during a directory refresh'
  const created = await request.post('/api/issue-records', { headers, data: { teamId: team.id, title } })
  expect(created.status()).toBe(201)
  const { id, version } = await created.json()
  const name = 'Retained label edit'
  const label = await request.post('/api/labels', { headers, data: { name, color: '#676f88' } })
  expect(label.status()).toBe(201)
  const { id: labelId } = await label.json()
  const comment = 'Activity visible during the baseline refresh'
  expect((await request.post(`/api/issues/${id}/comments`, { headers, data: { body: comment } })).status()).toBe(201)

  await page.goto(`/${workspaceKey}/team/${team.key.toLowerCase()}/all`)
  await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })
  await page.getByText(title, { exact: true }).first().click()
  await expect(page.getByText(comment, { exact: true })).toBeVisible()
  const trigger = page.getByRole('button', { name: 'Add labels', exact: true })
  await trigger.click()
  const originalTrigger = await trigger.elementHandle()
  const option = page.getByRole('option', { name, exact: true })
  await expect(option).toHaveAttribute('aria-checked', 'false')

  // Queue the read-model reset before the click handler starts the edit.
  // The retained authority and outbox survive this reset.
  await option.evaluate((element, dbName) => new Promise<void>((resolve, reject) => {
    const open = indexedDB.open(dbName)
    open.onupgradeneeded = () => open.transaction?.abort()
    open.onerror = () => reject(open.error)
    open.onsuccess = () => {
      const db = open.result
      element.addEventListener('click', () => {
        const tx = db.transaction('_meta', 'readwrite')
        const meta = tx.objectStore('_meta')
        const read = meta.get('workspace')
        read.onsuccess = () => meta.put({ ...read.result, baseline: crypto.randomUUID(), resume: undefined }, 'workspace')
        tx.oncomplete = () => { document.documentElement.dataset.fixtureReadModelReset = 'done' }
        db.close()
      }, { capture: true, once: true })
      resolve()
    }
  }), `flow-ls:${encodeURIComponent(viewer.id)}:${encodeURIComponent(workspace.id)}`)

  const path = `/api/issue-records/${id}`
  const release = Promise.withResolvers<void>()
  let refreshing = false
  await page.route('**/api/issue-records/bootstrap', async route => {
    if (route.request().headers()['x-flow-projection'] === 'issue-detail') {
      refreshing = true
      await release.promise
    }
    await route.continue()
  })
  const newLabel = 'Label added during refresh'
  try {
    const [saved] = await Promise.all([
      page.waitForResponse(response => new URL(response.url()).pathname === path && response.request().method() === 'PATCH'),
      option.click(),
    ])
    await expect(page.locator('html')).toHaveAttribute('data-fixture-read-model-reset', 'done')
    expect(saved.status()).toBe(200)
    expect(await saved.json()).toMatchObject({ version: version + 1 })
    const mutationId = saved.request().headers()['x-flow-local-mutation']
    expect(mutationId).toMatch(/^[0-9a-f-]{36}$/)
    await expect.poll(() => readLocalRow(page, mutationId, '_outbox', workspace.id)).toMatchObject({ outcome: { ok: true } })
    await expect.poll(() => refreshing).toBe(true)
    expect(await originalTrigger.evaluate(button => button.isConnected)).toBe(true)
    await expect(option).toHaveAttribute('aria-checked', 'true')
    await acceptanceCrop(page.locator('.property-command-labels'), 'labels-during-baseline-refresh')
    expect((await request.post('/api/labels', { headers, data: { name: newLabel, color: '#676f88' } })).status()).toBe(201)
  } finally { release.resolve() }
  await expect(page.getByRole('option', { name: newLabel, exact: true })).toBeVisible()
  await expect(option).toHaveAttribute('aria-checked', 'true')
  await expect(page.getByText(comment, { exact: true })).toBeVisible()
  expect(await originalTrigger.evaluate(button => button.isConnected)).toBe(true)
  const issue = await request.get(path, { headers })
  expect(issue.ok()).toBe(true)
  expect(await issue.json()).toMatchObject({ version: version + 1, labels: [{ id: labelId }] })
})

test.describe('phone issue properties', () => {
  test.use({ viewport: { width: 390, height: 844 }, hasTouch: true })

  test('saves an assignee when the retained authorization is invalidated at the tap', async ({ context, page, request, workspaceKey }) => {
    if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
      await context.addCookies((await request.storageState()).cookies)
    }
    const headers = { 'X-Workspace-Key': workspaceKey }
    await setAcceptanceAppearance(page, { locale: 'zh-CN', colorScheme: 'light' }, workspaceKey)
    expect((await request.patch('/api/account/settings', { headers, data: { pulseSchedule: 'never', timezone: 'UTC' } })).ok()).toBe(true)
    const { workspace, viewer, teams: [team], states } = await (await request.get('/api/bootstrap', { headers })).json()
    const state = states.find((state: { type: string; teamId?: string }) => state.type === 'unstarted' && !state.teamId)
    const title = 'Issue open during an authorization refresh'
    const created = await request.post('/api/issue-records', { headers, data: { teamId: team.id, stateId: state.id, title } })
    expect(created.status()).toBe(201)
    const { id, version } = await created.json()
    const path = `/api/issue-records/${id}`
    const isEdit = (response: Response) => new URL(response.url()).pathname === path && response.request().method() === 'PATCH'
    const writes: Array<string | undefined> = []
    const errors: string[] = []
    page.on('request', req => {
      if (new URL(req.url()).pathname === path && req.method() === 'PATCH') writes.push(req.headers()['x-flow-local-mutation'])
    })
    page.on('pageerror', error => errors.push(error.message))

    await page.goto(`/${workspaceKey}/team/${team.key.toLowerCase()}/all`)
    await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })
    await page.getByText(title, { exact: true }).tap()
    const properties = page.locator('.issue-mobile-properties')
    await properties.locator('[data-property="status"]').tap()
    const [status] = await Promise.all([
      page.waitForResponse(isEdit),
      page.getByRole('option', { name: /^(Done|\u5df2\u5b8c\u6210|\u5b8c\u6210)(?:\s|$)/ }).tap(),
    ])
    expect(status.status()).toBe(200)
    expect(await status.json()).toMatchObject({ version: version + 1, state: { type: 'completed' } })
    const mutationId = status.request().headers()['x-flow-local-mutation']
    expect(mutationId).toMatch(/^[0-9a-f-]{36}$/)
    await expect.poll(() => readLocalRow(page, mutationId, '_outbox', workspace.id)).toMatchObject({ outcome: { ok: true } })

    const assigneeSelector = '.issue-mobile-assignee [data-property="assignee"]'
    const assignee = properties.locator(assigneeSelector)
    await assignee.tap()
    const option = page.getByRole('option').filter({ hasText: viewer.displayName })
    await expect(option).toHaveAttribute('aria-checked', 'false')
    await acceptanceCrop(option, 'phone-assignee-before-authorization-refresh')
    // Apply the deletion marker before React handles the tap, while the issue
    // detail still has the retained outbox in its render-time scope.
    await option.evaluate((element, key) => {
      const retained = localStorage.getItem(key)
      if (!retained) throw new Error('Expected a retained local store')
      element.addEventListener('click', () => {
        localStorage.setItem(key, JSON.stringify({ ...JSON.parse(retained), deleting: true }))
        performance.mark('fixture:outbox-retired')
      }, { capture: true, once: true })
    }, `flow:local-store:flow-ls:${encodeURIComponent(viewer.id)}:${encodeURIComponent(workspace.id)}`)

    const releaseWrite = Promise.withResolvers<void>()
    await page.route(url => url.pathname === path, async route => {
      if (route.request().method() === 'PATCH') await releaseWrite.promise
      await route.continue()
    })
    const pending = page.waitForResponse(isEdit)
    void pending.catch(() => undefined)
    try {
      await withinBudget(page, 'Assign during authorization refresh', option, 'click', () => option.tap(), { selector: assigneeSelector, text: viewer.displayName })
    } finally { releaseWrite.resolve() }
    const saved = await pending
    expect(await page.evaluate(() => performance.getEntriesByName('fixture:outbox-retired').length)).toBe(1)
    expect(saved.status()).toBe(200)
    expect(saved.request().headers()['x-workspace-key']).toBe(workspaceKey)
    expect(saved.request().postDataJSON()).toMatchObject({ assigneeId: viewer.id, expectedVersion: version + 1 })
    expect(writes).toEqual([mutationId, undefined])
    expect(errors).toEqual([])
    expect(await (await request.get(path, { headers })).json()).toMatchObject({ version: version + 2, assignee: { id: viewer.id } })
    // Verify the saved value on a fresh page after retiring the local authorization.
    await page.reload()
    await expect(assignee).toContainText(viewer.displayName)
    await acceptanceCrop(assignee, 'phone-assignee-after-authorization-refresh')
  })
})
