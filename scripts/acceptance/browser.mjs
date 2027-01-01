import assert from 'node:assert/strict'
import { randomBytes } from 'node:crypto'
import { mkdir, readFile } from 'node:fs/promises'
import { createRequire } from 'node:module'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { bodyTiming, fuzzDocumentBody, observeDocumentBody } from './document-body.mjs'
import { api, memorySample, owner, ownerToken, startLoad } from './load.mjs'
import { documentCanvasFeedback, editor, issueRows, poll, runJourneys } from './journeys.mjs'
import { groupJourneys } from './groups.mjs'
import { browserResult, gone, p50, p95, requestFailures, steps, timeout, visible, watch, writeJSON } from './observe.mjs'

const require = createRequire(new URL('../../web/package.json', import.meta.url))
const { chromium } = require('playwright')
const origin = new URL(process.env.ACCEPTANCE_URL)
assert.equal(origin.hostname, '127.0.0.1')
const output = process.env.ACCEPTANCE_ARTIFACTS
const loadJSON = async name => JSON.parse(await readFile(join(process.env.ACCEPTANCE_SEED_DIR, name), 'utf8'))
const seed = await loadJSON('seed.json')
const tokens = await loadJSON('sessions.json')
assert.ok(tokens.length, 'legacy seed did not supply load sessions')
const token = await ownerToken()
const loginWindowEnd = performance.now() + 15 * 60_000
const probe = api(token, seed.workspace, 'probe')
const authorizationOnly = process.env.ACCEPTANCE_PROFILE === 'authorization'
const groupsOnly = process.env.ACCEPTANCE_PROFILE === 'groups'
const root = `/${seed.workspace}`
const teamBase = `${root}/team/${seed.teams[0].key}`
const issues = `${teamBase}/all`
const documents = `${teamBase}/documents`
const small = process.env.ACCEPTANCE_PROFILE === 'ci'
const documentSaveOnly = process.env.ACCEPTANCE_JOURNEY === 'document-save'
const runId = randomBytes(4).toString('hex')
const browser = await chromium.launch({ headless: true })
const status = { seed: seed.counts, chromium: browser.version(), scenarios: [], memory: [], infrastructure: [] }
const memoryController = new AbortController()
let stopping = false
const memory = (async () => {
  while (!stopping) {
    try {
      const sample = await memorySample()
      status.memory.push(sample)
      if (sample.totalMiB > 5120 || sample.freePercent !== null && (sample.freePercent < 25 || sample.load1 >= 20)) {
        status.infrastructure.push(`host guard at ${sample.totalMiB.toFixed(1)} MiB, free ${sample.freePercent ?? 'unknown'}%, load ${sample.load1.toFixed(2)}`)
        stopping = true
        memoryController.abort()
        await browser.close()
      }
    } catch (error) { status.infrastructure.push(`memory sampling failed (${error.code ?? error.name})`) }
    await sleep(4000, undefined, { signal: memoryController.signal }).catch(() => {})
  }
})()
const terminate = () => {
  status.infrastructure.push('run interrupted')
  stopping = true
  memoryController.abort()
  void browser.close()
}
process.once('SIGTERM', terminate)
process.once('SIGINT', terminate)

const profiles = [
  { name: 'desktop-en', width: 1440, height: 900, locale: 'en-US', mobile: false, fast3g: false },
  { name: 'phone-zh', width: 390, height: 844, locale: 'zh-CN', mobile: true, fast3g: false },
  { name: 'phone-zh-fast3g', width: 390, height: 844, locale: 'zh-CN', mobile: true, fast3g: true },
]

