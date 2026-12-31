import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test } from 'node:test'
import { runInNewContext } from 'node:vm'
import { runJourneys } from './journeys.mjs'
import { armVisibleFeedback, requestFailures, socketRecovered, steps, watch, watchRefresh } from './observe.mjs'

test('context closure bounds worker requests without a terminal event', t => {
  const origin = 'http://127.0.0.1:8080'
  const context = new EventEmitter()
  const page = new EventEmitter()
  const monitor = watch(context, origin)
  let now = 50_000
  t.mock.method(Date, 'now', () => now)
  context.emit('page', page)

  function workerFetch(path, status) {
    const request = {
      url: () => `${origin}${path}`,
      frame: () => { throw new Error('Worker requests have no frame') },
      method: () => 'GET',
      resourceType: () => 'fetch',
    }
    context.emit('request', request)
    context.emit('response', { request: () => request, status: () => status, headers: () => ({}) })
    return monitor.requests.at(-1)
  }

  const slow = workerFetch('/assets/slow.js', 200)
  now += 11_000
  const asset = workerFetch('/assets/main.js', 200)
  const bad = workerFetch('/assets/missing.js', 404)
  now += 150
  page.emit('close')
  assert.equal(asset.ms, undefined)
  now += 100
  context.emit('close')
  now += 100_000

  assert.equal(asset.ms, 250)
  assert.equal(asset.completionBoundary, 'context-closed')
  assert.deepEqual(requestFailures(asset), [])
  assert.deepEqual(requestFailures(bad), ['HTTP 404'])
  assert.deepEqual(requestFailures(slow), ['request exceeded 10 s (11250 ms)'])
})

function frameFixture() {
  const target = new EventTarget()
  const elements = new Map()
  const location = { pathname: '/before' }
  let time = 0, nextFrame
  const arm = runInNewContext(`(${armVisibleFeedback})`, {
    document: { querySelectorAll: selector => elements.get(selector) ?? [] },
    HTMLInputElement: class {},
    location,
    innerWidth: 390, innerHeight: 844,
    performance: { now: () => time },
    requestAnimationFrame: callback => { nextFrame = callback },
    cancelAnimationFrame: () => { nextFrame = undefined },
    setTimeout: () => 0, clearTimeout: () => {},
  })
  return {
    arm: options => arm(target, { ...options, limit: 16_000 }),
    send(type, key) {
      const event = new Event(type)
      Object.defineProperties(event, { timeStamp: { value: time }, key: { value: key } })
      target.dispatchEvent(event)
    },
    paint(at) {
      time = at
      const callback = nextFrame
      nextFrame = undefined
      callback?.()
    },
    location,
    show: (selector, textContent) => elements.set(selector, [{
      textContent,
      getBoundingClientRect: () => ({ top: 0, bottom: 10, left: 0, right: 10, width: 10, height: 10 }),
      checkVisibility: () => true,
    }]),
    remove: selector => elements.delete(selector),
  }
}

test('localized layout feedback measures when the requested tab appears', async () => {
  const browser = frameFixture()
  const observation = browser.arm({ selector: '[role=tab]', text: /^(Board|\u770b\u677f)$/ })
  browser.send('click')
  browser.show('[role=tab]', 'List')
  browser.paint(150)
  browser.show('[role=tab]', '\u770b\u677f')
  browser.paint(330)
  assert.equal(await observation.result, 330)
})

test('keyboard feedback waits for the requested key and destination', async () => {
  const browser = frameFixture()
  const observation = browser.arm({ selector: '#title', key: 'ArrowDown', path: '/next' })
  browser.show('#title')
  browser.send('keydown', 'ArrowUp')
  browser.paint(60)
  assert.equal(observation.clickAt, undefined)
  browser.send('keydown', 'ArrowDown')
  browser.paint(160)
  browser.location.pathname = '/next'
  browser.paint(240)
  browser.paint(430)
  observation.stop()
  assert.equal(await observation.result, 180)
})

