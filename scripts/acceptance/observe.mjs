import assert from 'node:assert/strict'
import { mkdir, writeFile } from 'node:fs/promises'
import { join } from 'node:path'

export const timeout = 16_000
const feedbackBudgetMs = 300
const feedbackBudgetProblem = `feedback budget: <${feedbackBudgetMs} ms`
const writeBudgetMs = 2000
const livePath = '/api/realtime/events'
const anonymousPaths = new Set(['/api/auth/session', '/api/account/bootstrap'])
const expectedAnonymous = request => request.method === 'GET' && anonymousPaths.has(request.path) && request.status === 401 && request.anonymous
const round = ms => Math.round(ms)
export const p95 = values => values.length ? values.toSorted((a, b) => a - b)[Math.ceil(.95 * values.length) - 1] : null
export const p50 = values => values.length ? values.toSorted((a, b) => a - b)[Math.ceil(.5 * values.length) - 1] : null

export async function watchRefresh(context, origin, report) {
  const tabs = new Set()
  const earlyRequests = new Map()
  report.documents = []
  report.trace = []
  const monitor = watch(context, origin, undefined, (request, item, url) => {
    if (item.path === '/api/sync/records') {
      item.surface = url.searchParams.get('surface')
      item.cursor = url.searchParams.has('cursor')
    } else if (item.type === 'document' || item.type === 'fetch' && request.serviceWorker() && !item.path.startsWith('/assets/')) {
      item.navigation = request.isNavigationRequest()
      item.worker = Boolean(request.serviceWorker())
      item.redirect = Boolean(request.redirectedFrom())
    } else if (item.method !== 'GET' || !(item.path.startsWith('/api/issue-records/') ||
      anonymousPaths.has(item.path) || item.path === '/api/sync/manifest' || item.path === '/api/sync/changes')) return
    item.step = report.edits.at(-1)?.step ?? 'startup'
    if (!item.tab) {
      item.worker ??= Boolean(request.serviceWorker())
      if (!item.worker) earlyRequests.set(item, request)
    }
    report.trace.push(item)
  })
  // A popup can start its navigation before the page event. Bind each new
  // document to its page before the screen observers start.
  await context.exposeBinding('recordRefreshDocument', ({ page, frame }, data) => {
    if (frame !== page.mainFrame()) return
    tabs.add(page)
    report.documents.push({ at: Date.now(), tab: [...tabs].indexOf(page) + 1, ...data })
  })
  await context.addInitScript(origin => {
    if (window !== top || location.origin !== origin) return
    void window.recordRefreshDocument({
      path: location.pathname, width: window.innerWidth, type: performance.getEntriesByType('navigation')[0]?.type,
      assetRecovery: Boolean(sessionStorage.getItem('flow:stale-chunk-reload-at')),
      loadedAt: performance.timeOrigin,
    })
  }, origin)
  monitor.describeStep = step => {
    const documents = report.documents.map(({ tab, path, width }) => `${tab} ${path} (${width}px)`)
    const reads = report.trace.filter(item => item.step === step).map(item => {
      // A navigation's frame can become available after the request starts.
      const tab = item.worker ? 'worker' : item.tab ?? monitor.requestTab(earlyRequests.get(item))
      if (!tab && item.type === 'document' && item.navigation) documents.push('unannounced tab ' + item.path)
      return `${tab ?? 'unannounced tab'} ${item.path} ${item.status ?? item.error ?? 'pending'}`
    })
    return { tabs: documents, reads }
  }
  monitor.checkDocuments = () => {
    assert.equal(tabs.size, 2, 'one document per tab')
    assert.equal(report.documents.length, 2, 'one document per tab')
    assert.ok(report.documents.every(doc => doc.type !== 'reload'), 'one document per tab')
  }
  return monitor
}

