import { execFile } from 'node:child_process'
import { loadavg } from 'node:os'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'

const exec = promisify(execFile)
const cookie = 'flow_clone_session'
const origin = process.env.ACCEPTANCE_URL
export const owner = { email: 'acceptance-owner@example.test', password: 'initial-pass' }

export function api(token, workspace, client, allowServerErrors = false) {
  return async (method, path, body, signal = AbortSignal.timeout(32_000)) => {
    const response = await fetch(new URL(path, origin), {
      method, signal, redirect: 'manual',
      headers: {
        'X-Workspace-Key': workspace, 'X-Acceptance-Client': client,
        Cookie: `${cookie}=${token}`, ...(body === undefined ? {} : { 'Content-Type': 'application/json' }),
      }, body: body === undefined ? undefined : JSON.stringify(body),
    })
    if (!response.ok && !(allowServerErrors && response.status >= 500)) {
      await response.body?.cancel()
      throw new Error(`${method} ${path.split('?')[0]} -> ${response.status}`)
    }
    return response
  }
}

export async function ownerToken() {
  const response = await fetch(`${origin}/api/auth/login`, {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Acceptance-Client': 'probe' },
    body: JSON.stringify(owner), signal: AbortSignal.timeout(15_000),
  })
  await response.body?.cancel()
  const token = response.headers.getSetCookie().find(value => value.startsWith(`${cookie}=`))?.split(';')[0].slice(cookie.length + 1)
  if (!response.ok || !token) throw new Error(`fixture API login returned ${response.status}`)
  return token
}

export async function drain(response) {
  if (response.body) for await (const chunk of response.body) { /* keep pooling connections without holding response bodies */ }
}

export const fullReaders = 24

export function startLoad(seed, tokens, ownerSession, small, label) {
  const controller = new AbortController()
  const { signal } = controller
  const counts = { readers: small ? 6 : fullReaders, writers: small ? 1 : 3, streams: small ? 2 : 10 }
  const readerPauseMs = small ? 250 : 750
  const results = { ...counts, readerPauseMs, connected: 0, peakConnected: 0, frames: 0, peakReading: 0, reads: {}, writes: 0, failures: [] }
  let reading = 0
  const routes = [
    '/api/teams?first=25', '/api/users?first=25', '/api/workflow-states?first=25', '/api/issue-labels?first=25',
    '/api/issue-records/bootstrap', `/api/issue-records?teamId=${seed.teams[0].id}&limit=50&projection=list`,
  ]
  const delay = ms => sleep(ms, undefined, { signal }).catch(error => { if (!signal.aborted) throw error })
  const report = (type, error) => {
    if (!signal.aborted && results.failures.length < 60) results.failures.push({ type, message: error.message })
  }
  const readers = Array.from({ length: counts.readers }, (_, index) => (async () => {
    const read = api(tokens[index % tokens.length], seed.workspace, `reader-${index}`)
    for (let step = index; !signal.aborted; step++) {
      const route = routes[step % routes.length]
      const path = route.split('?')[0]
      results.peakReading = Math.max(results.peakReading, ++reading)
      try {
        await drain(await read('GET', route, undefined, AbortSignal.any([signal, AbortSignal.timeout(32_000)])))
        results.reads[path] = (results.reads[path] ?? 0) + 1
      } catch (error) { report('reader', error) }
      finally { reading-- }
      await delay(readerPauseMs + index * 11)
    }
  })())
  const writers = Array.from({ length: counts.writers }, (_, index) => (async () => {
    const write = api(ownerSession, seed.workspace, `writer-${index}`)
    const request = (method, path, body) => write(method, path, body, AbortSignal.any([signal, AbortSignal.timeout(32_000)]))
    await delay(1500 + 750 * index)
    for (let turn = 0; !signal.aborted; turn++) {
      const title = `Background ${label} ${index}-${turn}`
      try {
        const issue = await (await request('POST', '/api/issue-records', { title, teamId: seed.teams[0].id })).json()
        await drain(await request('PATCH', `/api/issue-records/${issue.id}`, { priority: 2 }))
        const doc = await (await request('POST', '/api/documents', { title, teamIds: [seed.teams[1].id] })).json()
        await drain(await request('PATCH', `/api/documents/${doc.id}`, { content: 'Shift notes for the next team.' }))
        results.writes += 4
      } catch (error) { report('writer', error) }
      await delay(12_000 + 500 * index)
    }
  })())
  const streams = Array.from({ length: counts.streams }, (_, index) => (async () => {
    const listen = api(tokens[(counts.readers + index) % tokens.length], seed.workspace, `stream-${index}`)
    let lastID = ''
    while (!signal.aborted) {
      let connected = false
      try {
        const url = new URL('/api/realtime/events', origin)
        url.searchParams.set('workspace', seed.workspace)
        if (lastID) url.searchParams.set('since', lastID)
        const response = await listen('GET', `${url.pathname}${url.search}`, undefined, signal)
        if (!response.headers.get('content-type')?.includes('text/event-stream')) {
          await response.body?.cancel()
          throw new Error('realtime did not open an event stream')
        }
        connected = true
        results.peakConnected = Math.max(results.peakConnected, ++results.connected)
        let pending = ''
        for await (const chunk of response.body.pipeThrough(new TextDecoderStream())) {
          pending += chunk
          const lines = pending.split('\n')
          pending = lines.pop()
          for (const line of lines) {
            if (line.startsWith('id:')) lastID = line.slice(3).trim()
            if (line.startsWith('data:')) results.frames++
          }
        }
        if (!signal.aborted) report('realtime', new Error('stream closed'))
      } catch (error) { report('realtime', error) }
      finally { if (connected) results.connected-- }
      await delay(1000)
    }
  })())
  return {
    results,
    async stop() {
      controller.abort()
      await Promise.all([...readers, ...writers, ...streams])
    },
  }
}