test('project pin menus time the opening input and the requested team row', async () => {
  const page = {
    on() {}, locator() { return this }, getByRole() { return this }, getByLabel() { return this },
    filter() { return this }, first() { return this }, nth() { return this }, async fill() {},
  }
  const options = new Map()
  const stop = new Error('reached pin')
  const meter = {
    run: (name, body) => name === 'project-resource-link' && body(),
    step(name, step) {
      options.set(name, step.frameFeedback)
      if (name === 'Save the project link') return { id: 'link' }
      if (name === 'Pin project link to the team') throw stop
    },
  }
  const seed = { teams: [{ id: 'team' }], teamNames: ['Harbor Team 01'] }
  await assert.rejects(runJourneys({ page, seed, meter, prefix: 'test' }), stop)
  for (const [action, input, key, other, wanted] of [
    ['Open the project link menu', 'pointerdown', undefined, 'Edit', 'Pin to team'],
    ['Open Pin to team submenu', 'keydown', 'ArrowRight', 'Harbor Team 02', 'Harbor Team 01'],
    ['Pin project link to the team', 'click', undefined, 'Harbor Team 02', 'Harbor Team 01'],
  ]) {
    const feedback = options.get(action)
    assert.ok(feedback, action)
    const browser = frameFixture()
    const observation = browser.arm(feedback)
    browser.paint(350)
    browser.send(input, key)
    browser.show(feedback.selector, other)
    browser.paint(380)
    browser.show(feedback.selector, wanted)
    browser.paint(430)
    observation.stop()
    assert.equal(await observation.result, 80, action)
  }
})

test('search feedback measures the exact result from Enter', async () => {
  const browser = frameFixture()
  const result = '.workspace-search-results strong'
  const observation = browser.arm({ selector: result, text: /^Fixture guide$/, key: 'Enter' })
  browser.paint(225)
  assert.equal(observation.clickAt, undefined)
  browser.send('keydown', 'Enter')
  browser.show(result, 'Fixture guide (old)')
  browser.paint(300)
  browser.show(result, 'Fixture guide')
  browser.paint(360)
  assert.equal(await observation.result, 135)
})

test('frame feedback still measures a slow action when neither signal appears early', async () => {
  const browser = frameFixture()
  browser.show('#dialog')
  const observation = browser.arm({ selector: '#link', hidden: '#dialog' })
  browser.send('click')
  browser.paint(150)
  browser.remove('#dialog')
  browser.paint(340)
  observation.stop()
  assert.equal(await observation.result, 340)
})

test('submit feedback measures from click until the dialog is hidden', async () => {
  const browser = frameFixture()
  browser.show('#dialog')
  const observation = browser.arm({ hidden: '#dialog' })
  browser.paint(220)
  assert.equal(observation.clickAt, undefined)
  browser.send('click')
  browser.paint(260)
  browser.remove('#dialog')
  browser.paint(310)
  assert.equal(await observation.result, 90)
})

for (const input of ['contextmenu', 'pointerdown', 'pointerover']) {
  test(`menu feedback starts at ${input} and measures a slow paint`, async () => {
    const browser = frameFixture()
    const observation = browser.arm({ selector: '#menu-item', input })
    browser.send('click')
    browser.paint(450)
    assert.equal(observation.clickAt, undefined)

    browser.send(input)
    browser.paint(500)
    browser.show('#menu-item')
    browser.paint(790)
    assert.equal(await observation.result, 340)
  })
}

