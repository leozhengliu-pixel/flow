import assert from 'node:assert/strict'
import { test } from 'node:test'
import { checkSimilarIssues } from './journeys.mjs'
import { openRefreshList } from './refresh-pair.mjs'

test('the issue tab starts compact even before the click returns, while the list stays desktop', async () => {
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
