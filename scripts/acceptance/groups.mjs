import assert from 'node:assert/strict'
import { issueTitle } from './journeys.mjs'
import { gone, timeout, visible } from './observe.mjs'

const role = (scope, kind, name) => scope.getByRole(kind, { name, exact: true })
const button = (scope, name) => role(scope, 'button', name)
const field = (scope, name) => role(scope, 'textbox', name)
const rows = page => page.locator('[data-issue-row-id]')
const selection = (page, count) => role(page, 'toolbar', `${count} selected issues`)
const create = async (probe, path, body) => (await probe('POST', path, body)).json()
const project = ({ probe, seed, runId }, name) => create(probe, '/api/projects', {
  name: `${name} ${runId}`, teamIds: [seed.teams[0].id],
})
const open = ({ step, page }, name, path, target) => step(name, {
  act: () => page.goto(path, { waitUntil: 'commit', timeout }), done: visible(target), navigation: true,
})
const post = (path, status = 201) => ({ method: 'POST', path, status, unique: true })

async function replaceText(page, editor, text) {
  await editor.click()
  await editor.press('ControlOrMeta+a')
  if (text) await page.keyboard.insertText(text)
  else await page.keyboard.press('Backspace')
}

// Hold the first matching write before it reaches the server. Realtime and
// the HTTP acknowledgement must both come after the overlapping action.
async function duringWrite(page, method, path, start, overlap) {
  const matches = request => request.method() === method && new URL(request.url()).pathname === path
  const gate = Promise.withResolvers()
  let first
  const handler = async route => {
    if (!first && matches(route.request())) {
      first = route.request()
      await gate.promise
    }
    await route.continue()
  }
  await page.route(path, handler)
  try {
    await Promise.all([page.waitForRequest(matches, { timeout })
      .catch(() => assert.fail(`expected ${method} ${path} before the overlapping action`)), start()])
    await overlap()
    assert.ok(first, `${method} ${path} was not held during the second action`)
    const response = page.waitForResponse(value => value.request() === first, { timeout })
    gate.resolve()
    assert.ok((await response).ok(), `${method} ${path} failed after release`)
  } finally {
    gate.resolve()
    await page.unroute(path, handler)
  }
}

async function groupCount(page, name, count) {
  const header = page.locator('[data-my-issues-group-header]').filter({ has: page.getByText(name, { exact: true }) })
  await visible(header)()
  const points = header.locator('[data-my-issues-group-count="points"]')
  if (await points.isVisible()) await points.click()
  await visible(header.getByText(String(count), { exact: true }))()
}

async function chooseBulk(page, count, action, option) {
  await button(selection(page, count), 'Open command menu').click()
  await page.getByText(`Change ${action}...`, { exact: true }).click()
  return role(page, 'option', option)
}