for (const { samples, failed, error } of [
  { samples: [299], failed: false },
  { samples: [300, 299], failed: false },
  { samples: [306, 300], failed: true },
  { samples: [null], failed: true },
  { samples: [306], failed: true, error: 'required UI disappeared' },
]) {
  test(`feedback retry with samples ${JSON.stringify(samples)}${error ? ' and an action error' : ''}`, async t => {
    const output = await mkdtemp(join(tmpdir(), 'flow-feedback-'))
    t.after(() => rm(output, { recursive: true, force: true }))
    let hovered = 0, restored = 0
    const trigger = {
      async waitFor() {},
      async hover() { hovered++ },
      async evaluateHandle(_arm, options) {
        assert.equal(options.input, 'pointerover')
        assert.ok(hovered < samples.length)
        const state = { clickAt: Date.now(), result: samples[hovered], stop() {} }
        return { async evaluate(read, argument) { return read(state, argument) }, async dispose() {} }
      },
    }
    const page = { url: () => 'http://localhost', async screenshot() {} }
    const meter = steps({}, page, { requests: [], errors: [] }, output, 'desktop-en')
    const record = await meter.run('picker', () => meter.step('Open picker', {
      hover: trigger,
      frameFeedback: { selector: '#menu-item', input: 'pointerover' },
      async done() { if (error) throw new Error(error) },
      async restoreForFeedbackRetry() { assert.equal(hovered, 1); restored++ },
    }), { trace: false })

    assert.equal(hovered, samples.length)
    assert.equal(restored, samples.length - 1)
    assert.equal(record.actions.length, 1)
    const [entry] = record.actions
    assert.equal(entry.feedbackMs, samples[0])
    assert.equal(entry.feedbackRetry?.feedbackMs, samples[1])
    assert.equal(entry.problems.includes('feedback budget: <300 ms'), failed)
    assert.equal(record.error, error)
  })
}

test('budget failures name the action and distinguish feedback, writes and duplicate creates', async t => {
  const output = await mkdtemp(join(tmpdir(), 'flow-budget-'))
  t.after(() => rm(output, { recursive: true, force: true }))
  const log = t.mock.method(console, 'log', () => {})
  let now = 1000
  t.mock.method(Date, 'now', () => now)
  const write = { method: 'POST', path: '/resources', status: 201, unique: true }
  const requests = []
  const page = {
    url: () => 'http://localhost', async screenshot() {},
    async waitForResponse() { return { status: () => 201, json: async () => ({}) } },
  }
  const meter = steps({}, page, { requests, errors: [] }, output, 'desktop-en')
  await meter.run('project-resource-link', async () => {
    await meter.step('Open submenu', { act: async () => { now += 300 } })
    await meter.step('Save link', { write, act: async () => {
      requests.push({ ...write, at: now }, { ...write, at: now })
      now += 2000
    } })
    await meter.step('Fast action', { act: async () => { now += 299 } })
  }, { trace: false })
  const line = log.mock.calls[0].arguments[0]
  assert.match(line, /desktop-en project-resource-link: budget failure/)
  assert.match(line, /Open submenu.*feedback 300 ms.*<300 ms/)
  assert.match(line, /Save link.*write 2000 ms.*<2000 ms/)
  assert.match(line, /2 successful creates.*1/)
  assert.doesNotMatch(line, /Fast action/)
})

test('a refused socket is expected only after the same tab connects again', () => {
  const context = new EventEmitter()
  const monitor = watch(context, 'http://127.0.0.1:8080')
  const pages = [new EventEmitter(), new EventEmitter()]
  for (const page of pages) context.emit('page', page)
  const url = 'ws://127.0.0.1:8080/api/realtime/socket?workspace=w'
  function connect(page, live) {
    const socket = new EventEmitter()
    socket.url = () => url
    page.emit('websocket', socket)
    if (live) socket.emit('framereceived', { payload: '{}' })
  }
  function refuse(status) {
    pages[0].emit('console', { type: () => 'error', location: () => ({ url: '' }),
      text: () => `WebSocket connection to '${url}' failed: Error during WebSocket handshake: Unexpected response code: ${status}` })
    return monitor.errors.at(-1)
  }
  connect(pages[0], false)
  const refused = refuse(503)
  assert.equal(monitor.errors.length, 1)
  connect(pages[1], true)
  connect(pages[0], false)
  assert.equal(socketRecovered(refused, monitor.sockets), false)
  connect(pages[0], true)
  assert.equal(socketRecovered(refused, monitor.sockets), true)
  const denied = refuse(403)
  connect(pages[0], true)
  assert.equal(socketRecovered(denied, monitor.sockets), false)
})

