#!/usr/bin/env node

/*
 * Repeatable performance benchmark runner.
 *
 * The server scenarios are intentionally thin orchestration around
 * scripts/loadrig/loadrig.sh. The load rig owns fixture creation, process
 * lifecycle, route mixes, pprof, realtime streams and bounded-metadata
 * counters. This file adds a stable matrix, run metadata and report shaping.
 *
 * Examples:
 *
 *   node scripts/perf/benchmark.mjs list
 *   node scripts/perf/benchmark.mjs run --scenario issues --size small \
 *     --database sqlite --concurrency 10 --runs 3 --duration 30s
 *   node scripts/perf/benchmark.mjs report --input docs/performance-baseline.json \
 *     --out docs/performance-baseline.md
 */

import { execFileSync, spawn } from 'node:child_process'
import { once } from 'node:events'
import { createServer } from 'node:http'
import { gunzipSync } from 'node:zlib'
import { cpus, freemem, loadavg, platform, release, totalmem, arch } from 'node:os'
import {
  appendFileSync,
  existsSync,
  mkdirSync,
  readFileSync,
  readdirSync,
  renameSync,
  rmSync,
  statSync,
  writeFileSync,
} from 'node:fs'
import { join, resolve, dirname, relative } from 'node:path'
import { fileURLToPath } from 'node:url'
import { runAIBenchmark } from './ai-benchmark.mjs'

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '../..')
const HEAVY = process.env.FLOW_PERF_HEAVY ?? join(process.env.HOME ?? '', '.flow-local/heavy.sh')
const SCRATCH = resolve(process.env.FLOW_PERF_SCRATCH ?? '/tmp/codex-perf-benchmark')
const DEFAULT_OUTPUT = resolve(process.env.FLOW_PERF_OUTPUT ?? join(ROOT, 'docs/performance-baseline.json'))
const DEFAULT_DOCS = resolve(process.env.FLOW_PERF_DOCS ?? join(ROOT, 'docs/performance-baseline.md'))
const DEFAULT_RUN_OUTPUT = resolve(process.env.FLOW_PERF_OUTPUT ?? join(SCRATCH, 'matrix.json'))
const DEFAULT_RUN_DOCS = resolve(process.env.FLOW_PERF_DOCS ?? join(SCRATCH, 'matrix.md'))
const LOADRIG_SCRIPT = join(ROOT, 'scripts/loadrig/loadrig.sh')
const NODE = process.env.FLOW_PERF_NODE ??
  (existsSync(join(process.env.HOME ?? '', '.nvm/versions/node/v24.7.0/bin/node'))
    ? join(process.env.HOME ?? '', '.nvm/versions/node/v24.7.0/bin/node')
    : process.execPath)
const MIN_FREE_DISK_BYTES = 15 * 1024 ** 3
const MAX_LOAD_GUARD = 20
const LOW_LOAD_ADMISSION = 8
const LOW_LOAD_WAIT_MS = 10 * 60 * 1000
const activeChildren = new Set()
let interrupted = false

const sizeDefinitions = {
  small: {
    scale: 1,
    issues: 1_000,
    users: 20,
    teams: 6,
    documents: 78,
    description: 'about 1k issues, 20 users and six teams',
  },
  medium: {
    scale: 1,
    issues: 50_000,
    users: 300,
    teams: 30,
    documents: 1_050,
    agentPolls: true,
    description: 'about 50k issues, 300 users and 1k documents',
  },
  large: {
    scale: 4.76,
    issues: 200_000,
    users: 1_000,
    teams: 100,
    documents: 4_998,
    agentPolls: true,
    description: 'about 200k issues, 1k users, 5k documents and 100 teams',
  },
}

const concurrencyDefinitions = {
  '1': { vus: 1, think: '300ms', streams: 1, description: 'single active user' },
  '10': { vus: 10, think: '300ms', streams: 5, description: '10 active users' },
  '50': { vus: 50, think: '300ms', streams: 25, description: '50 active users' },
  '200': { vus: 200, think: '300ms', streams: 100, description: '200 active users' },
  burst: { vus: 200, think: '0ms', streams: 200, warmup: '0s', description: '200-user burst with no think time' },
}

const apiScenarios = [
  'mixed',
  'startup',
  'session',
  'issues',
  'comments',
  'documents-api',
  'projects',
  'inbox',
  'realtime',
  'search',
  'integrations',
  'api-sdk-mcp',
  'directories',
  'memory',
]

const scenarioMixes = {
  mixed: '',
  session: 'page.bootstrap=30,sync.changes=20,notifications=12,issue.list=15,project.list=8,document.detail=8,search=2',
  issues: 'issue.list=20,issue.detail=15,issue.history=5,issue.groups=8,issue.update=12,issue.create=3,issue.delete=2,issue.comment=5,search=5,page.bootstrap=3,sync.changes=5',
  comments: 'issue.comment=30,issue.update=12,issue.detail=12,notifications=8,sync.changes=8,search=3',
  'documents-api': 'document.detail=30,document.update=18,document.create=5,search=8,issue.list=8,sync.changes=8',
  projects: 'project.first=18,project.detail=18,project.update=6,issue.groups=10,issue.list=12,notifications=6,search=4',
  inbox: 'notifications=50,sync.changes=20,issue.detail=10,issue.list=10,search=5',
  realtime: 'issue.update=25,issue.comment=15,document.update=10,project.update=8,sync.changes=8,notifications=8,issue.detail=6',
  search: 'search=65,issue.list=10,document.detail=10,notifications=5,sync.changes=5',
  integrations: 'admin.webhooks=20,workflow.runs=20,workflow.run=4,project.list=10,notifications=10,issue.list=10,search=5',
  'api-sdk-mcp': 'apikey.issue.list=20,issue.list=15,search=10,project.list=10,document.detail=8,notifications=8,issue.detail=8,sync.changes=5',
  directories: 'issue.detail=10,team.list=8,user.list=8,state.list=8,issue-label.list=8,label.list=8,initiative.list=8,project.list=8,document.list=8,page.bootstrap=8,issue.update=8,issue.create=6,issue.delete=4',
  memory: 'document.update=30,document.detail=20,issue.create=15,issue.comment=15,issue.list=10,issue.detail=10',
}

const scenarioDescriptions = {
  mixed: 'Default user mix covering the major server routes',
  startup: 'Cold start, existing seeded database start and restart recovery',
  session: 'Bootstrap, Sync, notifications and first page reads',
  issues: 'Issue list, filters, grouping, detail, writes, sub-issues and triage mix',
  comments: 'Comments, activity, reactions and busy issue threads',
  'documents-api': 'Document reads, saves, history and collaboration API traffic',
  projects: 'Projects, cycles, initiatives, views, dashboards and roadmap reads',
  inbox: 'Inbox and notification reads with sync traffic',
  realtime: 'SSE/socket fan-out and write-to-delivery latency',
  search: 'Issue, document and global search',
  integrations: 'Webhooks, schedulers, workflows, imports and exports surfaces',
  'api-sdk-mcp': 'REST, SDK-shaped and MCP representative calls',
  directories: 'Directory reads (users, states, labels, initiatives, teams, projects, documents), bootstrap and issue writes',
  memory: 'Large bodies, concurrent requests and bounded-memory pressure',
  documents: 'Document checkpoint benchmark at 50 KB, 3 MB and 24 MB',
  frontend: 'Production web first load, route transitions, long tasks and heap',
}

const flags = ['off', 'on']
const databases = ['mysql', 'postgres', 'sqlite']
const allScenarios = [...apiScenarios, 'documents', 'frontend']

function usage() {
  return `Usage:
  benchmark.mjs list
  benchmark.mjs run --scenario <name> [--size <small|medium|large>] [--database <mysql|postgres|sqlite>]
    [--concurrency <1|10|50|200|burst>] [--flag <on|off|pair>] [--runs N] [--duration 60s]
    [--warmup 5s] [--resume] [--out path] [--docs path]
  benchmark.mjs report --input path [--out path]
  benchmark.mjs baseline --input path [--out path] [--docs path]
  benchmark.mjs ai --resume --out path [--docs path]

Scenarios: ${allScenarios.join(', ')}
Databases: ${databases.join(', ')}
Sizes: ${Object.keys(sizeDefinitions).join(', ')}
Concurrency: ${Object.keys(concurrencyDefinitions).join(', ')}`
}

function parseArgs(argv) {
  const [command = 'help', ...rest] = argv
  const values = { command, sizes: [], databases: [], concurrencies: [], flags: [] }
  for (let index = 0; index < rest.length; index += 1) {
    const token = rest[index]
    if (!token.startsWith('--')) throw new Error(`unexpected argument ${token}`)
    const key = token.slice(2)
    if (key === 'help') values.help = true
    else if (key === 'dry-run') values.dryRun = true
    else if (key === 'resume') values.resume = true
    else if (key === 'scenario' || key === 'size' || key === 'database' || key === 'concurrency' || key === 'flag' || key === 'runs' || key === 'duration' || key === 'warmup' || key === 'out' || key === 'docs' || key === 'input' || key === 'server') {
      const value = rest[++index]
      if (value === undefined) throw new Error(`missing value for --${key}`)
      if (key === 'size') values.sizes.push(...value.split(',').filter(Boolean))
      else if (key === 'database') values.databases.push(...value.split(',').filter(Boolean))
      else if (key === 'concurrency') values.concurrencies.push(...value.split(',').filter(Boolean))
      else if (key === 'flag') values.flags.push(...value.split(',').filter(Boolean))
      else if (key === 'scenario') values.scenarios = value.split(',').filter(Boolean)
      else values[key] = value
    } else {
      throw new Error(`unknown option --${key}`)
    }
  }
  return values
}

function numberOption(value, fallback, name) {
  const parsed = value === undefined ? fallback : Number(value)
  if (!Number.isInteger(parsed) || parsed < 1) throw new Error(`--${name} must be a positive integer`)
  return parsed
}

function durationSeconds(value, fallback) {
  if (value === undefined) return fallback
  const match = String(value).match(/^(\d+(?:\.\d+)?)(ms|s|m)$/)
  if (!match) throw new Error(`invalid duration ${value}`)
  const amount = Number(match[1])
  return match[2] === 'ms' ? amount / 1000 : match[2] === 'm' ? amount * 60 : amount
}

function selected(values, all, name) {
  const choice = values.length ? values : all
  for (const item of choice) if (!all.includes(item)) throw new Error(`invalid ${name} ${item}`)
  return choice
}

function now() {
  return new Date().toISOString()
}

function round(value, digits = 2) {
  if (!Number.isFinite(value)) return null
  const scale = 10 ** digits
  return Math.round(value * scale) / scale
}

function percentile(values, p) {
  const finite = values.filter(Number.isFinite).sort((a, b) => a - b)
  if (!finite.length) return null
  return finite[Math.min(finite.length - 1, Math.max(0, Math.ceil(finite.length * p) - 1))]
}

function spread(values) {
  const finite = values.filter(Number.isFinite)
  if (!finite.length) return { min: null, max: null, range: null }
  const min = Math.min(...finite)
  const max = Math.max(...finite)
  return { min: round(min), max: round(max), range: round(max - min) }
}

function hostSnapshot() {
  let commit = 'unknown'
  try {
    commit = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: ROOT, encoding: 'utf8' }).trim()
  } catch {}
  return {
    capturedAt: now(),
    commit,
    platform: `${platform()} ${release()}`,
    architecture: arch(),
    cpuModel: cpus()[0]?.model ?? 'unknown',
    cpuCount: cpus().length,
    totalMemoryBytes: totalmem(),
    freeMemoryBytes: effectiveFreeMemoryBytes(),
    freeDiskBytes: freeDiskBytes(),
    loadAverage: loadavg(),
    node: process.version,
    go: commandVersion('go', ['version']),
    docker: commandVersionAny([
      ['docker', ['version', '--format', '{{.Server.Version}}']],
      ['docker', ['info', '--format', '{{.ServerVersion}}']],
      ['docker', ['version']],
    ]),
  }
}

function effectiveFreeMemoryBytes() {
  if (platform() !== 'darwin') return freemem()
  try {
    const output = execFileSync('memory_pressure', ['-Q'], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] })
    const match = output.match(/System-wide memory free percentage:\s*([\d.]+)%/)
    if (match) return totalmem() * Number(match[1]) / 100
  } catch {}
  return freemem()
}

function freeDiskBytes(path = SCRATCH) {
  try {
    const output = execFileSync('df', ['-kP', path], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] })
    const line = output.trim().split('\n').filter(Boolean).at(-1)
    const availableBlocks = Number(line?.trim().split(/\s+/)[3])
    return Number.isFinite(availableBlocks) ? availableBlocks * 1024 : null
  } catch {
    return null
  }
}