async function bulkEdit(t) {
  const { page, seed, root, injected, step } = t
  // Fit all thirty checkboxes in one rendered window for the rollback check.
  await page.setViewportSize({ width: 1440, height: 1800 })
  const list = role(page, 'list', 'Issues')
  const title = n => `Bulk row ${String(n).padStart(3, '0')}`
  const row = n => rows(page).filter({ hasText: title(n) })
  const bottom = () => list.evaluate(node => { node.scrollTop = node.scrollHeight })
  const batch = '/api/issue-records/batch'
  const edits = []
  page.on('request', request => {
    const path = new URL(request.url()).pathname
    if (request.method() === 'POST' && path === batch ||
      request.method() === 'PATCH' && /^\/api\/(issues|issue-records)\/[^/]+$/.test(path)) edits.push(path)
  })
  await open(t, 'Open the paged team view', `${root}/team/${seed.teams[0].key}/view/seed-view-001`, row(1))
  await groupCount(page, 'Backlog', 120)
  const cursor = url => url.pathname === '/api/issue-records' && url.searchParams.get('cursor')
  await Promise.all([page.waitForRequest(req => Boolean(cursor(new URL(req.url()))), { timeout })
    .catch(() => assert.fail('scrolling the first 100 issues did not request a cursor page')), bottom()])
  await visible(row(101))()
  await bottom()
  await visible(row(120))()
  await role(row(91), 'checkbox', 'Select issue').click()
  await role(row(120), 'checkbox', 'Select issue').click({ modifiers: ['Shift'] })
  const expected = Array.from({ length: 30 }, (_, i) => title(91 + i))
  const checkSelection = async () => {
    await visible(selection(page, 30))()
    const checked = rows(page).filter({ has: page.getByRole('checkbox', { checked: true }) })
    assert.deepEqual(await checked.locator('[data-row-title]').allTextContents(), expected, 'expected rows 91–120 checked across both pages')
  }
  await checkSelection()
  await page.route(batch, route => {
    injected.set(route.request(), 409)
    return route.fulfill({ status: 409, json: { code: 'VERSION_CONFLICT', error: 'Conflict' } })
  }, { times: 1 })
  await (await chooseBulk(page, 30, 'status', 'Done')).click()
  await visible(page.getByText('Issue changed in another session', { exact: true }).first())()
  await checkSelection()
  assert.deepEqual(edits, [batch], 'failed edit must send just one batch')
  const moved = await step('Retry the selected 30 as Done', {
    click: await chooseBulk(page, 30, 'status', 'Done'), write: post(batch, 200),
    feedback: gone(role(page, 'option', 'Done')), done: gone(page.locator('[data-my-issues-bulk-bar]')),
  })
  await list.evaluate(node => { node.scrollTop = 0 })
  await groupCount(page, 'Backlog', 90)
  await bottom()
  await groupCount(page, 'Done', 30)
  await visible(row(91))()
  await bottom()
  await visible(row(120))()
  assert.deepEqual((await rows(page).locator('[data-row-title]').allTextContents()).slice(-30), expected, 'wrong issues moved to Done')
  assert.deepEqual(edits, [batch, batch], 'retry must send just one batch and no individual edits')
  t.restoreGroups.push(async () => {
    const { state } = await (await t.probe('GET', `/api/issue-records/${seed.issue.id}`)).json()
    assert.equal(state.type, 'backlog')
    await create(t.probe, batch, { issueIds: moved.map(issue => issue.id), update: { stateId: state.id } })
  })
}

async function hiddenGroup(t) {
  const { page, seed, root } = t
  const boxes = rows(page).getByRole('checkbox', { name: 'Select issue' })
  await open(t, 'Open three status groups', `${root}/team/${seed.teams[1].key}/all`, boxes.nth(5))
  const titles = rows(page).locator('[data-row-title]')
  const before = await titles.allTextContents()
  assert.equal(before.length, 6, 'expected six issues before hiding Todo')
  assert.ok(before.slice(2, 4).every(text => text.startsWith('Range unstarted')), 'Todo must be the middle group')
  const middle = page.locator('[data-my-issues-group-header]').filter({ hasText: 'Todo' })
  await middle.click({ button: 'right' })
  await role(page, 'menuitem', 'Hide group').click()
  await gone(middle)()
  assert.deepEqual(await titles.allTextContents(), [...before.slice(0, 2), ...before.slice(4)], 'Todo must hide just the two middle rows')
  await boxes.first().click()
  await boxes.last().click({ modifiers: ['Shift'] })
  await visible(selection(page, 4))()
  assert.equal(await rows(page).getByRole('checkbox', { checked: true }).count(), 4, 'Shift must include the visible rows between the endpoints')
}

