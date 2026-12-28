import assert from 'node:assert/strict'
import { test } from 'node:test'
import { checkSimilarIssues } from './journeys.mjs'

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
