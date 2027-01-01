import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { p95, writeJSON } from './observe.mjs'

const [mode, source, output, dialect] = process.argv.slice(2)
const read = async name => readFile(join(source, name), 'utf8').catch(error => {
  if (error.code !== 'ENOENT') throw error
  return ''
})
const jsonLines = text => {
  // A collector can still be appending its final batch when evidence is read.
  return text.slice(0, text.lastIndexOf('\n') + 1).trim().split('\n').filter(Boolean).map(line => JSON.parse(line))
}
const p50 = values => values.length ? values.toSorted((a, b) => a - b)[Math.ceil(values.length / 2) - 1] : null
const redact = value => String(value)
  .replace(/\b(https?|mysql|postgres(?:ql)?):\/\/[^\s"']+/gi, '$1://[address]')
  .replace(/\b[^\s:]+:[^\s@]+@tcp\([^)]*\)/g, '[database address]')
  .replace(/\b(?:[a-f0-9]{24,}|[A-Za-z0-9_-]{48,})\b/g, '[value]')
  .slice(0, 600)

function histogramUpperMs(histogram, q) {
  let count = 0
  for (const [index, bucket] of histogram.buckets.entries()) {
    if ((count += bucket) >= Math.ceil(histogram.count * q)) {
      return index < histogram.bounds.length ? histogram.bounds[index] * 1e3 : null
    }
  }
  return null
}

function serverExcerpt(text) {
  const relevant = []
  for (const line of text.trim().split('\n')) {
    if (!line) continue
    let row
    try { row = JSON.parse(line) } catch { relevant.push({ msg: redact(line) }); continue }
    if (row.level === 'WARN' || row.level === 'ERROR' || /bounded metadata|migration|listening|prepar|startup phase|startup ready|workspace store opened/.test(row.msg)) {
      const fields = Object.fromEntries(Object.entries(row).filter(([, value]) => typeof value === 'number' || typeof value === 'boolean'))
      for (const key of ['reason', 'cause', 'collection', 'action', 'route', 'phase', 'stages']) {
        if (typeof row[key] === 'string') fields[key] = redact(row[key])
      }
      relevant.push({ ...fields, time: row.time, level: row.level, msg: redact(row.msg),
        ...(typeof row.error === 'string' && { error: redact(row.error) }), request_id: row.request_id })
    }
  }
  // Keep startup state and the latest warnings without persisting raw logs.
  return relevant.length > 60 ? [...relevant.slice(0, 10), ...relevant.slice(-50)] : relevant
}

if (mode === 'seed') {
  await writeJSON(join(output, `seed-${dialect}.failure.json`), serverExcerpt(await read('seed.log')))
} else if (mode === 'startup') {
  const state = JSON.parse(await read('state.json') || '{}')
  const requests = jsonLines(await read('gateway.jsonl'))
  await writeJSON(join(output, 'startup.failure.json'), {
    exitCode: state.ExitCode, oomKilled: state.OOMKilled,
    healthResponses: requests.filter(row => row.path === '/api/health').map(({ status, ms }) => ({ status, ms })),
    server: serverExcerpt(await read('server.log')),
  })
} else if (mode === 'readiness') {
  const started = Date.parse(dialect)
  const requests = jsonLines(await read('gateway.jsonl')).filter(row => row.at >= started)
  const server = serverExcerpt(await read('server.log'))
  const first = path => requests.find(row => row.path === path && row.status === 200)
  const firstLive = first('/api/live')
  const firstReady = first('/api/health')
  const warming = requests.filter(row => !firstReady || row.at < firstReady.at)
  const startupMetrics = jsonLines(await read('stage.jsonl')).filter(row => row.kind === 'startup-metric' && row.at >= started)
  const latest = new Map(startupMetrics.map(({ name, fields, value }) => [`${name}:${fields['flow.kind'] ?? ''}`, value]))
  const listener = server.find(row => row.msg === 'startup phase finished' && row.phase === 'listener')
  const bindAt = listener ? Date.parse(listener.time) : Infinity
  const report = {
    listenerMs: listener?.elapsed_ms ?? null,
    firstLivenessMs: firstLive ? firstLive.at + firstLive.firstByteMs - started : null,
    firstReadinessMs: firstReady ? firstReady.at + firstReady.firstByteMs - started : null,
    startup502s: warming.filter(row => row.status === 502).length,
    readiness502s: warming.filter(row => row.path === '/api/health' && row.status === 502).length,
    afterBind502s: listener ? warming.filter(row => row.at >= bindAt && row.status === 502).length : null,
    afterLiveness502s: firstLive ? warming.filter(row => row.at >= firstLive.at && row.status === 502).length : null,
    readiness503s: warming.filter(row => row.path === '/api/health' && row.status === 503).length,
    readiness503sWithoutRetry: warming.filter(row => row.path === '/api/health' && row.status === 503 && !(Number(row.retryAfter) > 0)).length,
    warmingAPI: warming.filter(row => row.path === '/api/account/bootstrap')
      .map(({ status, ms, retryAfter }) => ({ status, ms, retryAfter })),
    firstBootstrap: requests.filter(row => row.client === 'startup-bootstrap')
      .map(({ status, ms, firstByteMs }) => ({ status, ms, firstByteMs })),
    startupMetrics: Object.fromEntries(latest),
    server,
  }
  await writeJSON(join(output, 'readiness.json'), report)
  if (report.afterBind502s > 0 || report.afterLiveness502s > 0 || report.readiness503sWithoutRetry > 0) {
    console.error('Unexpected gateway 502 after bind or readiness 503 without Retry-After')
    process.exitCode = 1
  }
} else if (mode === 'directories') {
  const [accessText, stageText, serverText, stateText] = await Promise.all([
    read('gateway.jsonl'), read('stage.jsonl'), read('server.log'), read('state.json'),
  ])
  const access = jsonLines(accessText)
  const health = access.filter(row => row.path === '/api/health')
  const started = Date.parse(JSON.parse(stateText || '{}').StartedAt)
  const firstHealthy = health.find(row => row.status === 200)
  const records = jsonLines(stageText).filter(row => row.kind === 'span')
  const refusals = new Map()
  for (const line of serverText.split('\n').filter(line => line.startsWith('{'))) {
    const row = JSON.parse(line)
    if (row.request_id && typeof row.cause === 'string') refusals.set(row.request_id, redact(row.cause))
  }
  const routes = {}
  for (const route of ['/api/teams', '/api/users', '/api/workflow-states', '/api/issue-labels']) {
    const requests = access.filter(row => row.path === route && row.client.startsWith('directory-'))
    const traceIDs = new Set(records.filter(row => row.root && row.fields['http.route'] === route && row.fields['flow.method'] === 'GET').map(row => row.id))
    const stages = {}
    for (const row of records) {
      if (row.root || !traceIDs.has(row.id)) continue
      stages[row.name] ??= { time: [], rows: [] }
      stages[row.name].time.push((row.fields['flow.stage.total_us'] ?? row.durationMs * 1000) / 1000)
      if (Number.isInteger(row.fields['flow.directory.rows_examined'])) stages[row.name].rows.push(row.fields['flow.directory.rows_examined'])
    }
    routes[route] = {
      requests: requests.length, traceCount: traceIDs.size, p95Ms: p95(requests.map(row => row.ms)),
      statuses: {}, refusalCauses: {},
      stages: Object.fromEntries(Object.entries(stages).map(([name, { time, rows }]) => [name, {
        samples: time.length, p50Ms: p50(time), p95Ms: p95(time), rowsP95: p95(rows),
      }])),
    }
    for (const row of requests) {
      const { statuses, refusalCauses } = routes[route]
      statuses[row.status] = (statuses[row.status] ?? 0) + 1
      if (row.status === 503) {
        const cause = refusals.get(row.requestId) ?? 'unobserved'
        refusalCauses[cause] = (refusalCauses[cause] ?? 0) + 1
      }
    }
  }
  await writeJSON(join(output, 'directory-evidence.json'), {
    startupMs: firstHealthy && Number.isFinite(started) ? firstHealthy.at + firstHealthy.ms - started : null,
    health502s: health.filter(row => row.status === 502).length,
    server: serverExcerpt(serverText), routes,
  })
} else if (mode === 'summarize' || mode === 'summarize-budget') {
  const [accessText, stageText, serverText, browserText] = await Promise.all([
    read('gateway.jsonl'), read('stage.jsonl'), read('server.log'),
    readFile(join(output, 'browser.json'), 'utf8').catch(error => { if (error.code !== 'ENOENT') throw error; return '' }),
  ])
  const records = jsonLines(stageText)
  const traces = records.filter(row => row.kind === 'span' && row.root && row.name !== 'Background job' && row.fields['http.route'])
  const spans = new Map()
  for (const row of records) {
    if (row.kind !== 'span' || row.root) continue
    if (!spans.has(row.id)) spans.set(row.id, [])
    spans.get(row.id).push({ name: row.name, durationMs: row.durationMs, ...row.fields })
  }
  const stageMs = (stages, name) => {
    const matches = stages?.filter(span => span.name === name)
    return matches?.length ? matches.reduce((total, span) => {
      // The span interval is the longest occurrence, while the attribute
      // includes all occurrences (for example, presence target and roster checks).
      const totalUs = span['flow.stage.total_us']
      return total + (typeof totalUs === 'number' ? totalUs / 1e3 : span.durationMs)
    }, 0) : null
  }
  const authorizationMs = id => stageMs(spans.get(id), 'authorization')
  const triageJobs = records.filter(row => row.kind === 'span' && row.root && row.name === 'Background job' && row.fields['flow.kind'] === 'triage')
    .map(row => {
      const stages = spans.get(row.id)
      return { durationMs: row.durationMs, candidateMs: stageMs(stages, 'triage.candidates'),
        providerMs: stageMs(stages, 'triage.provider'), writeMs: stageMs(stages, 'triage.write') }
    })
  const rss = records.filter(row => row.kind === 'rss' && row.bytes > 0).sort((a, b) => a.at - b.at)
  const nearestRSS = at => rss.findLast(row => row.at <= at) ?? null
  const stage = row => ({ ...row, durationMs: row.end - row.at, rssSample: nearestRSS(row.end), stages: spans.get(row.id) ?? [] })
  const workspaceDecode = row => spans.get(row.id)?.find(({ name }) => name === 'workspace.image.decode')
  const builtImage = row => row.fields['flow.bootstrap.image.build'] === 'built' && row.fields['flow.bootstrap.image.decode_us'] > 0
  // Scopes that decode only the bootstrap projection's collections:
  // bootstrap_stripped is the same collections without project descriptions
  // and document bodies (the paged bootstrap's image). Any other built scope,
  // workspace or one this list does not know, counts as a full decode.
  const bootstrapImage = row => builtImage(row) && ['bootstrap', 'bootstrap_stripped'].includes(row.fields['flow.bootstrap.image.scope'])
  const fullWorkspaceDecode = row => workspaceDecode(row) || (builtImage(row) && !bootstrapImage(row))
  const routes = new Map()
  const images = []
  const fullWorkspaceDecodes = traces.filter(fullWorkspaceDecode)
  const bootstrapImageBuilds = traces.filter(bootstrapImage)
  for (const row of traces) {
    const route = row.fields['http.route']
    if (!routes.has(route)) routes.set(route, [])
    routes.get(route).push(row)
    if (row.fields['flow.bootstrap.image.lookup']) images.push(row)
  }

  const access = jsonLines(accessText)
  const requests = access.filter(row => row.path !== '/api/health')
  const saveRequests = requests.filter(row => row.method === 'PATCH' && /^\/api\/documents\/[^/]+$/.test(row.path))
  const saveTraces = traces.filter(row => row.fields['flow.method'] === 'PATCH' && row.fields['http.route'] === '/api/documents/{id}')
  const saveTimes = saveTraces.filter(row => row.fields['flow.status'] === '2xx').map(row => row.durationMs).sort((a, b) => a - b)
  const expectedAnonymous = row => row.method === 'GET' && ['/api/auth/session', '/api/account/bootstrap'].includes(row.path) && row.status === 401 && !row.hasSession
  const badHTTP = requests.filter(row => row.status >= 400 && row.status !== 499 && !expectedAnonymous(row))
  const requestLogs = new Map()
  const slowDocumentSaves = []
  for (const line of serverText.trim().split('\n')) {
    if (!line.startsWith('{')) continue
    const row = JSON.parse(line)
    if (row.request_id && typeof row.duration_ms === 'number' && row.msg === 'http request') {
      requestLogs.set(row.request_id, { msg: row.msg, route: row.route, duration_ms: row.duration_ms })
    }
    if (row.msg === 'slow workspace mutation' && row.route === 'PATCH /api/documents/{id}') {
      slowDocumentSaves.push({ requestId: row.request_id, totalMs: row.total_ms, lockHeldMs: row.lock_held_ms, path: row.path,
        reasons: [...(row.stages ?? '').matchAll(/\bfallback:([a-z-]+)=/g)].map(match => match[1]) })
    }
  }
  const loggedFallbackAttempts = {}
  for (const save of slowDocumentSaves) {
    for (const reason of save.reasons) loggedFallbackAttempts[reason] = (loggedFallbackAttempts[reason] ?? 0) + 1
  }
  const latestDocumentMetrics = new Map()
  for (const row of records) {
    if (row.kind !== 'document-fallback' && row.kind !== 'document-lock') continue
    const key = `${row.kind}:${row.fields['flow.kind']}:${row.fields['flow.status'] ?? ''}`
    if ((latestDocumentMetrics.get(key)?.at ?? -1) <= row.at) latestDocumentMetrics.set(key, row)
  }
  const slow = requests.filter(row => !row.stream ? row.ms > 10_000 : row.firstByteMs > 10_000)
  const routePatterns = [...routes].map(([route, rows]) => ({ rows, pattern: new RegExp(`^${route.replace(/\{[^}]+\}/g, '[^/]+')}$`) }))
  const correlate = (request, authorizationProbe = false) => {
    const candidates = routePatterns.flatMap(({ rows, pattern }) => pattern.test(request.path) ? rows.filter(row =>
      row.fields['flow.method'] === request.method &&
        (!authorizationProbe || authorizationMs(row.id) !== null) &&
        row.at >= request.at - 50 && row.at <= request.at + 500 &&
        Math.abs(row.end - (request.at + request.ms)) <= 750) : [])
    return { ...request, log: requestLogs.get(request.requestId), traceCandidates: candidates.map(row => row.id),
      ...(candidates.length === 1 && { candidateStage: stage(candidates[0]) }) }
  }
  const accessByID = new Map(requests.filter(row => row.requestId).map(row => [row.requestId, row]))
  const browser = browserText ? JSON.parse(browserText) : null
  const browserSummary = browser?.expectedScenarios !== undefined
    ? JSON.parse(await readFile(join(output, 'browser-summary.json'), 'utf8').catch(() => 'null')) : undefined
  if (browserSummary?.repeated.length) {
    const repeated = JSON.parse(await readFile(join(output, 'repeat/browser.json'), 'utf8'))
    for (const scenario of repeated.scenarios) browser.scenarios.push({ ...scenario, name: scenario.name + '-repeat' })
  }
  const bodyAck = records.filter(row => row.kind === 'document-body-ack' && row.count > 0)
    .reduce((latest, row) => !latest || latest.at <= row.at ? row : latest, null)
  const authorization = browser?.authorization?.map(sample => {
    const request = accessByID.get(sample.requestId)
    const match = request ? correlate(request, true) : null
    const stages = match?.candidateStage?.stages ?? []
    return { ...sample, authorizationMs: stageMs(stages, 'authorization'), authenticationMs: stageMs(stages, 'authentication'), stages }
  })
  const journeyWrites = browser?.scenarios.flatMap(scenario => scenario.journeys.flatMap(journey =>
    journey.actions.filter(action => action.write).map(action => ({ scenario: scenario.name, journey: journey.name, action: action.name,
      feedbackMs: action.feedbackMs, completionMs: action.completionMs,
      requests: action.writeRequests.map(request => {
        const access = accessByID.get(request.requestId)
        return access ? correlate(access) : { ...request, log: requestLogs.get(request.requestId) }
      }),
    })))) ?? []
  const byDuration = (a, b) => b.ms - a.ms
  const errorCounts = {}
  for (const row of badHTTP) {
    const key = `${row.status} ${row.method} ${row.path}`
    errorCounts[key] = (errorCounts[key] ?? 0) + 1
  }
  const server = serverExcerpt(serverText)
  const bootstrapReadStages = new Set(['metadata.read.queue', 'metadata.read.service', 'bootstrap.read', 'bootstrap.prepare'])
  const telemetryGaps = []
  if (!traces.length) telemetryGaps.push('no HTTP route traces received')
  if (!rss.length) telemetryGaps.push('no process RSS gauge received')
  if (requests.some(row => row.path === '/api/issue-records/bootstrap') && !images.length) {
    telemetryGaps.push('no bootstrap image stage received')
  }
  if (browser?.scenarios?.some(scenario => scenario.documentBody?.transport === 'websocket') && !bodyAck) {
    telemetryGaps.push('no document body WebSocket acknowledgement histogram received')
  }
  await writeJSON(join(output, 'server-evidence.json'), {
    processRSSPeakBytes: rss.length ? Math.max(...rss.map(row => row.bytes)) : null,
    rss, traceCount: traces.length, telemetryGaps, requests: requests.length,
    badHTTPCount: badHTTP.length, errorCounts, over10Seconds: slow.length,
    cancelledByClient: requests.filter(row => row.status === 499).length,
    badHTTP: badHTTP.sort(byDuration).slice(0, 40).map(correlate),
    slow: slow.sort(byDuration).slice(0, 30).map(correlate),
    server,
    documentSaves: {
      serverSamples: saveTimes.length, serverP50Ms: saveTimes[Math.ceil(saveTimes.length / 2) - 1] ?? null, serverP95Ms: p95(saveTimes),
      socketAck: bodyAck && { samples: bodyAck.count, p50UpperMs: histogramUpperMs(bodyAck, .5), p95UpperMs: histogramUpperMs(bodyAck, .95) },
      responses: Object.fromEntries([...new Set(saveRequests.map(row => row.status))].map(status => [status, saveRequests.filter(row => row.status === status).length])),
      loggedFallbackRequests: slowDocumentSaves.filter(save => save.reasons.length).length,
      loggedFallbackAttempts,
      loggedScopedRequests: slowDocumentSaves.filter(save => save.path === 'scoped').length,
      observedWorkspaceDecodes: saveTraces.filter(fullWorkspaceDecode).length,
      maxLoggedWorkspaceLockMs: slowDocumentSaves.length ? Math.max(...slowDocumentSaves.map(save => save.lockHeldMs)) : null,
      lockSamples: slowDocumentSaves, metrics: [...latestDocumentMetrics.values()],
    },
    routeTimings: Object.fromEntries([...routes].sort().map(([route, rows]) => [route, {
      requests: rows.length, p95Ms: p95(rows.map(row => row.end - row.at)),
    }])),
    requestStages: traces.map(({ id, at, end, fields }) => ({
      traceId: id, method: fields['flow.method'], route: fields['http.route'], at, durationMs: end - at,
      authorizationMs: authorizationMs(id),
      rssSample: nearestRSS(end),
      imageBuild: fields['flow.bootstrap.image.build'] ?? null,
      estimatedImageBytes: fields['flow.bootstrap.image.bytes'] ?? null,
      imageDecodeUs: fields['flow.bootstrap.image.decode_us'] ?? null,
      imageBuildScope: fields['flow.bootstrap.image.scope'] ?? null,
      imageBuildCause: fields['flow.bootstrap.image.cause'] ?? null,
      workspaceImageDecode: workspaceDecode({ id }) ?? null,
      ...(mode === 'summarize-budget' && fields['http.route'] === '/api/issue-records/bootstrap' && {
        readStages: spans.get(id)?.filter(({ name }) => bootstrapReadStages.has(name)) ?? [],
      }),
    })),
    bootstrapSamples: images.length,
    bootstrapImageBuildCount: bootstrapImageBuilds.length,
    bootstrapImageBuildScopes: Object.fromEntries(['bootstrap', 'bootstrap_stripped'].map(scope =>
      [scope, bootstrapImageBuilds.filter(row => row.fields['flow.bootstrap.image.scope'] === scope).length])),
    fullWorkspaceDecodeCount: fullWorkspaceDecodes.length,
    fullWorkspaceDecodes: fullWorkspaceDecodes.slice(0, 20).map(stage),
    browserSummary, journeyWrites,
    authorization,
    triageJobs,
    stageEvents: records.filter(row => row.kind === 'log' && row.name === 'flow.request.slow').slice(-30),
    limitations: [
      'OTLP spans do not export the gateway request ID. Route, method and timing matches are candidates.',
      'RSS is process-wide and sampled. The bootstrap image byte metric is an estimated image size, not a universal decoder byte counter.',
      'A request with no image stage has unknown decode volume.',
    ],
  })
  if (mode === 'summarize' && (browserSummary?.failed || badHTTP.length || slow.length || fullWorkspaceDecodes.length || telemetryGaps.length ||
    authorization?.some(sample => sample.authorizationMs === null))) process.exitCode = 1
} else {
  throw new Error('unknown evidence mode')
}