function commandVersion(command, args) {
  try {
    return execFileSync(command, args, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim()
  } catch {
    return 'unavailable'
  }
}

function commandVersionAny(commands) {
  for (const [command, args] of commands) {
    const value = commandVersion(command, args)
    if (value !== 'unavailable' && value.trim() !== '') return value
  }
  return 'unavailable'
}

class ResourceGuardError extends Error {
  constructor(resource, message) {
    super(message)
    this.resource = resource
  }
}

function assertMemoryHeadroom(freeBytes = effectiveFreeMemoryBytes()) {
  const freeFraction = freeBytes / totalmem()
  if (freeFraction < 0.25) {
    throw new ResourceGuardError('memory', `aborting benchmark because free memory is ${(freeFraction * 100).toFixed(1)}%`)
  }
  return freeFraction
}

async function waitForDiskHeadroom(label) {
  while (true) {
    if (interrupted) throw new ResourceGuardError('signal', 'benchmark interrupted')
    assertMemoryHeadroom()
    const free = freeDiskBytes()
    if (free === null) throw new Error(`unable to measure free disk before ${label}`)
    if (free >= MIN_FREE_DISK_BYTES) return free
    process.stderr.write(`[perf] pausing ${label}: free disk ${(free / 2 ** 30).toFixed(1)} GiB is below 15 GiB\n`)
    await new Promise(resolveDelay => setTimeout(resolveDelay, 30_000))
  }
}

async function waitForRunHeadroom(label) {
  await waitForDiskHeadroom(label)
}

async function waitForLowLoad(label) {
  const started = Date.now()
  const samples = []
  while (true) {
    await waitForRunHeadroom(label)
    const sample = machineSample()
    samples.push(sample)
    const load = sample.loadAverage?.[0]
    if (Number.isFinite(load) && load < LOW_LOAD_ADMISSION) {
      return {
        ok: true,
        observedLoad: load,
        waitedMs: Date.now() - started,
        samples,
      }
    }
    const elapsedMs = Date.now() - started
    if (elapsedMs >= LOW_LOAD_WAIT_MS) {
      return {
        ok: false,
        observedLoad: Number.isFinite(load) ? load : null,
        waitedMs: elapsedMs,
        samples,
      }
    }
    process.stderr.write(
      `[perf] waiting for ${label}: load ${(Number.isFinite(load) ? load : NaN).toFixed(2)} is not below ${LOW_LOAD_ADMISSION}; `
      + `retrying for up to ${Math.ceil((LOW_LOAD_WAIT_MS - elapsedMs) / 1000)}s\n`,
    )
    await new Promise(resolveDelay => setTimeout(resolveDelay, 10_000))
  }
}

function machineSample() {
  return {
    at: now(),
    freeMemoryBytes: effectiveFreeMemoryBytes(),
    freeDiskBytes: freeDiskBytes(),
    loadAverage: loadavg(),
  }
}

function startMachineSampling(intervalMs = 1000) {
  const samples = [machineSample()]
  const timer = setInterval(() => {
    samples.push(machineSample())
  }, intervalMs)
  return {
    samples,
    stop() {
      clearInterval(timer)
      samples.push(machineSample())
      const freeMemory = samples.map(sample => sample.freeMemoryBytes).filter(Number.isFinite)
      const freeDisk = samples.map(sample => sample.freeDiskBytes).filter(Number.isFinite)
      const load = samples.map(sample => sample.loadAverage?.[0]).filter(Number.isFinite)
      return {
        samples,
        minimumFreeMemoryBytes: freeMemory.length ? Math.min(...freeMemory) : null,
        minimumFreeDiskBytes: freeDisk.length ? Math.min(...freeDisk) : null,
        peakLoadAverage1m: load.length ? Math.max(...load) : null,
      }
    },
  }
}

function readVarint(bytes, offset) {
  let value = 0n
  let shift = 0n
  let cursor = offset
  for (let count = 0; count < 10 && cursor < bytes.length; count += 1) {
    const part = bytes[cursor++]
    value |= BigInt(part & 0x7f) << shift
    if ((part & 0x80) === 0) return { value, offset: cursor }
    shift += 7n
  }
  throw new Error('invalid protobuf varint')
}

function skipProtobufValue(bytes, offset, wire) {
  if (wire === 0) return readVarint(bytes, offset).offset
  if (wire === 1) {
    if (offset + 8 > bytes.length) throw new Error('truncated fixed64 field')
    return offset + 8
  }
  if (wire === 2) {
    const length = readVarint(bytes, offset)
    const end = length.offset + Number(length.value)
    if (end > bytes.length) throw new Error('truncated length-delimited field')
    return end
  }
  if (wire === 5) {
    if (offset + 4 > bytes.length) throw new Error('truncated fixed32 field')
    return offset + 4
  }
  if (wire === 3) {
    let depth = 1
    let cursor = offset
    while (cursor < bytes.length) {
      const tag = readVarint(bytes, cursor)
      cursor = tag.offset
      const nestedWire = Number(tag.value & 7n)
      if (nestedWire === 3) {
        depth += 1
      } else if (nestedWire === 4) {
        depth -= 1
        if (depth === 0) return cursor
      } else {
        cursor = skipProtobufValue(bytes, cursor, nestedWire)
      }
    }
    throw new Error('unterminated protobuf group')
  }
  if (wire === 4) return offset
  throw new Error(`unsupported protobuf wire type ${wire}`)
}

function protobufFields(bytes) {
  const fields = []
  let offset = 0
  while (offset < bytes.length) {
    const tag = readVarint(bytes, offset)
    offset = tag.offset
    const number = Number(tag.value >> 3n)
    const wire = Number(tag.value & 7n)
    if (!number) throw new Error(`invalid protobuf field number at ${offset}`)
    if (wire === 0) {
      const value = readVarint(bytes, offset)
      fields.push({ number, wire, value: value.value })
      offset = value.offset
    } else if (wire === 1) {
      if (offset + 8 > bytes.length) throw new Error('truncated fixed64 field')
      fields.push({ number, wire, value: bytes.subarray(offset, offset + 8) })
      offset += 8
    } else if (wire === 2) {
      const length = readVarint(bytes, offset)
      offset = length.offset
      const end = offset + Number(length.value)
      if (end > bytes.length) throw new Error('truncated length-delimited field')
      fields.push({ number, wire, value: bytes.subarray(offset, end) })
      offset = end
    } else if (wire === 5) {
      if (offset + 4 > bytes.length) throw new Error('truncated fixed32 field')
      fields.push({ number, wire, value: bytes.subarray(offset, offset + 4) })
      offset += 4
    } else if (wire === 3) {
      offset = skipProtobufValue(bytes, offset, wire)
    } else if (wire === 4) {
      break
    } else {
      throw new Error(`unsupported protobuf wire type ${wire}`)
    }
  }
  return fields
}

function field(fields, number, wire) {
  return fields.find(item => item.number === number && (wire === undefined || item.wire === wire))
}

function fields(fields, number, wire) {
  return fields.filter(item => item.number === number && (wire === undefined || item.wire === wire))
}

function textField(fields, number) {
  const value = field(fields, number, 2)?.value
  return value ? Buffer.from(value).toString('utf8') : ''
}

function fixed64Number(value) {
  if (!Buffer.isBuffer(value) && !(value instanceof Uint8Array)) return null
  return new DataView(value.buffer, value.byteOffset, value.byteLength).getFloat64(0, true)
}

function fixed64Integer(value) {
  if (!Buffer.isBuffer(value) && !(value instanceof Uint8Array)) return null
  return Number(new DataView(value.buffer, value.byteOffset, value.byteLength).getBigUint64(0, true))
}

function anyValueText(bytes) {
  const value = protobufFields(bytes)
  return textField(value, 1) || textField(value, 2) || textField(value, 3) || textField(value, 4) || ''
}

function metricAttributes(pointFields, attributeNumber = 7) {
  const attributes = {}
  for (const item of fields(pointFields, attributeNumber, 2)) {
    const keyValue = protobufFields(item.value)
    const key = textField(keyValue, 1)
    const value = field(keyValue, 2, 2)
    if (key && value) attributes[key] = anyValueText(value.value)
  }
  return attributes
}

function numberDataPoint(pointBytes) {
  const point = protobufFields(pointBytes)
  const doubleValue = field(point, 4, 1)
  const intValue = field(point, 6, 0)
  const value = doubleValue ? fixed64Number(doubleValue.value) : intValue ? Number(intValue.value) : null
  return {
    count: 1,
    sum: value,
    value,
    attributes: metricAttributes(point),
  }
}

function histogramDataPoint(pointBytes) {
  const point = protobufFields(pointBytes)
  const count = field(point, 4, 1)
  const sum = field(point, 5, 1)
  return {
    count: count ? fixed64Integer(count.value) : 0,
    sum: sum ? fixed64Number(sum.value) : 0,
    attributes: metricAttributes(point, 9),
  }
}

function decodeTelemetryMetrics(body, headers = {}) {
  let bytes = Buffer.from(body)
  if (String(headers['content-encoding'] ?? '').toLowerCase() === 'gzip') bytes = gunzipSync(bytes)
  const result = []
  for (const resource of fields(protobufFields(bytes), 1, 2)) {
    for (const scope of fields(protobufFields(resource.value), 2, 2)) {
      for (const metric of fields(protobufFields(scope.value), 2, 2)) {
        const metricFields = protobufFields(metric.value)
        const name = textField(metricFields, 1)
        if (!name) continue
        const payload = field(metricFields, 5, 2) ?? field(metricFields, 7, 2) ??
          field(metricFields, 9, 2) ?? field(metricFields, 10, 2) ?? field(metricFields, 11, 2)
        if (!payload) continue
        const dataFields = protobufFields(payload.value)
        const pointBytes = fields(dataFields, 1, 2)
        const histogram = [9, 10, 11].includes(payload.number)
        const points = histogram
          ? pointBytes.map(point => histogramDataPoint(point.value))
          : pointBytes.map(point => numberDataPoint(point.value))
        for (const point of points) result.push({ name, kind: histogram ? 'histogram' : 'number', ...point })
      }
    }
  }
  return result
}

async function startTelemetryCollector() {
  const latest = new Map()
  let received = 0
  let decodeFailures = 0
  let lastDecodeError = null
  const server = createServer((request, response) => {
    const chunks = []
    request.on('data', chunk => chunks.push(chunk))
    request.on('end', () => {
      if (request.method === 'POST' && request.url?.startsWith('/v1/metrics')) {
        received += 1
        try {
          for (const metric of decodeTelemetryMetrics(Buffer.concat(chunks), request.headers)) {
            const key = `${metric.name}|${JSON.stringify(metric.attributes)}`
            latest.set(key, metric)
          }
        } catch (error) {
          decodeFailures += 1
          lastDecodeError = String(error.stack ?? error)
          // The collector stays available even when a future exporter schema
          // adds a field this bounded parser does not recognize.
        }
      }
      response.writeHead(200)
      response.end()
    })
  })
  server.listen(0, '127.0.0.1')
  await once(server, 'listening')
  const address = server.address()
  const port = typeof address === 'object' && address ? address.port : 0
  return {
    endpoint: `http://127.0.0.1:${port}`,
    reset() {
      latest.clear()
    },
    snapshot() {
      const metrics = [...latest.values()]
      const database = metrics.filter(metric => metric.name === 'flow.db.statement.duration')
      const queryCount = database.reduce((sum, metric) => sum + metric.count, 0)
      const queryTimeSeconds = database.reduce((sum, metric) => sum + (metric.sum ?? 0), 0)
      const byRoute = {}
      for (const metric of database) {
        const route = metric.attributes.route || 'unmatched'
        const row = byRoute[route] ?? { queryCount: 0, queryTimeMs: 0 }
        row.queryCount += metric.count
        row.queryTimeMs += (metric.sum ?? 0) * 1000
        byRoute[route] = row
      }
      const latestNumber = name => {
        const values = metrics.filter(metric => metric.name === name && metric.kind === 'number')
          .map(metric => metric.value)
          .filter(Number.isFinite)
        return values.length ? Math.max(...values) : null
      }
      const refusals = metrics
        .filter(metric => metric.name === 'flow.metadata.work.refusals' && metric.kind === 'number')
        .reduce((sum, metric) => sum + (metric.value ?? 0), 0)
      return {
        status: database.length ? 'ok' : 'unavailable',
        queryCount: database.length ? queryCount : null,
        queryTimeMs: database.length ? round(queryTimeSeconds * 1000) : null,
        byRoute: database.length ? byRoute : {},
        metadataWork: {
          budgetUsedBytes: latestNumber('flow.metadata.work.used_bytes'),
          budgetLimitBytes: latestNumber('flow.metadata.work.limit_bytes'),
          budgetPeakBytes: latestNumber('flow.metadata.work.peak_bytes'),
          refusals,
        },
        memoryBudget: {
          peakBytes: latestNumber('flow.memory.budget.peak_bytes'),
        },
        collector: { received, decodeFailures, lastDecodeError, metricSeries: latest.size },
      }
    },
    async close() {
      await new Promise(resolveClose => server.close(resolveClose))
    },
  }
}

function commandLabel(command, args) {
  return [command, ...args].join(' ')
}

function runChild(command, args, { cwd = ROOT, env = {}, logPath, echo = false, timeoutMs = 0, guard = true, inheritEnv = true } = {}) {
  if (logPath) mkdirSync(dirname(logPath), { recursive: true })
  const output = []
  const child = spawn(command, args, {
    cwd,
    env: inheritEnv ? { ...process.env, ...env } : env,
    stdio: logPath ? ['ignore', 'pipe', 'pipe'] : 'ignore',
    detached: true,
  })
  if (logPath) writeFileSync(logPath, '')
  const consume = chunk => {
    const text = chunk.toString()
    output.push(text)
    appendFileSync(logPath, text)
    if (echo) process.stderr.write(text)
  }
  child.stdout?.on('data', consume)
  child.stderr?.on('data', consume)
  const result = new Promise((resolveResult, reject) => {
    let stopped
    let killTimer
    const signalGroup = signal => {
      if (!child.pid) return
      try { process.kill(-child.pid, signal) } catch (error) {
        if (error.code !== 'ESRCH') throw error
      }
    }
    const stop = error => {
      if (stopped) return
      stopped = error
      signalGroup('SIGTERM')
      killTimer = setTimeout(() => signalGroup('SIGKILL'), 3000)
    }
    const stopForSignal = () => stop(new ResourceGuardError('signal', 'benchmark interrupted'))
    if (guard) activeChildren.add(stopForSignal)
    const timer = timeoutMs > 0 && setTimeout(() => stop(new Error(`${command} timed out after ${timeoutMs} ms`)), timeoutMs)
    const resourceTimer = guard && setInterval(() => {
      try {
        assertMemoryHeadroom()
        const free = freeDiskBytes()
        if (free === null || free < MIN_FREE_DISK_BYTES) {
          const observed = free === null ? 'unknown' : `${(free / 2 ** 30).toFixed(1)} GiB`
          throw new ResourceGuardError('disk', `pausing benchmark because free disk is ${observed} (minimum 15 GiB)`)
        }
      } catch (error) { stop(error) }
    }, 2000)
    child.on('error', error => { stopped ??= error })
    child.on('close', (code, signal) => {
      clearTimeout(timer)
      clearInterval(resourceTimer)
      clearTimeout(killTimer)
      activeChildren.delete(stopForSignal)
      if (stopped) {
        if (killTimer) signalGroup('SIGKILL')
        reject(stopped)
      } else resolveResult({ code: code ?? 1, signal, output: output.join('') })
    })
  })
  return { child, result }
}

async function runIsolatedAIServer(binary, cwd, env, task) {
  await waitForRunHeadroom('AI relay benchmark')
  const portProbe = createServer()
  portProbe.listen(0, '127.0.0.1')
  await once(portProbe, 'listening')
  const address = `127.0.0.1:${portProbe.address().port}`
  await new Promise(resolveClose => portProbe.close(resolveClose))
  const base = `http://${address}`
  const invocation = runChild(binary, [], { cwd, env: { ...env, FLOW_HTTP_ADDR: address }, inheritEnv: false })
  const exited = invocation.result.then(() => { throw new Error('AI benchmark server exited') })
  try {
    const ready = async () => {
      for (let index = 0; index < 80; index += 1) {
        if (await fetch(`${base}/api/health`, { signal: AbortSignal.timeout(1000) }).then(response => response.ok).catch(() => false)) return
        await new Promise(resolveDelay => setTimeout(resolveDelay, 250))
      }
      throw new Error('AI benchmark server did not become healthy')
    }
    await Promise.race([exited, ready()])
    return await Promise.race([exited, task(base)])
  } finally {
    invocation.child.kill('SIGTERM')
    const kill = setTimeout(() => invocation.child.kill('SIGKILL'), 5000)
    await invocation.result.catch(() => {})
    clearTimeout(kill)
  }
}

async function aiCommand(options) {
  if (!options.resume || !options.out || !existsSync(resolve(options.out))) throw new Error('ai needs --resume --out pointing to an existing matrix')
  const output = resolve(options.out)
  mkdirSync(SCRATCH, { recursive: true })
  const result = readJSON(output)
  if (result.ai?.calls > 0) throw new Error('this matrix already contains live relay calls')
  result.ai = await runAIBenchmark({
    scratch: SCRATCH,
    async getServer() {
      const home = loadrigHome('sqlite')
      await waitForRunHeadroom('AI server build')
      await ensureLoadrigBuilt(home)
      return join(home, 'bin/flow-server')
    },
    runServer: runIsolatedAIServer,
  })
  result.hotspots = buildHotspots(result.results, result.blockedTiers)
  writeJSONAtomic(output, result)
  writeFileSync(resolve(options.docs ?? DEFAULT_RUN_DOCS), buildMarkdown(result))
  console.log(JSON.stringify({ verification: result.ai.verification, calls: result.ai.calls, tokens: result.ai.tokens }, null, 2))
}

async function runChecked(command, args, options = {}) {
  const invocation = runChild(command, args, options)
  const result = await invocation.result
  if (result.code !== 0) {
    const tail = result.output.trim().split('\n').slice(-20).join('\n')
    const error = new Error(`${commandLabel(command, args)} exited ${result.code}${result.signal ? ` (${result.signal})` : ''}\n${tail}`)
    if (result.code === 75) error.admission = admissionFromShell(result.output)
    throw error
  }
  return result
}

function admissionEnv(concurrency, admission) {
  if (concurrency !== '200' && concurrency !== 'burst') return {}
  return { LOADRIG_CAPACITY_WAIT_SECONDS: String(Math.max(0, Math.floor((LOW_LOAD_WAIT_MS - admission.waitedMs) / 1000))) }
}

function admissionFromShell(output) {
  const match = output.match(/capacity admission timeout observed=(\S+) waited=(\d+)/)
  if (!match) return null
  return { ok: false, observedLoad: Number.isFinite(Number(match[1])) ? Number(match[1]) : null, waitedMs: Number(match[2]) * 1000 }
}

function notMeasurableRecord(base, admission, commands, machine = null, logArtifacts = []) {
  const samples = admission.samples ?? []
  return {
    ...base,
    finishedAt: now(),
    elapsedMs: admission.waitedMs,
    status: 'not-measurable',
    commands,
    logArtifacts,
    machine: machine ?? {
      samples,
      minimumFreeMemoryBytes: percentile(samples.map(sample => sample.freeMemoryBytes), 0),
      minimumFreeDiskBytes: percentile(samples.map(sample => sample.freeDiskBytes), 0),
      peakLoadAverage1m: percentile(samples.map(sample => sample.loadAverage?.[0]), 1),
    },
    profiling: { enabled: false, profiles: [] },
    metrics: null,
    failure: {
      kind: 'load-admission-timeout', reason: 'not measurable on this machine',
      admissionLimit: LOW_LOAD_ADMISSION, serverGuard: MAX_LOAD_GUARD,
      observedLoad: admission.observedLoad, waitedMs: admission.waitedMs,
    },
  }
}

function readJSON(path) {
  return JSON.parse(readFileSync(path, 'utf8'))
}

function writeJSONAtomic(path, value) {
  const temp = `${path}.${process.pid}.tmp`
  writeFileSync(temp, `${JSON.stringify(value, null, 2)}\n`)
  renameSync(temp, path)
}

function safeRelative(path) {
  const scratchPath = relative(SCRATCH, path)
  if (scratchPath === '' || !scratchPath.startsWith('..')) return `$FLOW_PERF_SCRATCH/${scratchPath}`
  return relative(ROOT, path) || path
}

function artifactAbsolutePath(path) {
  if (typeof path !== 'string') return null
  return path.startsWith('$FLOW_PERF_SCRATCH/')
    ? join(SCRATCH, path.slice('$FLOW_PERF_SCRATCH/'.length))
    : path
}

function preferCompressedLog(path) {
  const absolute = artifactAbsolutePath(path)
  if (!absolute || !absolute.endsWith('.log') || !existsSync(`${absolute}.gz`)) return path
  return safeRelative(`${absolute}.gz`)
}

function replicaLogArtifacts(home, label) {
  const paths = []
  for (let index = 0; index < 2; index += 1) {
    const log = join(home, 'reports', `${label}.replica-${index}.log`)
    if (existsSync(`${log}.gz`)) paths.push(safeRelative(`${log}.gz`))
    else if (existsSync(log)) paths.push(safeRelative(log))
  }
  return paths
}

function recordReplicaLogArtifacts(record) {
  if (!record.database || !record.size || !record.scenario) return []
  const home = loadrigHome(record.database)
  if (record.scenario === 'startup') {
    const prefix = `startup-${record.database}-${record.size}-run${record.run}-${record.flag}`
    return [...replicaLogArtifacts(home, `${prefix}-cold`), ...replicaLogArtifacts(home, `${prefix}-restart`)]
  }
  if (!apiScenarios.includes(record.scenario)) return []
  return replicaLogArtifacts(home, `${record.scenario}-${record.size}-${record.concurrency}-run${record.run}-${record.flag}`)
}

function loadrigHome(database) {
  return join(SCRATCH, 'loadrig', database)
}

function loadrigDataRoot(database, size) {
  return join(SCRATCH, 'loadrig-data', database, size)
}

function portBase(database) {
  const dbIndex = databases.indexOf(database)
  return 48610 + Math.max(0, dbIndex) * 300
}

function loadrigEnv(database, size, concurrency, scenario, duration, warmup, telemetryEndpoint, seedDB = null) {
  const sizeSpec = sizeDefinitions[size]
  const concurrencySpec = concurrencyDefinitions[concurrency]
  const home = loadrigHome(database)
  const output = join(SCRATCH, 'results', 'loadrig', database, size, scenario, concurrency)
  mkdirSync(output, { recursive: true })
  const env = {
    LOADRIG_HOME: home,
    LOADRIG_DATA_ROOT: loadrigDataRoot(database, size),
    LOADRIG_PORT_BASE: String(portBase(database)),
    LOADRIG_CONTAINER_PREFIX: 'flow-codex-perf-benchmark',
    LOADRIG_ALLOW_PULL: '0',
    SCALE: String(sizeSpec.scale),
    FLOW_LOADRIG_ISSUES: String(sizeSpec.issues),
    FLOW_LOADRIG_USERS: String(sizeSpec.users),
    FLOW_LOADRIG_TEAMS: String(sizeSpec.teams),
    FLOW_LOADRIG_AGENT_POLLS: sizeSpec.agentPolls ? '1' : '0',
    FLOW_LOADRIG_SUFFIX: `${database}-${size}-${Date.now()}`,
    VUS: String(concurrencySpec.vus),
    THINK: concurrencySpec.think,
    STREAMS: String(concurrencySpec.streams),
    DURATION: duration,
    WARMUP: warmup,
    MODEL: 'fake',
    MIX: scenarioMixes[scenario] ?? '',
    FLOW_LOADRIG_AGENT_MAX: '0',
    FLOW_LOADRIG_SAMPLE: '1s',
    FLOW_LOADRIG_REQUEST_TIMEOUT: '30s',
    FLOW_LOG_LEVEL: 'warn',
    MAX_LOAD: String(MAX_LOAD_GUARD),
    FLOW_PERF_RESULT_DIR: output,
    GOMAXPROCS: '2',
    GOFLAGS: '-p=1',
    GOMAXPROCS_REPLICA: '2',
    GOMAXPROCS_SEED: '2',
    GOMAXPROCS_DRIVER: '2',
  }
  const extraEnv = ['FLOW_LOG_LEVEL=warn']
  if (seedDB) env.LOADRIG_SEED_DB = seedDB
  if (telemetryEndpoint && process.env.FLOW_PERF_TELEMETRY !== '0') {
    extraEnv.push(
      'FLOW_TELEMETRY_ENABLED=true',
      `OTEL_EXPORTER_OTLP_ENDPOINT=${telemetryEndpoint}`,
      `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT=${telemetryEndpoint}/v1/metrics`,
      'OTEL_EXPORTER_OTLP_INSECURE=true',
      'OTEL_TRACES_SAMPLER=always_off',
      'OTEL_METRIC_EXPORT_INTERVAL=1000',
      'OTEL_METRIC_EXPORT_TIMEOUT=5000',
    )
    return {
      ...env,
      EXTRA_ENV: extraEnv.join(' '),
      FLOW_TELEMETRY_ENABLED: 'true',
      OTEL_EXPORTER_OTLP_ENDPOINT: telemetryEndpoint,
      OTEL_TRACES_SAMPLER: 'always_off',
      OTEL_METRIC_EXPORT_INTERVAL: '1000',
      OTEL_METRIC_EXPORT_TIMEOUT: '5000',
    }
  }
  env.EXTRA_ENV = extraEnv.join(' ')
  return env
}

async function ensureLoadrigBuilt(home) {
  const binary = join(home, 'bin/flow-server')
  const testBinary = join(home, 'bin/loadrig.test')
  if (existsSync(binary) && existsSync(testBinary)) {
    const sources = ['loadrig_drive_test.go', 'memory_load_test.go']
    if (sources.some(file => statSync(testBinary).mtimeMs < statSync(join(ROOT, 'api/cmd/server', file)).mtimeMs)) {
      await runChecked(HEAVY, ['go', 'test', '-tags', 'loadtest', '-c', '-o', testBinary, './cmd/server'], {
        cwd: join(ROOT, 'api'),
        env: { GOMAXPROCS: '2', GOFLAGS: '-p=1' },
        logPath: join(SCRATCH, 'logs', 'loadrig-test-rebuild.log'), timeoutMs: 30 * 60 * 1000,
      })
    }
    return
  }
  await runChecked(HEAVY, [LOADRIG_SCRIPT, 'build'], {
    env: {
      LOADRIG_HOME: home,
      LOADRIG_CONTAINER_PREFIX: 'flow-codex-perf-benchmark',
      GOMAXPROCS: '2',
      GOFLAGS: '-p=1',
    },
    logPath: join(SCRATCH, 'logs', 'loadrig-build.log'),
    echo: true,
    timeoutMs: 30 * 60 * 1000,
  })
}

function loadrigReportPath(home, label) {
  return join(home, 'reports', `${label}.json`)
}

function loadrigStartupPath(home, index = 0) {
  return join(home, 'run', `replica-${index}.startup`)
}

function loadrigTopology(database) {
  return database === 'mysql' ? 'mysql2' : database === 'postgres' ? 'pg2' : 'sqlite'
}

function loadrigSnapshotName(size) {
  return `flow_seed_${size}`
}

function loadrigFixturePath(database, size) {
  return join(loadrigDataRoot(database, size), `${loadrigTopology(database)}-out`, 'fixture.json')
}

function loadrigSnapshotPath(database, size) {
  const dataRoot = loadrigDataRoot(database, size)
  if (database === 'sqlite') return join(dataRoot, `sqlite-${loadrigSnapshotName(size)}`)
  const snapshotRoot = join(dataRoot, 'snapshots')
  const gzipPath = join(snapshotRoot, `${loadrigSnapshotName(size)}.sql.gz`)
  return existsSync(gzipPath) ? gzipPath : join(snapshotRoot, `${loadrigSnapshotName(size)}.sql`)
}

async function ensureLoadrigSeed({ database, size, env, seeded }) {
  if (seeded.has(size)) return
  const topology = loadrigTopology(database)
  const dataRoot = loadrigDataRoot(database, size)
  mkdirSync(dataRoot, { recursive: true })
  const fixturePath = loadrigFixturePath(database, size)
  const snapshotPath = loadrigSnapshotPath(database, size)
  if (existsSync(fixturePath) && existsSync(snapshotPath)) {
    await waitForRunHeadroom(`${database}/${size} snapshot restore`)
    await runChecked(HEAVY, [LOADRIG_SCRIPT, 'restore', topology, loadrigSnapshotName(size)], {
      env,
      logPath: join(SCRATCH, 'logs', `restore-${database}-${size}.log`),
      echo: true,
      timeoutMs: 4 * 60 * 60 * 1000,
    })
  } else {
    await waitForRunHeadroom(`${database}/${size} seed`)
    const seedEnv = {
      ...env,
      ...(size === 'large'
        ? { FLOW_RECORD_SPOOL_MAX_BYTES: String(8 * 1024 ** 3) }
        : {}),
    }
    await runChecked(HEAVY, [LOADRIG_SCRIPT, 'seed', topology], {
      env: seedEnv,
      logPath: join(SCRATCH, 'logs', `seed-${database}-${size}.log`),
      echo: true,
      timeoutMs: 4 * 60 * 60 * 1000,
    })
    await waitForRunHeadroom(`${database}/${size} snapshot`)
    await runChecked(HEAVY, [LOADRIG_SCRIPT, 'snapshot', topology, loadrigSnapshotName(size)], {
      env,
      logPath: join(SCRATCH, 'logs', `snapshot-${database}-${size}.log`),
      echo: true,
      timeoutMs: 4 * 60 * 60 * 1000,
    })
  }
  if (!existsSync(loadrigFixturePath(database, size))) {
    throw new Error(`load rig seed did not produce ${loadrigFixturePath(database, size)}`)
  }
  seeded.add(size)
}

async function cleanupLoadrigDatabase({ database, env }) {
  await runChecked(HEAVY, [LOADRIG_SCRIPT, 'down'], {
    env,
    logPath: join(SCRATCH, 'logs', `down-${database}.log`),
    timeoutMs: 10 * 60 * 1000,
    guard: false,
  }).catch(error => {
    process.stderr.write(`load rig cleanup failed for ${database}: ${error.message}\n`)
  })
}

function loadrigMetricURLs(envBase) {
  const base = Number(envBase.LOADRIG_PORT_BASE)
  return [0, 1].map(index => `http://127.0.0.1:${base + 10 + index}`)
}

async function fetchArtifact(url, path, timeoutMs = 30_000) {
  try {
    const response = await fetch(url, { signal: AbortSignal.timeout(timeoutMs) })
    if (!response.ok) return { status: response.status, path: null }
    const bytes = Buffer.from(await response.arrayBuffer())
    writeFileSync(path, bytes)
    return { status: response.status, path: safeRelative(path), bytes: bytes.length }
  } catch (error) {
    return { status: 'unavailable', path: null, error: String(error.message ?? error) }
  }
}

function startPprofCapture(metricURLs, output, label) {
  if (process.env.FLOW_PERF_PPROF !== '1' || metricURLs.length === 0) {
    return { promise: Promise.resolve({ enabled: false, profiles: [] }), finish: async () => ({ enabled: false, profiles: [] }) }
  }
  const profileDir = join(output, 'pprof', label)
  mkdirSync(profileDir, { recursive: true })
  const cpuPath = join(profileDir, 'cpu.pprof')
  const cpuPromise = fetchArtifact(`${metricURLs[0]}/debug/pprof/profile?seconds=${process.env.FLOW_PERF_PPROF_SECONDS ?? '5'}`, cpuPath, 120_000)
  return {
    promise: cpuPromise,
    async finish() {
      const cpu = await cpuPromise
      const profiles = [cpu]
      for (const [index, url] of metricURLs.entries()) {
        profiles.push(await fetchArtifact(`${url}/debug/pprof/heap`, join(profileDir, `replica-${index}-heap.pprof`)))
        profiles.push(await fetchArtifact(`${url}/debug/pprof/goroutine?debug=1`, join(profileDir, `replica-${index}-goroutine.txt`)))
      }
      return { enabled: true, profiles }
    },
  }
}

function runRecordBase({ scenario, database, size, concurrency, flag, run }) {
  return {
    schemaVersion: 1,
    scenario,
    database,
    size,
    concurrency,
    flag,
    run,
    startedAt: now(),
    sizeDefinition: sizeDefinitions[size],
    concurrencyDefinition: concurrencyDefinitions[concurrency],
  }
}

function recordKey(record) {
  return [record.scenario, record.database, record.size, record.concurrency, record.flag, record.run].join('|')
}

function extractLoadrigMetrics(report, databaseMetrics = null) {
  const overall = report.overall ?? {}
  const replicas = report.replicas ?? []
  const maxRSS = Math.max(0, ...replicas.map(value => Number(value.maxRSSMiB) || 0), ...replicas.map(value => Number(value.peakRSSMiB) || 0))
  const cpu = replicas.reduce((sum, value) => sum + (Number(value.cpuSeconds) || 0), 0)
  const classes = report.classes ?? {}
  const ops = report.ops ?? {}
  const hotspotOps = Object.entries(ops)
    .map(([name, value]) => ({ name, p95Ms: value.p95Ms ?? null, p99Ms: value.p99Ms ?? null, rps: value.rps ?? 0, errors: (value.status5xx ?? 0) + (value.networkErrors ?? 0) + (value.timeouts ?? 0) }))
    .sort((a, b) => (b.p95Ms ?? -1) - (a.p95Ms ?? -1))
    .slice(0, 15)
  const metadataRefusals = {}
  const metadataCounters = {}
  for (const replica of replicas) {
    for (const [name, value] of Object.entries(replica.counters ?? {})) {
      if (!Number.isFinite(Number(value))) continue
      if (/rejected|refusal|Refusals|refusals|budget/i.test(name) && Number(value) !== 0) {
        metadataRefusals[name] = (metadataRefusals[name] ?? 0) + Number(value)
      }
      if (/rejected|refusal|Refusals|refusals|budget/i.test(name)) {
        metadataCounters[name] = (metadataCounters[name] ?? 0) + Number(value)
      }
    }
  }
  const metadataPeak = replicas.reduce((peak, replica) => Math.max(
    peak,
    Number(replica.peakColdSlotWaiting) || 0,
    Number(replica.peakColdSlotsHeld) || 0,
  ), 0)
  return {
    projectViewerPages: report.projectViewerPages,
    requests: overall.count ?? 0,
    throughputRps: overall.rps ?? 0,
    latencyMs: { p50: overall.p50Ms ?? null, p95: overall.p95Ms ?? null, p99: overall.p99Ms ?? null, max: overall.maxMs ?? null },
    errors: { status4xx: overall.status4xx ?? 0, status5xx: overall.status5xx ?? 0, network: overall.networkErrors ?? 0, timeouts: overall.timeouts ?? 0, errorRate: overall.errorRate ?? 0 },
    maxRSSMiB: maxRSS || null,
    cpuSeconds: cpu || null,
    classes,
    ops,
    hotspotOps,
    realtime: report.realtime ?? {},
    // Single-workspace gate counters of the run (writeMu holds, full reloads,
    // Redis workspace lock by route, 503s by cause, read sources).
    gate: report.gate ?? null,
    replicas,
    database: databaseMetrics ?? {
      status: 'unavailable',
      queryCount: null,
      queryTimeMs: null,
      byRoute: {},
      reason: 'OTLP telemetry collector disabled',
    },
    metadataWork: {
      budgetUsedBytes: databaseMetrics?.metadataWork?.budgetUsedBytes ?? null,
      budgetLimitBytes: databaseMetrics?.metadataWork?.budgetLimitBytes ?? null,
      budgetPeakBytes: databaseMetrics?.metadataWork?.budgetPeakBytes ?? null,
      budgetPeakStatus: databaseMetrics?.metadataWork?.budgetPeakBytes === null ||
        databaseMetrics?.metadataWork?.budgetPeakBytes === undefined ? 'unavailable' : 'ok',
      peakAdmissionIndicators: metadataPeak,
      refusals: {
        ...metadataRefusals,
        ...(databaseMetrics?.metadataWork?.refusals ? { telemetry: databaseMetrics.metadataWork.refusals } : {}),
      },
      counters: metadataCounters,
    },
    memoryBudget: {
      peakBytes: databaseMetrics?.memoryBudget?.peakBytes ?? null,
    },
  }
}

async function runLoadrigApi({ scenarios, database, size, concurrency, flagsToRun, runs, duration, warmup, outputRoot, pass, onRecord, completedKeys }) {
  const scenarioNames = scenarios
  const home = pass.home
  const telemetry = process.env.FLOW_PERF_TELEMETRY === '0' ? null : await startTelemetryCollector()
  const firstScenario = scenarioNames[0]
  const envBase = loadrigEnv(database, size, concurrency, firstScenario, duration, warmup, telemetry?.endpoint, loadrigSnapshotName(size))
  await waitForRunHeadroom(`${database}/${size}/${concurrency} load-rig build`)
  await ensureLoadrigBuilt(home)
  await waitForRunHeadroom(`${database}/${size} seed`)
  try {
    await ensureLoadrigSeed({ database, size, env: envBase, seeded: pass.seeded })
  } catch (error) {
    await telemetry?.close()
    throw error
  }
  const records = []
  const logRoot = join(SCRATCH, 'logs', database, size)
  const topology = loadrigTopology(database)
  try {
    for (const flag of flagsToRun) {
      const pending = scenarioNames.flatMap(scenario =>
        Array.from({ length: runs }, (_, index) => index + 1)
          .filter(run => !completedKeys?.has([scenario, database, size, concurrency, flag, run].join('|')))
          .map(run => ({ scenario, run })),
      )
      if (!pending.length) continue
      await waitForRunHeadroom(`${database}/${size}/${concurrency}/${flag} server start`)
      const loadAdmission = concurrency === '200' || concurrency === 'burst'
        ? await waitForLowLoad(`${database}/${size}/${concurrency}/${flag} server start`)
        : { ok: true }
      if (!loadAdmission.ok) {
        for (const { scenario, run } of pending) {
          const record = {
            ...runRecordBase({ scenario, database, size, concurrency, flag, run }),
            seedSnapshot: loadrigSnapshotName(size),
            finishedAt: now(),
            elapsedMs: loadAdmission.waitedMs,
            status: 'not-measurable',
            commands: [commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology])],
            artifact: null,
            logArtifacts: [],
            profiling: { enabled: false, profiles: [] },
            machine: {
              samples: loadAdmission.samples,
              minimumFreeMemoryBytes: Math.min(...loadAdmission.samples.map(sample => sample.freeMemoryBytes).filter(Number.isFinite)),
              minimumFreeDiskBytes: Math.min(...loadAdmission.samples.map(sample => sample.freeDiskBytes).filter(Number.isFinite)),
              peakLoadAverage1m: Math.max(...loadAdmission.samples.map(sample => sample.loadAverage?.[0]).filter(Number.isFinite)),
            },
            metrics: null,
            failure: {
              kind: 'load-admission-timeout',
              reason: 'not measurable on this machine',
              admissionLimit: LOW_LOAD_ADMISSION,
              serverGuard: MAX_LOAD_GUARD,
              observedLoad: loadAdmission.observedLoad,
              waitedMs: loadAdmission.waitedMs,
            },
          }
          records.push(record)
          onRecord?.(record)
        }
        continue
      }
      const startLabel = `${firstScenario}-${size}-${concurrency}-${flag}`
      let startResult
      let sessionStarted = false
      try {
        startResult = await runChecked(HEAVY, [LOADRIG_SCRIPT, 'start', topology], {
          env: { ...envBase, ...admissionEnv(concurrency, loadAdmission) },
          logPath: join(logRoot, `${startLabel}-start.log`),
          echo: true,
          timeoutMs: 60 * 60 * 1000,
        })
        sessionStarted = true
        const startup = []
        for (let index = 0; index < 2; index += 1) {
          const startupPath = loadrigStartupPath(home, index)
          if (existsSync(startupPath)) startup.push(Number(readFileSync(startupPath, 'utf8').trim()))
        }
        for (const { scenario, run } of pending) {
          const env = loadrigEnv(database, size, concurrency, scenario, duration, warmup, telemetry?.endpoint, loadrigSnapshotName(size))
          const output = join(outputRoot, scenario, concurrency)
          mkdirSync(output, { recursive: true })
          await waitForRunHeadroom(`${database}/${size}/${scenario}/${concurrency}/${flag}/run${run}`)
          const runAdmission = concurrency === '200' || concurrency === 'burst'
            ? await waitForLowLoad(`${database}/${size}/${scenario}/${concurrency}/${flag}/run${run}`)
            : { ok: true }
          const label = `${scenario}-${size}-${concurrency}-run${run}-${flag}`
          const base = runRecordBase({ scenario, database, size, concurrency, flag, run })
          base.seedSnapshot = loadrigSnapshotName(size)
          if (!runAdmission.ok) {
            const record = {
              ...base,
              finishedAt: now(),
              elapsedMs: runAdmission.waitedMs,
              status: 'not-measurable',
              commands: [commandLabel(HEAVY, [LOADRIG_SCRIPT, 'drive', label])],
              artifact: null,
              logArtifacts: [],
              profiling: { enabled: false, profiles: [] },
              machine: {
                samples: runAdmission.samples,
                minimumFreeMemoryBytes: Math.min(...runAdmission.samples.map(sample => sample.freeMemoryBytes).filter(Number.isFinite)),
                minimumFreeDiskBytes: Math.min(...runAdmission.samples.map(sample => sample.freeDiskBytes).filter(Number.isFinite)),
                peakLoadAverage1m: Math.max(...runAdmission.samples.map(sample => sample.loadAverage?.[0]).filter(Number.isFinite)),
              },
              metrics: null,
              failure: {
                kind: 'load-admission-timeout',
                reason: 'not measurable on this machine',
                admissionLimit: LOW_LOAD_ADMISSION,
                serverGuard: MAX_LOAD_GUARD,
                observedLoad: runAdmission.observedLoad,
                waitedMs: runAdmission.waitedMs,
              },
            }
            records.push(record)
            onRecord?.(record)
            continue
          }
          const started = Date.now()
          const machine = startMachineSampling()
          let driveResult
          let report = null
          let profiling = { enabled: false, profiles: [] }
          let machineObservation
          try {
            telemetry?.reset()
            const pprof = startPprofCapture(loadrigMetricURLs(env), output, label)
            driveResult = await runChecked(HEAVY, [LOADRIG_SCRIPT, 'drive', label], {
              env: { ...env, ...admissionEnv(concurrency, runAdmission) },
              logPath: join(logRoot, `${label}-drive.log`),
              echo: true,
              timeoutMs: Math.max(10 * 60 * 1000, (durationSeconds(duration, 60) + durationSeconds(warmup, 5) + 60) * 1000),
            })
            await new Promise(resolveDelay => setTimeout(resolveDelay, 500))
            profiling = await pprof.finish()
            const reportPath = loadrigReportPath(home, label)
            report = existsSync(reportPath) ? readJSON(reportPath) : null
            const artifactPath = join(output, `${label}.json`)
            if (report) writeFileSync(artifactPath, `${JSON.stringify(report, null, 2)}\n`)
            machineObservation = machine.stop()
            const record = {
              ...base,
              finishedAt: now(),
              elapsedMs: Date.now() - started,
              status: report ? 'ok' : 'failed',
              commands: [
                commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology]),
                commandLabel(HEAVY, [LOADRIG_SCRIPT, 'drive', label]),
              ],
              startupSeconds: startup,
              artifact: safeRelative(artifactPath),
              logArtifacts: [
                safeRelative(join(logRoot, `${startLabel}-start.log`)),
                safeRelative(join(logRoot, `${label}-drive.log`)),
                ...replicaLogArtifacts(home, label),
              ],
              profiling,
              machine: machineObservation,
              metrics: report ? extractLoadrigMetrics(report, telemetry?.snapshot()) : null,
              failure: report ? null : { startExit: startResult.code, driveExit: driveResult.code },
            }
            if (scenario === 'projects' && report && !(report.projectViewerPages > 0)) {
              record.status = 'failed'
              record.failure = { reason: 'No measured project.first response used the viewer projection' }
            }
            records.push(record)
            onRecord?.(record)
          } catch (error) {
            machineObservation = machine.stop()
            if (error instanceof ResourceGuardError) throw error
            if (error.admission) {
              error.admission.waitedMs += runAdmission.waitedMs
              const record = notMeasurableRecord(base, error.admission, [commandLabel(HEAVY, [LOADRIG_SCRIPT, 'drive', label])], machineObservation, [safeRelative(join(logRoot, `${label}-drive.log`))])
              records.push(record)
              onRecord?.(record)
              continue
            }
            const failure = { message: error.message, startExit: startResult?.code ?? null, driveExit: driveResult?.code ?? null }
            const record = {
              ...base,
              finishedAt: now(),
              elapsedMs: Date.now() - started,
              status: 'failed',
              commands: [
                commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology]),
                commandLabel(HEAVY, [LOADRIG_SCRIPT, 'drive', label]),
              ],
              artifact: null,
              logArtifacts: [
                safeRelative(join(logRoot, `${startLabel}-start.log`)),
                safeRelative(join(logRoot, `${label}-drive.log`)),
                ...replicaLogArtifacts(home, label),
              ],
              profiling,
              machine: machineObservation,
              metrics: null,
              failure,
            }
            records.push(record)
            onRecord?.(record)
          }
        }
      } catch (error) {
        if (error instanceof ResourceGuardError) throw error
        if (error.admission) error.admission.waitedMs += loadAdmission.waitedMs
        for (const { scenario, run } of pending) {
          if (records.some(record => record.scenario === scenario && record.run === run && record.flag === flag)) continue
          const label = `${scenario}-${size}-${concurrency}-run${run}-${flag}`
          if (error.admission) {
            const base = runRecordBase({ scenario, database, size, concurrency, flag, run })
            const record = notMeasurableRecord(base, error.admission, [commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology])], null, [safeRelative(join(logRoot, `${startLabel}-start.log`))])
            records.push(record)
            onRecord?.(record)
            continue
          }
          const record = {
            ...runRecordBase({ scenario, database, size, concurrency, flag, run }),
            seedSnapshot: loadrigSnapshotName(size),
            finishedAt: now(),
            elapsedMs: 0,
            status: 'failed',
            commands: [commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology])],
            artifact: null,
            logArtifacts: [safeRelative(join(logRoot, `${startLabel}-start.log`))],
            profiling: { enabled: false, profiles: [] },
            machine: { samples: [], minimumFreeMemoryBytes: null, peakLoadAverage1m: null },
            metrics: null,
            failure: { message: error.message, startExit: startResult?.code ?? null },
          }
          records.push(record)
          onRecord?.(record)
        }
      } finally {
        if (sessionStarted) {
          await runChecked(HEAVY, [LOADRIG_SCRIPT, 'stop'], {
            env: envBase,
            logPath: join(logRoot, `${startLabel}-stop.log`),
            timeoutMs: 2 * 60 * 1000,
            guard: false,
          }).catch(error => {
            process.stderr.write(`load rig stop failed for ${startLabel}: ${error.message}\n`)
          })
        }
      }
    }
  } finally {
    await telemetry?.close()
  }
  return records
}

