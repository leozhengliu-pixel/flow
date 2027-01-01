import assert from 'node:assert/strict'
import { test } from 'node:test'
import { browserResult } from './observe.mjs'

function scenario(open, create) {
  const action = (name, feedbackMs) => ({ name, feedbackMs, problems: feedbackMs === null || feedbackMs >= 300 ? ['feedback budget: <300 ms'] : [] })
  return { name: 'desktop-en', workload: { failures: [] }, journeys: [
    { name: 'project-create', errors: [], actions: [action('Open dialog', open), action('Create project', create)] },
  ] }
}
const status = (...scenarios) => ({ scenarios, expectedScenarios: scenarios.length, infrastructure: [] })

test('one slow action repeats only its profile and reports both measurements', () => {
  const first = status(scenario(90, 348), { ...scenario(100, 120), name: 'phone-zh' })
  assert.deepEqual(browserResult(first).repeat, ['desktop-en'])
  const result = browserResult(first, status(scenario(100, 121)))
  assert.equal(result.failed, false)
  assert.deepEqual(result.comparisons, ['desktop-en project-create / Create project 348 ms, repeated 121 ms'])
  assert.equal(first.scenarios[0].journeys[0].actions[1].problems.length, 1)
})

test('two misses including exactly 300 ms fail even with repeated action names', () => {
  const first = scenario(90, 348)
  first.journeys[0].actions.push(...scenario(100, 110).journeys[0].actions)
  const result = browserResult(status(first), status(scenario(110, 300)))
  assert.equal(result.failed, true)
  assert.deepEqual(result.comparisons, ['desktop-en project-create / Create project 348 ms, repeated 300 ms'])
})

test('any other failure blocks a repeat across profiles and fails a repeat', () => {
  const first = status(scenario(90, 348))
  const interrupted = { ...first, infrastructure: ['interrupted'] }
  assert.deepEqual(browserResult(interrupted).repeat, [])
  assert.equal(browserResult(first, interrupted).failed, true)
  const problems = [
    { error: 'timeout' }, { requestProblems: [{}] }, { consoleErrors: [{}] }, { writeP95Ms: 2000 },
    { workload: { failures: [{}] } }, { workload: { admissionError: 'timeout', failures: [] } },
  ].map(fields => ({ ...scenario(90, 120), ...fields }))
  for (const message of ['2 successful creates (expected 1)', 'cold first usable page 6100 ms (expected <6000 ms)']) {
    const mixed = scenario(90, 348)
    mixed.journeys[0].actions[1].problems.push(message)
    problems.push(mixed)
  }
  for (const problem of [...problems, scenario(null, 100)]) {
    const mixed = browserResult(status(...first.scenarios, { ...problem, name: 'phone-zh' }))
    assert.equal(mixed.failed, true)
    assert.deepEqual(mixed.repeat, [])
    assert.equal(browserResult(first, status(problem)).failed, true)
  }
})

test('a different miss on repeat passes and prints both pairs', () => {
  const result = browserResult(status(scenario(90, 348)), status(scenario(310, 121)))
  assert.equal(result.failed, false)
  assert.deepEqual(result.comparisons.sort(), [
    'desktop-en project-create / Create project 348 ms, repeated 121 ms',
    'desktop-en project-create / Open dialog 90 ms, repeated 310 ms',
  ])
})