async function milestones(t) {
  const { page, root, probe } = t
  const item = await project(t, 'Milestones')
  const path = `/api/projects/${item.id}/milestones`
  const names = ['Design', 'Build', 'Review']
  for (const name of names) await create(probe, path, { name })
  const items = page.locator('.project-details-sidebar__milestone[draggable=true]')
  const labels = items.locator('strong')
  const order = async expected => {
    await visible(labels.nth(2))()
    assert.deepEqual(await labels.allTextContents(), expected, 'unexpected milestone order')
  }
  const beforeDesign = name => items.filter({ hasText: name }).dragTo(items.filter({ hasText: 'Design' }), {
    sourcePosition: { x: 12, y: 10 }, targetPosition: { x: 12, y: 4 },
  })
  await open(t, 'Open the milestone sidebar', `${root}/project/${item.slugId}/overview`, labels.nth(2))
  await order(names)
  const reorder = `${path}/reorder`
  const final = ['Build', 'Review', 'Design']
  let responses = 0
  const both = page.waitForResponse(response => new URL(response.url()).pathname === reorder &&
    response.request().method() === 'POST' && response.ok() && ++responses === 2, { timeout })
    .catch(() => assert.fail(`expected two saved milestone moves, received ${responses}`))
  await Promise.all([both, duringWrite(page, 'POST', reorder, () => beforeDesign('Build'), async () => {
    await order(['Build', 'Design', 'Review'])
    await beforeDesign('Review')
    await order(final)
  })])
  await page.reload({ waitUntil: 'commit' })
  await order(final)
}

async function projectComment(t) {
  const { page, root, runId, step } = t
  const item = await project(t, 'Discussion')
  const comments = `/api/projects/${item.id}/comments`
  const comment = field(page, 'Project comment')
  const update = field(page, 'Project update')
  const tab = name => role(page, 'tab', name)
  const first = `Sent ${runId}`, second = `Next ${runId}`, other = `Report ${runId}`
  const cards = page.locator('.project-activity__comment-body')
  await open(t, 'Open project Activity', `${root}/project/${item.slugId}/activity`, tab('Comment'))
  await tab('Comment').click()
  await replaceText(page, comment, first)
  await duringWrite(page, 'POST', comments, () => button(page, 'Comment').click(), async () => {
    await replaceText(page, comment, second)
    await tab('Update').click()
    await replaceText(page, update, other)
  })
  await visible(cards.filter({ hasText: first }))()
  await visible(button(page, 'Post update'))()
  assert.equal(await update.innerText(), other, 'posting a comment replaced the update draft')
  await tab('Comment').click()
  assert.equal(await comment.innerText(), second, 'posting a comment replaced the next comment')
  await step('Post the retained comment', {
    click: button(page, 'Comment'), write: post(comments),
    feedback: visible(button(page, 'Posting…')), done: visible(cards.filter({ hasText: second })),
  })
  await page.reload({ waitUntil: 'commit' })
  await visible(cards.nth(1))()
  assert.deepEqual((await cards.allInnerTexts()).map(text => text.trim()).sort(), [first, second].sort(), 'expected each posted comment exactly once')
}

async function diary(t) {
  const { page, root, runId, probe } = t
  const original = `Original ${runId}`, next = `Replacement ${runId}`
  const date = new Date().toISOString().slice(0, 10)
  const doc = await create(probe, '/api/documents', {
    title: `Diary ${runId}`, icon: 'Diary', content: original, contentData: { kind: 'diary', diaryDate: date },
  })
  const entry = field(page, 'Diary entry')
  await open(t, 'Open the original Diary entry', `${root}/diary`, entry.filter({ hasText: original }))
  await replaceText(page, entry, '')
  const saved = page.waitForResponse(response => new URL(response.url()).pathname === '/api/documents' &&
    response.request().method() === 'POST' && response.ok(), { timeout })
  const [replacement] = await Promise.all([saved.catch(() => assert.fail('Diary did not save a replacement after clearing the entry')),
    duringWrite(page, 'DELETE', `/api/documents/${doc.id}`,
      () => role(page, 'heading', 'My diary').click(), () => replaceText(page, entry, next))])
  const { id } = await replacement.json()
  t.restoreGroups.push(async () => (await probe('DELETE', `/api/documents/${id}`)).body?.cancel())
  await page.reload({ waitUntil: 'commit' })
  await visible(entry.filter({ hasText: next }).first())()
  assert.deepEqual(await entry.allInnerTexts(), [next], 'Diary must show one replacement and no original after reload')
}

