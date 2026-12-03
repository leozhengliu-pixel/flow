import { readFile } from 'node:fs/promises'
import { join } from 'node:path'
import { setTimeout as sleep } from 'node:timers/promises'
import { memorySample, ownerToken } from './load.mjs'
import { p95, writeJSON } from './observe.mjs'

const routes = ['/api/teams', '/api/users', '/api/workflow-states', '/api/issue-labels']
const concurrency = 10
const requestsPerClient = 10
const budgetMs = 2000
const budgetFailureRate = 0.01
const seed = JSON.parse(await readFile(join(process.env.ACCEPTANCE_SEED_DIR, 'seed.json'), 'utf8'))
const stop = new AbortController()
const memory = []
let blocked = ''

async function sample() {
  const row = await memorySample()
  memory.push(row)
  if (row.totalMiB > 5120 || (row.freePercent !== null && row.freePercent < 25) || row.load1 >= 20) {
    throw new Error(`Host guard stopped the cohort (${Math.round(row.totalMiB)} MiB, free ${row.freePercent}%, load ${row.load1.toFixed(1)})`)
  }
}

async function monitor() {
  while (!stop.signal.aborted) {
    try {
      await sleep(3000, undefined, { signal: stop.signal })
      await sample()
    } catch (error) {
      if (!stop.signal.aborted) {
        blocked = error.message
        stop.abort()
      }
    }
  }
}

const results = []
let watch
try {
  await sample()
  const token = await ownerToken()
  watch = monitor()
  for (const route of routes) {
    if (stop.signal.aborted) break
    const requests = []
    let active = 0
    let peak = 0
    await Promise.all(Array.from({ length: concurrency }, (_, index) => (async () => {
      for (let n = 0; n < requestsPerClient && !stop.signal.aborted; n++) {
        const start = performance.now()
        let status = 0
        peak = Math.max(peak, ++active)
        try {
          const response = await fetch(new URL(`${route}?first=25`, process.env.ACCEPTANCE_URL), {
            headers: { 'X-Workspace-Key': seed.workspace, Cookie: `flow_clone_session=${token}`, 'X-Acceptance-Client': `directory-${index}` },
            redirect: 'manual', signal: AbortSignal.any([stop.signal, AbortSignal.timeout(32_000)]),
          })
          await response.arrayBuffer()
          status = response.status
        } catch {
          // A transport error is an unsuccessful attempt with no HTTP status.
        } finally {
          active--
          requests.push({ status, ms: performance.now() - start })
        }
      }
    })()))
    const failures = requests.filter(row => row.status !== 200).length
    const p95Ms = p95(requests.map(row => row.ms))
    const failureRate = failures / requests.length
    results.push({ route, peak, requests: requests.length, failures, failureRate, p95Ms,
      busy: requests.filter(row => row.status === 503).length,
      pass: peak === concurrency && requests.length === concurrency * requestsPerClient && p95Ms <= budgetMs && failureRate <= budgetFailureRate })
  }
} catch (error) {
  blocked = error.message
} finally {
  stop.abort()
  await watch
  await writeJSON(join(process.env.ACCEPTANCE_ARTIFACTS, 'directories.json'), { concurrency, requestsPerClient, results, memory, blocked })
}
if (blocked || results.length !== routes.length || results.some(row => !row.pass)) process.exitCode = 1