test('only the injected batch conflict is expected, including its resource error', () => {
  const origin = 'http://127.0.0.1:8080'
  const context = new EventEmitter()
  const page = new EventEmitter()
  page.mainFrame = () => undefined
  const injected = new WeakMap()
  const monitor = watch(context, origin, injected)
  context.emit('page', page)
  const url = origin + '/api/issues/batch'
  function conflict(simulated) {
    const request = { url: () => url, method: () => 'POST', frame: () => ({ page: () => page }), resourceType: () => 'fetch' }
    context.emit('request', request)
    if (simulated) injected.set(request, 409)
    context.emit('response', { request: () => request, status: () => 409, headers: () => ({}) })
    page.emit('console', { type: () => 'error', location: () => ({ url }), text: () => 'Failed to load resource: the server responded with a status of 409 (Conflict)' })
    return requestFailures(monitor.requests.at(-1))
  }
  assert.deepEqual(conflict(true), [])
  assert.equal(monitor.errors.length, 0)
  assert.deepEqual(conflict(false), ['HTTP 409'])
  assert.equal(monitor.errors.length, 1)
})

test('refresh counts top-level documents from startup and rejects a reload in either tab', async () => {
  const origin = 'http://127.0.0.1:8080'
  for (const reload of [0, 1]) {
    const context = new EventEmitter()
    const report = { edits: [] }
    let binding, init
    context.exposeBinding = (_, callback) => { binding = callback }
    context.addInitScript = (fn, arg) => { init = () => runInNewContext(`(${fn})(arg)`, { ...globals, arg }) }
    const globals = { location: { origin, pathname: '/team' }, sessionStorage: { getItem: () => null } }
    globals.window = globals.top = globals
    const monitor = await watchRefresh(context, origin, report)
    const pages = [new EventEmitter(), new EventEmitter()]
    function navigate(index, type) {
      const page = pages[index]
      const frame = { page: () => page }
      page.mainFrame = () => frame
      globals.location.pathname = index ? '/issue' : '/team'
      globals.innerWidth = index ? 760 : 1440
      globals.performance = { getEntriesByType: () => [{ type }] }
      globals.recordRefreshDocument = data => binding({ page, frame }, data)
      context.emit('request', {
        url: () => origin + globals.location.pathname, method: () => 'GET', resourceType: () => 'document',
        frame: () => frame, isNavigationRequest: () => true, serviceWorker: () => null, redirectedFrom: () => null,
      })
      init()
    }
    context.emit('page', pages[0])
    navigate(0, 'navigate')
    navigate(1, 'navigate')
    context.emit('page', pages[1])
    monitor.checkDocuments()
    assert.deepEqual(report.documents.map(doc => doc.width), [1440, 760])
    // A worker fetch and a frame navigation create no new top-level document.
    context.emit('request', {
      url: () => origin + '/issue', method: () => 'GET', resourceType: () => 'fetch',
      frame: () => { throw new Error('No frame') }, isNavigationRequest: () => false, serviceWorker: () => ({}), redirectedFrom: () => null,
    })
    assert.equal(report.trace.at(-1).worker, true)
    context.emit('request', {
      url: () => origin + '/embedded', method: () => 'GET', resourceType: () => 'document',
      frame: () => ({ page: () => pages[1] }), isNavigationRequest: () => true, serviceWorker: () => null, redirectedFrom: () => null,
    })
    globals.top = {}
    init()
    globals.top = globals
    monitor.checkDocuments()
    navigate(reload, 'reload')
    assert.throws(() => monitor.checkDocuments(), /one document per tab/)
    assert.equal(report.documents.at(-1).type, 'reload')
  }
})

