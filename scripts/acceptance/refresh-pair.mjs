import assert from 'node:assert/strict'
import { execFile } from 'node:child_process'
import { once } from 'node:events'
import { writeFile } from 'node:fs/promises'
import { connect, createServer } from 'node:net'
import { networkInterfaces } from 'node:os'
import { join } from 'node:path'
import { Transform } from 'node:stream'
import { setTimeout as sleep } from 'node:timers/promises'
import { promisify } from 'node:util'
import { poll } from './journeys.mjs'
import { timeout, watchRefresh } from './observe.mjs'

// Containers that start or stop change the interfaces of the host. Chromium
// then aborts its downloads with ERR_NETWORK_CHANGED, so open it afterwards.
export async function quietNetwork({ read = networkInterfaces, wait = sleep, quiet = 5, limit = 30 } = {}) {
  let last, same = 0
  for (let second = 0; second < limit && same < quiet; second++) {
    const now = JSON.stringify(read())
    same = now === last ? same + 1 : 0
    last = now
    await wait(1000)
  }
  if (same < quiet) throw new Error('host network interfaces kept changing')
}

export async function openRefreshList(browser, base, session, report) {
  const desktop = { width: 1440, height: 900 }
  // The issue tab starts compact. Only the release list starts at desktop width.
  const context = await browser.newContext({ baseURL: base, viewport: { width: 760, height: 900 }, locale: 'en-US' })
  context.setDefaultTimeout(timeout)
  await context.addCookies([{ name: 'flow_clone_session', value: session, url: base, httpOnly: true }])
  const monitor = await watchRefresh(context, base, report)
  const list = await context.newPage()
  await list.setViewportSize(desktop)
  return { context, list, monitor, desktop }
}

export async function openRefreshIssue(list, target, workspace) {
  const href = await target.evaluate(node => node.closest('a[href][data-issue-row-id]')?.href)
  const expected = new URL(`/${workspace}/issue/HB01-22/inspect-harbor-signal-relay-r05-b`, list.url())
  assert.equal(href, expected.href, 'release issue link')
  // Initialize the tab before navigation so its first reads belong to a known page.
  const issue = await list.context().newPage()
  await issue.bringToFront()
  await issue.goto(href, { waitUntil: 'domcontentloaded' })
  assert.equal(issue.url(), href, 'opened release issue')
  return issue
}

const exec = promisify(execFile)
const docker = async (...args) => (await exec('docker', args)).stdout.trim()

// The CI seed fits in memory. Hold just the first directory scan of B's
// publication build (readColdPublishStateWithStamp) after arming each edit.
// Match across TCP chunks. Other connections, including page reads, run freely.
const scan = Buffer.from('r.field,r.record_key,r.collection_order,COALESCE(v.version,-1),0 FROM workspace_metadata_records r LEFT JOIN record_versions v ')
function delayInstall(port) {
  let armed
  const sockets = new Set()
  const proxy = createServer(client => {
    const database = connect(port, '127.0.0.1')
    for (const socket of [client, database]) {
      sockets.add(socket)
      socket.on('error', () => socket.destroy())
      socket.on('close', () => {
        sockets.delete(socket)
        client.destroy()
        database.destroy()
      })
    }
    let tail = Buffer.alloc(0)
    client.pipe(new Transform({
      transform(chunk, _, done) {
        if (armed) {
          const bytes = Buffer.concat([tail, chunk])
          tail = bytes.subarray(1 - scan.length)
          if (bytes.includes(scan)) {
            const hold = armed
            armed = undefined
            hold.start = Date.now()
            setTimeout(() => {
              hold.end = Date.now()
              hold.connected = !database.destroyed && !client.destroyed
              done(null, chunk)
            }, 4000)
            return
          }
        }
        done(null, chunk)
      },
    })).pipe(database).pipe(client)
  })
  return {
    proxy,
    arm(hold) {
      assert.ok(!armed)
      armed = hold
    },
    close() {
      proxy.close()
      for (const socket of sockets) socket.destroy()
    },
  }
}

export async function withPair(report, run) {
  const [image, network, db, address, bridge, logs] = process.argv.slice(2)
  const dir = process.env.ACCEPTANCE_GATEWAY_DIR
  const base = process.env.ACCEPTANCE_URL
  const redis = db + '-redis'
  const gate = delayInstall(Number(address.split(':')[1]))
  // run.sh removes these exact container IDs even on timeout.
  const flags = role => ['run', '-d', '--network', network, '--cidfile', join(logs, role + '.cid')]
  async function server(role, url) {
    const { stdout } = await exec('docker', [...flags(role), '--pull=never', '--memory', '1800m', '-p', '127.0.0.1::8080',
      '--read-only', '--cap-drop', 'ALL', '--security-opt', 'no-new-privileges', '--volume', '/app/data', '-e', 'TMPDIR=/app/data',
      '--add-host', 'host.docker.internal:host-gateway', '--mount', `type=bind,src=${dir}/server.yaml,dst=/etc/flow/config.yaml,readonly`,
      '-e', 'FLOW_DATABASE_DRIVER=mysql', '-e', 'FLOW_DATABASE_URL', '-e', 'FLOW_APP_URL=' + base,
      '-e', 'FLOW_REDIS_MODE=standalone', '-e', 'FLOW_REDIS_ADDRS=' + redis + ':6379',
      image, '/app/flow-api', '--config', '/etc/flow/config.yaml'], { env: { ...process.env, FLOW_DATABASE_URL: url } })
    const id = stdout.trim()
    const origin = 'http://' + await docker('port', id, '8080/tcp')
    assert.equal(new URL(origin).hostname, '127.0.0.1')
    await poll(async () => {
      const response = await fetch(origin + '/api/health', { signal: AbortSignal.timeout(2000) }).catch(() => null)
      await response?.body?.cancel()
      return response?.ok
    }, 60_000)
    return { id, origin }
  }
  try {
    gate.proxy.listen(0, bridge)
    await once(gate.proxy, 'listening')
    await docker(...flags('redis'), '--name', redis, 'redis:7-alpine', 'redis-server', '--save', '', '--appendonly', 'no')
    await poll(async () => await docker('exec', redis, 'redis-cli', 'ping').catch(() => '') === 'PONG')
    const url = process.env.FLOW_DATABASE_URL
    delete process.env.FLOW_DATABASE_URL
    const writer = await server('writer', url)
    const reader = await server('reader', url.replace(db + ':3306', bridge + ':' + gate.proxy.address().port))
    await writeFile(join(dir, 'upstream'), reader.origin + '\n')
    try {
      await run(writer.origin, gate.arm)
    } finally {
      const { stdout, stderr } = await exec('docker', ['logs', reader.id], { maxBuffer: 40 << 20 })
      // Retain only the existing server's successful reload timings.
      report.reloadMs = [...(stdout + stderr).matchAll(/Reload workspace took ([\d.]+)s/g)].map(match => Number(match[1]) * 1000)
    }
  } finally {
    gate.close()
  }
}
