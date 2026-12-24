import { initializeLocalStore } from './lib/local-store-db'
import { localStoreRoute, preloadLocalWorkspace, prepareLocalStartup, type LocalStartup } from './lib/local-store-resume'
import { beginStartup } from './lib/startup'
import { fetchAccountBootstrap, logoutEpoch, readAuthSession } from './lib/api-startup'
import { isProjectListRoute, parseAppRoute } from './lib/app-routes'

interface LocalStoreStartupOptions {
  appReady: Promise<unknown>
  renderApp: (prepared?: LocalStartup) => void | Promise<void>
  routePreload: Promise<unknown>
}

export function startLocalStoreStartup({ appReady, renderApp, routePreload }: LocalStoreStartupOptions) {
  const { pathname, search } = window.location
  const route = parseAppRoute(pathname, search)
  const localIssues = localStoreRoute(route)
  const workspaceKey = 'workspaceSlug' in route ? route.workspaceSlug ?? '' : ''
  const startup = beginStartup({
    fetchSession: readAuthSession,
    fetchAccount: fetchAccountBootstrap,
    fetchBootstrap: async (key, projection, signal, quiet) => {
      const [api, resources, queries] = await Promise.all([
        import('./lib/api'), import('./lib/resource-window-adapters'), import('./lib/query-window-surfaces'),
      ])
      signal.throwIfAborted()
      const surface = resources.resourceSyncSurface(route) ?? queries.queryWindowSyncSurface(route.kind)
      return resources.fetchResourceSurfaceBootstrap(key, surface, () => api.fetchBootstrap(key, projection, signal, quiet), signal, quiet)
    },
  }, {
    requestedWorkspaceKey: workspaceKey,
    isRoot: route.kind === 'root',
    routeKey: pathname + search,
    projection: isProjectListRoute(route) ? 'project-list' : route.kind === 'issue' ? 'issue-detail' : undefined,
    skipSpeculative: localIssues || undefined,
  })

  initializeLocalStore()
  const localStartup = localIssues && workspaceKey && preloadLocalWorkspace(workspaceKey)
    ? prepareLocalStartup(startup.ready, workspaceKey).then(prepared => prepared && {
      ...prepared, valid: () => startup.epoch === logoutEpoch && prepared.valid(),
    }).catch(() => undefined)
    : undefined

  // A retained local issue workspace can paint directly once its small
  // IndexedDB read is ready. The timeout keeps the normal startup shell in
  // charge when the store or route chunk is slow.
  return appReady.then(async () => {
    if (!localStartup) return renderApp()
    let timer: number | undefined
    try {
      return renderApp(await Promise.race([
        Promise.all([localStartup, routePreload]).then(([prepared]) => prepared || undefined),
        new Promise<undefined>(resolve => { timer = window.setTimeout(resolve, 100) }),
      ]))
    } finally {
      window.clearTimeout(timer)
    }
  })
}