function parseJSONLines(text) {
  const values = []
  for (const line of text.split('\n')) {
    const trimmed = line.trim()
    if (!trimmed.startsWith('{') || !trimmed.endsWith('}')) continue
    try {
      values.push(JSON.parse(trimmed))
    } catch {}
  }
  return values
}

async function runDocuments({ size, runs, flagsToRun, server, completedKeys, onRecord }) {
  const home = loadrigHome('sqlite')
  await ensureLoadrigBuilt(home)
  const binary = server ?? join(home, 'bin/flow-server')
  const sizes = size === 'small' ? '50000' : size === 'medium' ? '3000000' : '24000000'
  for (let run = 1; run <= runs; run += 1) {
    for (const flag of flagsToRun) {
      const mode = `after-${flag}`
      const checkpoints = flag === 'on'
      const recordKey = ['documents', 'sqlite', size, '1', flag, run].join('|')
      if (completedKeys?.has(recordKey)) continue
      const label = `documents-${size}-run${run}-${mode}`
      const scratch = join(SCRATCH, 'documents', size, `run-${run}-${mode}`)
      mkdirSync(scratch, { recursive: true })
      const args = [join(ROOT, 'scripts/bench-document-perf.mjs'), binary, 'after', scratch, String(43278 + run), '5', sizes]
      const env = {
        DOCUMENT_PERF_CHECKPOINTS: checkpoints ? 'true' : 'false',
        DOCUMENT_PERF_ARCHIVE_LOGS: 'true',
        FLOW_LOG_LEVEL: 'warn',
        GOMAXPROCS: '2',
        GOFLAGS: '-p=1',
      }
      const logPath = join(SCRATCH, 'logs', `${label}.log`)
      await waitForRunHeadroom(`documents/${size}/${mode}/run${run}`)
      const base = {
        ...runRecordBase({ scenario: 'documents', database: 'sqlite', size, concurrency: '1', flag, run }),
        sizeDefinition: { markdownBytes: Number(sizes) },
      }
      const machine = startMachineSampling()
      const command = [NODE, '--experimental-transform-types', ...args]
      const invocation = runChild(HEAVY, command, {
        env,
        logPath,
        echo: true,
        timeoutMs: 90 * 60 * 1000,
      })
      let result, machineObservation
      try { result = await invocation.result } finally { machineObservation = machine.stop() }
      const rows = parseJSONLines(result.output)
      const sample = rows.find(value => value.markdownBytes && Number.isInteger(value.samples))
      const diagnostics = rows.filter(value => value.readErrors || value.error)
      const ok = result.code === 0 && sample
      const serverLogs = readdirSync(scratch).filter(name => name.endsWith('.server.log.gz')).map(name => safeRelative(join(scratch, name)))
      onRecord({
        ...base, mode,
        finishedAt: now(),
        status: ok ? 'ok' : 'failed',
        commands: [commandLabel(HEAVY, ['env', `DOCUMENT_PERF_CHECKPOINTS=${checkpoints}`, ...command])],
        artifact: safeRelative(logPath),
        logArtifacts: [safeRelative(logPath), ...serverLogs],
        machine: machineObservation,
        metrics: { ...(sample ?? { markdownBytes: Number(sizes) }), diagnostics },
        failure: ok ? null : { exitCode: result.code, signal: result.signal, message: diagnostics.find(value => value.error)?.error ?? null },
      })
    }
  }
}

