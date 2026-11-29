import { expect, type APIRequestContext, type Browser, type Locator, type Page } from '@playwright/test'
import { existsSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs'
import { createRequire } from 'node:module'
import { dirname, join } from 'node:path'
import type { Metric } from 'web-vitals'
import type { LCPMetricWithAttribution } from 'web-vitals/attribution'
import { test } from './workspace-fixture'

type BenchmarkViewport = { name: string; width: number; height: number; mobile: boolean }
type Mode = 'cold' | 'transition'
type Entry = { at: number; value: number; id?: number; type: string }
type LcpStages = Pick<LCPMetricWithAttribution['attribution'], 'timeToFirstByte' | 'resourceLoadDelay' | 'resourceLoadDuration' | 'elementRenderDelay'>
type PerfWindow = Window & {
  benchmarkVitals: { lcp: number | null; lcpStages: LcpStages | null; cls: number | null; inp: number | null; entries: Entry[] }
}

const requestedSize = process.env.FLOW_PERF_WORKSPACE_SIZE
const size = requestedSize === 'large' || requestedSize === 'medium' ? requestedSize : 'small'
const issueCount = { small: 50, medium: 300, large: 500 }[size]
const collectionCount = { small: 3, medium: 12, large: 20 }[size]
const viewports: BenchmarkViewport[] = [
  { name: 'desktop', width: 1440, height: 900, mobile: false },
  { name: 'phone', width: 390, height: 844, mobile: true },
]
const require = createRequire(import.meta.url)
const vitalsScript = readFileSync(join(dirname(require.resolve('web-vitals/attribution')), 'web-vitals.attribution.iife.js'), 'utf8')

async function seed(request: APIRequestContext, workspaceKey: string) {
  const headers = { 'X-Workspace-Key': workspaceKey }
  const bootstrap = await request.get('/api/bootstrap', { headers })
  expect(bootstrap.ok()).toBe(true)
  const team = (await bootstrap.json()).teams[0] as { id: string; key: string }
  expect(team?.id).toBeTruthy()
  async function create(path: string, data: unknown) {
    const response = await request.post(path, { headers, data })
    expect(response.status(), `seed ${path}`).toBe(201)
    return response.json()
  }
  const issues = []
  for (let index = 0; index < issueCount; index += 1) {
    issues.push(await create('/api/issues', { title: `Performance issue ${index}`, teamId: team.id, description: 'Synthetic issue description.' }))
  }
  const documents = []
  for (let index = 0; index < collectionCount; index += 1) {
    await create('/api/projects', { name: `Performance project ${index}`, teamIds: [team.id] })
    documents.push(await create('/api/documents', { title: `Performance document ${index}`, content: 'Synthetic document paragraph.', teamIds: [team.id] }))
  }
  const preferences = await request.patch('/api/workspace/preferences', {
    headers, data: { welcomeMessageTitle: 'Performance notification', welcomeMessage: 'Synthetic notification.', welcomeMessageEnabled: true },
  })
  expect(preferences.ok()).toBe(true)
  expect((await request.post('/api/workspace/welcome-message/test', { headers })).ok()).toBe(true)
  return { team, issue: issues.at(-1) as { identifier: string }, document: documents.at(-1) as { slugId: string; id: string } }
}

function observePerformance(vitals: typeof import('web-vitals/attribution')) {
  const win = window as unknown as PerfWindow
  const state: PerfWindow['benchmarkVitals'] = win.benchmarkVitals = { lcp: null, lcpStages: null, cls: null, inp: null, entries: [] }
  const options = { reportAllChanges: true }
  vitals.onLCP(metric => {
    state.lcp = metric.value
    const { timeToFirstByte, resourceLoadDelay, resourceLoadDuration, elementRenderDelay } = metric.attribution
    state.lcpStages = { timeToFirstByte, resourceLoadDelay, resourceLoadDuration, elementRenderDelay }
  }, options)
  vitals.onCLS((metric: Metric) => { state.cls = metric.value }, options)
  vitals.onINP((metric: Metric) => { state.inp = metric.value }, options)
  for (const type of ['longtask', 'layout-shift', 'event', 'first-input']) {
    if (!PerformanceObserver.supportedEntryTypes.includes(type)) continue
    new PerformanceObserver(list => {
      for (const entry of list.getEntries()) {
        const detail = entry as PerformanceEntry & { hadRecentInput?: boolean; value?: number; interactionId?: number }
        if (detail.hadRecentInput) continue
        state.entries.push({ at: entry.startTime, type, value: detail.value ?? entry.duration, id: detail.interactionId })
      }
    }).observe({ type, buffered: true, durationThreshold: 16 } as PerformanceObserverInit)
  }
}

async function readClientMetrics(page: Page, mode: Mode, since: number, readyAt: number) {
  return page.evaluate(({ mode, since, readyAt }) => {
    const state = (window as unknown as PerfWindow).benchmarkVitals
    const entries = state.entries.filter(entry => entry.at >= since).sort((a, b) => a.at - b.at)
    const longTasks = entries.filter(entry => entry.type === 'longtask')
    const interactions = entries.filter(entry => (entry.type === 'event' || entry.type === 'first-input') && entry.id)
    const shifts = entries.filter(entry => entry.type === 'layout-shift')
    let cls = 0, session = 0, first = 0, previous = -Infinity
    for (const { at, value } of shifts) {
      if (at - previous >= 1000 || at - first >= 5000) { session = 0; first = at }
      session += value
      cls = Math.max(cls, session)
      previous = at
    }
    const maxInteraction = Math.max(0, ...interactions.map(entry => entry.value))
    const navigation = performance.getEntriesByType('navigation')[0] as PerformanceNavigationTiming | undefined
    const apiBeforeReady = (performance.getEntriesByType('resource') as PerformanceResourceTiming[]).filter(entry =>
      entry.startTime >= since && entry.responseEnd <= readyAt && new URL(entry.name).pathname.startsWith('/api/'),
    )
    const slowest = apiBeforeReady.sort((a, b) => b.duration - a.duration)[0]
    return {
      lcpMs: mode === 'cold' ? state.lcp : null,
      lcpStages: mode === 'cold' ? state.lcpStages : null,
      inpMs: mode === 'cold' ? state.inp : interactions.length ? maxInteraction : null,
      cls: mode === 'cold' ? state.cls ?? cls : cls,
      longTaskCount: longTasks.length,
      longTaskMaxMs: Math.max(0, ...longTasks.map(entry => entry.value)),
      longTaskTotalMs: longTasks.reduce((sum, entry) => sum + entry.value, 0),
      domContentLoadedMs: mode === 'cold' ? navigation?.domContentLoadedEventEnd ?? null : null,
      ttfbMs: mode === 'cold' ? navigation?.responseStart ?? null : null,
      apiRequestsBeforeReady: apiBeforeReady.length,
      longestApiRequestMs: slowest?.duration ?? null,
      apiServerTiming: slowest?.serverTiming.map(({ name, duration }) => ({ name, duration })) ?? [],
    }
  }, { mode, since, readyAt })
}

const routes = ['issues', 'board', 'issue-detail', 'documents', 'document-detail', 'inbox', 'projects'] as const
type Route = typeof routes[number]

function matrix(workspace: string, fixture: Awaited<ReturnType<typeof seed>>) {
  const team = `/${workspace}/team/${fixture.team.key}`
  return {
    'my-issues': `/${workspace}/my-issues/assigned`,
    overview: `${team}/overview`,
    issues: `${team}/all`,
    board: `${team}/all`,
    'issue-detail': `/${workspace}/issue/${fixture.issue.identifier}`,
    documents: `${team}/documents`,
    'document-detail': `/${workspace}/document/${fixture.document.slugId}`,
    inbox: `/${workspace}/inbox`,
    projects: `/${workspace}/projects/all`,
  }
}

const ready: Record<Route, string> = {
  issues: '[data-issue-explorer] [data-issue-row-id]',
  board: '[data-board-column]',
  'issue-detail': '.issue-view .title-editor',
  documents: '.team-documents [data-document-id]',
  'document-detail': '.document-title',
  inbox: '.flow-inbox-row',
  projects: '[role="row"]:has-text("Performance project")',
}

async function transitionTarget(page: Page, paths: ReturnType<typeof matrix>, route: Route, viewport: BenchmarkViewport, documentID: string) {
  if (route === 'board' || route === 'issue-detail' || route === 'inbox' || route === 'projects') {
    await page.goto(paths.issues)
    await page.locator(ready.issues).first().waitFor()
  } else if (route === 'document-detail') {
    await page.goto(paths.documents)
    await page.locator(ready.documents).first().waitFor()
  } else {
    await page.goto(route === 'documents' ? paths.overview : paths['my-issues'])
  }
  if (route === 'board') {
    await page.getByRole('button', { name: 'Display options', exact: true }).click()
    return page.getByRole('tab', { name: 'Board', exact: true })
  }
  if (route === 'issue-detail') return page.locator(ready.issues).first()
  if (route === 'document-detail') return page.locator(`[data-document-id="${documentID}"]`).getByText(/^Performance document/)
  if (route !== 'documents' && viewport.mobile) await page.getByRole('button', { name: 'Open sidebar', exact: true }).click({ timeout: 5000 })
  return page.locator(`a[href="${paths[route]}"]:visible`).first()
}

async function measure(browser: Browser, baseURL: string, viewport: BenchmarkViewport, workspace: string, fixture: Awaited<ReturnType<typeof seed>>, route: Route, mode: Mode) {
  const context = await browser.newContext({
    baseURL,
    viewport: { width: viewport.width, height: viewport.height },
    isMobile: viewport.mobile,
    hasTouch: viewport.mobile,
    deviceScaleFactor: viewport.mobile ? 2 : 1,
  })
  // Playwright can evaluate init scripts in a function scope, where `webVitals` is local.
  await context.addInitScript({ content: `${vitalsScript}\n;(${observePerformance.toString()})(webVitals)` })
  if (mode === 'cold' && route === 'board') {
    await context.addInitScript(({ workspace, team }) => {
      localStorage.setItem(`${workspace}:issue-explorer:team:${team}:all:display`, JSON.stringify({ layout: 'board', grouping: 'status', showEmptyGroups: false }))
    }, { workspace, team: fixture.team.id })
  }
  const page = await context.newPage()
  page.setDefaultTimeout(10_000)
  page.setDefaultNavigationTimeout(15_000)
  const client = await context.newCDPSession(page)
  const paths = matrix(workspace, fixture)
  const row = { size, viewport: viewport.name, width: viewport.width, height: viewport.height, route, mode }
  let phase = 'navigation'
  try {
    let since = 0
    let origin = 0
    let targetURL = paths[route]
    if (mode === 'cold') {
      const response = await page.goto(targetURL, { waitUntil: 'domcontentloaded', timeout: 15_000 })
      if (!response?.ok()) throw new Error('main document failed')
    } else {
      phase = 'source or click'
      const target: Locator = await transitionTarget(page, paths, route, viewport, fixture.document.id)
      if (route === 'issue-detail') targetURL = await target.getAttribute('href') ?? targetURL
      if (viewport.mobile) await target.tap({ trial: true, timeout: 5000 })
      else await target.click({ trial: true, timeout: 5000 })
      const clock = await page.evaluate(() => ({ timeOrigin: performance.timeOrigin, now: performance.now() }))
      since = clock.now
      origin = clock.timeOrigin
      if (viewport.mobile) await target.tap({ timeout: 5000 })
      else await target.click({ timeout: 5000 })
    }
    phase = 'destination content'
    const pathname = new URL(targetURL, baseURL).pathname
    await page.waitForURL(url => url.pathname === pathname || url.pathname.startsWith(`${pathname}/`), { timeout: 5000 })
    await page.locator(ready[route]).first().waitFor({ timeout: 10_000 })
    const paint = await page.evaluate(() => new Promise<{ at: number; origin: number }>(done => {
      requestAnimationFrame(() => requestAnimationFrame(() => done({ at: performance.now(), origin: performance.timeOrigin })))
    }))
    if (mode === 'transition' && paint.origin !== origin) throw new Error('destination opened a new document')
    phase = 'metrics'
    // Observe paints and input reporting briefly without including this window in navigationMs.
    await page.waitForTimeout(600)
    const metrics = await readClientMetrics(page, mode, since, paint.at)
    if (mode === 'cold' && metrics.lcpMs === null) throw new Error('no largest-contentful-paint entry observed')
    await client.send('HeapProfiler.collectGarbage')
    const heapBytes = (await client.send('Runtime.getHeapUsage')).usedSize
    return { ...row, navigationMs: Math.round((paint.at - since) * 10) / 10, ...metrics, heapBytes }
  } catch (error) {
    return { ...row, error: `${phase}: ${String(error).split('\n')[0]}` }
  } finally {
    await context.close()
  }
}

test.setTimeout(360_000)

test(`frontend performance matrix (${size})`, async ({ browser, request, workspaceKey }, testInfo) => {
  const output = process.env.FLOW_E2E_PERF_JSON
  const prior = output && existsSync(output) ? JSON.parse(readFileSync(output, 'utf8')) : null
  const saved = prior?.schemaVersion === 3 && prior.size === size && prior.issueCount === issueCount && prior.browser === browser.version()
    ? prior.rows as Awaited<ReturnType<typeof measure>>[] : []
  const fixture = await seed(request, workspaceKey)
  const rows = []
  const baseURL = String(testInfo.project.use.baseURL)
  for (const viewport of viewports) {
    for (const route of routes) {
      for (const mode of ['cold', 'transition'] as const) {
        const existing = saved.find(row => row.route === route && row.mode === mode && row.viewport === viewport.name && !('error' in row))
        rows.push(existing ?? await measure(browser, baseURL, viewport, workspaceKey, fixture, route, mode))
      }
    }
  }
  const payload = {
    schemaVersion: 3, generatedAt: new Date().toISOString(), size, issueCount,
    documentCount: collectionCount, projectCount: collectionCount, browser: browser.version(), rows,
  }
  if (output) {
    mkdirSync(dirname(output), { recursive: true })
    writeFileSync(output, `${JSON.stringify(payload, null, 2)}\n`)
  }
  await testInfo.attach(`frontend-${size}`, { body: JSON.stringify(payload, null, 2), contentType: 'application/json' })
  expect(rows.filter(row => 'error' in row)).toEqual([])
})