async function imports(t) {
  const { page, root, runId, seed } = t
  const now = new Date().toISOString()
  const job = {
    id: `import-${runId}`, filename: `issues-${runId}.csv`, userId: seed.ownerId, format: 'csv',
    status: 'running', progress: 0, headers: ['title'], imported: 0, errors: [], createdAt: now, updatedAt: now,
  }
  // A real small import may finish before the first render. Hold it running
  // for several visible progress changes, leaving the app's poll timer alone.
  let polls = 0, reloads = 0
  const bootstrap = '/api/issue-records/bootstrap'
  await page.route(bootstrap, async route => {
    const response = await route.fetch()
    if (!response.ok()) return route.fulfill({ response })
    await route.fulfill({ response, json: { ...await response.json(), importJobs: [job] } })
  })
  await page.route(`/api/imports/${job.id}`, route => route.fulfill({ json: { ...job, progress: ++polls * 10 } }))
  const row = page.locator('.advanced-job').filter({ hasText: job.filename })
  await open(t, 'Open settings with an import running', `${root}/settings/import-export`, row)
  page.on('request', request => {
    if (request.method() === 'GET' && [bootstrap, '/api/sync/manifest'].includes(new URL(request.url()).pathname)) reloads++
  })
  await visible(row.getByText('Importing 40%', { exact: true }))().catch(() =>
    assert.fail(`import progress did not reach 40% after ${polls} job reads and ${reloads} workspace reloads`))
  assert.ok(polls >= 4, 'expected four individual job reads')
  assert.equal(reloads, 0, 'running import reloaded the workspace while polling')
}

async function pulse(t) {
  const { page, seed, root, probe, runId } = t
  const cards = page.locator('.pulse-feed .pulse-post-card')
  const content = page.locator('.pulse-content')
  const cursors = new Set()
  page.on('request', request => {
    const url = new URL(request.url())
    const cursor = url.searchParams.get('cursor')
    if (url.pathname === '/api/pulse/feed' && cursor) cursors.add(cursor)
  })
  await open(t, 'Open all Pulse updates', `${root}/pulse/all`, cards.first().filter({ hasText: 'Harbor bulletin 01' }))
  // The feed renders smaller chunks inside each 30-update server page.
  for (let previous = await cards.count(); previous < 65; previous = await cards.count()) {
    await page.locator('.pulse-feed-sentinel').scrollIntoViewIfNeeded()
    await cards.nth(previous).waitFor({ state: 'attached', timeout })
  }
  assert.ok(cursors.size >= 2, 'expected two further Pulse pages while scrolling')
  const target = cards.filter({ hasText: 'Harbor bulletin 62' })
  await target.evaluate(node => node.scrollIntoView({ block: 'center' }))
  await button(target, 'Leave a comment').click()
  const reply = target.locator('.pulse-post-comment-editor [contenteditable=true]')
  const draft = `Pending reply ${runId}`
  await replaceText(page, reply, draft)
  await visible(button(target, 'Comment'))()
  await reply.scrollIntoViewIfNeeded()
  // Catch even a one-frame jump that returns to the original position.
  const movement = await reply.evaluateHandle(node => {
    const list = node.closest('.pulse-content')
    const top = node.getBoundingClientRect().top
    const scroll = list.scrollTop
    let frame, distance = 0
    const read = () => {
      distance = Math.max(distance, Math.abs(list.scrollTop - scroll), Math.abs(node.getBoundingClientRect().top - top))
    }
    const tick = () => { read(); frame = requestAnimationFrame(tick) }
    tick()
    return () => { cancelAnimationFrame(frame); read(); return { distance, scroll } }
  })
  const incoming = `Fresh bulletin ${runId}`
  const path = `/api/projects/${seed.project}/updates`
  const update = await create(probe, path, { body: incoming, health: 'onTrack' })
  t.restoreGroups.push(async () => (await probe('DELETE', `${path}/${update.id}`)).body?.cancel())
  await visible(content.getByText('New update available', { exact: true }))()
  const { distance, scroll } = await movement.evaluate(finish => finish())
  await movement.dispose()
  assert.ok(scroll > 0, 'expected to be reading deep in Pulse')
  assert.ok(distance <= 1, `Pulse moved the feed or open reply by ${distance}px`)
  assert.equal(await reply.innerText(), draft, 'live Pulse update replaced the open reply')
  assert.equal(await cards.count(), 65, 'Pulse changed the loaded pages before the reader requested new updates')
  await button(content, /New update available/).click()
  await visible(cards.first().filter({ hasText: incoming }))()
}

