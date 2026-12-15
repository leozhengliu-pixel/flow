import { afterEach, describe, expect, it, vi } from 'vitest'
import { parseAppRoute, type AppRoute } from './app-routes'

const SHELL = '<!doctype html><html><head><script type="module" src="/assets/index-Bx3k9_Qa.js"></script><link rel="stylesheet" href="/assets/index-Cs7k2_Pq.css"></head><body><div id="root"><div class="flow-startup"></div></div></body></html>'

/** The worker's script with an in-memory Cache API and a scripted network. */
async function loadWorker(
  network: (url: string) => Response | Promise<Response> = () => new Response('net'),
  stores = new Map<string, Map<string, Response>>(),
) {
  const listeners: Record<string, (event: unknown) => void> = {}
  const path = (request: string | Request) => new URL(typeof request === 'string' ? request : request.url, 'https://flow.test').pathname
  const caches = {
    match: async (request: string | Request, options: { cacheName: string }) => stores.get(options.cacheName)?.get(path(request))?.clone(),
    open: async (name: string) => {
      if (!stores.has(name)) stores.set(name, new Map())
      const store = stores.get(name)!
      return {
        match: async (request: string | Request) => store.get(path(request))?.clone(),
        put: async (request: string | Request, response: Response) => { store.set(path(request), response.clone()) },
        delete: async (request: string | Request) => store.delete(path(request)),
        keys: async () => [...store.keys()].map(key => new Request(`https://flow.test${key}`)),
      }
    },
    keys: async () => [...stores.keys()],
    delete: async (name: string) => stores.delete(name),
  }
  const fetch = vi.fn(async (input: string | Request) => {
    const url = typeof input === 'string' ? input : input.url
    const response = await network(url)
    Object.defineProperty(response, 'type', { value: 'basic' })
    return response
  })
  const self = {
    location: { origin: 'https://flow.test' },
    addEventListener: (type: string, fn: (event: unknown) => void) => { listeners[type] = fn },
    skipWaiting: vi.fn(), clients: { claim: vi.fn() },
  }
  vi.stubGlobal('self', self)
  vi.stubGlobal('caches', caches)
  vi.stubGlobal('fetch', fetch)
  vi.resetModules()
  await vi.importActual('../sw.js')
  const publish = async (keys: string[]) => {
    const waits: Promise<unknown>[] = []
    listeners.message({ data: { type: 'flow:workspaces', keys }, waitUntil: (promise: Promise<unknown>) => waits.push(promise) })
    await Promise.all(waits)
  }
  if (!stores.size) await publish(['acme'])
  const dispatch = async (url: string, init: { method?: string; mode?: string; headers?: HeadersInit; cache?: RequestCache } = {}) => {
    const respondWith = vi.fn()
    const waits: Promise<unknown>[] = []
    listeners.fetch({
      request: { method: init.method ?? 'GET', url, mode: init.mode ?? 'cors', headers: new Headers(init.headers), cache: init.cache },
      respondWith,
      waitUntil: (promise: Promise<unknown>) => waits.push(promise),
    })
    const response = respondWith.mock.calls[0]?.[0] as Promise<Response> | undefined
    const answered = response ? await response : undefined
    await Promise.all(waits)
    return answered
  }
  return { dispatch, fetch, stores, listeners, publish, self }
}

const pathOf = (input: unknown) => new URL(typeof input === 'string' ? input : (input as { url: string }).url, 'https://flow.test').pathname
const html = (body = SHELL) => new Response(body, { status: 200, headers: { 'content-type': 'text/html; charset=utf-8', 'content-length': '1', 'content-encoding': 'gzip', 'content-security-policy': "script-src 'self'" } })
const asset = () => new Response('file', { status: 200, headers: { 'content-type': 'text/javascript' } })

function network(pages: { shell?: string } = {}) {
  return (url: string) => new URL(url, 'https://flow.test').pathname.startsWith('/assets/') ? asset() : html(pages.shell)
}