async function documentSaveRun(profile, status, output, runId) {
  const record = { ...profile, journeys: [], workload: null }
  status.scenarios.push(record)
  const context = await newContext(profile)
  const monitor = watch(context, origin.origin)
  const page = await context.newPage()
  const body = observeDocumentBody(page)
  const path = `${root}/document/${seed.saveDocumentSlug}`
  const id = seed.saveDocument
  const savePath = `/api/documents/${id}`
  const write = { method: 'PATCH', path: savePath, status: 200 }
  const saveFields = new Set()
  const titleFields = new Set()
  const socketPaths = new Set()
  const patches = []
  let typedAt, usesDeltas, apiWithOneEditor
  let binaryFramesSent = 0
  page.on('websocket', socket => {
    socketPaths.add(new URL(socket.url()).pathname)
    socket.on('framesent', ({ payload }) => { if (Buffer.isBuffer(payload)) binaryFramesSent++ })
  })
  page.on('request', request => {
    if (request.method() !== write.method || new URL(request.url()).pathname !== savePath) return
    const fields = Object.keys(request.postDataJSON() ?? {})
    const target = fields.includes('title') ? titleFields : saveFields
    for (const field of fields) target.add(field)
  })
  page.on('response', response => {
    const request = response.request()
    if (request.method() !== 'PATCH' || new URL(response.url()).pathname !== savePath || !response.ok() ||
      Object.hasOwn(request.postDataJSON() ?? {}, 'title') || typedAt === undefined) return
    patches.push({ bytes: request.postDataBuffer().length, elapsedMs: performance.now() - typedAt })
  })
  const editorBody = editor(page)
  const read = async path => (await probe('GET', path)).json()
  const meter = steps(context, page, monitor, output, profile.name, journey => { record.journeys.push(journey) }, false)
  let load
  try {
    await context.addCookies([{ name: 'flow_clone_session', value: token, url: origin.href, httpOnly: true }])
    await page.goto(path, { waitUntil: 'commit', timeout })
    await visible(editorBody)()
    await poll(() => body.joins.has(id))
    usesDeltas = body.joins.get(id)
    load = startLoad(seed, tokens, token, small, `document-save-${runId}`)
    record.workload = load.results
    await poll(() => load.results.connected === load.results.streams, 20_000).catch(error => {
      record.workload.admissionError = error.message
    })
    const placeCaret = async () => {
      const paragraph = editorBody.locator(':scope > p').last()
      await paragraph.click({ timeout })
      await paragraph.evaluate(node => node.ownerDocument.getSelection().collapse(node, node.childNodes.length))
    }
    const append = async line => {
      await page.keyboard.press('Enter')
      typedAt = performance.now()
      body.typed()
      await page.keyboard.insertText(line)
    }
    const documentBreadcrumb = page.getByRole('navigation', { name: 'Document breadcrumb' })
    const project = documentBreadcrumb.getByRole('link', { name: seed.saveDocumentProject, exact: true })
    const checkSave = (saved, line) => {
      assert.equal(saved.id, seed.saveDocument)
      assert.ok(saved.content?.includes(line), 'save response lacks latest edit')
    }
    await meter.run('document-autosave', async () => {
      for (let edit = 0; edit < 6; edit++) {
        const line = `Acceptance ${runId} autosave ${edit + 1}`
        await placeCaret()
        const seen = body.samples.length
        const saved = await meter.step('Autosave text in the existing document', {
          act: () => append(line), done: visible(editorBody.getByText(line, { exact: true })), write: usesDeltas ? undefined : write,
        })
        if (usesDeltas) await poll(() => body.samples.length > seen)
        else checkSave(saved, line)
      }
      const { apiMiB, apiCPUPercent } = await memorySample()
      apiWithOneEditor = { apiMiB, apiCPUPercent }
    }, { trace: false })
    const left = await meter.run('document-leave', async () => {
      const line = `Acceptance ${runId} save on leaving`
      const leavePath = await project.getAttribute('href', { timeout })
      await placeCaret()
      await append(line)
      const saved = await meter.step('Leave through the project breadcrumb', {
        click: project, done: () => page.waitForURL(url => url.pathname === leavePath, { timeout, waitUntil: 'commit' }),
        write: usesDeltas ? undefined : write,
      })
      if (!usesDeltas) checkSave(saved, line)
      await poll(async () => (await read(`${savePath}?history=summary`)).content?.includes(line))
      const reopened = await context.newPage()
      try {
        await reopened.goto(path, { waitUntil: 'commit', timeout })
        const savedLine = editor(reopened).getByText(line, { exact: true })
        await visible(savedLine)()
        await savedLine.scrollIntoViewIfNeeded({ timeout })
        await reopened.screenshot({ path: join(output, 'document-save-reopened.png') })
      } finally {
        await reopened.close()
      }
    }, { trace: false })
    const timing = values => ({ p50: p50(values), p95: p95(values) })
    record.documentBody = {
      transport: usesDeltas ? 'websocket' : 'patch',
      navigationMs: left.actions[0]?.feedbackMs ?? null,
      apiWithOneEditor,
      ...(usesDeltas ? bodyTiming(body.samples.filter(sample => sample.documentId === id)) : {
        samples: patches.length,
        bytes: timing(patches.map(sample => sample.bytes)),
        keystrokeToAckMs: timing(patches.map(sample => sample.elapsedMs)),
      }),
    }
    const fuzzDurationMs = Number(process.env.ACCEPTANCE_BODY_FUZZ_MS ?? 0)
    if (usesDeltas && fuzzDurationMs > 0 && !stopping && apiWithOneEditor) await meter.run('document-body-fuzz', async () => {
      await page.goto(path, { waitUntil: 'commit', timeout })
      await visible(editorBody)()
      const result = record.documentBody.fuzz = {}
      await fuzzDocumentBody({ page, context, path, id, editor, read, poll, durationMs: fuzzDurationMs, firstObserver: body,
        apiWithOneEditor, resourceSamples: status.memory, result, runId })
    }, { trace: false })
    if (usesDeltas) assert.equal(saveFields.size, 0, 'body edits used PATCH')
    await meter.run('document-title', async () => {
      await page.goto(path, { waitUntil: 'commit', timeout })
      const title = page.getByRole('textbox', { name: 'Document title' })
      await visible(title)()
      const value = `Harbor Runbook ${runId}`
      const saved = await meter.step('Save the title of the existing document', {
        act: async () => { await title.fill(value); await title.press('Tab') },
        done: visible(documentBreadcrumb.getByText(value, { exact: true })), write,
      })
      assert.equal(saved.id, seed.saveDocument)
      assert.equal(saved.title, value)
    }, { trace: false })
  } catch (error) {
    record.error = String(error.message).split('\n')[0]
  } finally {
    await finishProfile(load?.stop(), context.close())
    record.consoleErrors = monitor.errors
    record.requestProblems = monitor.requests.map(item => ({ ...item, problems: requestFailures(item) })).filter(item => item.problems.length)
    const writes = record.journeys.flatMap(journey => journey.actions.filter(action => action.write))
    record.writeP95Ms = p95(writes.map(action => action.completionMs).filter(Number.isFinite))
    record.saveRequest = { method: write.method, path: '/api/documents/{id}', bodyFields: [...saveFields].sort(), titleFields: [...titleFields].sort() }
    record.collaboration = { socketPaths: [...socketPaths].sort(), binaryFramesSent }
  }
}

