import { lazy, useState, useSyncExternalStore, type ComponentType } from 'react'
import { reloadForStaleChunk } from './stale-chunk-reload'

/** Share the module request between navigation and speculative preloading. */
export function lazyPage<Module, Name extends keyof Module>(
  loader: () => Promise<Module>,
  exportName: Name,
  options?: { mountPreloaded: boolean } | { emptyWhileLoading: true },
): Module[Name] extends ComponentType<infer Props> ? ComponentType<Props> & { preload: () => Promise<void> } : never {
  let pending: Promise<{ default: ComponentType<any> }> | undefined
  const load = () => pending ??= (async () => {
    const module = await loader()
    const component = module[exportName]
    if (typeof component !== 'function' && typeof component !== 'object') {
      throw new Error(`Missing lazy page export: ${String(exportName)}`)
    }
    return { default: component as ComponentType<any> }
  })().catch(error => {
    pending = undefined
    throw error
  })
  // Recover only when a render needs the module. Background preloads can fail on an otherwise usable page.
  const renderLoad = () => load().catch(error => {
    reloadForStaleChunk(error)
    throw error
  })
  if (options && 'emptyWhileLoading' in options) {
    // An overlay with an empty pending state can mount as soon as its import
    // resolves, without waiting for a suspense fallback to be replaced.
    let result: Awaited<ReturnType<typeof load>> | { error: unknown } | undefined
    let opening: Promise<void> | undefined
    const snapshot = () => result
    const subscribe = (notify: () => void) => {
      let active = true
      void opening?.then(() => { if (active) notify() })
      return () => { active = false }
    }
    const Overlay = (props: Record<string, unknown>) => {
      opening ??= renderLoad().then(module => { result = module }, error => { result = { error } })
      const current = useSyncExternalStore(subscribe, snapshot)
      if (!current) return null
      if ('error' in current) throw current.error
      return <current.default {...props} />
    }
    return Object.assign(Overlay, { preload: () => load().then(module => { result = module }) }) as never
  }
  const Lazy = lazy(renderLoad)
  if (!options?.mountPreloaded) {
    return Object.assign(Lazy, { preload: () => load().then(() => undefined) }) as never
  }
  let ready: ComponentType<any> | undefined
  const localLoad = () => load().then(module => {
    ready = module.default
    return module
  })
  // A preloaded route mounts directly. An instance that suspended keeps the
  // same lazy component for its lifetime.
  const Page = (props: Record<string, unknown>) => {
    const [Component] = useState(() => ready ?? Lazy)
    return <Component {...props} />
  }
  return Object.assign(Page, { preload: () => localLoad().then(() => undefined) }) as never
}
