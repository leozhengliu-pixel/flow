import { expect, type Page, type Request } from '@playwright/test'
import { createConnection } from 'node:net'
import { join } from 'node:path'
import { readLocalRow, test } from './fixture'

test.use({ workspaceNamePrefix: 'Heap' })

async function firefoxHeap(page: Page) {
  const path = join(process.env.FLOW_LOCAL_STORE_ARTIFACTS ?? '/tmp/codex-web-local-first', 'ff.sock')
  const socket = createConnection(path).setTimeout(15_000, () => socket.destroy(new Error('Firefox memory reporter timed out')))
  const chunks = socket[Symbol.asyncIterator]()
  let buffer = Buffer.alloc(0)
  const receive = async () => {
    for (;;) {
      const colon = buffer.indexOf(58)
      if (colon >= 0) {
        const end = colon + 1 + Number(buffer.subarray(0, colon).toString())
        if (buffer.length >= end) {
          const result = JSON.parse(buffer.subarray(colon + 1, end).toString())
          buffer = buffer.subarray(end)
          return result
        }
      }
      const chunk = await chunks.next()
      if (chunk.done) throw new Error('Firefox debugger disconnected')
      buffer = Buffer.concat([buffer, chunk.value])
    }
  }
  const call = async (to: string, type: string) => {
    const packet = JSON.stringify({ to, type })
    socket.write(`${Buffer.byteLength(packet)}:${packet}`)
    for (;;) {
      const response = await receive()
      if (response.from !== to || response.type === 'garbage-collection') continue
      if (response.error) throw new Error(`Firefox ${type}: ${response.error}`)
      return response
    }
  }
  try {
    await receive()
    const { tabs } = await call('root', 'listTabs')
    const tab = tabs.find((item: { url: string }) => item.url === page.url())
    expect(tab).toBeDefined()
    const { frame } = await call(tab.actor, 'getTarget')
    await call(frame.memoryActor, 'attach')
    try {
      const census = await call(frame.memoryActor, 'takeCensus')
      const sum = (value: unknown): number => {
        if (!value || typeof value !== 'object') return 0
        if ('bytes' in value && typeof value.bytes === 'number') return value.bytes
        return Object.values(value).reduce((total, child) => total + sum(child), 0)
      }
      return sum(census)
    } finally { await call(frame.memoryActor, 'detach') }
  } finally { socket.destroy() }
}

async function heapBytes(page: Page, engine: string) {
  await page.requestGC()
  if (engine === 'firefox') return firefoxHeap(page)
  if (engine === 'webkit') {
    // Playwright's WebKit transport exposes the Inspector heap snapshot used
    // by Web Inspector. Format 3 uses [id, selfSize, class, flags] per node.
    const client = page as unknown as { _connection: { toImpl(page: Page): { delegate: { _session: {
      send(name: 'Heap.enable' | 'Heap.disable'): Promise<void>
      send(name: string): Promise<{ snapshotData: string }>
    } } } } }
    const session = client._connection.toImpl(page).delegate._session
    await session.send('Heap.enable')
    let snapshotData: string
    try {
      ({ snapshotData } = await session.send('Heap.snapshot'))
    } finally {
      // Release the inspector's snapshot chain between measurements.
      await session.send('Heap.disable').catch(() => undefined)
    }
    const { type, version, nodes, nodeClassNames } = JSON.parse(snapshotData)
    expect([type, version]).toEqual(['Inspector', 3])
    let bytes = 0
    const byClass = process.env.FLOW_LOCAL_STORE_PROFILE === '1' ? new Map<number, number>() : undefined
    for (let i = 1; i < nodes.length; i += 4) {
      bytes += nodes[i]
      if (byClass) byClass.set(nodes[i + 1], (byClass.get(nodes[i + 1]) ?? 0) + nodes[i])
    }
    if (byClass) {
      const largest = [...byClass].sort((a, b) => b[1] - a[1]).slice(0, 6)
      console.log('WebKit heap by class (B)', largest.map(([id, size]) => [nodeClassNames[id], size]))
    }
    return bytes
  }
  const session = await page.context().newCDPSession(page)
  try { return (await session.send('Runtime.getHeapUsage')).usedSize }
  finally { await session.detach() }
}