async function runMemory({ size, concurrency, runs, duration, output, completedKeys, onRecord }) {
  const home = loadrigHome('sqlite')
  const spec = concurrencyDefinitions[concurrency]
  mkdirSync(output, { recursive: true })
  for (let run = 1; run <= runs; run += 1) {
    const base = runRecordBase({ scenario: 'memory', database: 'sqlite', size, concurrency, flag: 'on', run })
    if (completedKeys?.has(recordKey(base))) continue
    const label = `memory-${size}-${concurrency}-run${run}`
    const reportPath = join(output, `${label}.json`)
    const logPath = join(SCRATCH, 'logs', `${label}.log`)
    const archivedLog = safeRelative(`${logPath}.gz`)
    const profiles = concurrency === '50' && run === 1 ? [join(output, `${label}-cpu.pprof`), join(output, `${label}-heap.pprof`)] : []
    const args = [LOADRIG_SCRIPT, 'admitted', join(home, 'bin/loadrig.test'), '-test.run', '^TestLoadLargeWorkspace$', '-test.timeout', '10m', '-test.v', `-perf-memory-think=${spec.think}`]
    if (profiles.length) args.push(`-test.cpuprofile=${profiles[0]}`, `-test.memprofile=${profiles[1]}`)
    const commands = [commandLabel(HEAVY, args)]
    const scale = { small: 0.1, medium: 1, large: 4.76 }[size]
    const env = {
      LOADRIG_HOME: home,
      MAX_LOAD: String(MAX_LOAD_GUARD),
      FLOW_LOAD_SCALE: String(scale),
      FLOW_LOAD_CONCURRENCY: String(spec.vus),
      FLOW_LOAD_DURATION: duration,
      FLOW_LOAD_WRITE_EVERY: '2s',
      FLOW_LOAD_REPORT: reportPath,
      FLOW_LOG_LEVEL: 'warn',
      GOMAXPROCS: '2',
      GOFLAGS: '-p=1',
      GOMEMLIMIT: process.env.GOMEMLIMIT ?? '1536MiB',
      TMPDIR: SCRATCH,
    }
    await waitForRunHeadroom(label)
    await ensureLoadrigBuilt(home)
    const admission = concurrency === '200' || concurrency === 'burst' ? await waitForLowLoad(label) : { ok: true }
    if (!admission.ok) {
      onRecord(notMeasurableRecord(base, admission, commands))
      continue
    }
    rmSync(reportPath, { force: true })
    const machine = startMachineSampling()
    const invocation = runChild(HEAVY, args, {
      env: { ...env, ...admissionEnv(concurrency, admission) },
      cwd: output,
      logPath,
      timeoutMs: 20 * 60 * 1000,
    })
    let result, machineObservation
    try { result = await invocation.result } finally {
      machineObservation = machine.stop()
      if (existsSync(logPath)) execFileSync('gzip', ['-f', logPath])
    }
    const missed = result.code === 75 && admissionFromShell(result.output)
    if (missed) {
      missed.waitedMs += admission.waitedMs
      onRecord(notMeasurableRecord(base, missed, commands, machineObservation, [archivedLog]))
      continue
    }
    const report = existsSync(reportPath) ? readJSON(reportPath) : null
    const ok = result.code === 0 && report
    const requests = Object.values(report?.routes ?? {}).reduce((total, route) => total + route.count, 0)
    const errors = Object.values(report?.routes ?? {}).reduce((total, route) => total + route.errors, 0)
    const capturedProfiles = profiles.filter(existsSync).map(safeRelative)
    onRecord({
      ...base,
      sizeDefinition: { scale, issues: 80, notes: 'Two in-process replicas share SQLite and miniredis. Scale applies to synthetic metadata collections.' },
      finishedAt: now(),
      status: ok ? 'ok' : 'failed',
      commands,
      artifact: report ? safeRelative(reportPath) : archivedLog,
      logArtifacts: [archivedLog],
      machine: machineObservation,
      profiling: { enabled: profiles.length > 0, profiles: capturedProfiles },
      metrics: report ? { ...report, requests, errors: { count: errors, errorRate: requests ? errors / requests : null } } : null,
      failure: ok ? null : { exitCode: result.code, signal: result.signal },
    })
    rmSync(join(output, 'loadrig.test'), { force: true })
  }
}