test('refresh names an unannounced tab separately from its worker and resolves late page events', async () => {
  const origin = 'http://127.0.0.1:8080'
  const context = new EventEmitter()
  context.exposeBinding = context.addInitScript = () => {}
  const step = 'Similar issues'
  const monitor = await watchRefresh(context, origin, { edits: [{ step }] })
  context.emit('page', new EventEmitter())
  const issue = new EventEmitter()
  const frame = { page: () => issue }
  issue.mainFrame = () => frame
  let ready = false
  function get(path, type, worker = false) {
    const request = {
      url: () => origin + path, method: () => 'GET', resourceType: () => type,
      frame() { if (!ready || worker) throw new Error('Frame unavailable'); return frame },
      serviceWorker: () => worker ? {} : null, isNavigationRequest: () => type === 'document', redirectedFrom: () => null,
    }
    context.emit('request', request)
    context.emit('response', { request: () => request, status: () => 200, headers: () => ({}) })
    context.emit('requestfinished', request)
  }
  get('/issue/HB01-22', 'document')
  get('/issue/HB01-22', 'fetch', true)
  get('/api/issue-records/lr-issue-000063/similar', 'fetch')
  assert.deepEqual(monitor.describeStep(step), {
    tabs: ['unannounced tab /issue/HB01-22'],
    reads: [
      'unannounced tab /issue/HB01-22 200',
      'worker /issue/HB01-22 200',
      'unannounced tab /api/issue-records/lr-issue-000063/similar 200',
    ],
  })
  ready = true
  context.emit('page', issue)
  const later = monitor.describeStep(step)
  assert.deepEqual(later.tabs, [])
  assert.equal(later.reads[0], '2 /issue/HB01-22 200')
  assert.equal(later.reads[1], 'worker /issue/HB01-22 200')
})

test('refresh keeps the step, refusal and each later records request', async () => {
  const origin = 'http://127.0.0.1:8080'
  const context = new EventEmitter()
  context.exposeBinding = context.addInitScript = () => {}
  const report = { edits: [{ step: 'My issues' }] }
  await watchRefresh(context, origin, report)
  for (const status of [503, 200]) {
    const request = {
      url: () => origin + '/api/sync/records?surface=local-store&cursor=next', method: () => 'GET',
      frame: () => null, resourceType: () => 'fetch', serviceWorker: () => null,
    }
    context.emit('request', request)
    context.emit('response', { request: () => request, status: () => status, headers: () => ({ 'retry-after': '1' }) })
    context.emit('requestfinished', request)
  }
  assert.deepEqual(report.trace.map(item => item.status), [503, 200])
  const [first] = report.trace
  assert.equal(first.step, 'My issues')
  assert.equal(first.surface, 'local-store')
  assert.equal(first.cursor, true)
  assert.equal(first.retryAfter, '1')
})

test('the refresh trace distinguishes an aborted issue read from a different similar response', async () => {
  const origin = 'http://127.0.0.1:8080'
  const context = new EventEmitter()
  context.exposeBinding = context.addInitScript = () => {}
  const report = { edits: [{ step: 'Similar issues' }] }
  await watchRefresh(context, origin, report)
  const get = path => {
    const request = {
      url: () => origin + path, method: () => 'GET', resourceType: () => 'fetch',
      frame: () => null, serviceWorker: () => null, failure: () => ({ errorText: 'net::ERR_ABORTED' }),
    }
    context.emit('request', request)
    return request
  }
  const manifest = get('/api/sync/manifest')
  context.emit('response', { request: () => manifest, status: () => 200, headers: () => ({}) })
  context.emit('requestfailed', get('/api/issue-records/HB01-22'))
  const other = get('/api/issue-records/lr-issue-000060/similar?limit=5')
  context.emit('response', { request: () => other, status: () => 200, headers: () => ({}) })
  get('/api/issue-records/lr-issue-000063/similar?limit=5')
  assert.deepEqual(report.trace.map(item => [item.step, item.path, item.status, item.error]), [
    ['Similar issues', '/api/sync/manifest', 200, undefined],
    ['Similar issues', '/api/issue-records/HB01-22', undefined, 'net::ERR_ABORTED'],
    ['Similar issues', '/api/issue-records/lr-issue-000060/similar', 200, undefined],
    ['Similar issues', '/api/issue-records/lr-issue-000063/similar', undefined, undefined],
  ])
})