test('keeps a 50,000-issue workspace on paged reads across repeat visits', async ({ page, request, workspaceKey }, info) => {
  test.setTimeout(300_000)
  const headers = { 'X-Workspace-Key': workspaceKey }
  const { teams } = await (await request.get('/api/bootstrap', { headers })).json()
  const team = teams[0]
  expect((await request.patch('/api/account/settings', { headers, data: { pulseSchedule: 'never', language: 'en-US', timezone: 'UTC' } })).ok()).toBe(true)
  for (let batch = 0; batch < 10; batch++) {
    const csv = ['title,description', ...Array.from({ length: 5000 }, (_, i) => `Heap issue ${batch * 5000 + i},Issue body stays outside the local summary`) ].join('\n')
    const preview = await request.post('/api/imports/preview', {
      headers, multipart: { file: { name: `heap-${batch}.csv`, mimeType: 'text/csv', buffer: Buffer.from(csv) } },
    })
    expect(preview.status()).toBe(201)
    const { id } = await preview.json()
    const applied = await request.post(`/api/imports/${id}/commit`, { headers, data: { mapping: { title: 'title', description: 'description' }, teamId: team.id } })
    expect(applied.status()).toBe(202)
    await expect.poll(async () => {
      const response = await request.get(`/api/imports/${id}`, { headers })
      const { status, imported } = await response.json()
      await response.dispose()
      return [status, imported]
    }, { timeout: 30_000 }).toEqual(['completed', 5000])
  }
  const path = `/${workspaceKey}/team/${team.key.toLowerCase()}/all`
  await page.setViewportSize({ width: 1440, height: 900 })
  const first = page.locator('[data-issue-row-id]').first()
  for (let visit = 0; visit < 2; visit++) {
    const fetched: string[] = []
    const track = (request: Request) => fetched.push(new URL(request.url()).pathname)
    page.on('request', track)
    const manifest = page.waitForResponse(response => {
      const url = new URL(response.url())
      return url.pathname === '/api/sync/manifest' && url.searchParams.get('counts') === '1' && url.searchParams.get('mode') === 'issues'
    })
    const directory = page.waitForResponse(response => new URL(response.url()).pathname === '/api/issue-records/bootstrap')
    if (visit === 0) await page.goto(path, { waitUntil: 'domcontentloaded' })
    else await page.reload({ waitUntil: 'domcontentloaded' })
    expect(await (await manifest).json()).toMatchObject({ issueCount: 50_000 })
    expect(await (await directory).json()).toMatchObject({ issueCollectionPaged: true, issues: [] })
    await expect(first).toBeVisible({ timeout: 60_000 })
    await expect(page.locator('header').filter({ hasText: /^Backlog\s*50000$/ })).toBeVisible()
    await expect.poll(() => readLocalRow(page, 'workspace', '_meta')).toMatchObject({ fullCollections: [] })
    expect(await readLocalRow(page, 'workspace', '_meta')).not.toHaveProperty('resume')
    expect(await readLocalRow(page, (await first.getAttribute('data-issue-row-id'))!)).toBeUndefined()
    expect(fetched).toContain('/api/issue-records')
    expect(fetched).not.toContain('/api/sync/records')
    expect(fetched).not.toContain('/api/bootstrap')
    page.off('request', track)
  }
  const bytes = await heapBytes(page, info.project.name)
  console.log(`local-store ${info.project.name}: 50,000 issues, paged JS heap ${bytes} B`)
  expect(bytes).toBeGreaterThan(0)
  expect(bytes).toBeLessThan(96 * 1024 * 1024)
  await first.click()
  await expect(page.getByRole('textbox', { name: 'Issue title', exact: true })).toHaveText(/^Heap issue \d+$/)
})