async function runStartup({ database, size, runs, pass, onRecord, completedKeys }) {
  const home = pass.home
  const env = loadrigEnv(database, size, '1', 'startup', '1s', '0s', null, loadrigSnapshotName(size))
  await ensureLoadrigBuilt(home)
  await ensureLoadrigSeed({ database, size, env, seeded: pass.seeded })
  const topology = loadrigTopology(database)
  const records = []
  for (let run = 1; run <= runs; run += 1) {
    for (const flag of ['on']) {
      const recordKey = ['startup', database, size, '1', flag, run].join('|')
      if (completedKeys?.has(recordKey)) continue
      const label = `startup-${database}-${size}-run${run}-${flag}`
      const startLog = join(SCRATCH, 'logs', `${label}.log`)
      const coldReplicaLabel = `${label}-cold`
      const restartReplicaLabel = `${label}-restart`
      await waitForRunHeadroom(`${database}/${size}/startup/${flag}/run${run}`)
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'start', topology], { env, logPath: startLog, echo: true, timeoutMs: 60 * 60 * 1000 })
      const first = [0, 1].map(index => loadrigStartupPath(home, index)).filter(existsSync).map(path => Number(readFileSync(path, 'utf8').trim()))
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'stop'], { env, logPath: join(SCRATCH, 'logs', `${label}-stop-1.log`), timeoutMs: 2 * 60 * 1000 })
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'archive', coldReplicaLabel], { env, logPath: join(SCRATCH, 'logs', `${coldReplicaLabel}-archive.log`), timeoutMs: 2 * 60 * 1000 })
      await waitForRunHeadroom(`${database}/${size}/startup/${flag}/run${run} restart`)
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'start', topology], { env, logPath: join(SCRATCH, 'logs', `${label}-restart.log`), echo: true, timeoutMs: 60 * 60 * 1000 })
      const restart = [0, 1].map(index => loadrigStartupPath(home, index)).filter(existsSync).map(path => Number(readFileSync(path, 'utf8').trim()))
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'stop'], { env, logPath: join(SCRATCH, 'logs', `${label}-stop-2.log`), timeoutMs: 2 * 60 * 1000 })
      await runChecked(HEAVY, [LOADRIG_SCRIPT, 'archive', restartReplicaLabel], { env, logPath: join(SCRATCH, 'logs', `${restartReplicaLabel}-archive.log`), timeoutMs: 2 * 60 * 1000 })
      const record = {
        ...runRecordBase({ scenario: 'startup', database, size, concurrency: '1', flag, run }),
        seedSnapshot: loadrigSnapshotName(size),
        finishedAt: now(),
        status: 'ok',
        commands: [
          commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology]),
          commandLabel(HEAVY, [LOADRIG_SCRIPT, 'stop']),
          commandLabel(HEAVY, [LOADRIG_SCRIPT, 'start', topology]),
        ],
        metrics: { coldStartSeconds: first, restartSeconds: restart },
        logArtifacts: [
          safeRelative(startLog),
          safeRelative(join(SCRATCH, 'logs', `${label}-restart.log`)),
          safeRelative(join(SCRATCH, 'logs', `${label}-stop-1.log`)),
          safeRelative(join(SCRATCH, 'logs', `${label}-stop-2.log`)),
          safeRelative(join(SCRATCH, 'logs', `${coldReplicaLabel}-archive.log`)),
          safeRelative(join(SCRATCH, 'logs', `${restartReplicaLabel}-archive.log`)),
          ...replicaLogArtifacts(home, coldReplicaLabel),
          ...replicaLogArtifacts(home, restartReplicaLabel),
        ],
      }
      records.push(record)
      onRecord?.(record)
    }
  }
  return records
}

async function runFrontend({ size, runs, output, completedKeys, previousResults, build, onRecord }) {
  const config = join(ROOT, 'web/playwright.performance.config.ts')
  const web = join(ROOT, 'web')
  const home = loadrigHome('sqlite')
  const playwright = join(web, 'node_modules/.bin/playwright')
  const args = [playwright, 'test', '--config', config, '--workers=1']
  for (let run = 1; run <= runs; run += 1) {
    const base = runRecordBase({ scenario: 'frontend', database: 'sqlite', size, concurrency: '1', flag: 'on', run })
    if (completedKeys?.has(recordKey(base))) continue
    if (!existsSync(playwright)) {
      onRecord({ ...base, finishedAt: now(), status: 'unavailable', unavailable: ['Install the repository web dependencies with npm ci.'] })
      continue
    }
    if (!build.ready) {
      await waitForRunHeadroom('frontend production build')
      await ensureLoadrigBuilt(home)
      await runChecked(HEAVY, ['npm', 'run', 'build'], { cwd: web, logPath: join(SCRATCH, 'logs', 'frontend-build.log'), timeoutMs: 600_000 })
      build.ready = true
    }
    const logPath = join(SCRATCH, 'logs', `frontend-${size}-run${run}.log`)
    const apiLog = join(SCRATCH, 'frontend', size, `run-${run}.api.log`)
    const resultDir = join(SCRATCH, 'frontend', size, `run-${run}-test-results`)
    const configPath = join(dirname(resultDir), 'server.yaml')
    const env = {
      FLOW_E2E_WEB_MODE: 'preview',
      FLOW_PERF_BENCHMARK_ONLY: '1',
      FLOW_PERF_WORKSPACE_SIZE: size,
      FLOW_E2E_DATABASE_PATH: join(SCRATCH, 'frontend', size, `run-${run}.db`),
      FLOW_E2E_API_BIN: join(home, 'bin/flow-server'),
      FLOW_E2E_API_LOG: apiLog,
      FLOW_E2E_PERF_JSON: join(output, `frontend-${size}-run${run}.json`),
      FLOW_CONFIG_FILE: configPath,
      FLOW_DATABASE_DRIVER: 'sqlite',
      FLOW_STORAGE_LOCAL_PATH: join(SCRATCH, 'frontend', size, `run-${run}-uploads`),
      FLOW_LOG_LEVEL: 'warn',
      GOMAXPROCS: '2',
      GOFLAGS: '-p=1',
    }
    mkdirSync(dirname(env.FLOW_E2E_API_LOG), { recursive: true })
    await waitForRunHeadroom(`frontend/${size}/run${run}`)
    writeFileSync(configPath, 'server:\n  database:\n    driver: sqlite\n')
    const previous = previousResults.find(record => recordKey(record) === recordKey(base))?.metrics?.frontend
    if (previous) {
      mkdirSync(output, { recursive: true })
      writeJSONAtomic(env.FLOW_E2E_PERF_JSON, previous)
    } else {
      rmSync(env.FLOW_E2E_PERF_JSON, { force: true })
    }
    const machine = startMachineSampling()
    const invocation = runChild(HEAVY, [...args, '--output', resultDir], {
      cwd: web,
      env,
      logPath,
      echo: true,
      timeoutMs: 60 * 60 * 1000,
    })
    let result, machineObservation
    try { result = await invocation.result } finally {
      machineObservation = machine.stop()
      if (existsSync(apiLog)) execFileSync('gzip', ['-f', apiLog])
    }
    const payload = existsSync(env.FLOW_E2E_PERF_JSON) ? readJSON(env.FLOW_E2E_PERF_JSON) : null
    const rows = payload?.rows ?? []
    const navigation = rows.map(row => row.navigationMs).filter(Number.isFinite)
    const errors = rows.filter(row => row.error).length
    const ok = result.code === 0 && payload?.size === size && rows.length === 28 && errors === 0
    onRecord({
      ...base,
      finishedAt: now(),
      status: ok ? 'ok' : 'failed',
      commands: [commandLabel(HEAVY, ['npm', 'run', 'build']), commandLabel(HEAVY, args)],
      artifact: existsSync(env.FLOW_E2E_PERF_JSON) ? safeRelative(env.FLOW_E2E_PERF_JSON) : safeRelative(logPath),
      logArtifacts: [safeRelative(logPath), ...[`${apiLog}.gz`, resultDir].filter(existsSync).map(safeRelative)],
      machine: machineObservation,
      metrics: payload ? {
        requests: rows.length,
        latencyMs: {
          p50: percentile(navigation, 0.5),
          p95: percentile(navigation, 0.95),
          p99: percentile(navigation, 0.99),
        },
        throughputRps: null,
        errors: { count: errors, errorRate: rows.length ? errors / rows.length : null },
        maxRSSMiB: null,
        frontend: payload,
      } : null,
      failure: ok ? null : {
        exitCode: result.code, signal: result.signal, rows: rows.length, errors,
        failedRoutes: rows.filter(row => row.error).map(row => pick(row, ['viewport', 'route', 'mode', 'error'])),
      },
    })
  }
}

function normalizeRecord(record) {
  const metrics = record.metrics ?? {}
  const latency = metrics.latencyMs ?? {}
  const databaseMetrics = metrics.database ?? {}
  const metadataWork = metrics.metadataWork ?? {}
  const refusalCount = Object.values(metadataWork.refusals ?? {})
    .map(value => Number(value))
    .filter(Number.isFinite)
    .reduce((sum, value) => sum + value, 0)
  const documentP50 = metrics.saveP50Ms ?? metrics.openP50Ms ?? null
  const documentP95 = metrics.saveP95Ms ?? metrics.openP95Ms ?? null
  const documentRSS = metrics.peakRSSMiB ?? metrics.savePeakRSSMiB ?? null
  const logArtifacts = [
    ...(record.logArtifacts ?? []),
    ...recordReplicaLogArtifacts(record),
  ].map(preferCompressedLog)
  return {
    ...record,
    ...(authRejection(record) ? { workloadStatus: 'auth-rejected' } : {}),
    ...(logArtifacts.length ? { logArtifacts: [...new Set(logArtifacts)] } : {}),
    normalized: {
      p50Ms: latency.p50 ?? metrics.p50Ms ?? documentP50,
      p95Ms: latency.p95 ?? metrics.p95Ms ?? documentP95,
      p99Ms: latency.p99 ?? metrics.p99Ms ?? null,
      throughputRps: metrics.throughputRps ?? null,
      errorRate: metrics.errors?.errorRate ?? (metrics.refusals?.length ? metrics.refusals.length / Math.max(1, metrics.samples ?? 0) : null),
      maxRSSMiB: metrics.maxRSSMiB ?? metrics.maxRSS ?? documentRSS,
      dbQueryCount: databaseMetrics.queryCount ?? null,
      dbQueryTimeMs: databaseMetrics.queryTimeMs ?? null,
      metadataWorkPeakBytes: metadataWork.budgetPeakBytes ?? null,
      metadataRefusalCount: refusalCount,
    },
  }
}

function authRejection(record) {
  const operations = Object.values(record.metrics?.ops ?? {})
  const requests = operations.reduce((sum, op) => sum + (op.count ?? 0), 0)
  const denied = operations.reduce((sum, op) => sum + (op.codes?.['401'] ?? 0), 0)
  return denied > 0 && denied * 2 >= requests ? { denied, requests } : null
}

function comparisonStatus(record) {
  return record.status === 'ok' && authRejection(record) ? 'auth-rejected' : record.status
}

function blockedTierFor(blockedTiers, database, size) {
  return (blockedTiers ?? []).find(value =>
    value.database === database && value.size === size && value.status === 'blocked',
  )
}

function buildCoverage(blockedTiers = []) {
  const rows = []
  for (const scenario of allScenarios) {
    for (const size of Object.keys(sizeDefinitions)) {
      for (const database of scenario === 'frontend' || scenario === 'documents' || scenario === 'memory' ? ['sqlite'] : databases) {
        for (const concurrency of scenario === 'startup' || scenario === 'frontend' || scenario === 'documents' ? ['1'] : Object.keys(concurrencyDefinitions)) {
          const scenarioFlags = scenario === 'frontend' || scenario === 'memory' ? ['on'] : scenario === 'documents' ? ['off', 'on'] : flags
          for (const flag of scenarioFlags) {
            const blocked = blockedTierFor(blockedTiers, database, size)
            rows.push({
              scenario,
              size,
              database,
              concurrency,
              flag,
              status: blocked ? 'blocked' : 'not-run',
              ...(blocked ? { reason: blocked.reason } : {}),
            })
          }
        }
      }
    }
  }
  return rows
}

function latestResultRecords(input) {
  if (Array.isArray(input)) return input
  return input.results ?? []
}

function summarizeCoverage(coverage, rollups) {
  const cellKey = row => [row.scenario, row.database, row.size, row.concurrency, row.flag].join('|')
  const byCell = new Map(rollups.map(row => [cellKey(row), row]))
  return coverage.map(row => {
    const measured = byCell.get(cellKey(row))
    return { ...row, status: measured ? measured.statuses.join(',') : row.status }
  })
}

function rollup(records) {
  const groups = new Map()
  for (const record of records) {
    const key = [record.scenario, record.database, record.size, record.concurrency, record.flag].join('|')
    if (!groups.has(key)) groups.set(key, [])
    groups.get(key).push(record)
  }
  return [...groups.entries()].map(([key, values]) => {
    const [scenario, database, size, concurrency, flag] = key.split('|')
    const ok = values.filter(value => comparisonStatus(value) === 'ok')
    const metric = name => ok.map(value => value.normalized?.[name]).filter(Number.isFinite)
    const p95 = metric('p95Ms')
    const p50 = metric('p50Ms')
    const p99 = metric('p99Ms')
    const rps = metric('throughputRps')
    const rss = metric('maxRSSMiB')
    const errors = metric('errorRate')
    const dbQueries = metric('dbQueryCount')
    const dbTime = metric('dbQueryTimeMs')
    const metadataPeak = metric('metadataWorkPeakBytes')
    const metadataRefusals = metric('metadataRefusalCount')
    return {
      scenario,
      database,
      size,
      concurrency,
      flag,
      runs: values.length,
      successfulRuns: ok.length,
      statuses: [...new Set(values.map(comparisonStatus))],
      p50Ms: round(percentile(p50, 0.5)),
      p95Ms: round(percentile(p95, 0.5)),
      p99Ms: round(percentile(p99, 0.5)),
      throughputRps: round(percentile(rps, 0.5)),
      errorRate: round(percentile(errors, 0.5), 5),
      maxRSSMiB: round(percentile(rss, 0.5)),
      dbQueryCount: round(percentile(dbQueries, 0.5)),
      dbQueryTimeMs: round(percentile(dbTime, 0.5)),
      metadataWorkPeakBytes: round(percentile(metadataPeak, 0.5)),
      metadataRefusalCount: round(percentile(metadataRefusals, 0.5)),
      spread: {
        p95Ms: spread(p95),
        throughputRps: spread(rps),
        maxRSSMiB: spread(rss),
        dbQueryCount: spread(dbQueries),
        dbQueryTimeMs: spread(dbTime),
      },
    }
  })
}

const hotspotDirections = {
  'page.bootstrap': 'Serve the bootstrap from the resident decoded generation and cache encoded projections by collection generation and visibility scope.',
  'issue.list': 'Carry query indexes across unchanged metadata generations and keep issue list projections on bounded record readers.',
  'issue.detail': 'Avoid workspace-wide metadata walks for point reads and reuse the resident record image.',
  'issue.update': 'Measure the workspace write queue and compare lock hold time against schema and journal work. Move repeatable preparation ahead of the lock.',
  'issue.comment': 'Trace commit, notification fan-out and journal publish independently. Narrow the write to the issue discussion and affected recipients.',
  'issue.history': 'Page issue history from its issue key and project only the returned events.',
  'issue.groups': 'Precompute group counts from collection indexes and bound aggregation work per page.',
  search: 'Batch search candidates and decode only selected result rows. Keep search work inside an explicit admission budget.',
  'document.update': 'Prepare document writes from the resident image before the workspace lock and fold large bodies incrementally.',
  'document.detail': 'Reuse installed document snapshots and avoid repeated body decode for summary reads.',
  notifications: 'Use recipient and unread indexes for inbox reads and batch fan-out persistence.',
  'project.update': 'Prepare project mutations outside the write lock and publish only changed records.',
  'project.list': 'Use a stable project directory snapshot with pagination and encoded response reuse.',
  'sync.changes': 'Bound replay pages and avoid a full metadata reload when a journal delta is sufficient.',
  'realtime.lag': 'Move fan-out serialization off the write path and cap per-client replay work.',
  'workflow.runs': 'Index due and recent runs by workspace and status, then page scheduler reads.',
  'admin.webhooks': 'Profile the administrative list with a large workspace and load only webhook rows and the policy required to authorize them.',
  'document.editor-save': 'Use the checkpoint path for small deltas on large documents and confirm that rolling it out preserves durable acknowledgements and canonical reads.',
  'document.canonical-open': 'Reduce full reconstruction or transfer on the first canonical read and measure fold CPU, WAL writes and editor open separately.',
  'replica.startup': 'Measure database restore, readiness probes, workspace recovery and index construction separately. Ensure replica startup work is bounded by the active workspace set.',
  'mcp-list-issues': 'Reuse the REST issue query plan for MCP pagination and avoid a second full projection.',
  'memory.bootstrap': 'Profile bootstrap encoding during cross-replica writes. Test encoded-response reuse across unchanged generations, and measure admission wait alongside projection size.',
}

