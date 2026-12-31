import assert from 'node:assert/strict'
import { test } from 'node:test'
import { checkSimilarIssues } from './journeys.mjs'
import { openRefreshIssue, openRefreshList, quietNetwork } from './refresh-pair.mjs'

test('the issue tab starts compact while the list stays desktop', async () => {
  const browser = {
    newContext({ viewport }) {
      return {
        on() {}, setDefaultTimeout() {}, addCookies() {}, exposeBinding() {}, addInitScript() {},
        newPage: () => ({ viewport, setViewportSize(size) { this.viewport = size } }),
      }
    },
  }
  const { context, list } = await openRefreshList(browser, 'http://localhost', '', {})
  const popup = context.newPage()
  assert.deepEqual(list.viewport, { width: 1440, height: 900 })
  assert.deepEqual(popup.viewport, { width: 760, height: 900 })
})

test('the release link opens in the list context without waiting for a popup event', async () => {
  const href = 'http://localhost/teamspace/issue/HB01-22/inspect-harbor-signal-relay-r05-b'
  const calls = []
  const issue = {
    async bringToFront() { calls.push('front') },
    async goto(url, options) { calls.push([url, options.waitUntil]) },
    url: () => href,
  }
  const context = {
    async waitForEvent(event) { throw new Error('unannounced ' + event) },
    async newPage() { calls.push('create'); return issue },
  }
  const list = { context: () => context, url: () => 'http://localhost/teamspace/release/signals/issues' }
  const title = link => ({
    async click() {},
    evaluate: fn => fn({ closest: selector => {
      assert.match(selector, /^a\[href\]/)
      return link
    } }),
  })
  assert.equal(await openRefreshIssue(list, title({ href }), 'teamspace'), issue)
  assert.deepEqual(calls, ['create', 'front', [href, 'domcontentloaded']])
  calls.length = 0
  await assert.rejects(openRefreshIssue(list, title(null), 'teamspace'), /release issue link/)
  await assert.rejects(openRefreshIssue(list, title({ href: href.replace('HB01-22', 'HB01-23') }), 'teamspace'), /release issue link/)
  await assert.rejects(openRefreshIssue(list, title({ href: href.replace('localhost', 'example.test') }), 'teamspace'), /release issue link/)
  assert.deepEqual(calls, [])
})

test('the opened relay shows its three peers in ranked order', () => {
  const matches = [
    'HB01-23\nInspect harbor signal relay R05-C',
    'HB01-24\nInspect harbor signal relay R05-D',
    'HB01-21\nInspect harbor signal relay R05-A',
  ]
  checkSimilarIssues(matches)
  assert.throws(() => checkSimilarIssues(matches.slice(0, 1)), assert.AssertionError)
  assert.throws(() => checkSimilarIssues(matches.toReversed()), assert.AssertionError)
  assert.throws(() => checkSimilarIssues(['HB01-8\nSearch results ignore archived filter (#21)', ...matches.slice(1)]), assert.AssertionError)
})

test('the browser opens only after the host interfaces stop changing', async () => {
  let seconds = 0
  const wait = async () => { seconds++ }
  await quietNetwork({ read: () => ({ veth: Math.min(seconds, 4) }), wait })
  assert.equal(seconds, 10)
  await assert.rejects(quietNetwork({ read: () => seconds, wait }), /kept changing/)
})