async function finishProfile(...tasks) {
  if ((await Promise.allSettled(tasks)).some(task => task.status === 'rejected')) status.infrastructure.push('profile cleanup failed')
}

async function newContext({ width, height, locale, mobile }) {
  const context = await browser.newContext({ baseURL: origin.href, viewport: { width, height }, locale, timezoneId: 'UTC', isMobile: mobile, hasTouch: mobile })
  await context.addInitScript(({ locale, origin }) => {
    if (window.location.origin === origin) localStorage.setItem('flow:locale', locale)
  }, { locale, origin: origin.origin })
  context.setDefaultTimeout(timeout)
  return context
}

async function measureAuthorization() {
  const issuePath = `/api/issue-records/${seed.issue.id}`
  const agentTasksPath = `/api/agent-tasks?issueId=${encodeURIComponent(seed.issue.id)}`
  const projectPath = `/api/projects/${seed.project}`
  const documentPath = `/api/documents/${seed.document}`
  const { secret } = await (await probe('POST', '/api/api-keys', { name: 'Acceptance task poll', scopes: ['read'] })).json()
  assert.ok(secret, 'fixture API key must have a secret')
  let { version } = await (await probe('GET', issuePath)).json()
  assert.ok(Number.isSafeInteger(version), 'fixture issue has a version')
  const context = await newContext(profiles[0])
  try {
    await context.addCookies([{ name: 'flow_clone_session', value: token, url: origin.origin }])
    const page = await context.newPage()
    await page.goto('/api/health')
    status.authorization = []
    let generation = (await (await probe('GET', `${issuePath}/suggestions`)).json()).suggestionsGeneratedAt
    for (let attempt = 0; attempt < 5 && !stopping; attempt++) {
      const text = `Authorization fixture save ${runId} ${attempt}.`
      const contentData = { type: 'doc', content: [{ type: 'paragraph', content: [{ type: 'text', text }] }] }
      const estimate = attempt % 2 ? 3 : 5
      const disposed = await (await probe('POST', '/api/documents', { title: `Disposable ${runId} ${attempt}`, teamIds: [seed.teams[0].id] })).json()
      const samples = [
        ['document save', 'PATCH', documentPath, { content: text, contentData }, result => result.content === text],
        ['comments open', 'GET', `${documentPath}/comments`, undefined, result => Array.isArray(result) && result.length === 0],
        ['estimate edit', 'PATCH', issuePath, { estimate, expectedVersion: version }, result => result.estimate === estimate && result.version > version],
        ['project detail', 'GET', `/api/projects/${seed.projectSlug}`, undefined, result => result.id === seed.project],
        ['project updates', 'GET', `${projectPath}/updates`, undefined, Array.isArray],
        ['project history', 'GET', `${projectPath}/history`, undefined, () => true],
        ['issue labels', 'GET', '/api/issue-labels?first=25', undefined, result => result.nodes.some(label => label.id === seed.labelId)],
        ['issue presence minimal', 'POST', '/api/realtime/presence', { clientId: 'acceptance-issue', issueId: seed.issue.id }, (_, status) => status === 204, { 'X-Flow-Presence': 'minimal' }],
        ['issue presence roster', 'POST', '/api/realtime/presence', { clientId: 'acceptance-issue', issueId: seed.issue.id }, result => result.some(item => item.issueId === seed.issue.id)],
        ['document presence minimal', 'POST', '/api/realtime/presence', { clientId: 'acceptance-document', documentId: seed.document }, (_, status) => status === 204, { 'X-Flow-Presence': 'minimal' }],
        ['document presence roster', 'POST', '/api/realtime/presence', { clientId: 'acceptance-document', documentId: seed.document }, result => result.some(item => item.documentId === seed.document)],
        ['project recent', 'POST', '/api/recent', { type: 'project', id: seed.project }, (_, status) => status === 204],
        ['document recent', 'POST', '/api/recent', { type: 'document', id: seed.document }, (_, status) => status === 204],
        ['document attachment', 'POST', `${documentPath}/attachments`, undefined, result => result.title === 'fixture.txt', {}, true],
        ['document trash', 'DELETE', `/api/documents/${disposed.id}`, undefined, (_, status) => status === 204],
        ['triage suggestions', 'GET', `${issuePath}/suggestions`, undefined, result => result.issueId === seed.issue.id],
        ['triage refresh', 'POST', `${issuePath}/suggestions/refresh`, undefined, (result, status) => status === 200 ? Array.isArray(result) : status === 202 && result.pending === true],
        ['agent tasks session', 'GET', agentTasksPath, undefined, () => true],
        ['agent tasks bearer', 'GET', agentTasksPath, undefined, () => true, { Authorization: `Bearer ${secret}` }],
      ]
      for (const [name, method, path, body, check, headers, attachment] of samples) {
        const result = await page.evaluate(async ({ method, path, body, headers, attachment, workspace }) => {
          let payload = body === undefined ? undefined : JSON.stringify(body)
          if (attachment) {
            payload = new FormData()
            payload.append('file', new File(['Acceptance fixture'], 'fixture.txt', { type: 'text/plain' }))
          }
          const start = performance.now()
          const response = await fetch(path, {
            method, headers: { 'X-Workspace-Key': workspace, 'X-Acceptance-Client': 'authorization', ...(body !== undefined && { 'Content-Type': 'application/json' }), ...headers },
            body: payload, signal: AbortSignal.timeout(30_000),
          })
          const value = response.ok && response.status !== 204 ? await response.json() : null
          return { value, status: response.status, requestId: response.headers.get('x-request-id'), ms: performance.now() - start }
        }, { method, path, body, headers, attachment, workspace: seed.workspace })
        status.authorization.push({ name, status: result.status, requestId: result.requestId, ms: result.ms })
        assert.ok(result.status >= 200 && result.status < 300, `${name} returned ${result.status}`)
        assert.ok(check(result.value, result.status), `${name} did not return the expected result`)
        if (name === 'estimate edit') version = result.value.version
        if (name === 'triage refresh') {
          await sleep(850)
          await poll(async () => {
            const current = await (await probe('GET', `${issuePath}/suggestions`)).json()
            assert.ok(!current.failed, 'triage refresh failed in the background')
            if (current.pending || !current.suggestionsGeneratedAt || current.suggestionsGeneratedAt === generation) return false
            generation = current.suggestionsGeneratedAt
            return true
          })
          version = (await (await probe('GET', issuePath)).json()).version
        }
        if (path === '/api/realtime/presence' || path === '/api/recent' || path === agentTasksPath || name === 'triage suggestions') await sleep(850)
      }
      // Keep successive requests to the same route outside the trace matching window.
      if (attempt < 4) await sleep(800)
    }
  } finally {
    await context.close()
  }
}