export function watch(context, origin, injected, onRequest) {
  const requests = [], errors = [], sockets = []
  const monitor = { requests, errors, sockets, signingIn: false }
  const pending = new Map()
  let pageCount = 0
  const tabs = new WeakMap()
  const navigations = new WeakMap()
  function requestFrame(request) {
    try { return request.frame() } catch { /* a service worker or an early navigation */ }
  }
  monitor.requestTab = request => tabs.get(requestFrame(request)?.page())
  function endRequests(boundary, matches = () => true) {
    const now = Date.now()
    for (const [request, item] of pending) {
      if (!matches(item)) continue
      item.ms = now - item.at
      item.error = 'net::ERR_ABORTED'
      item.completionBoundary = boundary
      pending.delete(request)
    }
  }
  // Worker fetches can outlive their pages, but closing the context ends them.
  context.on('close', () => endRequests('context-closed'))
  context.on('page', page => {
    const tab = ++pageCount
    tabs.set(page, tab)
    page.on('close', () => endRequests('page-closed', item => item.tab === tab))
    page.on('framenavigated', frame => {
      if (frame !== page.mainFrame()) return
      const navigation = navigations.get(page)
      if (!navigation) return
      const url = new URL(frame.url())
      url.hash = ''
      if (url.href !== navigation.url) return
      navigations.delete(page)
      // Chromium can discard a document without a terminal event for every request.
      endRequests('new-document', item => item.tab === tab && item.ordinal < navigation.ordinal)
    })
    page.on('websocket', socket => {
      const item = { at: Date.now(), tab, path: new URL(socket.url()).pathname }
      sockets.push(item)
      // Only an open socket carries frames.
      socket.on('framereceived', () => { item.live = true })
    })
    page.on('pageerror', error => errors.push({ at: Date.now(), tab: tabs.get(page), message: error.message }))
    page.on('console', entry => {
      if (entry.type() !== 'error') return
      const url = entry.location().url
      const path = URL.canParse(url) ? new URL(url).pathname : ''
      if (injected && entry.text().startsWith('Failed to load resource:')) {
        const item = requests.findLast(item => item.tab === tab && item.path === path)
        if (item?.injected && entry.text().includes(`status of ${item.status}`)) return
      }
      if (entry.text().includes('401') && requests.some(item => item.tab === tabs.get(page) && item.path === path &&
        Date.now() - item.at < timeout && expectedAnonymous(item))) return
      errors.push({ at: Date.now(), tab: tabs.get(page), message: entry.text().slice(0, 500), path })
    })
  })
  context.on('request', request => {
    const url = new URL(request.url())
    if (url.origin !== origin) return
    const frame = requestFrame(request)
    const page = frame?.page()
    const tab = page && tabs.get(page)
    const ordinal = requests.length
    if (page && frame === page.mainFrame() && request.isNavigationRequest()) {
      navigations.set(page, { url: url.href, ordinal })
    }
    const item = { at: Date.now(), tab, ordinal, method: request.method(), path: url.pathname, type: request.resourceType(),
      ...(monitor.signingIn && anonymousPaths.has(url.pathname) && { anonymous: true }) }
    onRequest?.(request, item, url)
    requests.push(item)
    pending.set(request, item)
  })
  context.on('response', response => {
    const item = pending.get(response.request())
    if (!item) return
    item.firstByteMs = Date.now() - item.at
    item.status = response.status()
    if (item.status === 503) item.retryAfter = response.headers()['retry-after']
    if (injected?.get(response.request()) === item.status) item.injected = true
    item.live = item.path === livePath && item.status === 200
    item.requestId = response.headers()['x-request-id']
    item.serverTiming = response.headers()['server-timing']
  })
  const finish = (request, error) => {
    const item = pending.get(request)
    if (!item) return
    pending.delete(request)
    item.ms = Date.now() - item.at
    if (error) item.error = error
  }
  context.on('requestfinished', request => finish(request))
  context.on('requestfailed', request => finish(request, request.failure()?.errorText ?? 'request failed'))
  return monitor
}

// A server that installs a held reload refuses new sockets with 503 and the
// page tries again. The browser logs every refusal. It is expected only when
// a later socket of the same tab works.
export function socketRecovered(error, sockets) {
  return error.message.startsWith('WebSocket connection to ') && error.message.includes('Unexpected response code: 503') &&
    sockets.some(socket => socket.tab === error.tab && socket.at >= error.at && socket.live && error.message.includes(socket.path))
}

export function requestFailures(request, at = Date.now()) {
  const problems = []
  // Session is allowed to be absent before signing in. Domain 4xx responses
  // otherwise fail, including conflicts and throttling.
  if (request.status >= 400 && !request.injected && !expectedAnonymous(request)) problems.push(`HTTP ${request.status}`)
  const pendingMs = request.ms ?? at - request.at
  if ((!request.live || request.firstByteMs >= 10_000) && pendingMs > 10_000) problems.push(`request exceeded 10 s (${pendingMs} ms)`)
  if (request.error && request.error !== 'net::ERR_ABORTED') problems.push(request.error)
  return problems
}