function stageBreakdownFor(record, operationName) {
  const stages = []
  const { database, replicas = [], realtime, ops } = record.metrics ?? {}
  const add = (stage, value, units = ' ms') => {
    if (Number.isFinite(value)) stages.push({ stage, detail: `${stage} ${round(value)}${units}` })
  }
  add('request p95', ops?.[operationName]?.p95Ms)
  add('delivery p95', operationName === 'realtime.lag' ? realtime?.lagP95Ms : undefined)
  const sql = database?.byRoute?.[ops?.[operationName]?.pattern]
  if (sql?.queryCount) add('route SQL cumulative export', sql.queryTimeMs)
  else if (database?.queryCount) add('SQL cumulative export (replica session)', database.queryTimeMs)
  for (const [key, stage] of Object.entries({
    coldFacadeDecodeAvgMs: 'facade decode avg', coldViewDecodeAvgMs: 'view decode avg',
    coldWriteLockAvgMs: 'cold write lock avg', coldWritePublishAvgMs: 'cold write publish avg',
    writerLockWaitAvgMs: 'writer lock wait avg',
  })) {
    add(`${stage} (max replica avg)`, percentile(replicas.map(replica => replica.bounded?.[key]).filter(value => value > 0), 1))
  }
  add('max workspace lock hold (run-wide)', percentile(replicas.flatMap(replica => (replica.lockHolds ?? []).map(hold => hold.maxMs)), 1))
  if (record.profiling?.profiles?.length) stages.push({ stage: 'pprof', detail: 'pprof captured' })
  return stages
}

function browserStages(row) {
  const values = row.lcpStages
    ? [['TTFB', row.lcpStages.timeToFirstByte], ['resource delay', row.lcpStages.resourceLoadDelay],
        ['resource load', row.lcpStages.resourceLoadDuration], ['element render delay', row.lcpStages.elementRenderDelay]]
    : [['interaction', row.inpMs]]
  values.push(['route ready', row.navigationMs], ['longest API request before ready', row.longestApiRequestMs], ['total long task time', row.longTaskTotalMs])
  return values.filter(([, value]) => Number.isFinite(value)).map(([stage, value]) => ({ stage, detail: `${stage} ${round(value)} ms` }))
}

function buildHotspots(records, blockedTiers = []) {
  const blocked = blockedTiers.map(tier => ({
    score: null,
    operation: 'large-seed.recovery',
    scenario: 'startup',
    database: tier.database,
    size: tier.size,
    concurrency: 'seed',
    p95Ms: null,
    p99Ms: null,
    errors: 'blocked',
    stages: (tier.attempts ?? []).map(attempt => {
      const spool = Number.isFinite(attempt.spoolBytes) ? `, ${attempt.spoolBytes / 1024 ** 2} MiB configured spool` : ''
      const elapsed = Number.isFinite(attempt.durationSeconds) ? ` (${round(attempt.durationSeconds / 60, 1)} min)` : ''
      return { stage: attempt.phase, detail: `${attempt.mode} (${attempt.phase}${spool}) ${attempt.outcome}${elapsed}` }
    }),
    direction: 'Stream metadata collection recovery and bound each collection independently, with an explicit disk-backed admission budget before attempting a 200k-issue seed.',
  }))
  const rejected = records.filter(record => comparisonStatus(record) === 'auth-rejected')
    .map(record => ({ record, ...authRejection(record) }))
    .sort((a, b) => b.denied - a.denied)
  const worstAuth = rejected[0]
  if (worstAuth) {
    const { record, denied, requests } = worstAuth
    const { database, size, scenario, concurrency, flag, run } = record
    blocked.push({
      score: null, operation: 'fixture.authentication', database, size, scenario, concurrency, flag, representativeRun: run,
      errors: denied, count: requests, p95Ms: null,
      stages: [{ stage: 'authentication', detail: `HTTP 401 dominated ${rejected.length} repetitions. The shown repetition recorded ${denied} denials in ${requests} requests.` }],
      direction: 'Check seeded sessions for each replica after restoring or cloning a snapshot. Compare session row presence and expiry without exposing credentials, then confirm authenticated reads before driving the workload.',
    })
  }
  const documentGroups = Map.groupBy(records.filter(record => record.scenario === 'documents'), record => `${record.size}/${record.flag}`)
  for (const documents of documentGroups.values()) {
    const refused = documents.filter(record => record.status === 'failed' && record.metrics?.refusals?.length)
    if (refused.length < 2) continue
    const { database, size, flag, run, metrics } = refused[0]
    const errors = refused.reduce((sum, record) => sum + record.metrics.refusals.length, 0)
    const count = refused.reduce((sum, record) => sum + (record.metrics.samples ?? 0), errors)
    const codes = [...new Set(refused.flatMap(record => record.metrics.refusals))]
    const loggedStages = metrics.diagnostics?.flatMap(row => row.server ?? []).find(event => event.writeStages)?.writeStages
    blocked.push({
      score: null, operation: 'document.save-refusal', scenario: 'documents', database, size, concurrency: '1', flag,
      representativeRun: run, p95Ms: null, errors, count,
      stages: [
        { stage: 'save', detail: `${refused.length} repetitions stopped at HTTP ${codes.join('/')}. Completed saves in the shown repetition had p95 ${metrics.saveP95Ms} ms and wrote ${metrics.saveWALBytesPerEdit} B of WAL per edit.` },
        ...(loggedStages ? [{ stage: 'slow mutation log', detail: loggedStages }] : []),
      ],
      direction: 'Compare full-save metadata and record work with checkpoint deltas. Trace admission, commit and retained allocations on the second edit. Use the document size and flag in the table to reproduce the refusal.',
    })
  }
  const groups = new Map()
  function add(record, operation, data) {
    if (!Number.isFinite(data.p95Ms) || !data.count) return
    const key = [operation, record.scenario, record.database, record.size, record.concurrency, record.flag].join('|')
    if (!groups.has(key)) groups.set(key, [])
    groups.get(key).push({ ...data, operation, record })
  }
  for (const record of records.filter(record => comparisonStatus(record) === 'ok')) {
    const metric = record.metrics ?? {}
    for (const [name, op] of Object.entries(metric.ops ?? {})) {
      add(record, name, {
        ...op,
        errors: (op.status5xx ?? 0) + (op.networkErrors ?? 0) + (op.timeouts ?? 0),
        goalMs: 1000,
      })
    }
    const realtime = metric.realtime
    if (realtime?.lagSamples) {
      add(record, 'realtime.lag', { p95Ms: realtime.lagP95Ms, p99Ms: realtime.lagP99Ms, count: realtime.lagSamples, errors: 0, goalMs: 500 })
    }
    if (record.scenario === 'documents') {
      const stages = entries => entries.filter(([key]) => Number.isFinite(metric[key]))
        .map(([key, label, unit]) => ({ stage: label, detail: `${label} ${metric[key]} ${unit}` }))
      add(record, 'document.editor-save', { p95Ms: metric.saveP95Ms, count: metric.samples, errors: 0, goalMs: 500, stages: stages([
        ['saveCPUMsPerEdit', 'CPU/edit', 'ms'], ['saveWALBytesPerEdit', 'WAL/edit', 'B'], ['savePeakRSSMiB', 'save peak RSS', 'MiB'],
      ]) })
      add(record, 'document.canonical-open', { p95Ms: metric.firstOpenMs, count: 1, errors: 0, goalMs: 1000, stages: stages([
        ['pendingOpenMs', 'pending editor read', 'ms'], ['foldCPUMs', 'canonical open CPU', 'ms'], ['foldWALBytes', 'canonical open WAL', 'B'],
      ]) })
    }
    if (record.scenario === 'startup') {
      const startup = Math.max(...(metric.coldStartSeconds ?? []))
      add(record, 'replica.startup', { p95Ms: startup * 1000, count: 1, errors: 0, goalMs: 10_000, stages: [
        { stage: 'cold health probe', detail: `cold max replica ${startup}s, restart max replica ${Math.max(...(metric.restartSeconds ?? []))}s` },
      ] })
    }
    if (record.scenario === 'memory') {
      for (const [route, stats] of Object.entries(metric.routes ?? {})) {
        add(record, `memory.${route}`, {
          p95Ms: stats.p95ms, count: stats.count, errors: stats.errors, goalMs: 1000,
          stages: [
            { stage: 'route p95', detail: `route p95 ${stats.p95ms} ms` },
            { stage: 'test process', detail: `peak RSS ${metric.maxRSSMiB} MiB, heap ${metric.peakHeapInuseMiB} MiB peak and ${metric.settledHeapInuseMiB} MiB after settlement, GC pause ${round(metric.gcPauseTotalMs)} ms` },
          ],
        })
      }
    }
    for (const row of metric.frontend?.rows ?? []) {
      const cold = row.mode === 'cold'
      add(record, `browser.${row.route}.${row.viewport}.${row.mode}`, {
        p95Ms: cold ? row.lcpMs : row.navigationMs,
        count: 1, errors: 0, goalMs: cold ? 2500 : 500, stages: browserStages(row),
        direction: cold
          ? 'Track the LCP element through startup and check whether its render waits on API data or main-thread work.'
          : 'Trace the clicked route through data fetch, rendering and paint. Reuse already-loaded data where the trace confirms repeated work.',
      })
    }
  }
  const candidates = []
  for (const rows of groups.values()) {
    if (rows.length < 2) continue
    const selected = [...rows].sort((a, b) => a.p95Ms - b.p95Ms)[Math.ceil(rows.length / 2) - 1]
    const { record, operation, p95Ms, p99Ms, errors, goalMs, count, direction } = selected
    const { scenario, database, size, concurrency, flag } = record
    const weight = { '1': 1, '10': 1, '50': 0.8, '200': 0.55, burst: 0.35 }[concurrency]
    const score = (p95Ms / goalMs) * (1 + Math.log10(1 + count)) * (1 + 3 * Math.min(1, errors / count)) * weight
    candidates.push({
      score: round(score), operation, scenario, database, size, concurrency, flag, p95Ms: round(p95Ms), p99Ms: round(p99Ms), errors, count,
      representativeRun: record.run, repetitions: rows.length,
      stages: selected.stages ?? stageBreakdownFor(record, operation),
      direction: direction ?? hotspotDirections[operation] ?? 'Profile the route against a single operation mix and isolate database work, decoding and serialization before changing it.',
    })
  }
  const unique = new Map()
  for (const candidate of candidates.sort((a, b) => b.score - a.score)) {
    if (!unique.has(candidate.operation)) unique.set(candidate.operation, candidate)
  }
  return [...blocked, ...unique.values()].slice(0, 15)
}

function markdownTable(rows, columns) {
  const header = `| ${columns.map(column => column.label).join(' | ')} |`
  const divider = `| ${columns.map(() => '---').join(' | ')} |`
  const body = rows.map((row, index) => `| ${columns.map(column => {
    const value = column.value(row, index)
    return value === null || value === undefined || value === '' ? 'not measured' : String(value).replaceAll('|', '\\|').replaceAll('\n', ' ')
  }).join(' | ')} |`)
  return [header, divider, ...body].join('\n')
}

function operationRows(records) {
  const groups = new Map()
  for (const record of records.filter(value => value.status === 'ok')) {
    const status = comparisonStatus(record)
    for (const [operation, metric] of Object.entries(record.metrics?.ops ?? {})) {
      const key = [record.scenario, record.database, record.size, record.concurrency, record.flag, operation, status].join('|')
      if (!groups.has(key)) groups.set(key, [])
      groups.get(key).push({
        scenario: record.scenario,
        database: record.database,
        size: record.size,
        concurrency: record.concurrency,
        flag: record.flag,
        operation,
        status,
        count: metric.count ?? null,
        p50Ms: metric.p50Ms ?? null,
        p95Ms: metric.p95Ms ?? null,
        p99Ms: metric.p99Ms ?? null,
        rps: metric.rps ?? null,
        errors: (metric.status4xx ?? 0) + (metric.status5xx ?? 0) + (metric.networkErrors ?? 0) + (metric.timeouts ?? 0),
        denied: metric.codes?.['401'] ?? 0,
      })
    }
  }
  return [...groups.values()].map(rows => ({
    ...rows[0],
    runs: rows.length,
    ...Object.fromEntries(['count', 'p50Ms', 'p95Ms', 'p99Ms', 'rps', 'errors', 'denied'].map(name => [name, round(percentile(rows.map(row => row[name]), 0.5))])),
  })).sort((a, b) => (b.p95Ms ?? -1) - (a.p95Ms ?? -1))
}

function documentRows(records) {
  return records
    .filter(record => record.scenario === 'documents')
    .map(record => ({
      size: record.size,
      run: record.run,
      mode: record.mode,
      flag: record.flag,
      markdownBytes: record.metrics?.markdownBytes ?? null,
      saveP50Ms: record.metrics?.saveP50Ms ?? null,
      saveP95Ms: record.metrics?.saveP95Ms ?? null,
      saves: record.metrics?.samples ?? null,
      saveCPUMs: record.metrics?.saveCPUMsPerEdit ?? null,
      firstOpenMs: record.metrics?.firstOpenMs ?? null,
      openP95Ms: record.metrics?.openP95Ms ?? null,
      peakRSSMiB: record.metrics?.peakRSSMiB ?? null,
      savePeakRSSMiB: record.metrics?.savePeakRSSMiB ?? null,
      foldCPUMs: record.metrics?.foldCPUMs ?? null,
      saveWALBytes: record.metrics?.saveWALBytesPerEdit ?? null,
      foldWALBytes: record.metrics?.foldWALBytes ?? null,
      refusals: record.metrics?.refusals?.length ?? null,
      detail: record.failure?.message ?? (record.metrics?.diagnostics ?? []).flatMap(row => row.readErrors ?? []).map(row => `${row.name} ${row.status}`).join(', '),
      status: record.status,
    }))
}

function frontendRows(records) {
  const rows = []
  for (const record of records.filter(value => value.scenario === 'frontend')) {
    for (const row of record.metrics?.frontend?.rows ?? []) {
      rows.push({
        size: record.size,
        run: record.run,
        viewport: row.viewport,
        route: row.route,
        mode: row.mode,
        navigationMs: row.navigationMs ?? null,
        lcpMs: row.lcpMs ?? null,
        inpMs: row.inpMs ?? null,
        cls: row.cls ?? null,
        longTaskMaxMs: row.longTaskMaxMs ?? null,
        longTaskCount: row.longTaskCount ?? null,
        heapMiB: Number.isFinite(row.heapBytes) ? round(row.heapBytes / 2 ** 20) : null,
        error: row.error ?? null,
      })
    }
  }
  return rows
}

function startupRows(records) {
  return records.filter(record => record.scenario === 'startup').map(record => ({
    database: record.database, size: record.size, flag: record.flag, run: record.run, status: record.status,
    cold: record.metrics?.coldStartSeconds?.join(' / '), restart: record.metrics?.restartSeconds?.join(' / '),
  }))
}

function memoryRows(records) {
  return records.filter(record => record.scenario === 'memory').map(record => {
    const m = record.metrics ?? {}
    return {
      size: record.size, concurrency: record.concurrency, run: record.run, status: record.status,
      duration: m.durationSeconds, count: m.requests, maxInFlight: m.maxInFlight,
      rss: m.maxRSSMiB, heap: m.peakHeapInuseMiB, settledHeap: m.settledHeapInuseMiB,
      gc: m.gcPauseTotalMs, writes: m.writes, writeErrors: m.writeErrors, errors: m.errors?.count,
    }
  })
}

function columns(...keys) {
  return keys.map(item => {
    const [key, label = key] = Array.isArray(item) ? item : [item]
    return { label, value: row => row[key] }
  })
}

function notMeasurableRows(records) {
  const groups = new Map()
  for (const record of records.filter(value => value.status === 'not-measurable')) {
    const key = [record.database, record.size, record.concurrency, record.flag].join('|')
    const current = groups.get(key) ?? {
      database: record.database,
      size: record.size,
      concurrency: record.concurrency,
      flag: record.flag,
      scenarios: new Set(),
      runs: 0,
      observedLoads: [],
      maxWaitMs: 0,
    }
    current.scenarios.add(record.scenario)
    current.runs += 1
    if (Number.isFinite(record.failure?.observedLoad)) current.observedLoads.push(record.failure.observedLoad)
    current.maxWaitMs = Math.max(current.maxWaitMs, Number(record.failure?.waitedMs) || 0)
    groups.set(key, current)
  }
  return [...groups.values()].map(value => ({
    database: value.database,
    size: value.size,
    concurrency: value.concurrency,
    flag: value.flag,
    scenarios: [...value.scenarios].sort().join(', '),
    runs: value.runs,
    observedLoad: value.observedLoads.length ? round(percentile(value.observedLoads, 0.5), 2) : null,
    maxWaitMinutes: value.maxWaitMs ? round(value.maxWaitMs / 60_000, 1) : null,
  }))
}