async function network(page, context, profile) {
  if (!profile.fast3g) return
  const cdp = await context.newCDPSession(page)
  await cdp.send('Network.enable')
  await cdp.send('Network.emulateNetworkConditions', {
    offline: false, latency: 150, downloadThroughput: 1_500_000 / 8, uploadThroughput: 750_000 / 8, connectionType: 'cellular3g',
  })
}

async function signIn(page, meter, monitor, measured) {
  const email = page.locator('input[name="email"]')
  monitor.signingIn = true
  await meter.step('Open the sign-in form', { act: () => page.goto(`/login?returnTo=${encodeURIComponent(issues)}`, { waitUntil: 'commit', timeout }), done: visible(email), navigation: true })
  await email.fill(owner.email)
  await page.locator('input[name="password"]').fill(owner.password)
  let firstLanding
  await meter.step('Submit sign-in and open team Issues', {
    click: page.locator('form button.auth-primary'), feedback: visible(page.locator('.auth-spinner')),
    ...(measured && { firstUsable: 'cold' }),
    done: async () => {
      await gone(email)()
      await page.waitForURL(url => url.pathname === root || url.pathname.startsWith(`${root}/`) ||
        url.pathname === `/${seed.alternate}` || url.pathname.startsWith(`/${seed.alternate}/`), { timeout, waitUntil: 'commit' })
      firstLanding = new URL(page.url()).pathname
      if (firstLanding !== issues) {
        // An auth redirect can be transient while account bootstrap finishes.
        await page.waitForURL(url => url.pathname === issues, { timeout: 5000 }).catch(error => {
          if (error.name !== 'TimeoutError') throw error
        })
      }
      const landing = new URL(page.url()).pathname
      if (landing !== issues) throw new Error(`Sign-in returned to ${landing} instead of ${issues}`)
      await visible(issueRows(page))()
    },
  }).finally(() => { monitor.signingIn = false })
  assert.ok((await page.context().cookies()).some(cookie => cookie.name === 'flow_clone_session'), 'browser has no signed-in session')
  return firstLanding
}

