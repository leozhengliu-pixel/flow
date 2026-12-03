import { expect, type Page } from '@playwright/test'
import { join } from 'node:path'
import { editIssueTitle, readLocalRow, reloadDocument, test } from './fixture'

test.use({ serviceWorkers: 'block' })

function useDirectoryShadow(page: Page) {
  // Exercise the directory shadow used by servers without issue resume.
  return page.route(url => url.pathname === '/api/sync/manifest' && url.searchParams.get('mode') === 'issues',
    route => route.fulfill({ status: 404 }))
}

async function measureEntries(page: Page, kind: string) {
  return page.evaluate(kind => performance.getEntriesByName(`flow:local-store:${kind}`).map(entry => entry.duration), kind)
}

async function nextDay(page: Page) {
  await page.evaluate(() => {
    const original = Date.now.bind(Date)
    Date.now = () => original() + 24 * 60 * 60_000 + 1000
    window.dispatchEvent(new Event('online'))
  })
}

test('applies 40 consecutive issue deltas to a retained paged workspace', async ({ page, request, workspaceKey }, info) => {
  const headers = { 'X-Workspace-Key': workspaceKey }
  expect((await request.patch('/api/account/settings', { headers, data: { pulseSchedule: 'never', timezone: 'UTC' } })).ok()).toBe(true)
  const { teams: [team] } = await (await request.get('/api/bootstrap', { headers })).json()
  const issue = await request.post('/api/issues', { headers, data: { teamId: team.id, title: 'Journal seed', description: 'Editor body stays on its loader' } })
  expect(issue.status()).toBe(201)
  const { id } = await issue.json()
  await page.goto(`/${workspaceKey}/team/${team.key.toLowerCase()}/all`)
  await expect(page.getByText('Journal seed', { exact: true })).toBeVisible()
  await expect.poll(() => measureEntries(page, 'checksum-match')).toHaveLength(1)
  const baseline = await readLocalRow(page, id)
  expect(baseline).toMatchObject({ id, title: 'Journal seed', _v: expect.stringMatching(/^\d+$/) })
  expect(baseline).not.toHaveProperty('description')

  const batches = 40
  for (let i = 1; i <= batches; i++) {
    const title = `Journal change ${i}`
    const changed = await request.patch(`/api/issue-records/${id}`, { headers, data: { title } })
    expect(changed.status()).toBe(200)
    await expect.poll(() => readLocalRow(page, id), { intervals: [25, 50, 100] }).toMatchObject({
      id, title, _v: String(BigInt(baseline!._v!) + BigInt(i)),
    })
  }
  await expect(page.getByText('Journal change 40', { exact: true })).toBeVisible()
  await expect.poll(() => measureEntries(page, 'delta-write')).toHaveLength(batches)
  const samples = (await measureEntries(page, 'delta-write')).sort((a, b) => a - b)
  const p95 = samples[Math.ceil(samples.length * 0.95) - 1]
  console.log(`local-store ${info.project.name}: ${samples.length} batches, p95=${p95.toFixed(2)} ms`)
  expect(p95).toBeLessThan(8)
  expect(await measureEntries(page, 'checksum-mismatch')).toEqual([])
})