function hotspotSection(hotspots) {
  return [
    '## Worst hot spots',
    '',
    'Fixture failures and repeated save refusals rank first because they block the affected workflows. Latency rows use repeated tail timings relative to an investigation threshold, with weights for observed request volume, the share of 5xx, timeouts or transport errors, and concurrency. The thresholds are ranking inputs. SQL and lock stages describe work across the replica session or request mix, and their timings can overlap.',
    '',
    markdownTable(hotspots, [
      { label: '#', value: (_, index) => index + 1 },
      { label: 'operation', value: row => row.operation },
      { label: 'scenario', value: row => row.scenario },
      { label: 'database', value: row => row.database },
      { label: 'size/users', value: row => `${row.size}/${row.concurrency}` },
      { label: 'flag/run', value: row => row.flag ? `${row.flag}/${row.representativeRun}` : null },
      { label: 'tail ms', value: row => row.p95Ms },
      { label: 'errors / samples', value: row => row.count ? `${row.errors} / ${row.count}` : row.errors },
      { label: 'stage breakdown', value: row => row.stages.map(stage => stage.detail).join(', ') || 'route trace unavailable' },
    ]),
    '',
    ...hotspots.map((row, index) => `${index + 1}. **${row.operation}**. ${row.direction}`),
    '',
  ]
}

function buildMarkdown(input) {
  const records = latestResultRecords(input)
  const rollups = rollup(records)
  const hotspots = buildHotspots(records, input.blockedTiers)
  const operations = input.operationRows ?? operationRows(records)
  const documents = input.documentRows ?? documentRows(records)
  const frontend = input.frontendRows ?? frontendRows(records)
  const startups = startupRows(records)
  const memory = memoryRows(records)
  const notMeasurable = input.notMeasurableRows ?? notMeasurableRows(records)
  const host = input.host ?? hostSnapshot()
  const tierRows = [...new Set(rollups.map(row => `${row.database}/${row.size}`))].map(tier => {
    const [database, size] = tier.split('/')
    const api = rollups.filter(row => row.database === database && row.size === size && apiScenarios.includes(row.scenario) && row.scenario !== 'memory')
    return {
      database, size, points: api.length,
      complete: api.filter(row => row.successfulRuns === row.runs).length,
      partial: api.filter(row => row.successfulRuns > 0 && row.successfulRuns < row.runs).length,
      excluded: api.filter(row => row.successfulRuns === 0).length,
    }
  }).filter(row => row.points)
  const generatedAt = input.generatedAt ?? now()
  const measured = rollups.filter(row => row.statuses?.includes('ok')).length
  const coverage = input.coverage ?? buildCoverage(input.blockedTiers)
  const summary = summarizeCoverage(coverage, rollups)
  const unrun = summary.filter(row => row.status === 'not-run').length
  const rejected = records.filter(record => comparisonStatus(record) === 'auth-rejected')
  const affected = rollups.filter(row => row.statuses.includes('auth-rejected')).length
  const ai = input.ai
  const retries = records.flatMap(record => (record.previousAttempts ?? []).map(attempt => ({ ...record, attempt })))

  const lines = [
    '# Performance baseline',
    '',
    `The recorded run series began ${generatedAt}. Host information was last captured ${host.capturedAt ?? 'at an unknown time'}. The benchmark checkout started at \`${host.commit}\`.`,
    '',
    '## Method',
    '',
    'The harness runs one isolated workload at a time through `~/.flow-local/heavy.sh` with `GOMAXPROCS=2` and `GOFLAGS=-p=1`. Each server run records route latency, throughput, response codes, realtime delivery lag, process CPU, peak RSS, heap and goroutine samples, metadata admission and write-lock timing. The committed JSON retains the comparison metrics for each repetition. Raw reports, logs and profiles live under the benchmark scratch directory.',
    '',
    'The default matrix uses MySQL first, PostgreSQL second and SQLite third. One database container stays alive for a complete database pass. Each workspace size is seeded once, and subsequent runs clone the saved snapshot. Containers use the `flow-codex-perf-benchmark-` prefix and are removed after each database pass. The runner aborts below 25% free memory and pauses below 15 GiB free disk. It keeps `MAX_LOAD=20` and waits up to 10 minutes for 1-minute load below 8 before each 200-user or burst run. Replica request logs run at WARN and are gzipped after each run.',
    '',
    `The API points used ${input.policy?.runs ?? 3} repetitions with \`${input.policy?.duration ?? 'unknown'}\` of arrivals and \`${input.policy?.warmup ?? 'unknown'}\` warmup. Requests already in flight could finish after arrivals stopped and had a 30-second timeout. The sessions reused replicas across mixes at the same load and flag. Each API point is a short stress snapshot, so sparse percentiles and runs that hit the timeout should be read with their sample counts. Rollups use the nearest-rank median across successful repetitions. PostgreSQL and MySQL used two replicas with Redis, while the SQLite API lane used one. The API/SDK/MCP load mix measures API-key REST and related HTTP calls. The document benchmark separately probes the SDK and MCP document read.`,
    '',
    'API small targets 1,000 issues and 20 users across six teams. Medium targets 50,000 issues and 300 users across 30 teams. In the API and startup lanes, the flag controls bounded metadata. The document lane toggles checkpoint acceptance while keeping bounded metadata enabled. The browser and memory lanes use one configuration. The 1-, 10-, 50- and 200-user mixes use a 300 ms pause between requests. Burst uses 200 users with zero pause.',
    '',
    'The document rows call `scripts/bench-document-perf.mjs` with checkpoint acceptance off and on at 50 KB, 3 MB and 24 MB. Each repetition attempts five one-character edits. The script submits checkpoint deltas for the 3 MB and 24 MB cases with the flag on and uses full saves at 50 KB in both settings. The first canonical open and subsequent editor opens have separate timings. The memory test uses two in-process replicas sharing one SQLite database and miniredis. It holds issue count at 80 and scales the synthetic metadata collections by 0.1 and 1 for small and medium.',
    '',
    'The browser suite serves a Vite production build with one Playwright worker. The desktop viewport is 1440 x 900. The phone viewport is 390 x 844 with touch enabled. The small and medium fixtures contain 50 and 300 issues, respectively. Each cold load starts a fresh browser context against a seeded API. Each transition starts from a loaded app and uses a real click or tap. Navigation ends when destination content is visible and two animation frames have elapsed. Cold LCP and CLS use web-vitals. The transition INP column gives the longest eligible Event Timing entry for the action window. Missing entries are unmeasured. The same-document rows use route readiness for render timing. Long-task values cover navigation and the following 600 ms. Heap is used JavaScript heap after forced GC and excludes DOM and native memory.',
    '',
    `The benchmark used ${host.platform} on an ${host.architecture} ${host.cpuModel} with ${host.cpuCount} logical CPUs, ${(host.totalMemoryBytes / 2 ** 30).toFixed(1)} GiB RAM and ${(host.freeDiskBytes / 2 ** 30).toFixed(1)} GiB free disk at capture. The runner reported Node ${host.node}, Go \`${host.go}\` and Docker ${host.docker}. The DB images were \`mysql:8.4\` and \`postgres:17-alpine\`. SQLite used the application's \`modernc.org/sqlite\` driver.`,
    '',
    ...hotspotSection(hotspots),
    ...(input.profileNotes?.length ? [
      '## Diagnostic evidence',
      '',
      ...input.profileNotes.flatMap(note => [`### ${note.title}`, '', note.detail, '']),
    ] : []),
    '## Matrix coverage',
    '',
    `${measured} rollups have a successful measurement. ${summary.filter(row => row.status === 'blocked').length} points were blocked during fixture setup. ${unrun} catalog points remain unrun.`,
    '',
    ...(tierRows.length ? [
      markdownTable(tierRows, columns('database', 'size', ['points', 'API points attempted'], ['complete', 'all repetitions comparable'], ['partial', 'some repetitions comparable'], ['excluded', 'zero comparable repetitions'])),
      '',
    ] : []),
    ...(rejected.length ? [
      `HTTP 401 accounted for at least half of all requests in ${rejected.length} completed repetitions across ${affected} points. These repetitions have comparison status \`auth-rejected\`. The original driver status and response counts remain in the JSON and the operation table. Comparison rollups and latency rankings exclude them. The API error rate in the main table covers 5xx and transport errors. The operation table includes 4xx.`,
      '',
    ] : []),
    markdownTable(
      summary,
      [
        { label: 'scenario', value: row => row.scenario },
        { label: 'database', value: row => row.database },
        { label: 'size', value: row => row.size },
        { label: 'users', value: row => row.concurrency },
        { label: 'flag', value: row => row.flag },
        { label: 'status', value: row => row.status ?? 'not-run' },
      ],
    ),
    '',
    ...(input.blockedTiers?.length
      ? [
        '## Blocked tiers',
        '',
        markdownTable(
          input.blockedTiers,
          [
            { label: 'database', value: row => row.database },
            { label: 'size', value: row => row.size },
            { label: 'status', value: row => row.status },
            { label: 'workspace', value: row => `${row.workspace?.issues ?? '?'} issues, ${row.workspace?.users ?? '?'} users, ${row.workspace?.documents ?? '?'} documents, ${row.workspace?.teams ?? '?'} teams` },
            { label: 'reason', value: row => row.reason },
          ],
        ),
        '',
      ]
      : []),
    ...(notMeasurable.length
      ? [
        '## Not measurable on this machine',
        '',
        'The harness kept the server load guard at 20 and admitted 200-user and burst points only when the 1-minute machine load was below 8. Points that did not reach that admission level within 10 minutes are recorded here. They need a larger host or a CI capacity runner.',
        '',
        markdownTable(
          notMeasurable,
          [
            { label: 'database', value: row => row.database },
            { label: 'size', value: row => row.size },
            { label: 'users', value: row => row.concurrency },
            { label: 'flag', value: row => row.flag },
            { label: 'scenarios', value: row => row.scenarios },
            { label: 'runs', value: row => row.runs },
            { label: 'median observed load', value: row => row.observedLoad },
            { label: 'max wait minutes', value: row => row.maxWaitMinutes },
          ],
        ),
        '',
      ]
      : []),
    '## Results',
    '',
    markdownTable(
      rollups,
      [
        { label: 'scenario', value: row => row.scenario },
        { label: 'database', value: row => row.database },
        { label: 'size', value: row => row.size },
        { label: 'users', value: row => row.concurrency },
        { label: 'flag', value: row => row.flag },
        { label: 'status', value: row => row.statuses.join(', ') },
        { label: 'comparable / attempted', value: row => `${row.successfulRuns} / ${row.runs}` },
        { label: 'p50 ms', value: row => row.p50Ms },
        { label: 'p95 ms', value: row => row.p95Ms },
        { label: 'p95 range ms', value: row => row.spread.p95Ms.min === null ? null : `${row.spread.p95Ms.min} to ${row.spread.p95Ms.max}` },
        { label: 'p99 ms', value: row => row.p99Ms },
        { label: 'req/s', value: row => row.throughputRps },
        { label: 'errors', value: row => row.errorRate },
        { label: 'peak RSS MiB', value: row => row.maxRSSMiB },
        { label: 'DB queries', value: row => row.dbQueryCount },
        { label: 'DB time ms', value: row => row.dbQueryTimeMs },
        { label: 'metadata refusals', value: row => row.metadataRefusalCount },
      ],
    ),
    '',
    'The report preserves the last observed cumulative OTLP export. It can include earlier mixes on the same replicas and background queries. The original collector can overwrite a series shared by both replicas. SQL seconds sum concurrent work and may exceed wall time. Use request timings and driver counters for per-run comparisons. Database-internal CPU, rows examined and lock waits were unavailable.',
    '',
    '## Startup and restart',
    '',
    'Seconds from replica launch to healthy response per replica. Seed and clone durations are outside these timings.',
    '',
    startups.length ? markdownTable(startups, columns('database', 'size', 'flag', 'run', ['cold', 'cold seconds'], ['restart', 'restart seconds'], 'status')) : 'No startup observations.',
    '',
    '## Memory stress',
    '',
    memory.length ? markdownTable(memory, columns('size', 'concurrency', 'run', ['duration', 'arrival seconds'], ['count', 'reads'], ['maxInFlight', 'max in flight'], ['rss', 'peak RSS MiB'], ['heap', 'peak heap in use MiB'], ['settledHeap', 'settled heap MiB'], ['gc', 'GC pauses ms'], 'writes', ['writeErrors', 'write errors'], 'errors', 'status')) : 'No memory-stress observations.',
    '',
    '## Server operation results',
    '',
    operations.length ? markdownTable(
      operations,
      [
        { label: 'scenario', value: row => row.scenario },
        { label: 'database', value: row => row.database },
        { label: 'size', value: row => row.size },
        { label: 'users', value: row => row.concurrency },
        { label: 'flag', value: row => row.flag },
        { label: 'operation', value: row => row.operation },
        { label: 'comparison status', value: row => row.status },
        { label: 'reps', value: row => row.runs },
        { label: 'count', value: row => row.count },
        { label: 'p50 ms', value: row => row.p50Ms },
        { label: 'p95 ms', value: row => row.p95Ms },
        { label: 'p99 ms', value: row => row.p99Ms },
        { label: 'req/s', value: row => row.rps },
        { label: 'errors', value: row => row.errors },
        { label: 'HTTP 401', value: row => row.denied },
      ],
    ) : 'No server operation rows were measured.',
    '',
    '## Document results',
    '',
    documents.length ? markdownTable(
      documents,
      [
        { label: 'size', value: row => row.size },
        { label: 'run', value: row => row.run },
        { label: 'mode', value: row => row.mode },
        { label: 'flag', value: row => row.flag },
        { label: 'bytes', value: row => row.markdownBytes },
        { label: 'edits saved', value: row => row.saves },
        { label: 'save p50 ms', value: row => row.saveP50Ms },
        { label: 'save p95 ms', value: row => row.saveP95Ms },
        { label: 'save CPU ms/edit', value: row => row.saveCPUMs },
        { label: 'first open ms', value: row => row.firstOpenMs },
        { label: 'open p95 ms', value: row => row.openP95Ms },
        { label: 'peak RSS MiB', value: row => row.peakRSSMiB },
        { label: 'save RSS MiB', value: row => row.savePeakRSSMiB },
        { label: 'fold CPU ms', value: row => row.foldCPUMs },
        { label: 'save WAL bytes/edit', value: row => row.saveWALBytes },
        { label: 'fold WAL bytes', value: row => row.foldWALBytes },
        { label: 'refusals', value: row => row.refusals },
        { label: 'status', value: row => row.status },
        { label: 'diagnostic', value: row => row.detail },
      ],
    ) : 'No document rows were measured.',
    '',
    '## Frontend route results',
    '',
    frontend.length ? markdownTable(
      frontend,
      [
        { label: 'size', value: row => row.size },
        { label: 'run', value: row => row.run },
        { label: 'viewport', value: row => row.viewport },
        { label: 'route', value: row => row.route },
        { label: 'mode', value: row => row.mode },
        { label: 'navigation ms', value: row => row.navigationMs },
        { label: 'LCP ms', value: row => row.lcpMs },
        { label: 'INP ms', value: row => row.inpMs },
        { label: 'CLS', value: row => row.cls },
        { label: 'long task ms', value: row => row.longTaskMaxMs },
        { label: 'long tasks', value: row => row.longTaskCount },
        { label: 'heap MiB', value: row => row.heapMiB },
        { label: 'error', value: row => row.error },
      ],
    ) : 'No frontend route rows were measured.',
    '',
    '## AI relay',
    '',
    ...(ai ? [
      `Checked \`${ai.relay}/models\` at ${ai.checkedAt} for \`${ai.requestedModel}\`. ${ai.verification.ok ? `Verified \`${ai.verification.verifiedModel}\`.` : `Verification stopped at \`${ai.verification.reason}\`${ai.verification.code ? ` (\`${ai.verification.code}\`)` : ''}.`}`,
      '',
      markdownTable(ai.scenarios.map(row => ({
        scenario: row.name, status: row.status, calls: row.calls.length, finished: row.samples?.filter(sample => sample.completed).length ?? 0,
        total: round(percentile((row.samples ?? []).filter(sample => sample.completed).map(sample => sample.totalMs), .5)),
        output: round(percentile((row.samples ?? []).filter(sample => sample.completed).map(sample => sample.firstOutputMs), .5)),
      })), columns('scenario', 'status', 'calls', 'finished', ['total', 'median completion ms'], ['output', 'median first output ms'])),
      '',
      `Total upstream inference calls ${ai.calls}. Recorded tokens ${ai.tokens.total} (${ai.tokens.input} input and ${ai.tokens.output} output) across ${ai.tokens.callsWithUsage} calls with usage.`,
    ] : ['No live AI relay measurements are present. The load rig uses its fake provider.']),
    '',
    ...(retries.length ? [
      '## Resumed attempts', '',
      markdownTable(retries.map(record => ({
        point: `${record.database}/${record.size}/${record.scenario}/${record.concurrency}/${record.flag}`,
        run: record.run, before: record.attempt.status, after: record.status,
        cause: record.attempt.failure?.message?.split('\n').at(-1) ?? record.attempt.failure?.reason,
      })), columns('point', 'run', 'before', 'after', 'cause')), '',
    ] : []),
  ]

  lines.push(
    '',
    '## CI candidates',
    '',
    'Start with deterministic SQLite single-user issue list and detail, search, 50 KB document save, 10-client realtime delivery, and an error-count check. Collect longer samples on a stable runner before setting percentile thresholds. A nightly lane can track MySQL and PostgreSQL medium at 10 users, browser cold LCP and route readiness on both viewports, and memory peak and recovery. Schedule 200-user, burst and large fixture recovery as dedicated capacity jobs.',
    '',
    '## Reproduction',
    '',
    '```sh',
    'node scripts/perf/benchmark.mjs list',
    'node scripts/perf/benchmark.mjs run --scenario search --size medium --database sqlite --concurrency 50 --runs 3 --duration 2s --warmup 0s',
    'node scripts/perf/benchmark.mjs run --scenario documents --size large --runs 3',
    'node scripts/perf/benchmark.mjs run --scenario frontend --size small,medium --runs 3',
    'node scripts/perf/benchmark.mjs run --scenario memory --size small,medium --concurrency 1,10,50,200,burst --runs 3 --duration 10s',
    '```',
    '',
    'Use `--flag off`, `--flag on`, or `--flag pair` to select document checkpoint scenarios. Server workloads use the current startup profile. Add `--resume` with the same raw output path after interruption. The default scratch directory is `/tmp/codex-perf-benchmark`. Use `baseline --input <raw matrix>` to export the comparison JSON and Markdown. The separate `ai --resume --out <raw matrix>` command uses `FLOW_AGENT_UPSTREAM_KEY` from the owner relay environment and verifies the model before starting an isolated server.',
    '',
    '## Limits and findings',
    '',
    'The API series collected OTLP metrics with request trace sampling disabled. SQL exports are cumulative across mixes in a replica session. Replicas that export the same metric and attributes can replace each other in the collector. The memory CPU and heap profiles cover the test process, including fixture setup. Set `FLOW_PERF_PPROF=1` on a diagnostic run to collect API CPU, heap and goroutine profiles.',
    '',
  )
  return `${lines.join('\n').trimEnd()}\n`
}