async function cacheState(page) {
  return page.evaluate(async ({ workspace, workspaceId, teamID, viewerId }) => {
    const raw = localStorage.getItem(`flow:navigation:${viewerId}:${workspace}`)
    const navigation = raw && JSON.parse(raw)
    const names = await indexedDB.databases()
    const { name } = names.find(db => db.name?.startsWith('flow-ls:') && db.name.endsWith(`:${encodeURIComponent(workspaceId)}`)) ?? {}
    let meta, team
    if (name) ({ meta, team } = await new Promise((resolve, reject) => {
      const open = indexedDB.open(name)
      open.onerror = () => reject(open.error)
      open.onsuccess = () => {
        const db = open.result
        if (!db.objectStoreNames.contains('_meta') || !db.objectStoreNames.contains('team')) { db.close(); resolve({}); return }
        const tx = db.transaction(['_meta', 'team'], 'readonly')
        const a = tx.objectStore('_meta').get('workspace')
        const b = tx.objectStore('team').get(teamID)
        tx.oncomplete = () => { db.close(); resolve({ meta: a.result, team: b.result }) }
        tx.onerror = () => { db.close(); reject(tx.error) }
      }
    }))
    const navRow = navigation?.data?.teams?.find(row => row.id === teamID)
    const localStoreMarks = performance.getEntriesByType('mark').map(entry => entry.name).filter(name => name.startsWith('flow:local-store:'))
    return { navigationBytes: raw ? new TextEncoder().encode(raw).length : 0, revision: meta?.resume?.revision ?? null,
      checkpoint: Boolean(meta?.resume), indexedName: team?.name ?? null, navigationName: navRow?.name ?? null,
      name: team?.name ?? navRow?.name ?? null, localStoreMarks: [...new Set(localStoreMarks)] }
  }, { workspace: seed.workspace, workspaceId: seed.workspaceId, teamID: seed.teams[0].id, viewerId: seed.ownerId })
}

