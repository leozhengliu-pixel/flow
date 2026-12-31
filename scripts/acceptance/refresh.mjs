import assert from 'node:assert/strict'
import { readFile } from 'node:fs/promises'
import { createRequire } from 'node:module'
import { join } from 'node:path'
import { api, ownerToken } from './load.mjs'
import { checkSimilarIssues, issueRows, poll } from './journeys.mjs'
import { p95, socketRecovered, visible, writeJSON } from './observe.mjs'
import { openRefreshIssue, openRefreshList, quietNetwork, withPair } from './refresh-pair.mjs'

const { chromium } = createRequire(new URL('../../web/package.json', import.meta.url))('playwright')
const seed = JSON.parse(await readFile(join(process.env.ACCEPTANCE_SEED_DIR, 'seed.json'), 'utf8'))
const base = process.env.ACCEPTANCE_URL
const report = { visibleLimitMs: 8000, edits: [], problems: [] }
const releaseRows = '.flow-release-issues [data-issue-row-id]'
const projectLink = '.sidebar-favorite-link[href*="/project/"]'
const releaseLink = '.sidebar-favorite-link[href$="/release/signals/issues"]'

function summarize(requests) {
  const routes = new Map()
  for (const item of requests) {
    if (item.method !== 'GET') continue
    const path = item.path.replace(/^\/api\/(issue-records|projects|agent-tasks)\/(lr-issue-|seed-|harbor-|inspection-)[^/]+/, '/api/$1/{id}')
    if (!routes.has(path)) routes.set(path, [])
    routes.get(path).push(item)
  }
  return Object.fromEntries([...routes].sort(([a], [b]) => a.localeCompare(b)).map(([route, items]) => {
    // A live stream has no completion time. Report its time to headers.
    const times = items.map(item => item.live ? item.firstByteMs : item.ms).filter(Number.isFinite)
    return [route, { count: items.length, refusals: items.filter(item => item.status === 503).length,
      samples: times.length, p95Ms: p95(times) }]
  }))
}