async function runCommand(options) {
  const scenarioChoices = selected(options.scenarios ?? (options.scenario ? [options.scenario] : []), allScenarios, 'scenario')
  const sizes = selected(options.sizes, Object.keys(sizeDefinitions), 'size')
  const databasesForRun = selected(options.databases, databases, 'database')
  const concurrencies = selected(options.concurrencies, Object.keys(concurrencyDefinitions), 'concurrency')
  const runs = numberOption(options.runs, 3, 'runs')
  const duration = options.duration ?? '60s'
  const warmup = options.warmup ?? '5s'
  const flagChoice = options.flags.length ? options.flags : ['pair']
  for (const flag of flagChoice) if (!['on', 'off', 'pair'].includes(flag)) throw new Error(`invalid flag ${flag}`)
  const flagsToRun = flagChoice.flatMap(flag => flag === 'pair' ? flags : [flag])
  const output = resolve(options.out ?? DEFAULT_RUN_OUTPUT)
  mkdirSync(dirname(output), { recursive: true })
  mkdirSync(SCRATCH, { recursive: true })
  const result = options.resume && existsSync(output) ? readJSON(output) : {
    schemaVersion: 1,
    generatedAt: now(),
    host: hostSnapshot(),
    policy: { runs, duration, warmup, flags: flagsToRun, memoryAbortFreeFraction: 0.25, diskPauseFreeBytes: MIN_FREE_DISK_BYTES },
    requested: { scenarios: scenarioChoices, sizes, databases: databasesForRun, concurrencies, flags: flagsToRun },
    results: [],
    blockedTiers: [],
  }
  result.host = hostSnapshot()
  result.policy ??= { runs, duration, warmup, flags: flagsToRun, memoryAbortFreeFraction: 0.25, diskPauseFreeBytes: MIN_FREE_DISK_BYTES }
  const previousRequested = result.requested ?? {}
  result.requested = {
    scenarios: [...new Set([...(previousRequested.scenarios ?? []), ...scenarioChoices])],
    sizes: [...new Set([...(previousRequested.sizes ?? []), ...sizes])],
    databases: [...new Set([...(previousRequested.databases ?? []), ...databasesForRun])],
    concurrencies: [...new Set([...(previousRequested.concurrencies ?? []), ...concurrencies])],
    flags: [...new Set([...(previousRequested.flags ?? []), ...flagsToRun])],
  }
  result.blockedTiers = result.blockedTiers ?? []
  result.results = (result.results ?? []).map(normalizeRecord)
  const completedKeys = new Set(result.results
    .filter(record => record.status === 'ok' || record.status === 'not-measurable')
    .map(recordKey))
  const persist = (record, progress) => {
    const normalized = normalizeRecord(record)
    const previous = result.results.find(value => recordKey(value) === recordKey(normalized))
    if (previous && previous.status !== 'ok') {
      const { status, startedAt, finishedAt, failure, logArtifacts, machine } = previous
      normalized.previousAttempts = [...(previous.previousAttempts ?? []), { status, startedAt, finishedAt, failure, logArtifacts, machine }]
    }
    result.results = result.results.filter(value => recordKey(value) !== recordKey(normalized))
    result.results.push(normalized)
    result.host = hostSnapshot()
    result.progress = { ...progress, completed: result.results.length }
    writeJSONAtomic(output, result)
    if (normalized.status === 'ok' || normalized.status === 'not-measurable') completedKeys.add(recordKey(normalized))
  }
  const writeFinal = () => {
    result.results = result.results.map(normalizeRecord)
    result.coverage = buildCoverage(result.blockedTiers)
    result.rollups = rollup(result.results)
    result.hotspots = buildHotspots(result.results, result.blockedTiers)
    result.coverageSummary = summarizeCoverage(result.coverage, result.rollups)
    delete result.progress
    writeJSONAtomic(output, result)
    const docsPath = resolve(options.docs ?? DEFAULT_RUN_DOCS)
    writeFileSync(docsPath, buildMarkdown(result))
    return docsPath
  }

  if (options.dryRun) {
    result.coverage = buildCoverage(result.blockedTiers)
    writeJSONAtomic(output, result)
    console.log(JSON.stringify({ output, requested: result.requested, coverage: result.coverage.length }, null, 2))
    return result
  }

  const serverScenarios = scenarioChoices.filter(scenario => apiScenarios.includes(scenario) && scenario !== 'memory')
  for (const database of serverScenarios.length ? databasesForRun : []) {
    const pass = { home: loadrigHome(database), seeded: new Set() }
    let cleanupEnv = loadrigEnv(database, sizes[0] ?? 'small', '1', 'mixed', duration, warmup, null, loadrigSnapshotName(sizes[0] ?? 'small'))
    try {
      for (const size of sizes) {
        if (blockedTierFor(result.blockedTiers, database, size)) continue
        const startupScenario = serverScenarios.includes('startup')
        if (startupScenario) {
          const env = loadrigEnv(database, size, '1', 'startup', duration, warmup, null, loadrigSnapshotName(size))
          cleanupEnv = env
          const pending = runs * flags.length
          const done = result.results.filter(record =>
            record.scenario === 'startup' && record.database === database && record.size === size &&
            record.concurrency === '1' && completedKeys.has(recordKey(record)),
          ).length
          if (done < pending) {
            await runStartup({ database, size, runs, pass, completedKeys, onRecord: record => persist(record, { database, size, scenario: 'startup', concurrency: '1', flag: record.flag, run: record.run }) })
          }
        }
        const workloadScenarios = serverScenarios.filter(scenario => scenario !== 'startup')
        for (const concurrency of concurrencies) {
          const pending = workloadScenarios.some(scenario => ['on'].some(flag =>
            Array.from({ length: runs }, (_, index) => index + 1).some(run =>
              !completedKeys.has([scenario, database, size, concurrency, flag, run].join('|')),
            ),
          ))
          if (!pending) continue
          await runLoadrigApi({
            scenarios: workloadScenarios,
            database,
            size,
            concurrency,
            flagsToRun: ['on'],
            runs,
            duration,
            warmup,
            outputRoot: join(SCRATCH, 'results', 'loadrig', database, size),
            pass,
            completedKeys,
            onRecord: record => persist(record, { database, size, scenario: record.scenario, concurrency, flag: record.flag, run: record.run }),
          })
        }
      }
    } finally {
      if (cleanupEnv) await cleanupLoadrigDatabase({ database, env: cleanupEnv })
    }
  }

  if (scenarioChoices.includes('memory')) {
    for (const size of sizes) {
      for (const concurrency of concurrencies) {
        await runMemory({ size, concurrency, runs, duration, output: join(SCRATCH, 'results', 'memory'), completedKeys, onRecord: record => persist(record, { database: 'sqlite', size, scenario: 'memory', concurrency }) })
      }
    }
  }
  if (scenarioChoices.includes('documents')) {
    for (const size of sizes) {
      await runDocuments({ size, runs, flagsToRun, server: options.server, completedKeys, onRecord: record => persist(record, { database: 'sqlite', size, scenario: 'documents', concurrency: '1' }) })
    }
  }
  if (scenarioChoices.includes('frontend')) {
    const build = { ready: false }
    for (const size of sizes) {
      await runFrontend({ size, runs, output: join(SCRATCH, 'results', 'frontend'), completedKeys, previousResults: result.results, build, onRecord: record => persist(record, { database: 'sqlite', size, scenario: 'frontend', concurrency: '1' }) })
    }
  }
  const docsPath = writeFinal()
  console.log(JSON.stringify({ output, docs: docsPath, records: result.results.length, rollups: result.rollups.length, hotspots: result.hotspots.length }, null, 2))
  return result
}

function reportCommand(options) {
  if (!options.input) throw new Error('--input is required for report')
  const input = readJSON(resolve(options.input))
  const output = resolve(options.out ?? options.output ?? DEFAULT_DOCS)
  mkdirSync(dirname(output), { recursive: true })
  writeFileSync(output, buildMarkdown(input))
  console.log(`wrote ${output}`)
}

function pick(source, keys) {
  return Object.fromEntries(keys.filter(key => source && Object.hasOwn(source, key)).map(key => [key, source[key]]))
}

function compactRecord(record) {
  const row = pick(record, ['schemaVersion', 'scenario', 'database', 'size', 'concurrency', 'flag', 'run', 'startedAt', 'finishedAt', 'elapsedMs', 'startupSeconds', 'seedSnapshot', 'status', 'mode', 'artifact', 'logArtifacts', 'profiling', 'normalized'])
  if (authRejection(record)) row.workloadStatus = 'auth-rejected'
  const compactMachine = machine => pick(machine, ['minimumFreeMemoryBytes', 'minimumFreeDiskBytes', 'peakLoadAverage1m'])
  const compactFailure = failure => {
    if (!failure) return null
    const result = pick(failure, ['kind', 'reason', 'exitCode', 'startExit', 'driveExit', 'signal', 'admissionLimit', 'serverGuard', 'observedLoad', 'waitedMs', 'rows', 'errors', 'failedRoutes'])
    // Keep the diagnostic and exclude command lines that may embed local configuration.
    if (failure.message) result.message = failure.message.split('\n').at(-1)
    return result
  }
  row.machine = compactMachine(record.machine)
  row.failure = compactFailure(record.failure)
  if (record.previousAttempts?.length) {
    row.previousAttempts = record.previousAttempts.map(attempt => ({
      ...pick(attempt, ['status', 'startedAt', 'finishedAt', 'logArtifacts']),
      machine: compactMachine(attempt.machine), failure: compactFailure(attempt.failure),
    }))
  }
  const metrics = record.metrics
  if (!metrics) return { ...row, metrics: null }
  if (['frontend', 'documents', 'memory', 'startup'].includes(record.scenario)) {
    if (record.scenario === 'memory') row.sizeDefinition = record.sizeDefinition
    return { ...row, metrics }
  }
  row.metrics = pick(metrics, ['requests', 'throughputRps', 'latencyMs', 'errors', 'maxRSSMiB', 'cpuSeconds', 'ops', 'classes', 'realtime', 'database', 'memoryBudget'])
  row.metrics.ops = Object.fromEntries(Object.entries(metrics.ops ?? {}).map(([name, { examples, ...measurements }]) => [name, measurements]))
  row.metrics.metadataWork = pick(metrics.metadataWork, ['budgetPeakBytes', 'budgetPeakStatus', 'peakAdmissionIndicators', 'refusals'])
  row.metrics.replicas = (metrics.replicas ?? []).map(replica => pick(replica, [
    'cpuSeconds', 'cpuPercentOfOneCore', 'maxRSSMiB', 'endRSSMiB', 'peakRSSMiB', 'peakHeapInuseMiB', 'endHeapInuseMiB', 'peakGoroutines', 'gcRuns', 'bounded', 'lockHolds',
  ]))
  return row
}

function baselineCommand(options) {
  if (!options.input) throw new Error('--input is required for baseline')
  const inputPath = resolve(options.input)
  const output = resolve(options.out ?? DEFAULT_OUTPUT)
  if (inputPath === output) throw new Error('baseline output must differ from the raw matrix')
  const input = readJSON(inputPath)
  const matrix = pick(input, ['schemaVersion', 'generatedAt', 'host', 'policy', 'requested', 'blockedTiers', 'ai', 'profileNotes'])
  matrix.artifactType = 'compact-benchmark-baseline'
  const records = latestResultRecords(input).map(compactRecord)
  matrix.coverage = buildCoverage(matrix.blockedTiers)
  matrix.rollups = rollup(records)
  matrix.hotspots = buildHotspots(records, matrix.blockedTiers)
  matrix.coverageSummary = summarizeCoverage(matrix.coverage, matrix.rollups)
  delete matrix.coverage
  // Keep one line per repetition so keys remain diffable without duplicating the raw logs and samples.
  const entries = Object.entries(matrix).map(([key, value]) => `  ${JSON.stringify(key)}: ${JSON.stringify(value)}`)
  entries.push(`  "results": [\n${records.map(record => `    ${JSON.stringify(record)}`).join(',\n')}\n  ]`)
  mkdirSync(dirname(output), { recursive: true })
  const temp = `${output}.${process.pid}.tmp`
  writeFileSync(temp, `{\n${entries.join(',\n')}\n}\n`)
  renameSync(temp, output)
  const docs = resolve(options.docs ?? DEFAULT_DOCS)
  writeFileSync(docs, buildMarkdown({ ...matrix, results: records }))
  console.log(JSON.stringify({ output, docs, records: records.length, rollups: matrix.rollups.length, hotspots: matrix.hotspots.length }))
}

function listCommand() {
  console.log(JSON.stringify({
    scenarios: allScenarios.map(name => ({ name, description: scenarioDescriptions[name] })),
    sizes: sizeDefinitions,
    concurrency: concurrencyDefinitions,
    databases,
    flags: { server: flags, documents: ['off', 'on'], frontend: ['on'] },
    commands: {
      server: 'node scripts/perf/benchmark.mjs run --scenario issues --size medium --database mysql --concurrency 50 --runs 3',
      documents: 'node scripts/perf/benchmark.mjs run --scenario documents --size large --runs 3',
      frontend: 'node scripts/perf/benchmark.mjs run --scenario frontend --size large --runs 3',
    },
  }, null, 2))
}

async function main() {
  const options = parseArgs(process.argv.slice(2))
  if (options.help || options.command === 'help') {
    console.log(usage())
    return
  }
  if (options.command === 'list') {
    listCommand()
    return
  }
  if (options.command === 'report') {
    reportCommand(options)
    return
  }
  if (options.command === 'baseline') {
    baselineCommand(options)
    return
  }
  if (options.command === 'ai') {
    await aiCommand(options)
    return
  }
  if (options.command === 'run') {
    for (const signal of ['SIGINT', 'SIGTERM']) process.once(signal, () => {
      interrupted = true
      for (const stop of activeChildren) stop()
    })
    while (true) {
      try {
        await runCommand(options)
        break
      } catch (error) {
        if (!(error instanceof ResourceGuardError) || error.resource !== 'disk') throw error
        process.stderr.write(`[perf] ${error.message}\n`)
        await waitForDiskHeadroom('benchmark resume')
        options.resume = true
      }
    }
    return
  }
  throw new Error(`unknown command ${options.command}\n\n${usage()}`)
}

main().catch(error => {
  process.stderr.write(`${error.stack ?? error}\n`)
  process.exitCode = 1
})
