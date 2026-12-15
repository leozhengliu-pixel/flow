import { expect } from '@playwright/test'
import { createServer, request as httpRequest } from 'node:http'
import type { AddressInfo } from 'node:net'
import { readLocalRow, reloadDocument, test as workspace } from './fixture'

const test = workspace.extend<{ shellOrigin: { url: string; disconnect: () => Promise<void> } }>({
  shellOrigin: async ({ baseURL }, provide) => {
    const upstream = new URL(baseURL!)
    const proxy = createServer((incoming, outgoing) => {
      const path = incoming.url?.split('?')[0]
      if (path === '/authorize') {
        outgoing.writeHead(200, { 'content-type': 'text/html' })
        outgoing.end('<h1>Identity bridge</h1>')
        return
      }
      if (path?.endsWith('/search') && incoming.url?.includes('?bridge')) {
        outgoing.writeHead(302, { location: '/authorize?from=search' })
        outgoing.end()
        return
      }
      const request = httpRequest({
        hostname: upstream.hostname, port: upstream.port, path: incoming.url,
        method: incoming.method, headers: incoming.headers,
      }, response => {
        outgoing.writeHead(response.statusCode ?? 502, response.headers)
        response.pipe(outgoing)
      })
      outgoing.on('close', () => request.destroy())
      request.on('error', () => outgoing.destroy())
      incoming.pipe(request)
    })
    await new Promise<void>((resolve, reject) => {
      proxy.once('error', reject)
      proxy.listen(0, '127.0.0.1', resolve)
    })
    const disconnect = () => new Promise<void>(resolve => {
      proxy.close(() => resolve())
      proxy.closeAllConnections()
    })
    const url = `http://127.0.0.1:${(proxy.address() as AddressInfo).port}`
    try { await provide({ url, disconnect }) }
    finally { if (proxy.listening) await disconnect() }
  },
})

test.use({ workspaceNamePrefix: 'Shell' })

test('activates the production app-shell worker alongside the local store', async ({ page, context, request, workspaceKey, shellOrigin }) => {
  if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
    await context.addCookies((await request.storageState()).cookies)
  }
  const headers = { 'X-Workspace-Key': workspaceKey }
  const settings = await request.patch('/api/account/settings', { headers, data: { pulseSchedule: 'never', timezone: 'UTC' } })
  expect(settings.ok()).toBe(true)
  const bootstrap = await request.get('/api/bootstrap', { headers })
  expect(bootstrap.ok()).toBe(true)
  const { teams } = await bootstrap.json()
  const title = 'Production shell fixture'
  const seeded = await request.post('/api/issues', { headers, data: { teamId: teams[0].id, title } })
  expect(seeded.status()).toBe(201)
  const { id } = await seeded.json()
  const loaded = page.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records/bootstrap')
  const caughtUp = page.waitForResponse(response => new URL(response.url()).searchParams.get('surface') === 'local-store' && new URL(response.url()).pathname === '/api/sync/changes')
  await page.goto(`${shellOrigin.url}/${workspaceKey}/team/${teams[0].key.toLowerCase()}/all`)
  await expect(page.getByText(title, { exact: true })).toBeVisible()
  expect((await loaded).headers()['x-flow-local-store']).toBeDefined()
  expect((await caughtUp).status()).toBe(200)
  await expect.poll(() => page.evaluate(() => navigator.serviceWorker.controller?.state)).toBe('activated')
  const checksumCount = () => page.evaluate(() => performance.getEntriesByName('flow:local-store:checksum-match').length)
  await expect.poll(checksumCount, { timeout: 15_000 }).toBeGreaterThan(0)
  expect(await readLocalRow(page, id)).toMatchObject({ id, title })
  expect(await readLocalRow(page, 'workspace', '_meta')).toMatchObject({ resume: { schema: 2, issueCount: 1 } })
  await reloadDocument(page)
  await expect(page.getByText(title, { exact: true })).toBeVisible()
  await expect.poll(checksumCount, { timeout: 15_000 }).toBeGreaterThan(0)
  await expect.poll(() => page.evaluate(async () => !!await (await caches.open('flow-shell-v2')).match('/__flow-app-shell'))).toBe(true)
  await page.evaluate(async () => { await (await navigator.serviceWorker.getRegistration())!.update() })
  await expect.poll(() => page.evaluate(() => navigator.serviceWorker.controller?.state)).toBe('activated')

  // Activity opens the paged directory without seeding the issue store.
  const activity = await context.newPage()
  try {
    const loaded = activity.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records/bootstrap')
    await activity.goto(`${shellOrigin.url}/${workspaceKey}/my-issues/activity`)
    const response = await loaded
    expect(response.ok()).toBe(true)
    expect(await response.json()).toMatchObject({ issueCollectionPaged: true, issues: [] })
  } finally {
    await activity.close()
  }

  const apiPath = '/api/sync/manifest?surface=local-store'
  expect((await page.evaluate(async ({ apiPath, workspaceKey }) => {
    return (await fetch(apiPath, { headers: { 'X-Workspace-Key': workspaceKey } })).status
  }, { apiPath, workspaceKey }))).toBe(200)
  // WebKit's setOffline can fail requests before the worker receives them.
  // Disconnect this test's origin so the browser still exercises the worker.
  await shellOrigin.disconnect()
  const result = await page.evaluate(async ({ apiPath, workspaceKey }) => {
    const asset = (await (await caches.open('flow-shell-v2')).keys()).find(entry => new URL(entry.url).pathname.startsWith('/assets/'))!
    const cached = await fetch(asset.url, { cache: 'no-store' })
    const api = await fetch(apiPath, { headers: { 'X-Workspace-Key': workspaceKey } }).catch(() => null)
    return { asset: cached.status, api: api?.status ?? null }
  }, { apiPath, workspaceKey })
  expect(result).toEqual({ asset: 200, api: null })
})

test('leaves same-origin proxy pages and redirects intact and opens Flow offline', async ({ page, context, request, workspaceKey, shellOrigin }) => {
  if (process.env.FLOW_LOCAL_STORE_REAL_AUTH === '1') {
    await context.addCookies((await request.storageState()).cookies)
  }
  const workspace = `${shellOrigin.url}/${workspaceKey}`
  await page.goto(`${workspace}/inbox`)
  await expect(page.locator('main').first()).toBeVisible()
  await expect.poll(() => page.evaluate(() => navigator.serviceWorker.controller?.state)).toBe('activated')
  await page.reload()
  await expect.poll(() => page.evaluate(async () => !!await caches.match('/__flow-app-shell'))).toBe(true)

  const bridge = await page.goto(`${shellOrigin.url}/authorize?client_id=flow`)
  await expect(page.getByRole('heading', { name: 'Identity bridge' })).toBeVisible()
  expect(bridge?.fromServiceWorker()).toBe(false)
  await page.goto(`${workspace}/search?bridge`)
  await expect(page).toHaveURL(`${shellOrigin.url}/authorize?from=search`)
  await expect(page.getByRole('heading', { name: 'Identity bridge' })).toBeVisible()

  await shellOrigin.disconnect()
  const offline = await page.goto(`${workspace}/projects/all`)
  expect(offline?.fromServiceWorker()).toBe(true)
  expect(offline?.headers()['x-flow-shell-assets']).toContain('/assets/')
  expect(await offline?.text()).toContain('class="flow-startup"')
})
