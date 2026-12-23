import { useEffect, useMemo, useRef } from 'react'

export type ResyncRead = { waitUntil?: (read: Promise<void>) => void }

/** Keep the resync pending through failed reads until a fresh read succeeds or the list leaves. */
export function useResyncRead(scope?: string) {
  const pending = useRef<Promise<void>>(undefined)
  const release = useRef<() => void>(undefined)
  const generation = useRef(0)
  const read = useMemo(() => {
    const clear = () => {
      generation.current++
      release.current?.()
      pending.current = undefined
      release.current = undefined
    }
    return {
      invalidate({ waitUntil }: ResyncRead) {
        if (!waitUntil) return
        generation.current++
        pending.current ??= new Promise<void>(resolve => { release.current = resolve })
        waitUntil(pending.current)
      },
      start() {
        const current = generation.current
        return () => { if (generation.current === current) clear() }
      },
      clear,
    }
  }, [])
  useEffect(() => read.clear, [read, scope])
  return read
}
