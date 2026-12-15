/**
 * Registers /sw.js, which caches content-hashed /assets/ files and provides an offline shell for Flow pages.
 * Production only. Set localStorage['flow:disable-sw'] = '1' (or build with VITE_DISABLE_SW=1) to opt out,
 * which also removes a worker and caches that an earlier visit installed.
 */

import workerURL from '../sw.js?worker&url'

const DISABLE_KEY = 'flow:disable-sw'
// The worker's caches: hashed files and the app shell (any version).
const CACHE_PATTERN = /^flow-(?:assets|shell)-/

export function serviceWorkerEnabled(
  env: { PROD?: boolean; VITE_DISABLE_SW?: string } = import.meta.env,
  nav: { serviceWorker?: unknown } = navigator,
) {
  if (!env.PROD || env.VITE_DISABLE_SW === '1' || !nav.serviceWorker) return false
  try {
    return localStorage.getItem(DISABLE_KEY) !== '1'
  } catch {
    return true
  }
}

// Send only workspace keys, including when a new worker claims an already open page.
export function syncWorkerWorkspaces(keys: string[]) {
  if (!serviceWorkerEnabled()) return
  const workers = navigator.serviceWorker
  const publish = () => {
    if (workers.controller?.scriptURL === new URL(workerURL, window.location.href).href) {
      workers.controller.postMessage({ type: 'flow:workspaces', keys })
    }
  }
  workers.addEventListener('controllerchange', publish)
  publish()
  return () => workers.removeEventListener('controllerchange', publish)
}

// Tells a worker that keeps running for an old page to stop writing caches (see public/sw.js).
const RETIRE = 'flow:retire'

async function removeServiceWorker() {
  const registrations = await navigator.serviceWorker.getRegistrations()
  const workers = new Set([navigator.serviceWorker.controller, ...registrations.flatMap(registration => [registration.active, registration.waiting, registration.installing])])
  for (const worker of workers) worker?.postMessage(RETIRE)
  await Promise.all(registrations.map(registration => registration.unregister()))
  if (typeof caches === 'undefined') return
  const keys = await caches.keys()
  await Promise.all(keys.filter(key => CACHE_PATTERN.test(key)).map(key => caches.delete(key)))
}

export function registerServiceWorker() {
  if (typeof navigator === 'undefined' || !('serviceWorker' in navigator)) return
  const enabled = serviceWorkerEnabled()
  // A controlled navigation already triggers the browser's update check.
  // Registering the same script again can overlap the next navigation.
  if (enabled && navigator.serviceWorker.controller?.scriptURL === new URL(workerURL, window.location.href).href) return
  // Registration waits for load so the worker never competes with the first paint.
  const run = () => {
    const task = enabled ? navigator.serviceWorker.register(workerURL) : removeServiceWorker()
    void Promise.resolve(task).catch(() => {})
  }
  if (!enabled && !import.meta.env.PROD) return
  if (document.readyState === 'complete') run()
  else window.addEventListener('load', run, { once: true })
}
