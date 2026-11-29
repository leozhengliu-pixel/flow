// Node 24+. Pass a built server, its mode, and an empty scratch directory.
import { execFileSync, spawn } from 'node:child_process'
import { createHash } from 'node:crypto'
import { once } from 'node:events'
import { closeSync, existsSync, mkdtempSync, openSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs'
import { createRequire, registerHooks } from 'node:module'
import { createServer } from 'node:net'
import { join, resolve } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { gzipSync } from 'node:zlib'
import { DatabaseSync } from 'node:sqlite'

const webRequire = createRequire(new URL('../web/package.json', import.meta.url))
const { Doc, XmlElement, XmlText, applyUpdate, encodeStateAsUpdate, encodeStateVector } = webRequire('yjs')
const sdkRoot = new URL('../sdk/typescript/src/', import.meta.url).href
const sdkHook = registerHooks({
  resolve(specifier, context, nextResolve) {
    if (context.parentURL?.startsWith(sdkRoot) && specifier.startsWith('./') && specifier.endsWith('.js')) {
      return nextResolve(specifier.slice(0, -3) + '.ts', context)
    }
    return nextResolve(specifier, context)
  },
})
const { FlowClient } = await import('../sdk/typescript/src/client.ts')
sdkHook.deregister()
const [binary, mode, scratch, port = '43278', count = '5', sizes = '50000,3000000,24000000'] = process.argv.slice(2)
const workMiB = Number(process.env.FLOW_METADATA_WORK_BYTES ?? 3072 * 2 ** 20) / 2 ** 20
const checkCrash = process.env.DOCUMENT_PERF_CHECK_CRASH === 'true'
const parallelDocuments = process.env.DOCUMENT_PERF_TWO_DOCUMENTS === 'true'
const existingDocument = process.env.DOCUMENT_PERF_EXISTING_DOCUMENT === 'true'
const checkpoints = mode === 'after' && process.env.DOCUMENT_PERF_CHECKPOINTS !== 'false'
const logLevel = process.env.FLOW_LOG_LEVEL ?? (process.env.DOCUMENT_PERF_PHASES === 'true' ? 'debug' : 'info')
if (!binary || !['before', 'after'].includes(mode) || !scratch || !Number.isInteger(+count) || +count < 1 ||
    !Number.isInteger(+port) || +port < 1 || +port > 65535) {
  throw new Error('usage: node --experimental-transform-types scripts/bench-document-perf.mjs SERVER before|after SCRATCH [PORT] [SAMPLES] [SIZES]')
}

const percentile = (values, p) => values.length ? [...values].sort((a, b) => a - b)[Math.ceil(values.length * p) - 1] : NaN
const rounded = value => Math.round(value * 10) / 10
const baseURL = `http://127.0.0.1:${port}`
const workspace = 'doc-perf'
const headers = { 'Content-Type': 'application/json', 'X-Workspace-Key': workspace, 'X-Client-ID': 'doc-perf-bench' }
const diagnosticMessages = new Set([
  'Workspace snapshot is busy; retry later',
  'The server cannot take on this change right now; it was not saved',
  'Database is temporarily unavailable',
  'Could not search documents',
])

async function request(method, path, body, extraHeaders) {
  const start = performance.now()
  const requestHeaders = path === '/api/health' || path === '/api/workspaces' ? { 'Content-Type': 'application/json' } : headers
  const response = await fetch(baseURL + path, { method, headers: { ...requestHeaders, ...extraHeaders }, body, signal: AbortSignal.timeout(180_000) })
  const raw = await response.text()
  if (!response.ok) {
    const error = new Error(`${method} ${path}: HTTP ${response.status}`)
    error.status = response.status
    if (raw.length < 2048) {
      try {
        const parsed = JSON.parse(raw)
        const message = parsed.error?.message ?? parsed.message ?? parsed.error
        if (diagnosticMessages.has(message)) error.detail = message
      } catch { /* The response did not contain a JSON API error. */ }
    }
    const retryAfter = response.headers.get('Retry-After')
    if (/^\d{1,4}$/.test(retryAfter ?? '')) error.retryAfter = Number(retryAfter)
    throw error
  }
  return { ms: performance.now() - start, raw }
}

function logReadDiagnostics(dir) {
  const events = []
  for (const line of readFileSync(join(dir, 'server.log'), 'utf8').split('\n')) {
    const request = line.match(/route="((?:GET |PATCH )\/api\/(?:documents(?:\/\{id\})?(?:\/checkpoint)?|search))"/)
    const duration = line.match(/\bduration_ms=([0-9.]+)/)
    if (request && duration) events.push({ route: request[1], ms: rounded(Number(duration[1])) })
    else if (line.includes('document checkpoint fold deferred')) {
      const phase = line.match(/(?:replay document checkpoint|merge document checkpoint state|install document checkpoint):/)?.[0]
      const cause = line.match(/(?:metadata process work budget exceeded|context deadline exceeded|database (?:write busy|is locked)|bounded metadata coverage is incomplete)/)?.[0]
      events.push({ foldDeferred: true, phase, cause })
    } else if (/msg="sync records (?:busy|unavailable)"/.test(line)) {
      const cause = line.match(/\bcause=([a-z_]{1,40})(?: |$)/)?.[1]
      if (cause) events.push({ syncRead: cause })
    } else if (line.includes('msg="slow workspace mutation" event=document.updated')) {
      const stages = line.match(/\bstages="([a-z_:0-9= -]+)"/)?.[1]
      if (stages) events.push({ writeStages: stages })
    }
  }
  return events.slice(-28)
}

function foldPhases(dir) {
  return readFileSync(join(dir, 'server.log'), 'utf8').split('\n')
    .filter(line => line.includes('msg="document checkpoint fold"'))
    .map(line => Object.fromEntries([...line.matchAll(/\b(edits|\w+_ms)=([\d.]+)\b/g)]
      .map(([, name, value]) => [name, rounded(Number(value))])))
}

function sampleRSS(child, interval = 25) {
  const start = processStats(child.pid)
  let peak = start.rss
  const timer = setInterval(() => {
    if (child.exitCode === null && child.signalCode === null) peak = Math.max(peak, processStats(child.pid).rss)
  }, interval)
  return () => {
    clearInterval(timer)
    if (child.exitCode === null && child.signalCode === null) peak = Math.max(peak, processStats(child.pid).rss)
    return { startRSSMiB: rounded(start.rss / (1 << 20)), peakRSSMiB: rounded(peak / (1 << 20)),
      deltaRSSMiB: rounded((peak - start.rss) / (1 << 20)) }
  }
}

function processStats(pid) {
  const [cpu, rss] = execFileSync('ps', ['-p', String(pid), '-o', 'time=', '-o', 'rss='], { encoding: 'utf8' }).trim().split(/\s+/)
  if (cpu === undefined || rss === undefined) throw new Error('server exited during measurement')
  return { cpu: cpu.split(/[:-]/).reduce((sum, value) => sum * 60 + Number(value), 0), rss: Number(rss) * 1024 }
}

function walSize(db) {
  const path = `${db}-wal`
  return existsSync(path) ? statSync(path).size : 0
}

function truncateWAL(db) {
  const sql = new DatabaseSync(db)
  try { sql.exec('PRAGMA busy_timeout=5000; PRAGMA wal_checkpoint(TRUNCATE)') } finally { sql.close() }
}

async function joinDocument(doc) {
  const start = performance.now()
  const socket = new WebSocket(`${baseURL.replace('http:', 'ws:')}/api/realtime/socket?workspace=${workspace}&clientId=doc-perf-bench`)
  try {
    return await new Promise((resolve, reject) => {
      const timeout = setTimeout(() => reject(new Error('socket join timed out')), 15_000)
      const fail = () => { clearTimeout(timeout); reject(new Error('socket join closed')) }
      socket.addEventListener('error', fail, { once: true })
      socket.addEventListener('close', fail, { once: true })
      socket.addEventListener('open', () => socket.send(JSON.stringify({
        type: 'document.join', documentId: doc.collaborationId || doc.id,
        ...(checkpoints ? { knownContentVersion: doc.contentVersion } : {}),
      })), { once: true })
      socket.addEventListener('message', event => {
        if (typeof event.data !== 'string') return
        const msg = JSON.parse(event.data)
        if (msg.type === 'error') { clearTimeout(timeout); reject(new Error(msg.message)) }
        if (msg.type === 'document.sync' && !msg.more) {
          clearTimeout(timeout)
          resolve(performance.now() - start)
        }
      })
    })
  } finally {
    socket.close()
  }
}

async function run(size) {
  const probe = createServer()
  probe.listen(Number(port), '127.0.0.1')
  await once(probe, 'listening')
  await new Promise((resolve, reject) => probe.close(error => error ? reject(error) : resolve()))

  const dir = mkdtempSync(join(resolve(scratch), `${mode}-${size}-`))
  const db = join(dir, 'flow.db')
  const file = join(dir, 'config.yaml')
  function startServer(acceptCheckpoints = checkpoints) {
    writeFileSync(file, `server:\n  documents:\n    requestBodyMaxBytes: 134217728\n${acceptCheckpoints ? '    checkpoints: true\n' : ''}`)
    const log = openSync(join(dir, 'server.log'), 'a')
    try {
      return spawn(resolve(binary), [], {
        cwd: dir,
        stdio: ['ignore', log, log],
        env: {
          ...process.env, GOMAXPROCS: '2', FLOW_AUTH_DISABLED: 'true',
          FLOW_DATABASE_DRIVER: 'sqlite', FLOW_DATABASE_PATH: db, FLOW_HTTP_ADDR: `127.0.0.1:${port}`,
          FLOW_CONFIG_FILE: file, FLOW_RECORD_HYDRATION: 'on', FLOW_RECORD_JOURNAL: 'on',
          FLOW_METADATA_CATALOG: 'on', FLOW_BOUNDED_METADATA: 'on', FLOW_SYNC_V2: 'on',
          FLOW_LOG_LEVEL: logLevel,
          FLOW_METADATA_WORK_BYTES: `${workMiB * 2 ** 20}`, FLOW_WORKSPACE_STATE_MAX_BYTES: `${512 << 20}`,
          FLOW_DATABASE_MAX_TRANSACTION_BYTES: `${1024 << 20}`,
        },
      })
    } finally {
      closeSync(log)
    }
  }
  let child = startServer(checkpoints && !existingDocument)
  const waitForServer = async () => {
    for (let i = 0; ; i++) {
      try { await request('GET', '/api/health'); return } catch (error) {
        if (child.exitCode !== null || child.signalCode !== null || i === 239) throw new Error(`startup failed (${dir}): ${error.message}`)
        await sleep(250)
      }
    }
  }
  let peak = 0
  let sample
  try {
    await waitForServer()
    await request('POST', '/api/workspaces', JSON.stringify({ name: 'Doc Perf', urlKey: workspace, region: 'us', tutorial: false }))
    // Build the same three projections as a Tiptap paragraph and use real
    // V1 updates for a one-character edit. Persistence timing excludes the
    // cost of generating the browser payload.
    const text = 'document perf benchmark sample text '.repeat(Math.ceil(size / 35)).slice(0, size)
    const contentData = text => ({ content: [{ content: [{ text, type: 'text' }], type: 'paragraph' }], type: 'doc' })
    const ydoc = new Doc()
    const paragraph = new XmlElement('paragraph')
    const ytext = new XmlText()
    ydoc.getXmlFragment('prosemirror').insert(0, [paragraph])
    paragraph.insert(0, [ytext])
    ytext.insert(0, text)
    const contentState = () => Buffer.from(encodeStateAsUpdate(ydoc)).toString('base64')
    const seed = title => request('POST', '/api/documents', JSON.stringify({
      title, content: text, contentData: contentData(text), contentState: contentState(),
    }))
    const seeded = await seed('Document performance')
    let doc = JSON.parse(seeded.raw)
    const peerID = parallelDocuments && checkpoints && size >= 1_000_000
      ? JSON.parse((await seed('Second document performance')).raw).id : undefined
    if (existingDocument && checkpoints) {
      const stopped = once(child, 'exit')
      child.kill('SIGTERM')
      await stopped
      child = startServer()
      await waitForServer()
    }
    const peer = peerID ? JSON.parse((await request('GET', `/api/documents/${peerID}?history=summary&checkpoint=latest`)).raw) : undefined
    const path = `/api/documents/${doc.id}`
    const read = `${path}?history=summary`
    const editorRead = checkpoints ? `${read}&checkpoint=latest` : read
    // Warm both code paths and establish the browser's authoritative base.
    const cold = await request('GET', editorRead)
    doc = JSON.parse(cold.raw)
    if (doc.content.length !== size) throw new Error('fixture length mismatch')
    const initialJoin = await joinDocument(doc).then(rounded).catch(error => error.message)
    const saves = [], written = [], refusals = []
    const startCPU = processStats(child.pid).cpu
    let endCPU = startCPU
    sample = setInterval(() => {
      if (child.exitCode === null && child.signalCode === null) peak = Math.max(peak, processStats(child.pid).rss)
    }, 125)
    let receipt, peerReceipt
    const staged = []
    for (let edit = 0; edit < +count; edit++) {
      const tail = String.fromCharCode(65 + edit % 26)
      const previous = edit === 0 ? text : text.slice(0, -1) + String.fromCharCode(65 + (edit - 1) % 26)
      const next = text.slice(0, -1) + tail
      const vector = encodeStateVector(ydoc)
      ydoc.transact(() => {
        ytext.delete(size - 1, 1)
        ytext.insert(size - 1, tail)
      })
      const data = JSON.stringify(contentData(previous))
      const input = checkpoints && size >= 1_000_000
        ? {
            expectedVersion: doc.version, expectedContentVersion: doc.contentVersion,
            snapshotDelta: {
              parentReceipt: receipt,
              content: { offset: size - 1, delete: 1, insert: tail },
              data: { offset: data.indexOf(previous) + size - 1, delete: 1, insert: tail },
              dataBase: createHash('sha256').update(data).digest('hex'),
              stateUpdate: Buffer.from(encodeStateAsUpdate(ydoc, vector)).toString('base64'),
            },
          }
        : { content: next, contentData: contentData(next), contentState: contentState(), expectedContentVersion: doc.contentVersion }
      const payload = JSON.stringify(input)
      truncateWAL(db)
      const start = walSize(db)
      let result
      try {
        result = await request('PATCH', 'snapshotDelta' in input ? `${path}/checkpoint` : read, payload)
      } catch (error) {
        if (!error.status) throw error
        refusals.push(error.status)
        break
      }
      const saved = JSON.parse(result.raw)
      if ('snapshotDelta' in input) {
        if (!saved.receipt) throw new Error('server did not acknowledge checkpoint')
        receipt = saved.receipt
        staged.push(input.snapshotDelta)
      } else {
        doc = saved
      }
      saves.push(result.ms)
      written.push(Math.max(0, walSize(db) - start))
      endCPU = processStats(child.pid).cpu
    }
    const saveCPU = endCPU - startCPU
    const savePeakRSS = Math.max(peak, processStats(child.pid).rss)
    const readErrors = []
    const endpointError = (name, error) => {
      const status = typeof error.status === 'number' && error.status > 0 ? `HTTP ${error.status}` : error.name
      readErrors.push({ name, status, detail: error.detail, retryAfter: error.retryAfter })
      return status
    }
    const serverSaves = readFileSync(join(dir, 'server.log'), 'utf8').split('\n')
      .filter(line => line.includes('route="PATCH /api/documents/{id}'))
      .slice(0, saves.length)
      .map(line => Number(line.match(/\bduration_ms=([0-9.]+)/)?.[1]))
    const checkRequestLogs = ['debug', 'info'].includes(logLevel.toLowerCase())
    if (saves.length !== Number(count) || checkRequestLogs && (serverSaves.length !== saves.length || serverSaves.some(value => !Number.isFinite(value)))) {
      process.exitCode = 1
    }
    const stagePeer = async () => {
      if (!peer) return
      for (const delta of staged) {
        const result = await request('PATCH', `/api/documents/${peerID}/checkpoint`, JSON.stringify({
          expectedVersion: peer.version, expectedContentVersion: peer.contentVersion,
          snapshotDelta: { ...delta, parentReceipt: peerReceipt },
        }))
        peerReceipt = JSON.parse(result.raw).receipt
      }
    }
    // Stage both logs before restarting so the measured canonical reads
    // can exercise cold replay without first warming it via the editor.
    if (checkCrash) await stagePeer()
    if (checkCrash && receipt) {
      const stopped = once(child, 'exit')
      child.kill('SIGKILL')
      await stopped
      child = startServer()
      await waitForServer()
    }
    const measure = async (name, path) => request('GET', path).then(result => rounded(result.ms)).catch(error => endpointError(name, error))
    truncateWAL(db)
    const expected = saves.length ? text.slice(0, -1) + String.fromCharCode(65 + (saves.length - 1) % 26) : text
    const pending = checkCrash && receipt ? undefined : await request('GET', editorRead)
    const pendingDoc = pending && JSON.parse(pending.raw)
    if (pendingDoc && pendingDoc.content !== expected) throw new Error('lost edit on editor read')
    const pendingJoinMs = pendingDoc && await joinDocument(pendingDoc).then(rounded).catch(error => error.message)
    const pendingReadWALBytes = walSize(db)
    // Populate the second log just before simultaneous point reads.
    if (!checkCrash) await stagePeer()
    if (peer) truncateWAL(db)
    const foldStartWAL = walSize(db)
    const finishFoldRSS = sampleRSS(child)
    const foldCPU = processStats(child.pid).cpu
    let firstOpenMs
    let secondOpenMs, foldRSS, foldCPUMs
    try {
      const canonical = await Promise.allSettled([
        request('GET', read),
        ...(peer ? [request('GET', `/api/documents/${peerID}?history=summary`)] : []),
      ])
      foldRSS ??= finishFoldRSS()
      foldCPUMs ??= rounded((processStats(child.pid).cpu - foldCPU) * 1000)
      const [primary, second] = canonical
      if (second) {
        secondOpenMs = second.status === 'fulfilled' ? rounded(second.value.ms) : endpointError('second canonical fold', second.reason)
        if (second.status === 'fulfilled' && JSON.parse(second.value.raw).content !== expected) {
          throw new Error('second canonical fold lost acknowledged content')
        }
      }
      if (primary.status === 'rejected') throw primary.reason
      const first = primary.value
      doc = JSON.parse(first.raw)
      if (doc.content !== expected) throw new Error(`lost edit after fold (${doc.content?.length ?? 0}/${expected.length} characters, version ${doc.version})`)
      if (saves.length && mode === 'after' && receipt) {
        const restored = new Doc()
        applyUpdate(restored, Buffer.from(doc.contentState, 'base64'))
        if (restored.getXmlFragment('prosemirror').firstChild.toArray()[0].toString() !== doc.content) throw new Error('folded Yjs differs from Markdown')
        restored.destroy()
      }
      firstOpenMs = rounded(first.ms)
    } catch (error) {
      if (!error.status) throw error
      firstOpenMs = endpointError('canonical fold', error)
    } finally {
      foldRSS ??= finishFoldRSS()
      foldCPUMs ??= rounded((processStats(child.pid).cpu - foldCPU) * 1000)
    }
    const foldWALBytes = walSize(db) - foldStartWAL
    const phases = foldPhases(dir)
    const reads = []
    for (let i = 0; i < +count; i++) {
      const ms = await measure('editor GET', editorRead)
      if (typeof ms !== 'number') break
      reads.push(ms)
    }
    const fullReadMs = await measure('full REST GET', path)
    const search = async (name, endpoint, collection) => request('GET', endpoint).then(result => {
      if (!JSON.parse(result.raw)[collection]?.some(item => item.id === doc.id)) {
        readErrors.push({ name, status: 'indexed document missing' })
        return 'indexed document missing'
      }
      return rounded(result.ms)
    }).catch(error => endpointError(name, error))
    const searchMs = await search('document search', '/api/documents?first=5&query=benchmark', 'nodes')
    const previewMs = await search('workspace search preview', '/api/search?q=benchmark&types=document', 'results')
    let joinMs
    try { joinMs = rounded(await joinDocument(doc)) } catch (error) { joinMs = error.message }
    const apiKey = await request('POST', '/api/api-keys', JSON.stringify({ name: 'Document benchmark', scopes: ['read'] }))
      .then(result => JSON.parse(result.raw).secret).catch(() => undefined)
    let sdkReadMs = 'key unavailable', mcpReadMs = 'key unavailable'
    if (apiKey) {
      const sdk = new FlowClient({ apiKey, apiUrl: baseURL, headers: { 'X-Workspace-Key': workspace } })
      const start = performance.now()
      sdkReadMs = await sdk.document(doc.id).then(result => {
        if (result.content !== doc.content) throw new Error('SDK content mismatch')
        return rounded(performance.now() - start)
      }).catch(error => endpointError('SDK GET', error))
      const mcp = {
        jsonrpc: '2.0', id: 1, method: 'tools/call',
        params: { name: 'get_document', arguments: { id: doc.id } },
      }
      mcpReadMs = await request('POST', '/mcp', JSON.stringify(mcp), {
        Authorization: `Bearer ${apiKey}`, Accept: 'application/json, text/event-stream',
      }).then(result => {
        const body = JSON.parse(result.raw)
        if (body.error || body.result?.isError) throw new Error('tool error')
        return rounded(result.ms)
      }).catch(error => endpointError('MCP get_document', error))
    } else {
      readErrors.push({ name: 'SDK and MCP key', status: 'key unavailable' })
    }
    const issueReadMs = await (async () => {
      const boot = JSON.parse((await request('GET', '/api/bootstrap?surface=issues')).raw)
      const teamId = boot.teams?.[0]?.id
      if (!teamId) return 'team unavailable'
      const created = await request('POST', '/api/issue-records', JSON.stringify({ title: 'Document benchmark issue', description: text, teamId }))
      const issue = JSON.parse(created.raw)
      if (!issue.id) return 'issue unavailable'
      return measure('issue GET', `/api/issue-records/${issue.id}`)
    })().catch(error => endpointError('issue fixture', error))
    peak = Math.max(peak, processStats(child.pid).rss)
    console.log(JSON.stringify({
      mode, checkpoints, markdownBytes: size, workMiB, samples: saves.length, refusals,
      ...(existingDocument && checkpoints ? { existingDocument: true } : {}),
      saveP50Ms: rounded(percentile(saves, .5)), saveP95Ms: rounded(percentile(saves, .95)),
      serverSaveP50Ms: rounded(percentile(serverSaves, .5)), serverSaveP95Ms: rounded(percentile(serverSaves, .95)),
      saveCPUMsPerEdit: rounded(saveCPU * 1000 / saves.length), savePeakRSSMiB: rounded(savePeakRSS / (1 << 20)), peakRSSMiB: rounded(peak / (1 << 20)),
      saveWALBytesPerEdit: rounded(written.reduce((a, b) => a + b, 0) / saves.length),
      ...(checkCrash && receipt ? { recoveredAfterCrash: true } : {}),
      ...(pending ? { pendingOpenMs: rounded(pending.ms), pendingReadWALBytes, pendingJoinMs } : {}),
      foldWALBytes, firstOpenMs, ...(peer ? { secondOpenMs } : {}), foldRSS, foldCPUMs, phases,
      coldOpenMs: rounded(cold.ms), openP50Ms: rounded(percentile(reads, .5)),
      openP95Ms: rounded(percentile(reads, .95)), fullReadMs, searchMs, previewMs, initialJoin, joinMs, sdkReadMs, mcpReadMs, issueReadMs,
    }))
    if (readErrors.length) {
      if (readErrors.some(({ name, status }) => name !== 'issue fixture' || status !== 'HTTP 413')) process.exitCode = 1
      console.error(JSON.stringify({ mode, markdownBytes: size, readErrors, server: logReadDiagnostics(dir) }))
    }
    ydoc.destroy()
  } catch (error) {
    console.error(JSON.stringify({ mode, markdownBytes: size, phases: foldPhases(dir), server: logReadDiagnostics(dir) }))
    throw error
  } finally {
    clearInterval(sample)
    if (child.exitCode === null && child.signalCode === null) {
      const stopped = once(child, 'exit')
      child.kill('SIGTERM')
      await stopped
    }
    if (process.env.DOCUMENT_PERF_ARCHIVE_LOGS === 'true' && existsSync(join(dir, 'server.log'))) {
      writeFileSync(`${dir}.server.log.gz`, gzipSync(readFileSync(join(dir, 'server.log'))))
    }
    rmSync(dir, { recursive: true, force: true })
  }
}

for (const size of sizes.split(',').map(Number)) {
  try { await run(size) } catch (error) {
    console.error(JSON.stringify({ mode, markdownBytes: size, error: error.message }))
    process.exitCode = 1
  }
}