export function visible(locator) {
  return () => locator.waitFor({ state: 'visible', timeout })
}

export function gone(locator) {
  return () => locator.waitFor({ state: 'hidden', timeout })
}

export function route(page, pattern) {
  return () => page.waitForURL(pattern, { timeout, waitUntil: 'commit' })
}

export function armVisibleFeedback(trigger, { selector, text, key, path, hidden, limit, input = key ? 'keydown' : 'click' }) {
  let finish
  const result = new Promise(resolve => { finish = resolve })
  let frame, clickAt
  function stop(ms = null) {
    clearTimeout(deadline)
    cancelAnimationFrame(frame)
    trigger.removeEventListener(input, measure, true)
    finish(ms)
  }
  function hasBox(element, inViewport) {
    const rect = element.getBoundingClientRect()
    if (rect.width <= 0 || rect.height <= 0 || !element.checkVisibility({ opacityProperty: inViewport, visibilityProperty: true })) return false
    return !inViewport || rect.bottom > 0 && rect.top < innerHeight && rect.right > 0 && rect.left < innerWidth
  }
  function measure(event) {
    if (key && event.key !== key) return
    trigger.removeEventListener(input, measure, true)
    clickAt = Date.now()
    const observe = () => {
      if (!path || location.pathname === path) {
        const shown = selector && Array.from(document.querySelectorAll(selector)).some(element => {
          const content = element instanceof HTMLInputElement ? element.value : element.textContent
          const matches = !text || (typeof text === 'string' ? content?.includes(text) : text.test(content?.trim() ?? ''))
          return matches && hasBox(element, true)
        })
        const gone = hidden && !Array.from(document.querySelectorAll(hidden)).some(element => hasBox(element, false))
        if (shown || gone) {
          stop(performance.now() - event.timeStamp)
          return
        }
      }
      frame = requestAnimationFrame(observe)
    }
    frame = requestAnimationFrame(observe)
  }
  const deadline = setTimeout(stop, limit)
  trigger.addEventListener(input, measure, true)
  return { get clickAt() { return clickAt }, result, stop }
}