async function profileRun(profile, status, output, runId, primeWithSession) {
  const record = { ...profile, journeys: [], warm: {}, workload: null }
  status.scenarios.push(record)
  const settings = await (await probe('PATCH', '/api/account/settings', { language: profile.locale })).json()
  assert.equal(settings.language, profile.locale)
  const warm = await newContext(profile)
  const warmMonitor = watch(warm, origin.origin)
  const priming = await warm.newPage()
  const recordJourney = async journey => {
    record.journeys.push(journey)
    await writeJSON(join(output, 'browser.json'), status)
  }
  const observe = page => steps(warm, page, warmMonitor, output, profile.name, recordJourney, profile.mobile)
  const primeMeter = observe(priming)
  let load, cold, coldMonitor
  const prefix = `AC-${runId}-${profile.name}`
  try {
    await warm.tracing.start({ screenshots: false, snapshots: true, sources: false })
    await primeMeter.run('prime-browser-cache', async () => {
      if (primeWithSession) await warm.addCookies([{ name: 'flow_clone_session', value: token, url: origin.href, httpOnly: true }])
      else await signIn(priming, primeMeter, warmMonitor, false).catch(async error => {
        if (!(await warm.cookies()).some(cookie => cookie.name === 'flow_clone_session')) throw error
      })
      // The Issues route can populate IndexedDB before Documents measures the
      // navigation cache. A blocked issue list should not prevent that check.
      if (new URL(priming.url()).pathname !== issues) {
        try {
          await primeMeter.step('Open team Issues to prime the local store', {
            act: () => priming.goto(issues, { waitUntil: 'commit', timeout }), done: visible(issueRows(priming)), navigation: true,
          })
        } catch (error) { record.warm.primeIssuesError = error.message }
      }
      record.warm.issuePrime = await cacheState(priming)
      await priming.goto(documents, { waitUntil: 'commit', timeout })
      await visible(priming.getByRole('button', { name: /^(New document|新建文档)$/ }).filter({ visible: true }).first())()
      record.warm.before = await poll(async () => {
        const cache = await cacheState(priming)
        return (cache.checkpoint || cache.navigationBytes > 0) && cache.name && cache
      }, 45_000)
    })
    await priming.close()

    load = startLoad(seed, tokens, token, small, prefix)
    record.workload = load.results
    await poll(() => load.results.connected === load.results.streams, 20_000).catch(error => {
      record.workload.admissionError = error.message
    })

    cold = await newContext(profile)
    coldMonitor = watch(cold, origin.origin)
    const coldPage = await cold.newPage()
    await network(coldPage, cold, profile)
    const coldMeter = steps(cold, coldPage, coldMonitor, output, profile.name, recordJourney, profile.mobile)
    await cold.tracing.start({ screenshots: false, snapshots: true, sources: false })
    await coldMeter.run('cold-sign-in-and-workspace', async () => {
      try { await signIn(coldPage, coldMeter, coldMonitor, true) }
      finally {
        record.signInLanding = new URL(coldPage.url()).pathname
        record.language = await coldPage.locator('html').getAttribute('lang').catch(() => null)
      }
      assert.ok(record.language && profile.locale.startsWith(record.language), 'workspace language did not match the scenario')
    })
    if (record.signInLanding !== issues && !stopping) await coldMeter.run('cold-open-workspace', async () => {
      await coldMeter.step('Open team Issues after the sign-in redirect', {
        act: () => coldPage.goto(issues, { waitUntil: 'commit', timeout }), done: visible(issueRows(coldPage)),
        firstUsable: 'cold', navigation: true,
      })
    })

    const warmContext = record.warm.before ? warm : cold
    const monitor = warmContext === warm ? warmMonitor : coldMonitor
    if (warmContext === warm) {
      // End the cold run before changing the team for the stale reopen.
      await cold.tracing.stop()
      await cold.close()
      cold = undefined
    }

    // A separate authenticated connection changes the server after all warm
    // context tabs are closed. The real browser's storage can neither ingest
    // that change nor receive realtime events while it has zero pages.
    const newName = `${prefix} server change`
    const teamPath = `/api/workspaces/${seed.workspace}/teams/${seed.teams[0].id}`
    let edited = false
    if (record.warm.before) {
      try {
        const changed = await (await probe('PATCH', teamPath, { name: newName })).json()
        edited = changed.name === newName
        record.warm.serverName = changed.name
      } catch (error) { record.warm.editError = error.message }
    }
    const warmPage = warmContext === warm ? await warm.newPage() : coldPage
    if (warmContext === warm) await network(warmPage, warm, profile)
    const meter = warmContext === warm ? observe(warmPage) : coldMeter
    await meter.run('stale-reopen-and-create', async () => {
      const newDoc = warmPage.getByRole('button', { name: /^(New document|新建文档)$/ }).filter({ visible: true }).first()
      if (edited && warmContext === warm) {
        await warmPage.goto('/api/health', { waitUntil: 'domcontentloaded', timeout })
        record.warm.reopened = await cacheState(warmPage)
      }
      const requestStart = monitor.requests.length
      await meter.step('Reopen team Documents from the existing session', {
        act: () => warmPage.goto(documents, { waitUntil: 'commit', timeout }), done: visible(newDoc),
        firstUsable: record.warm.before ? 'warm' : 'cold', navigation: true,
      })
      const before = Date.now()
      const oldName = record.warm.before?.name
      record.warm.check = {
        bootstrapReadyBeforeClick: monitor.requests.slice(requestStart).some(item => item.status === 200 && item.path.endsWith('/bootstrap') &&
          !item.path.includes('/account/') && item.ms !== undefined && item.at + item.ms <= before),
        staleRowBeforeReopen: Boolean(edited && record.warm.reopened?.name === oldName && oldName !== newName),
        staleIndexedRowBeforeReopen: Boolean(edited && record.warm.reopened?.indexedName && record.warm.reopened.indexedName !== newName),
        staleNavigationRowBeforeReopen: Boolean(edited && record.warm.reopened?.navigationName && record.warm.reopened.navigationName !== newName),
        staleNameVisibleAtFirstUsable: Boolean(oldName && await warmPage.getByText(oldName, { exact: true }).filter({ visible: true }).first().isVisible()),
        localResumeMark: await warmPage.evaluate(() => performance.getEntriesByName('flow:local-store:resume').length),
      }
      const create = await meter.step('Immediately choose New document', {
        click: newDoc, done: visible(editor(warmPage)), write: { method: 'POST', path: '/api/documents', status: 201, unique: true },
        ...documentCanvasFeedback(warmPage),
      })
      assert.equal(create.teamIds.includes(seed.teams[0].id), true)
      assert.ok(record.warm.check.staleRowBeforeReopen, 'warm run lacks proof of a stale on-disk row')
    })
    if (record.warm.reopened?.checkpoint && !profile.fast3g) await meter.run('reopen-local-store-issues', async () => {
      await meter.step('Reopen team Issues with a retained IndexedDB checkpoint', {
        act: () => warmPage.goto(issues, { waitUntil: 'commit', timeout }), done: visible(issueRows(warmPage)), firstUsable: 'warm', navigation: true,
      })
      record.warm.issueReopened = await cacheState(warmPage)
    })
    if (edited) {
      try { await (await probe('PATCH', teamPath, { name: seed.teamNames[0] })).body?.cancel() }
      catch (error) { status.infrastructure.push(`restore generated team name: ${error.message}`) }
    }
    if (!stopping && !profile.fast3g) {
      record.documentBody = []
      await runJourneys({ page: warmPage, context: warmContext, seed, meter, probe, prefix, mobile: profile.mobile,
        bodyMetrics: record.documentBody, resourceSample: memorySample, resourceSamples: status.memory })
    }
    await warmContext.tracing.stop()
  } catch (error) {
    record.error = String(error.message).split('\n')[0]
  } finally {
    await finishProfile(load?.stop(), cold?.close(), warm.close())
    const writes = record.journeys.flatMap(journey => journey.actions.filter(action => action.write))
    record.writeP95Ms = p95(writes.map(action => action.completionMs).filter(Number.isFinite))
    record.writeFailures = writes.filter(action => action.completionMs === null).length
    record.consoleErrors = [...warmMonitor.errors, ...(coldMonitor?.errors ?? [])]
    record.requestProblems = [...warmMonitor.requests, ...(coldMonitor?.requests ?? [])].flatMap(request => {
      const problems = requestFailures(request)
      return problems.length ? [{ ...request, problems }] : []
    })
  }
}