const MiB = 1024 ** 2
function dockerMiB(text) {
  const match = text.trim().match(/^([\d.]+)\s*(B|KiB|MiB|GiB|kB|MB|GB)$/)
  if (!match) throw new Error('unknown Docker memory unit')
  return Number(match[1]) * ({ B: 1, KiB: 1024, MiB, GiB: 1024 ** 3, kB: 1e3, MB: 1e6, GB: 1e9 })[match[2]] / MiB
}

export async function memorySample() {
  const docker = [process.env.ACCEPTANCE_DB, process.env.ACCEPTANCE_API]
  const [containers, processes, free] = await Promise.all([
    exec('docker', ['stats', '--no-stream', '--format', '{{.Name}}\t{{.MemUsage}}\t{{.CPUPerc}}', ...docker], { timeout: 8000 }),
    exec('ps', ['-axo', 'pid=,ppid=,rss='], { timeout: 4000 }),
    process.platform === 'darwin' ? exec('memory_pressure', ['-Q'], { timeout: 4000 }) : null,
  ])
  const usage = new Map(containers.stdout.trim().split('\n').map(line => {
    const [name, memory, cpu] = line.split('\t')
    return [name, { memory: dockerMiB(memory.split('/')[0]), cpu: parseFloat(cpu) }]
  }))
  if (docker.some(name => !usage.has(name))) throw new Error('missing container memory sample')
  const rows = processes.stdout.trim().split('\n').map(line => line.trim().split(/\s+/).map(Number))
  const descendants = (id, seen = new Set()) => {
    seen.add(id)
    for (const [pid, parent] of rows) if (parent === id && !seen.has(pid)) descendants(pid, seen)
    return seen
  }
  const rss = ids => rows.reduce((total, [pid, , value]) => total + (ids.has(pid) ? value / 1024 : 0), 0)
  const nodeMiB = rss(new Set([process.pid]))
  const browserMiB = rss(descendants(process.pid)) - nodeMiB
  const gatewayMiB = rss(new Set([Number(process.env.ACCEPTANCE_GATEWAY_PID)]))
  const [db, api] = docker.map(name => usage.get(name))
  const { memory: dbMiB, cpu: dbCPUPercent } = db
  const { memory: apiMiB, cpu: apiCPUPercent } = api
  const freePercent = free ? Number(free.stdout.match(/free percentage:\s*(\d+)%/)?.[1]) : null
  return { at: Date.now(), dbMiB, apiMiB, dbCPUPercent, apiCPUPercent, gatewayMiB, nodeMiB, browserMiB,
    totalMiB: dbMiB + apiMiB + gatewayMiB + nodeMiB + browserMiB, freePercent, load1: loadavg()[0] }
}