test('checks the paged directory baseline, divergence and cleanup in IndexedDB', async ({ page, context, browser, request, workspaceKey }, info) => {
  await useDirectoryShadow(page)
  const headers = { 'X-Workspace-Key': workspaceKey }
  const settings = await request.patch('/api/account/settings', {
    headers, data: { pulseSchedule: 'never', language: 'en-US', interfaceTheme: 'Light', timezone: 'UTC' },
  })
  expect(settings.status()).toBe(200)
  const bootstrap = await request.get('/api/bootstrap', { headers })
  expect(bootstrap.status()).toBe(200)
  const { teams } = await bootstrap.json()
  const team = teams[0]
  const response = await request.post('/api/issues', { headers, data: { teamId: team.id, title: 'Journal seed', description: 'Editor body stays on its loader' } })
  expect(response.status()).toBe(201)
  const { id } = await response.json()
  const project = await request.post('/api/projects', { headers, data: { name: 'Journal project', teamIds: [team.id] } })
  expect(project.status()).toBe(201)
  const { id: projectId } = await project.json()
  const path = `/${workspaceKey}/team/${team.key.toLowerCase()}/all`
  const manifest = await request.get('/api/sync/manifest?surface=local-store', { headers })
  expect(manifest.status()).toBe(200)
  const baseline = await manifest.json()
  expect(baseline.capabilities).toEqual(['local-store-shadow-v1'])

  // Safari has no requestIdleCallback in some releases. Exercise the timer
  // path in all engines, with the optional storage estimate missing.
  await context.addInitScript(() => {
    Object.defineProperty(window, 'requestIdleCallback', { configurable: true, value: undefined })
    if (navigator.storage) Object.defineProperty(navigator.storage, 'estimate', { configurable: true, value: undefined })
    localStorage.setItem('flow:locale', 'en-US')
  })
  await page.emulateMedia({ colorScheme: 'light' })
  await page.setViewportSize({ width: 1440, height: 900 })
  await page.goto(path)
  await expect(page.getByText('Journal seed')).toBeVisible()
  await expect.poll(async () => (await measureEntries(page, 'checksum-match')).length).toBeGreaterThan(0)
  await expect.poll(() => readLocalRow(page, projectId, 'project')).toMatchObject({ id: projectId, name: 'Journal project', _v: null })
  expect(await readLocalRow(page, id)).toBeUndefined()

  // At the next manifest reconciliation, a row changed outside its cursor
  // transaction must be detected and the database removed.
  await page.evaluate(async id => {
    const { name } = (await indexedDB.databases()).find(db => db.name?.startsWith('flow-ls:'))!
    await new Promise<void>((resolve, reject) => {
      const open = indexedDB.open(name!)
      open.onerror = () => reject(open.error)
      open.onsuccess = () => {
        const db = open.result
        const tx = db.transaction('project', 'readwrite')
        tx.objectStore('project').delete(id)
        tx.oncomplete = () => { db.close(); resolve() }
        tx.onabort = () => { db.close(); reject(tx.error) }
      }
    })
  }, projectId)
  const manifestCheck = page.waitForResponse(response => response.url().includes('/api/sync/manifest?surface=local-store'))
  await nextDay(page)
  expect((await manifestCheck).ok()).toBe(true)
  await expect.poll(() => measureEntries(page, 'count-match')).toHaveLength(1)
  await expect.poll(() => measureEntries(page, 'checksum-mismatch')).toHaveLength(1)
  await expect.poll(() => readLocalRow(page, projectId, 'project')).toBeUndefined()
  await expect(page.getByText('Journal seed', { exact: true })).toBeVisible()

  // A restart seeds directory rows again and issue edits stay on the network.
  await reloadDocument(page)
  await expect.poll(() => readLocalRow(page, projectId, 'project')).toMatchObject({ name: 'Journal project', _v: null })

  const editedTitle = 'Title edited in this tab'
  await page.getByText('Journal seed', { exact: true }).click()
  const editor = page.getByRole('textbox', { name: 'Issue title', exact: true })
  const saved = page.waitForResponse(response => response.request().method() === 'PATCH' &&
    new URL(response.url()).pathname === `/api/issue-records/${id}`, { timeout: 10_000 })
  await editIssueTitle(editor, editedTitle)
  expect((await saved).status()).toBe(200)
  await page.goBack()
  await expect(page.getByText(editedTitle, { exact: true })).toBeVisible()
  expect(await readLocalRow(page, id)).toBeUndefined()

  const shots = process.env.FLOW_LOCAL_STORE_SHOTS
  if (shots) {
    const width = info.project.name === 'webkit' ? 375 : 390
    for (const [viewport, theme, language] of [
      [{ width: 1440, height: 900 }, 'light', 'en-US'],
      [{ width: 1440, height: 900 }, 'dark', 'zh-CN'],
      [{ width, height: 844 }, 'light', 'en-US'],
      [{ width, height: 844 }, 'dark', 'zh-CN'],
    ] as const) {
      const settings = await request.patch('/api/account/settings', { headers, data: { language, interfaceTheme: theme === 'light' ? 'Light' : 'Dark' } })
      expect(settings.ok()).toBe(true)
      const review = await browser.newContext({ viewport, colorScheme: theme, locale: language })
      try {
        const view = await review.newPage()
        await view.goto(new URL(path, page.url()).href)
        await expect(view.locator('html')).toHaveAttribute('lang', language === 'en-US' ? 'en' : language)
        await expect(view.locator('html')).toHaveAttribute('data-theme', theme)
        await expect(view.getByText(editedTitle, { exact: true })).toBeVisible()
        await expect.poll(() => readLocalRow(view, projectId, 'project')).toMatchObject({ name: 'Journal project' })
        expect(await view.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(viewport.width)
        await view.screenshot({ path: join(shots, `${info.project.name}-${viewport.width}-${theme}-${language}.png`), animations: 'disabled' })
      } finally {
        await review.close()
      }
    }
  }

  // Label writes currently invalidate the collection instead of supplying an
  // upsert. The shadow must recover from a newly authorized baseline.
  const label = await request.post('/api/labels', { headers, data: { name: 'Journal label', color: '#676f88' } })
  expect(label.status()).toBe(201)
  const { id: labelId } = await label.json()
  await page.evaluate(() => window.dispatchEvent(new Event('online')))
  await expect.poll(() => readLocalRow(page, labelId, 'label')).toMatchObject({ name: 'Journal label', _v: null })
})

test.describe('storage errors', () => {
  test.use({ workspaceNamePrefix: 'Storage' })

  test('keeps the network path when opening or writing IndexedDB fails', async ({ page, context, request, workspaceKey }) => {
    await useDirectoryShadow(page)
    const headers = { 'X-Workspace-Key': workspaceKey }
    const { teams } = await (await request.get('/api/bootstrap', { headers })).json()
    const title = 'Network fallback issue'
    const issue = await request.post('/api/issues', { headers, data: { teamId: teams[0].id, title } })
    expect(issue.status()).toBe(201)
    const { id } = await issue.json()
    const project = await request.post('/api/projects', { headers, data: { name: 'Storage project', teamIds: [teams[0].id] } })
    expect(project.status()).toBe(201)
    const { id: projectId } = await project.json()
    await context.addInitScript(() => {
      Object.defineProperty(IDBTransaction.prototype, 'commit', { configurable: true, value: undefined })
      const open = IDBFactory.prototype.open
      IDBFactory.prototype.open = function (name, ...args) {
        if (name.startsWith('flow-ls:') && !sessionStorage.getItem('fixture-allow-idb')) {
          performance.mark('fixture:storage-denied')
          throw new DOMException('Fixture denied IndexedDB', 'SecurityError')
        }
        return open.call(this, name, ...args)
      }
      const put = IDBObjectStore.prototype.put
      IDBObjectStore.prototype.put = function (...args) {
        if (this.name === 'project' && this.transaction.db.name.startsWith('flow-ls:') && sessionStorage.getItem('fixture-deny-write')) {
          performance.mark('fixture:quota-exceeded')
          throw new DOMException('Fixture refused the IndexedDB write', 'QuotaExceededError')
        }
        return put.apply(this, args)
      }
    })
    await page.goto(`/${workspaceKey}/team/${teams[0].key.toLowerCase()}/all`)
    await expect(page.getByText(title, { exact: true })).toBeVisible()
    await expect.poll(() => page.evaluate(() => performance.getEntriesByName('fixture:storage-denied').length)).toBeGreaterThan(0)
    expect(await readLocalRow(page, 'missing')).toBeUndefined()
    await page.evaluate(() => sessionStorage.setItem('fixture-allow-idb', 'true'))
    await reloadDocument(page)
    await expect(page.getByText(title, { exact: true })).toBeVisible()
    await expect.poll(() => readLocalRow(page, projectId, 'project')).toMatchObject({ name: 'Storage project' })
    await expect.poll(async () => (await measureEntries(page, 'checksum-match')).length).toBeGreaterThan(0)
    await page.evaluate(() => sessionStorage.setItem('fixture-deny-write', 'true'))
    expect((await request.patch(`/api/projects/${projectId}`, { headers, data: { name: 'Quota failure' } })).ok()).toBe(true)
    await expect.poll(() => page.evaluate(() => performance.getEntriesByName('fixture:quota-exceeded').length)).toBeGreaterThan(0)
    await expect.poll(() => page.evaluate(async () => (await indexedDB.databases()).some(db => db.name?.startsWith('flow-ls:')))).toBe(false)
    const updated = 'Network fallback after quota failure'
    expect((await request.patch(`/api/issues/${id}`, { headers, data: { title: updated } })).ok()).toBe(true)
    await expect(page.getByText(updated, { exact: true })).toBeVisible()
  })
})

test.describe('server count checks', () => {
  test.use({ workspaceNamePrefix: 'Count' })

  test('detects an incomplete directory when the stored checksum agrees with the mirror', async ({ page, request, workspaceKey }) => {
    await useDirectoryShadow(page)
    const headers = { 'X-Workspace-Key': workspaceKey }
    const settings = await request.patch('/api/account/settings', { headers, data: { pulseSchedule: 'never', timezone: 'UTC' } })
    expect(settings.status()).toBe(200)
    const { teams } = await (await request.get('/api/bootstrap', { headers })).json()
    const project = await request.post('/api/projects', { headers, data: { name: 'Baseline project', teamIds: [teams[0].id] } })
    expect(project.status()).toBe(201)
    const { id } = await project.json()
    const missing = await request.post('/api/projects', { headers, data: { name: 'Omitted project', teamIds: [teams[0].id] } })
    expect(missing.status()).toBe(201)
    const { id: missingId } = await missing.json()
    await page.route(url => url.pathname === '/api/issue-records/bootstrap', async route => {
      const response = await route.fetch()
      expect(response.ok()).toBe(true)
      const directory = await response.json()
      expect(directory.projects).toContainEqual(expect.objectContaining({ id: missingId, name: 'Omitted project' }))
      const projects = directory.projects.filter((project: { id: string }) => project.id !== missingId)
      await route.fulfill({ response, json: { ...directory, projects } })
    }, { times: 1 })
    await page.goto(`/${workspaceKey}/team/${teams[0].key.toLowerCase()}/all`)
    await expect.poll(() => readLocalRow(page, id, 'project')).toMatchObject({ name: 'Baseline project' })
    expect(await readLocalRow(page, missingId, 'project')).toBeUndefined()
    await expect.poll(() => measureEntries(page, 'checksum-match')).toHaveLength(1)
    await nextDay(page)
    await expect.poll(() => measureEntries(page, 'count-mismatch')).toHaveLength(1)
    expect(await measureEntries(page, 'checksum-mismatch')).toEqual([])
    await expect.poll(() => readLocalRow(page, id, 'project')).toBeUndefined()
  })
})