const restoreGroups = []
async function groupsRun(profile, status, output, runId) {
  const started = performance.now()
  const record = { ...profile, name: 'groups', journeys: [], consoleErrors: [], requestProblems: [] }
  status.scenarios.push(record)
  const signedIn = async session => {
    const context = await newContext(profile)
    await context.addCookies([{ name: 'flow_clone_session', value: session, url: origin.href, httpOnly: true }])
    return context
  }
  try {
    for (const restore of restoreGroups.splice(0)) await restore()
    await (await probe('PATCH', '/api/account/settings', { language: profile.locale })).body?.cancel()
    for (const [name, journey] of Object.entries(groupJourneys)) {
      if (stopping) break
      const context = await signedIn(token)
      const injected = new WeakMap()
      const monitor = watch(context, origin.origin, injected)
      const page = await context.newPage()
      const meter = steps(context, page, monitor, output, record.name, result => record.journeys.push(result), false)
      const withMember = async check => {
        const peer = await signedIn(tokens[0])
        const other = watch(peer, origin.origin)
        try { await check(await peer.newPage()) }
        finally {
          await peer.close()
          monitor.errors.push(...other.errors)
          monitor.requests.push(...other.requests.map(item => ({ ...item, member: true })))
        }
      }
      try {
        await context.tracing.start({ screenshots: false, snapshots: true, sources: false })
        await meter.run(name, () => journey({ page, seed, root, probe, withMember, injected, runId, restoreGroups, step: meter.step }))
        await context.tracing.stop()
      } finally {
        await context.close()
        record.consoleErrors.push(...monitor.errors)
        for (const item of monitor.requests) {
          const problems = requestFailures(item)
          if (problems.length) record.requestProblems.push({ ...item, problems })
        }
        await writeJSON(join(output, 'browser.json'), status)
      }
    }
    assert.equal(record.journeys.length, Object.keys(groupJourneys).length, 'groups run interrupted')
    record.writeP95Ms = p95(record.journeys.flatMap(journey => journey.actions.filter(action => action.write).map(action => action.completionMs)).filter(Number.isFinite))
    record.elapsedMs = Math.round(performance.now() - started)
    assert.ok(record.elapsedMs < 360_000, 'groups exceeded six minutes')
  } catch (error) {
    record.error = String(error.message).split('\n')[0]
    console.error(record.error)
  }
}