function responseFor(page, { method, path, status }) {
  const responseBody = page.waitForResponse(response => {
    const pathname = new URL(response.url()).pathname
    return response.request().method() === method && (typeof path === 'string' ? pathname === path : path.test(pathname))
  }, { timeout }).then(async response => {
    if (response.status() !== status) throw new Error(`${method} ${new URL(response.url()).pathname} returned ${response.status()}, expected ${status}`)
    if (status === 204) return null
    return response.json()
  })
  let timer
  const deadline = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${method} ${path} did not complete within ${timeout} ms`)), timeout)
  })
  return Promise.race([responseBody, deadline]).finally(() => clearTimeout(timer))
}

export function steps(context, page, monitor, output, scenario, onJourney, touch) {
  const dir = join(output, scenario)
  let journey, actions
  const label = () => `.${actions.length}`
  const short = error => String(error.message ?? error).replace(/\x1b\[[0-9;]*m/g, '').split('\n').slice(0, 4).join(' ').slice(0, 500)
  const newAction = (name, { write, firstUsable, navigation }) => ({
    name, at: Date.now(), feedbackMs: null, completionMs: null, problems: [], write: Boolean(write), ...(firstUsable && { firstUsable }), ...(navigation && { navigation: true }),
  })
  async function measure(entry, { click, hover, button, act, done, feedback, frameFeedback, write, firstUsable, navigation }) {
    const match = write && (item => item.method === write.method && (typeof write.path === 'string' ? item.path === write.path : write.path.test(item.path)))
    const startIndex = monitor.requests.length
    const trigger = click ?? hover
    let clickAt, visibleAt, completeAt
    let response, frameObserver
    try {
      let handle
      if (trigger) await trigger.waitFor({ state: 'visible', timeout })
      if (frameFeedback) {
        frameObserver = await (trigger ?? page.locator('html')).evaluateHandle(armVisibleFeedback, { ...frameFeedback, limit: timeout })
      } else if (click) {
        handle = `${scenario}-${journey}${label()}`
        await click.evaluate((element, key) => element.addEventListener('click', () => {
          window[key] = Date.now()
        }, { capture: true, once: true }), handle)
      }
      entry.at = Date.now()
      const sent = write ? responseFor(page, write) : Promise.resolve()
      sent.catch(() => {})
      if (hover) await hover.hover({ timeout })
      else if (!click) await act()
      else if (touch && !button) await click.tap({ timeout })
      else await click.click({ button, timeout })
      if (handle) clickAt = await page.evaluate(key => window[key], handle).catch(() => undefined)
      if (frameObserver) {
        clickAt = await frameObserver.evaluate(state => state.clickAt)
        if (clickAt !== undefined) entry.inputDispatchMs = Math.max(0, clickAt - entry.at)
      }
      const start = clickAt ?? entry.at
      entry.at = start
      const effect = (done?.() ?? Promise.resolve()).then(() => { completeAt = Date.now() })
      const signal = feedback?.().then(() => { visibleAt = Date.now() }).catch(() => {})
      await Promise.all([effect, sent.then(value => { response = value })])
      entry.feedbackMs = round(Math.max(0, Math.min(visibleAt ?? Infinity, completeAt) - start))
      entry.completionMs = round(Date.now() - start)
      // The feedback waiter can outlive a fast successful action.
      void signal
    } catch (error) {
      entry.error = short(error)
      if (visibleAt) entry.feedbackMs = round(visibleAt - (clickAt ?? entry.at))
      entry.elapsedMs = Date.now() - entry.at
    } finally {
      if (frameObserver) {
        // Keep the polling measurement for comparison with older replays.
        entry.observerFeedbackMs = entry.feedbackMs
        const elapsed = await frameObserver.evaluate((state, failed) => {
          if (failed) state.stop()
          return state.result
        }, entry.error !== undefined).catch(() => null)
        entry.feedbackMs = elapsed === null ? null : round(Math.max(0, elapsed))
        await frameObserver.dispose()
      }
    }
    entry.end = Date.now()
    if (match) {
      const writes = monitor.requests.slice(startIndex).filter(match)
      entry.writeRequests = writes.map(({ status, path, at, firstByteMs, ms, requestId }) => ({
        status, path, dispatchMs: at - entry.at, firstByteMs, ms, requestId,
      }))
      if (write.unique) {
        const count = writes.filter(item => item.status === write.status).length
        if (count > 1) entry.problems.push(`${count} successful creates (expected 1)`)
      }
    }
    if (!navigation && (entry.feedbackMs === null || entry.feedbackMs >= feedbackBudgetMs)) entry.problems.push(feedbackBudgetProblem)
    const usableBudgetMs = firstUsable === 'warm' ? 3000 : 6000
    if (entry.completionMs === null || firstUsable && entry.completionMs >= usableBudgetMs) {
      entry.problems.push(firstUsable ? `${firstUsable} first usable page ${entry.completionMs} ms (expected <${usableBudgetMs} ms)` : 'action did not complete')
    }
    if (entry.error !== undefined) throw new Error(entry.error)
    return response
  }

  async function step(name, options) {
    const entry = newAction(name, options)
    actions.push(entry)
    const response = await measure(entry, options)
    if (options.restoreForFeedbackRetry && options.frameFeedback && !entry.write &&
        entry.feedbackMs !== null && entry.feedbackMs >= feedbackBudgetMs &&
        entry.problems.length === 1 && entry.problems[0] === feedbackBudgetProblem) {
      await options.restoreForFeedbackRetry()
      const retry = entry.feedbackRetry = newAction(name, options)
      await measure(retry, options)
      if (!retry.problems.length) entry.problems.pop()
    }
    return response
  }

  async function run(name, body, { trace = true } = {}) {
    journey = name
    actions = []
    const record = { name, actions, at: Date.now(), url: new URL(page.url(), 'http://localhost').pathname }
    const errorFrom = monitor.errors.length
    if (trace) await context.tracing.startChunk({ title: `${scenario}: ${name}` })
    try { await body() } catch (error) { record.error = short(error) }
    record.end = Date.now()
    record.finalUrl = new URL(page.url(), 'http://localhost').pathname
    record.errors = monitor.errors.slice(errorFrom)
    record.requests = monitor.requests.filter(item => item.at >= record.at && item.at <= record.end)
    const badRequest = record.requests.some(item => requestFailures(item, record.end).length)
    const failures = actions.flatMap((action, index) => {
      const problems = action.problems.map(problem => problem === feedbackBudgetProblem
        ? `feedback ${action.feedbackMs === null ? 'missing' : action.feedbackMs + ' ms'} (expected <${feedbackBudgetMs} ms)` : problem)
      if (action.write && action.completionMs >= writeBudgetMs) problems.push(`write ${action.completionMs} ms (expected <${writeBudgetMs} ms)`)
      return problems.length ? [`#${index + 1} ${action.name}: ${problems.join(', ')}`] : []
    })
    if (record.error || record.errors.length || badRequest || failures.length) {
      await mkdir(dir, { recursive: true })
      const basename = join(dir, name)
      record.screenshot = await page.screenshot({ path: `${basename}.png`, timeout: 3000 })
        .then(() => `${basename}.png`, () => null)
      if (trace) await context.tracing.stopChunk({ path: `${basename}.zip` }).then(() => {
        record.trace = `${basename}.zip`
      }, error => { record.traceError = short(error) })
    } else if (trace) await context.tracing.stopChunk()
    await onJourney?.(record)
    const budget = failures.length ? 'budget failure ' + failures.join(' | ') : 'completed'
    console.log(`${scenario} ${name}: ${record.error ?? (record.errors.length || badRequest ? 'browser or request failure' : budget)}`)
    return record
  }
  return { run, step }
}

