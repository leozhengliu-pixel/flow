import { lazy, useLayoutEffect, useState, useSyncExternalStore, type ComponentType } from 'react'
import { reloadForStaleChunk } from './stale-chunk-reload'

type PageProps<T> = T extends ComponentType<infer Props> ? Props : never

/** Share the module request between navigation and speculative preloading. */
export function lazyPage<Module, Name extends keyof Module>(
  loader: () => Promise<Module>,
  exportName: Name,
  options?: { mountPreloaded: boolean } | { emptyWhileLoading: true; loadingEscape?: (props: PageProps<Module[Name]>) => (() => void) | undefined },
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
    // Share successes, but keep a failure with the opening that reports it.
    let result: Awaited<ReturnType<typeof load>> | undefined
    const open = () => {
      let failure: { error: unknown } | undefined
      const opening = renderLoad().then(module => { result = module }, error => { failure = { error } })
      const subscribe = (notify: () => void) => {
        let active = true
        void opening.then(() => { if (active) notify() })
        return () => { active = false }
      }
      return { subscribe, snapshot: () => failure ?? result }
    }
    const Overlay = (props: PageProps<Module[Name]> & Record<string, unknown>) => {
      const [request] = useState(open)
      const current = useSyncExternalStore(request.subscribe, request.snapshot)
      const dismiss = !current && options.loadingEscape?.(props)
      useLayoutEffect(() => {
        if (!dismiss) return
        const escape = (event: KeyboardEvent) => {
          if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
          event.preventDefault()
          dismiss()
        }
        window.addEventListener('keydown', escape, true)
        return () => window.removeEventListener('keydown', escape, true)
      }, [dismiss])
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
