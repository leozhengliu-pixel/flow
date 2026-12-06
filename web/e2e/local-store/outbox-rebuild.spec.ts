import { expect } from '@playwright/test'
import { readLocalRow, test } from './fixture'

test.use({ workspaceNamePrefix: 'Outbox rebuild' })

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

  await page.goto(`/${workspaceKey}/team/${team.key.toLowerCase()}/all`)
  await expect.poll(() => readLocalRow(page, 'workspace', '_meta', workspace.id)).toMatchObject({ resume: { schema: 2 } })
  await page.getByText(title, { exact: true }).first().click()
  await page.getByRole('button', { name: 'Add labels', exact: true }).click()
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
  await expect(option).toHaveAttribute('aria-checked', 'true')
  const issue = await request.get(path, { headers })
  expect(issue.ok()).toBe(true)
  expect(await issue.json()).toMatchObject({ version: version + 1, labels: [{ id: labelId }] })
})