async function restore(t) {
  const { root, seed, runId, page, probe, step } = t
  const team = seed.teams[1]
  const title = `Restore ${runId}`
  const item = await create(probe, '/api/issue-records', { teamId: team.id, title })
  await (await probe('DELETE', `/api/issues/${item.id}`)).body?.cancel()
  const row = page.locator('.archive-row').filter({ hasText: title })
  await open(t, 'Find the issue in Recently deleted', `${root}/team/${team.key}/archive/recently-deleted`, row)
  await button(row, 'Open actions').click()
  const restore = role(page, 'menuitem', 'Restore')
  await step('Restore the issue from its row menu', {
    click: restore, feedback: gone(restore), done: gone(row), write: post(/^\/api\/trash\/[^/]+\/restore$/, 200),
  })
  await open(t, 'Reopen the restored issue', `${root}/issue/${item.identifier}`, issueTitle(page).filter({ hasText: title }))
  t.restoreGroups.push(async () => (await probe('DELETE', `/api/issues/${item.id}`)).body?.cancel())
}

async function memberEdit(t) {
  const { page, root, seed, runId, withMember, probe, step } = t
  const team = seed.teams[2]
  const issue = title => create(probe, '/api/issue-records', { title, priority: 4, teamId: team.id })
  const first = await issue(`Selected ${runId}`)
  const second = await issue(`Neighbour ${runId}`)
  const row = name => rows(page).filter({ hasText: name })
  await open(t, 'Open issues as the owner', `${root}/team/${team.key}/all`, row(first.title))
  for (const item of [first, second]) await role(row(item.title), 'checkbox', 'Select issue').click()
  await visible(selection(page, 2))()
  const changed = `Member edit ${runId}`
  await withMember(async peer => {
    await peer.goto(`${root}/issue/${first.identifier}`, { waitUntil: 'commit' })
    const editor = issueTitle(peer)
    await visible(editor.filter({ hasText: first.title }))()
    await editor.fill(changed)
    await editor.press('Enter')
    await visible(peer.locator('.issue-breadcrumb').getByText(changed))()
    await visible(row(changed))()
    for (const title of [changed, second.title]) {
      await visible(row(title).getByRole('checkbox', { checked: true }))()
    }
    await step('Apply priority to the live selection', {
      click: await chooseBulk(page, 2, 'priority', 'Medium'), write: post('/api/issue-records/batch', 200),
      feedback: gone(role(page, 'option', 'Medium')), done: gone(page.locator('[data-my-issues-bulk-bar]')),
    })
    await page.reload({ waitUntil: 'commit' })
    for (const title of [changed, second.title]) {
      await visible(page.locator('[data-issue-row-id][aria-label*="Medium Priority"]').filter({ hasText: title }))()
    }
  })
}

export const groupJourneys = {
  'bulk-across-pages': bulkEdit,
  'shift-over-hidden-group': hiddenGroup,
  'rapid-milestone-order': milestones,
  'project-comment-tabs': projectComment,
  'diary-replacement': diary,
  'running-import': imports,
  'pulse-live-reply': pulse,
  'recently-deleted': restore,
  'member-edits-selection': memberEdit,
}
