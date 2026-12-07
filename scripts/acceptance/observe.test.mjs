import assert from 'node:assert/strict'
import { EventEmitter } from 'node:events'
import { test } from 'node:test'
import { runInNewContext } from 'node:vm'
import { armVisibleFeedback, requestFailures, watch } from './observe.mjs'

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

for (const input of ['contextmenu', 'pointerdown']) {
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