const selectedProfiles = authorizationOnly ? [] : documentSaveOnly || groupsOnly ? profiles.slice(0, 1) : profiles
const run = groupsOnly ? groupsRun : documentSaveOnly ? documentSaveRun : profileRun
const repeatDir = join(output, 'repeat')
status.expectedScenarios = selectedProfiles.length
let second
try {
  if (authorizationOnly) await measureAuthorization()
  for (const profile of selectedProfiles) {
    if (stopping) break
    await run(profile, status, output, runId)
    await writeJSON(join(output, 'browser.json'), status)
  }
  const { repeat } = browserResult(status)
  if (repeat.length) {
    console.log('Repeating feedback profiles:', repeat.join(', '))
    await mkdir(repeatDir)
    second = { ...status, expectedScenarios: repeat.length, scenarios: [] }
    // The probe and three pairs of sign-ins use seven of eight logins per 15 minutes.
    // Reserve the eighth for cold sign-in if cache priming needs no new measurement.
    const primeWithSession = repeat.length === 1 && !status.scenarios.some(row =>
      row.journeys.some(j => j.name === 'prime-browser-cache' && j.actions.some(action => action.problems.length)))
    if (!primeWithSession && performance.now() < loginWindowEnd) {
      console.log('Waiting for the next sign-in window before repeating')
      await sleep(Math.ceil(loginWindowEnd - performance.now()), undefined, { signal: memoryController.signal })
    }
    for (const profile of selectedProfiles) {
      if (stopping || status.infrastructure.length) break
      if (!repeat.includes(groupsOnly ? 'groups' : profile.name)) continue
      await run(profile, second, repeatDir, `${runId}-repeat`, primeWithSession)
      await writeJSON(join(repeatDir, 'browser.json'), second)
    }
  }
} catch (error) {
  status.infrastructure.push(String(error.message).split('\n')[0])
} finally {
  stopping = true
  memoryController.abort()
  await browser.close()
  await memory
  await writeJSON(join(second ? repeatDir : output, 'browser.json'), second ?? status)
}

// The artifact expires. Keep the slowest reactions in the log, so a miss of
// the limit can be compared with other days.
const scenarios = status.scenarios.concat(second?.scenarios.map(row => ({ ...row, repeat: true })) ?? [])
for (const { name, journeys, repeat } of scenarios) {
  const slowest = journeys.flatMap(journey => journey.actions.filter(action => !action.navigation && Number.isFinite(action.feedbackMs))
    .map(action => ({ text: `${journey.name} / ${action.name} ${action.feedbackMs} ms`, ms: action.feedbackMs })))
    .sort((a, b) => b.ms - a.ms).slice(0, 8)
  console.log(`${name}${repeat ? '-repeat' : ''} slowest feedback: ${slowest.map(item => item.text).join(' | ')}`)
}

const summary = browserResult(status, second)
for (const line of summary.comparisons) console.log(line)
await writeJSON(join(output, 'browser-summary.json'), summary)
if (summary.failed) {
  const failed = scenarios.filter(scenario => summary.failures.includes(scenario.name))
  process.exitCode = 1
  if (status.infrastructure.length) console.error('infrastructure', JSON.stringify(status.infrastructure.slice(0, 5)))
  for (const { name, error, writeP95Ms, requestProblems = [], consoleErrors = [], workload, journeys } of failed) {
    console.error(name + ' failed', JSON.stringify({
      error, writeP95Ms, admissionError: workload?.admissionError, workloadFailures: workload?.failures?.slice(0, 5),
      requests: requestProblems.slice(0, 10).map(({ method, path, status, ms, problems }) => ({ method, path, status, ms, problems })),
      errors: consoleErrors.slice(0, 10).map(({ tab, path, message }) => ({ tab, path, message: message.slice(-200) })),
      journeys: journeys.filter(journey => journey.error || journey.errors.length || journey.actions.some(action => action.problems.length))
        .map(({ name, error, errors, actions }) => ({ name, error, errors: errors.slice(0, 5), actions: actions.filter(action => action.problems.length).map(({ name, problems }) => ({ name, problems })) })),
    }, null, 1))
  }
}