describe('service worker script', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('can open every Flow page kind offline for a known workspace', async () => {
    // Adding an AppRoute kind requires an example, checked against the same parser as the SPA.
    const pages = {
      root: '/', 'workspace-root': '/acme', inbox: '/acme/inbox', search: '/acme/search',
      'new-issue': '/acme/new', diary: '/acme/diary', welcome: '/acme/welcome',
      meetings: '/acme/meetings', meeting: '/acme/meeting/1', automations: '/acme/automations',
      'automation-new': '/acme/automations/new', 'automation-detail': '/acme/automation/1',
      'automation-runs': '/acme/automation/1/runs', pulse: '/acme/pulse', 'my-issues': '/acme/my-issues',
      reviews: '/acme/reviews', review: '/acme/review/1', 'workspace-issues': '/acme/issues/all',
      'team-issues': '/acme/team/ENG/all', 'team-overview': '/acme/team/ENG/overview',
      'team-board': '/acme/team/ENG/board', 'team-triage': '/acme/team/ENG/triage',
      'team-updates': '/acme/team/ENG/updates', 'team-update': '/acme/team/ENG/update/1',
      'team-resources': '/acme/team/ENG/resources', 'team-links': '/acme/team/ENG/links',
      'team-documents': '/acme/team/ENG/documents', 'team-loops': '/acme/team/ENG/loops',
      'team-members': '/acme/team/ENG/members', 'team-cycles': '/acme/team/ENG/cycles',
      'team-initiatives': '/acme/team/ENG/initiatives', 'cycle-upcoming': '/acme/team/ENG/cycle/upcoming',
      cycle: '/acme/team/ENG/cycle/1', 'workspace-saved-view': '/acme/view/1',
      'team-saved-view': '/acme/team/ENG/view/1', 'workspace-views': '/acme/views',
      'workspace-views-new': '/acme/views/issues/new', 'workspace-members': '/acme/members',
      'member-profile': '/acme/profiles/alex', 'workspace-customers': '/acme/customers',
      customer: '/acme/customer/1', documents: '/acme/documents', analytics: '/acme/analytics',
      dashboards: '/acme/dashboards', document: '/acme/document/1', 'release-note': '/acme/release-note/1',
      label: '/acme/issue-label/bug', drafts: '/acme/drafts', agent: '/acme/agent',
      'coding-session': '/acme/diff/1', releases: '/acme/release-pipelines',
      'release-pipeline': '/acme/pipeline/1/releases', release: '/acme/pipeline/1/release/2/issues',
      asks: '/acme/asks', loops: '/acme/loops', 'loop-editor': '/acme/loops/new',
      loop: '/acme/loop/1', 'loop-run': '/acme/loop/1/run/2', 'team-archive': '/acme/team/ENG/archive',
      'workspace-teams': '/acme/teams', 'new-team': '/acme/settings/new-team', settings: '/acme/settings/account',
      'team-views': '/acme/team/ENG/views', 'team-views-new': '/acme/team/ENG/views/issues/new',
      projects: '/acme/projects/all', initiatives: '/acme/initiatives', initiative: '/acme/initiative/1',
      'team-projects': '/acme/team/ENG/projects/all', 'projects-new-view': '/acme/projects/view/new',
      'projects-saved-view': '/acme/projects/view/1', 'team-projects-new-view': '/acme/team/ENG/projects/view/new',
      'team-projects-saved-view': '/acme/team/ENG/projects/view/1', project: '/acme/project/1',
      'project-saved-view': '/acme/project/1/view/2', issue: '/acme/issue/ACM-1/title?x=1',
    } satisfies Record<Exclude<AppRoute['kind'], 'not-found' | 'workspace-onboarding'>, string>
    const worker = await loadWorker(network())
    await worker.dispatch('https://flow.test/', { mode: 'navigate' })
    const restarted = await loadWorker(() => { throw new TypeError('Offline') }, worker.stores)
    for (const [kind, path] of Object.entries(pages)) {
      const url = new URL(path, 'https://flow.test')
      expect(parseAppRoute(url.pathname, url.search).kind, path).toBe(kind)
      const response = await restarted.dispatch(url.href, { mode: 'navigate' })
      expect(await response?.text(), path).toBe(SHELL)
    }
  })

  it('caches only content-hashed build output under /assets/', async () => {
    const worker = await loadWorker(() => asset())
    expect(await worker.dispatch('https://flow.test/assets/index-Bx3k9_Qa.js')).toBeDefined()
    expect(await worker.dispatch('https://flow.test/assets/logo.svg')).toBeUndefined()
    expect(await worker.dispatch('https://flow.test/api/issues')).toBeUndefined()
    expect(await worker.dispatch('https://other.test/assets/index-Bx3k9_Qa.js')).toBeUndefined()
    expect(await worker.dispatch('https://flow.test/assets/index-Bx3k9_Qa.js', { headers: { range: 'bytes=0-1' } })).toBeUndefined()
  })

  it('leaves unknown routes, server paths, auth pages, files and other methods to the browser', async () => {
    const worker = await loadWorker(network())
    await worker.dispatch('https://flow.test/', { mode: 'navigate' })
    worker.fetch.mockClear()
    for (const page of ['/authorize?client_id=flow', '/iam/callback?code=abc', '/token', '/jwks', '/userinfo',
      '/healthz', '/nginx-health', '/delivery-dashboard', '/delivery-dashboard/', '/flow/', '/strix/', '/unknown',
      '/unrelated/inbox', '/acme/unknown', '/acme/inbox/extra', '/api/health', '/api', '/uploads/a/b.png', '/scim/v2/Users', '/mcp', '/oauth/token', '/oauth/authorize', '/.well-known/oauth-authorization-server',
      '/login', '/signup', '/auth/google/callback', '/auth/oidc/callback', '/auth/token', '/auth/saml/acme', '/connect/oauth/complete', '/invite/abc', '/join',
      '/join/abc', '/mobile-auth', '/reset-password', '/verify-email', '/forgot-password', '/sw.js', '/favicon.svg', '/tour/intro.gif', '/email/logo.png', '/fonts/inter.woff2']) {
      expect(await worker.dispatch(`https://flow.test${page}`, { mode: 'navigate' }), page).toBeUndefined()
    }
    expect(await worker.dispatch('https://flow.test/acme', { mode: 'navigate', method: 'POST' })).toBeUndefined()
    expect(await worker.dispatch('https://other.test/acme', { mode: 'navigate' })).toBeUndefined()
    expect(worker.fetch).not.toHaveBeenCalled()
  })

  it('replaces the known workspace set when membership changes or the viewer signs out', async () => {
    const worker = await loadWorker(network())
    const visit = (path: string) => worker.dispatch(`https://flow.test${path}`, { mode: 'navigate' })
    await worker.publish(['example', 'second', 'auth', 'api'])
    expect(await visit('/example/')).toBeDefined()
    expect(await visit('/second/inbox')).toBeDefined()
    expect(await visit('/acme')).toBeUndefined()
    expect(await visit('/auth/inbox')).toBeUndefined()
    expect(await visit('/api/issues')).toBeUndefined()
    await worker.publish([])
    expect(await visit('/example/')).toBeUndefined()
    expect(await visit('/second/inbox')).toBeUndefined()
    expect(await visit('/')).toBeDefined()
  })

  it('preserves redirects, HTTP errors and sibling HTML even on a matching workspace path', async () => {
    let answer: Response | undefined
    const worker = await loadWorker(url => answer ?? network()(url))
    const visit = (cache?: RequestCache) => worker.dispatch('https://flow.test/acme/inbox', { mode: 'navigate', cache })
    await visit()
    for (const cache of ['default', 'reload', 'no-cache'] as const) {
      for (const response of [
        Response.redirect('https://flow.test/authorize'),
        new Response('Unavailable', { status: 503 }),
        html(SHELL.replace('flow-startup', 'sibling-app')),
      ]) {
        answer = response
        expect(await visit(cache)).toBe(response)
        expect(await worker.stores.get('flow-shell-v2')!.get('/__flow-app-shell')!.clone().text()).toBe(SHELL)
      }
    }
  })

  it('stores a complete shell for offline use and serves the latest deploy online', async () => {
    let shell = SHELL
    const worker = await loadWorker(url => new URL(url, 'https://flow.test').pathname.startsWith('/assets/') ? asset() : html(shell))
    // First navigation: from the network; the shell and its files are stored.
    expect(await (await worker.dispatch('https://flow.test/acme/inbox', { mode: 'navigate' }))!.text()).toBe(SHELL)
    const stored = worker.stores.get('flow-shell-v2')!
    expect([...stored.keys()].sort()).toEqual(['/__flow-app-shell', '/__flow-workspaces', '/assets/index-Bx3k9_Qa.js', '/assets/index-Cs7k2_Pq.css'])
    // The stored copy drops headers that describe the network body.
    const kept = stored.get('/__flow-app-shell')!
    expect(kept.headers.get('content-length')).toBeNull()
    expect(kept.headers.get('content-encoding')).toBeNull()
    expect(kept.headers.get('content-security-policy')).toBe("script-src 'self'")

    // A new deploy is visible immediately, even with a complete stored shell.
    shell = SHELL.replace('index-Bx3k9_Qa.js', 'index-Nw4k9_Zz.js')
    worker.fetch.mockClear()
    expect(await (await worker.dispatch('https://flow.test/acme/inbox', { mode: 'navigate' }))!.text()).toBe(shell)
    expect(worker.fetch.mock.calls.map(call => pathOf(call[0]))).toEqual(['/acme/inbox', '/assets/index-Nw4k9_Zz.js'])
    expect(await (await worker.dispatch('https://flow.test/acme', { mode: 'navigate' }))!.text()).toBe(shell)
    expect([...stored.keys()].sort()).toEqual(['/__flow-app-shell', '/__flow-workspaces', '/assets/index-Cs7k2_Pq.css', '/assets/index-Nw4k9_Zz.js'])
    // The previous build's files move to the trimmed cache (an open page of that build may still ask for them).
    expect(worker.stores.get('flow-assets-v3')?.has('/assets/index-Bx3k9_Qa.js')).toBe(true)
  })

  it('never serves a shell whose files are gone, and never stores a page that is not the app', async () => {
    const worker = await loadWorker(network())
    await worker.dispatch('https://flow.test/acme', { mode: 'navigate' })
    const stored = worker.stores.get('flow-shell-v2')!
    stored.delete('/assets/index-Cs7k2_Pq.css')
    worker.fetch.mockClear()
    await worker.dispatch('https://flow.test/acme', { mode: 'navigate' })
    // Not served from the cache: the navigation itself went to the network (and restored the files).
    expect(pathOf(worker.fetch.mock.calls[0][0])).toBe('/acme')
    expect(stored.has('/assets/index-Cs7k2_Pq.css')).toBe(true)

    const other = await loadWorker(url => new URL(url, 'https://flow.test').pathname.startsWith('/assets/') ? new Response('missing', { status: 404 }) : html())
    await other.dispatch('https://flow.test/acme', { mode: 'navigate' })
    expect(other.stores.get('flow-shell-v2')?.has('/__flow-app-shell') ?? false).toBe(false)
    const error = await loadWorker(() => new Response('<html>Bad gateway</html>', { status: 502, headers: { 'content-type': 'text/html' } }))
    await error.dispatch('https://flow.test/acme', { mode: 'navigate' })
    expect(error.stores.get('flow-shell-v2')?.has('/__flow-app-shell') ?? false).toBe(false)
  })

  it('reloads from the stored shell when the network is offline', async () => {
    let online = true
    const worker = await loadWorker(url => {
      if (!online) throw new TypeError('Offline')
      return network()(url)
    })
    await worker.dispatch('https://flow.test/acme', { mode: 'navigate' })
    online = false
    const response = await worker.dispatch('https://flow.test/acme', { mode: 'navigate', cache: 'reload' })
    expect(await response?.text()).toBe(SHELL)
    worker.stores.get('flow-shell-v2')!.delete('/assets/index-Cs7k2_Pq.css')
    await expect(worker.dispatch('https://flow.test/acme', { mode: 'navigate' })).rejects.toThrow('Offline')
  })

  it('retires only older Flow caches on activation', async () => {
    const worker = await loadWorker()
    worker.listeners.install({})
    expect(worker.self.skipWaiting).toHaveBeenCalledOnce()
    for (const name of ['flow-assets-v2', 'flow-assets-v3', 'flow-shell-v1', 'flow-shell-v2', 'unrelated']) worker.stores.set(name, new Map())
    const waits: Promise<unknown>[] = []
    worker.listeners.activate({ waitUntil: (promise: Promise<unknown>) => waits.push(promise) })
    await Promise.all(waits)
    expect(worker.self.clients.claim).toHaveBeenCalledOnce()
    expect([...worker.stores.keys()].sort()).toEqual(['flow-assets-v3', 'flow-shell-v2', 'unrelated'])
  })
})
