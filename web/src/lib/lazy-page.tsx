import { lazy, useLayoutEffect, useState, type ComponentType } from 'react'
import { useLatestRef } from '@/hooks/use-latest-ref'
import { reloadForStaleChunk } from './stale-chunk-reload'

const openings = new Set<(event: KeyboardEvent) => void>()
const layers = () => document.querySelectorAll(':is([role="dialog"], [role="alertdialog"], [role="menu"], [role="listbox"]):not([data-state="closed"], [hidden])')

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
    const Overlay = (props: PageProps<Module[Name]> & Record<string, unknown>) => {
      const [current, setCurrent] = useState<typeof result | { error: unknown }>(() => result)
      const dismiss = !current && options.loadingEscape?.(props)
      const loading = !current && (!options.loadingEscape || !!dismiss)
      useLayoutEffect(() => {
        if (!loading) return
        let active = true
        void load().then(module => {
          result = module
          if (active) setCurrent(module)
        }, error => {
          if (!active) return
          reloadForStaleChunk(error)
          setCurrent({ error })
        })
        return () => { active = false }
      }, [loading])
      const close = useLatestRef(dismiss || undefined)
      const listening = !!dismiss
      useLayoutEffect(() => {
        if (!listening) return
        // A menu or dialog opened later gets the first Escape.
        const below = new Set(layers())
        const escape = (event: KeyboardEvent) => {
          if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
          if ([...openings].at(-1) !== escape || [...layers()].some(layer => !below.has(layer))) return
          event.preventDefault()
          event.stopPropagation()
          close.current?.()
        }
        openings.add(escape)
        window.addEventListener('keydown', escape, true)
        return () => {
          openings.delete(escape)
          window.removeEventListener('keydown', escape, true)
        }
      }, [close, listening])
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