// Look on every painted frame, including the interval between a request and
// its replacement rows. Keep the handle in this document for the whole walk.
function observeScreen() {
  const problems = new Set()
  let rows, scroll
  function check() {
    if ([...document.querySelectorAll('[data-flow-toast][data-kind="error"], [role="alert"]')].some(node => node.innerText.trim() && node.checkVisibility()) ||
        /temporarily unavailable|something went wrong|failed to (load|fetch)|could(n't| not) load|request failed|unexpected error/i.test(document.body.innerText)) {
      problems.add('error on ' + location.pathname)
    }
    if (rows && ![...document.querySelectorAll(rows)].some(row => row.checkVisibility() && row.getBoundingClientRect().height)) {
      problems.add('empty list on ' + location.pathname)
    }
    if (scroll && (!scroll.node.isConnected || Math.abs(scroll.node.scrollTop - scroll.top) > 1)) {
      problems.add('lost scroll on ' + location.pathname)
    }
    requestAnimationFrame(check)
  }
  check()
  return {
    track(selector) {
      rows = selector
      scroll = null
    },
    scrollTop: () => scroll?.node.scrollTop,
    scrollList() {
      for (let node = document.querySelector(rows); node; node = node.parentElement) {
        if (node.scrollHeight - node.clientHeight < 300 || !/auto|scroll/.test(getComputedStyle(node).overflowY)) continue
        node.scrollTop = 300
        scroll = { node, top: node.scrollTop }
        return scroll.top
      }
      return 0
    },
    problems,
  }
}

async function walk(writer, arm) {
  const session = await ownerToken()
  const request = api(session, seed.workspace, 'refresh')
  await (await request('PATCH', '/api/account/settings', { language: 'en-US' })).json()
  await quietNetwork()
  const browser = await chromium.launch({ headless: true })
  const { context, list, monitor, desktop } = await openRefreshList(browser, base, session, report)
  let page = list
  const go = async key => {
    await page.keyboard.press('g')
    await page.keyboard.press(key)
  }
  let screen, listScreen
  async function track(selector) {
    await visible(page.locator(selector).first())()
    await screen.evaluate((state, rows) => state.track(rows), selector)
  }

  // A new edit starts each leg. Navigate only once B is building its copy.
  // The actual page requests, including retries, are observed by watch().
  async function during(step, act, currentProject) {
    const name = 'Inspection ' + (report.edits.length + 1)
    const edit = { step, name, sent: Date.now(), hold: {}, reads: [] }
    report.edits.push(edit)
    arm(edit.hold)
    const saved = await request('PATCH', writer + '/api/projects/' + seed.project, { name })
    assert.equal((await saved.json()).name, name)
    edit.saved = Date.now()
    await poll(() => edit.hold.start, 5000)
    async function read(matches, click) {
      const [response] = await Promise.all([
        context.waitForEvent('response', r => r.request().method() === 'GET' && matches(new URL(r.url()))),
        click(),
      ])
      const path = new URL(response.url()).pathname
      edit.reads.push({ path, status: response.status(), at: response.request().timing().startTime })
      if (!response.ok()) report.problems.push(step + ' ' + path + ' GET ' + response.status())
      return response
    }
    await act(read)
    await poll(() => edit.hold.end, 6000)
    assert.ok(edit.hold.connected && edit.hold.end - edit.hold.start > 3000, step + ' short installation')
    for (const { path, at } of edit.reads) {
      if (at < edit.hold.start || at >= edit.hold.end) report.problems.push(path + ' missed installation')
    }
    // Keep the same project in view across edits, including when the
    // compact issue or the settings panel replaces the workspace sidebar.
    for (const target of [list.locator(projectLink), currentProject].filter(Boolean)) {
      await target.getByText(name, { exact: true }).waitFor({
        state: 'visible', timeout: Math.max(1, report.visibleLimitMs - (Date.now() - edit.sent)),
      })
    }
    edit.visibleMs = Date.now() - edit.sent
    assert.ok(edit.visibleMs <= report.visibleLimitMs, step + ' project name arrived late')
    // An editor refused during the installation reconnects while its page stays
    // open. Leaving earlier would abandon the retry. The final check reports it.
    await poll(() => monitor.errors.every(error => !error.message.startsWith('WebSocket connection to ') ||
      socketRecovered(error, monitor.sockets)), 15000).catch(() => {})
  }

  try {
    await list.goto('/' + seed.workspace + '/team/' + seed.teams[0].key + '/all')
    await visible(issueRows(list))()
    await visible(list.locator(releaseLink))()
    await poll(() => monitor.requests.some(item => item.live))
    listScreen = screen = await list.evaluateHandle(observeScreen)
    await during('Release issues', async read => {
      await read(url => url.pathname === '/api/issue-records' && url.searchParams.get('releaseId') === 'seed-release',
        () => list.locator(releaseLink).click())
      await track(releaseRows)
      assert.match(await list.locator(releaseRows + ' [data-row-title]').first().innerText(), /^Inspect harbor signal relay /)
      report.scrollBefore = await listScreen.evaluate(state => state.scrollList())
      assert.equal(report.scrollBefore, 300, 'release scroll')
    })
    // Read the link from the visible row without moving the scrolled list.
    const target = list.locator(releaseRows + '[data-issue-row-id="lr-issue-000063"] [data-row-title]')
    assert.equal(await target.innerText(), 'Inspect harbor signal relay R05-B')
    assert.ok(await target.evaluate(node => {
      const { top, bottom } = node.getBoundingClientRect()
      return top > innerHeight / 3 && bottom < innerHeight * 2 / 3
    }), 'HB01-22 outside the scrolled viewport')
    await during('Similar issues', async read => {
      const response = await read(url => url.pathname === '/api/issue-records/lr-issue-000063/similar', async () => {
        page = await openRefreshIssue(list, target, seed.workspace)
        assert.equal(await page.evaluate(() => window.innerWidth), 760, 'compact issue viewport')
        screen = await page.evaluateHandle(observeScreen)
      })
      assert.ok(response.request().frame().page() === page, 'similar issues read in the issue tab')
      await track('.similar-issue-open')
      await page.locator('.similar-issue-open').first().scrollIntoViewIfNeeded()
      checkSimilarIssues(await page.locator('.similar-issue-open').allInnerTexts())
    })
    await screen.evaluate(state => state.track(null))
    await page.setViewportSize(desktop)
    await visible(page.locator(projectLink))()
    await during('Project tasks', async read => {
      await page.locator(projectLink).click()
      await read(url => url.pathname === '/api/agent-tasks' && url.searchParams.get('resourceType') === 'project' &&
        url.searchParams.get('resourceId') === seed.project, () => page.locator('.project-detail-page__tabs a[href$="/activity"]').click())
      await track('[data-agent-task-id="seed-inspection"]')
      const reply = page.locator('[data-agent-task-id="seed-inspection"]').getByText('Signals checked', { exact: true })
      await visible(reply)()
      await reply.scrollIntoViewIfNeeded()
    }, page.locator('.project-detail-page__crumb'))
    await screen.evaluate(state => state.track(null))
    await go('s')
    await page.locator('.settings-sidebar').getByText('AI & agents', { exact: true }).click()
    const coding = page.locator('.feature-ai-settings button').filter({ hasText: 'Coding sessions' })
    await visible(coding)()
    await during('Coding settings', async read => {
      await read(url => url.pathname === '/api/coding/environments', () => coding.click())
      await visible(page.getByTestId('coding-sessions-settings').locator('h1'))()
      const result = page.locator('.cs-environments .cs-empty-row, .cs-environments [role="alert"]')
      await visible(result)()
      if (await result.getAttribute('role') === 'alert') report.problems.push('coding environment error')
    })
    await during('My issues', async read => {
      await read(url => url.pathname === '/api/issue-records' && url.searchParams.get('filter')?.includes(seed.ownerId), () => go('m'))
      await track('[data-my-issues-surface] [data-issue-row-id]')
    })
    await during('Inbox', async read => {
      await screen.evaluate(state => state.track(null))
      await read(url => url.pathname === '/api/notifications' && Number(url.searchParams.get('limit')) > 1, () => go('i'))
      await track('[data-notification-id] .flow-inbox-row')
    })
    await during('Return to release', async () => {
      page = list
      await list.bringToFront()
      await visible(list.locator(releaseRows).first())()
    })
    report.scrollAfter = await listScreen.evaluate(state => state.scrollTop())
    assert.equal(report.scrollAfter, report.scrollBefore, 'release scroll after return')
    monitor.checkDocuments()
  } catch (error) {
    const step = report.edits.at(-1)?.step ?? 'startup'
    if (step === 'Similar issues' && page !== list) {
      report.issueTab = await page.evaluate(() => ({
        path: location.pathname, width: window.innerWidth,
        preview: Boolean(document.querySelector('.issue-loading-preview')),
        detail: Boolean(document.querySelector('.issue-view:not(.issue-loading-preview)')),
        compactProperties: Boolean(document.querySelector('.issue-property-fields .issue-mobile-properties')),
        matches: document.querySelectorAll('.similar-issue-open').length,
      })).catch(() => null)
    }
    console.error(`${step} failed`, { ...monitor.describeStep(step), issueTab: report.issueTab })
    throw error
  } finally {
    for (const handle of new Set([listScreen, screen])) {
      if (handle) report.problems.push(...await handle.evaluate(state => [...state.problems]).catch(() => ['document replaced']))
    }
    await browser.close()
    report.get = summarize(monitor.requests)
    const errors = monitor.errors.filter(error => !socketRecovered(error, monitor.sockets))
    report.socketRefusals = monitor.errors.length - errors.length
    report.consoleErrors = errors.length
    report.errorSources = errors.map(({ at, tab, path, message }) => ({
      at, tab, path, network: message.match(/net::ERR_[A-Z_]+/)?.[0], message: message.slice(-200),
    }))
    report.assetFailures = monitor.requests.filter(item => item.path.startsWith('/assets/') && (item.error || item.status >= 400))
    for (const item of monitor.requests) {
      if (item.method === 'GET' && item.status >= 400) report.problems.push(item.path + ' HTTP ' + item.status)
    }
  }
}

try {
  await withPair(report, walk)
  assert.ok(report.reloadMs.some(ms => ms > 3000), 'no completed shared reload longer than 3s')
  assert.deepEqual(report.problems, [])
  assert.equal(report.consoleErrors, 0, 'browser errors')
} catch (error) {
  // The artifact expires. Keep what tells a page reload or a lost file from a fault of this script in the log.
  const { problems, errorSources, assetFailures, documents } = report
  console.error('refresh evidence', JSON.stringify({ problems, errorSources, assetFailures, documents }, null, 1))
  throw error
} finally {
  await writeJSON(join(process.env.ACCEPTANCE_ARTIFACTS, 'refresh.json'), report)
}
