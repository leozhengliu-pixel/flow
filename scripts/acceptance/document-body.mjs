import assert from 'node:assert/strict'
import { setTimeout as sleep } from 'node:timers/promises'
import { p50, p95, timeout, visible } from './observe.mjs'

function updateHeader(payload) {
  if (!Buffer.isBuffer(payload) || payload[0] !== 1 || payload.length < 6) return
  const docEnd = 3 + payload.readUInt16BE(1)
  if (docEnd + 2 >= payload.length) return
  const idEnd = docEnd + 2 + payload.readUInt16BE(docEnd)
  if (idEnd >= payload.length) return
  return { documentId: payload.toString('utf8', 3, docEnd), updateId: payload.toString('utf8', docEnd + 2, idEnd) }
}

export function observeDocumentBody(page) {
  const joins = new Map()
  const lastMessage = new Map()
  const sent = new Map()
  const samples = []
  let typedAt
  page.on('websocket', socket => {
    if (new URL(socket.url()).pathname !== '/api/realtime/socket') return
    socket.on('framesent', ({ payload }) => {
      const frame = updateHeader(payload)
      if (frame && joins.get(frame.documentId)) sent.set(frame.updateId, { ...frame, bytes: payload.length, sentAt: performance.now(), typedAt })
    })
    socket.on('framereceived', ({ payload }) => {
      if (typeof payload === 'string') {
        try {
          const message = JSON.parse(payload)
          if (message.documentId && message.type?.startsWith('document.')) lastMessage.set(message.documentId, message.type)
          if (message.type === 'document.sync' && !message.more) joins.set(message.documentId, message.bodyDeltas === true)
        } catch { /* Unrelated message. */ }
        return
      }
      const frame = updateHeader(payload)
      const update = frame && sent.get(frame.updateId)
      if (!update) return
      sent.delete(frame.updateId)
      samples.push({ ...update, ackAt: performance.now() })
    })
  })
  return { joins, lastMessage, samples, typed: () => { typedAt = performance.now() } }
}

export function bodyTiming(samples) {
  const stats = values => ({ p50: p50(values), p95: p95(values) })
  return {
    samples: samples.length,
    bytes: stats(samples.map(sample => sample.bytes)),
    keystrokeToAckMs: stats(samples.filter(sample => sample.typedAt !== undefined).map(sample => sample.ackAt - sample.typedAt)),
    sendToAckMs: stats(samples.map(sample => sample.ackAt - sample.sentAt)),
  }
}

function bodyText(editor) {
  return editor.evaluate(element => {
    const content = element.cloneNode(true)
    content.querySelectorAll('.collaboration-carets__caret').forEach(caret => caret.remove())
    return content.textContent
  })
}

function tokenCoverage(text, tokens) {
  const counts = new Map()
  for (const [token] of (text ?? '').matchAll(/\bdelta-\d+-[0-9a-z-]+-end\b/g)) counts.set(token, (counts.get(token) ?? 0) + 1)
  const missing = tokens.filter(token => !counts.has(token))
  const duplicates = tokens.filter(token => counts.get(token) > 1)
  return { missing: missing.length, duplicates: duplicates.length, missingExamples: missing.slice(0, 10), duplicateExamples: duplicates.slice(0, 10) }
}

const complete = coverage => coverage.missing === 0 && coverage.duplicates === 0

// The same seeded edit stream runs on either database. Reload at staggered
// intervals to cover reconnect with pending input while the passive load runs.
export async function fuzzDocumentBody({ page, context, path, id, editor, read, poll, durationMs, firstObserver, apiWithOneEditor, resourceSamples, result, runId }) {
  const other = await context.newPage()
  const secondObserver = observeDocumentBody(other)
  const editors = [{ tab: page, observer: firstObserver }, { tab: other, observer: secondObserver }]
  const firstSample = firstObserver.samples.length
  const tokens = []
  let startedAt
  let stoppedAt
  let verified = false
  let storedBody
  try {
    await other.goto(path, { waitUntil: 'domcontentloaded', timeout })
    await visible(editor(other))()
    await poll(() => secondObserver.joins.get(id))
    startedAt = Date.now()
    let iteration = 0
    let seed = 284
    do {
      seed = (Math.imul(seed, 1664525) + 1013904223) >>> 0
      const at = (seed >>> 16) % 2
      const { tab } = editors[at]
      await tab.bringToFront()
      const writers = iteration % 6 === 0 ? editors : [editors[at]]
      await Promise.all(writers.map(async ({ tab, observer }) => {
        const token = `delta-${iteration++}-${seed.toString(16)}${runId ? '-' + runId : ''}-end`
        const body = editor(tab)
        await body.press(process.platform === 'darwin' ? 'Meta+ArrowDown' : 'Control+End', { timeout })
        observer.typed()
        await tab.keyboard.insertText(` ${token} `)
        const local = await body.evaluate((element, text) => ({
          inserted: element.textContent.includes(text),
          focused: element === element.ownerDocument.activeElement,
          visible: !element.ownerDocument.hidden,
        }), token)
        assert.ok(local.inserted, `editor did not accept ${token} (${JSON.stringify(local)})`)
        tokens.push(token)
      }))
      if (iteration % 13 === 0) await tab.reload({ waitUntil: 'domcontentloaded', timeout })
      await sleep(450 + seed % 200)
    } while (Date.now() - startedAt < durationMs)
    stoppedAt = Date.now()
    await poll(async () => {
      storedBody = (await read(`/api/documents/${id}?history=summary`)).content
      return complete(tokenCoverage(storedBody, tokens))
    }, 30_000)
    for (const { tab } of editors) {
      await tab.bringToFront()
      await poll(async () => complete(tokenCoverage(await bodyText(editor(tab)), tokens)))
    }
    assert.equal(await bodyText(editor(page)), await bodyText(editor(other)), 'tabs did not converge')
    verified = true
  } finally {
    stoppedAt ??= Date.now()
    const coverage = await Promise.all(editors.map(async ({ tab, observer }) => {
      try {
        const body = tab.locator('.document-editor .ProseMirror').first()
        const readOnly = await body.getAttribute('aria-readonly', { timeout: 1000 })
        return { ...tokenCoverage(await bodyText(body), tokens), readOnly, lastMessage: observer.lastMessage.get(id) }
      } catch {
        return { unavailable: true, lastMessage: observer.lastMessage.get(id) }
      }
    }))
    const samples = resourceSamples.filter(sample => sample.at >= startedAt && sample.at <= stoppedAt)
    const apiWithTwoEditors = samples.length ? {
      apiMiB: p50(samples.map(sample => sample.apiMiB)),
      apiCPUPercent: p50(samples.map(sample => sample.apiCPUPercent)),
    } : null
    Object.assign(result, {
      elapsedMs: startedAt === undefined ? 0 : stoppedAt - startedAt, edits: tokens.length, editors: 2, verified,
      apiWithOneEditor, apiWithTwoEditors, resourceSamples: samples.length,
      apiMiBPerAddedEditor: apiWithTwoEditors && apiWithTwoEditors.apiMiB - apiWithOneEditor.apiMiB,
      apiCPUPercentPerAddedEditor: apiWithTwoEditors && apiWithTwoEditors.apiCPUPercent - apiWithOneEditor.apiCPUPercent,
      timing: bodyTiming([...firstObserver.samples.slice(firstSample), ...secondObserver.samples].filter(sample => sample.documentId === id)),
      coverage: { stored: storedBody === undefined ? null : tokenCoverage(storedBody, tokens), tabs: coverage },
    })
    await other.close()
  }
}