export async function writeJSON(path, value) {
  await writeFile(path, `${JSON.stringify(value, null, 2)}\n`, { mode: 0o600 })
}

// A profile may exercise the same action more than once. Compare its slowest sample.
function feedback(scenario) {
  const { error, requestProblems, consoleErrors, writeP95Ms, workload, journeys } = scenario
  let failed = Boolean(error !== undefined || requestProblems?.length || consoleErrors?.length || writeP95Ms >= writeBudgetMs ||
    (scenario.name !== 'groups' && (!workload || workload.admissionError || workload.failures.length)))
  const times = new Map()
  for (const journey of journeys) {
    if (journey.error !== undefined || journey.traceError !== undefined || journey.errors.length) failed = true
    for (const { name, navigation, feedbackMs, problems, error, write, completionMs } of journey.actions) {
      const measured = !navigation && Number.isFinite(feedbackMs)
      const miss = measured && feedbackMs >= feedbackBudgetMs
      if (error !== undefined || (!navigation && !measured) || (write && completionMs >= writeBudgetMs) ||
          problems.some(problem => !miss || problem !== feedbackBudgetProblem)) failed = true
      if (!measured) continue
      const key = journey.name + ' / ' + name
      times.set(key, Math.max(times.get(key) ?? 0, feedbackMs))
    }
  }
  return { failed, times }
}

export function browserResult(first, second) {
  const repeat = new Set(), comparisons = [], failures = []
  const repeated = second?.scenarios.map(row => row.name) ?? []
  const show = ms => ms === undefined ? 'missing' : ms + ' ms'
  for (const scenario of first.scenarios) {
    const { name } = scenario
    const before = feedback(scenario)
    const retry = second?.scenarios.find(row => row.name === name)
    const after = retry && feedback(retry)
    let failed = before.failed || after?.failed
    for (const key of new Set([...before.times.keys(), ...(after?.times.keys() ?? [])])) {
      const a = before.times.get(key), b = after?.times.get(key)
      if (!(a >= feedbackBudgetMs || b >= feedbackBudgetMs)) continue
      if (!second) repeat.add(name)
      else {
        comparisons.push(`${name} ${key} ${show(a)}, repeated ${show(b)}`)
        if (a >= feedbackBudgetMs && (b === undefined || b >= feedbackBudgetMs)) failed = true
      }
    }
    if (failed) failures.push(name)
  }
  const failed = Boolean(failures.length || first.infrastructure.length || second?.infrastructure.length ||
    first.scenarios.length !== first.expectedScenarios || (second && repeated.length !== second.expectedScenarios))
  return { failed, failures, repeat: failed ? [] : [...repeat], repeated, comparisons }
}
