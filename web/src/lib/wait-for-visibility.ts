export function waitForVisibility(signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    const visible = () => {
      if (!signal.aborted && document.visibilityState === 'hidden') return
      document.removeEventListener('visibilitychange', visible)
      signal.removeEventListener('abort', visible)
      if (signal.aborted) reject(signal.reason)
      else resolve()
    }
    document.addEventListener('visibilitychange', visible)
    signal.addEventListener('abort', visible)
    visible()
  })
}

// One cancellable wait. A visible tab can wake early, subject to the server's deadline.
export function waitForRead(signal: AbortSignal, delay: number, retryAfter = 0) {
  return new Promise<void>((resolve, reject) => {
    let timer: ReturnType<typeof setTimeout> | undefined
    const earliest = Date.now() + retryAfter
    const finish = () => {
      if (!signal.aborted && document.visibilityState === 'hidden') return
      clearTimeout(timer)
      signal.removeEventListener('abort', finish)
      document.removeEventListener('visibilitychange', wake)
      window.removeEventListener('online', wake)
      if (signal.aborted) reject(signal.reason)
      else resolve()
    }
    const schedule = (ms: number) => {
      clearTimeout(timer)
      if (document.visibilityState !== 'hidden') timer = setTimeout(finish, Math.max(ms, earliest - Date.now()))
    }
    const wake = () => schedule(Math.random() * 2000)
    if (signal.aborted) return finish()
    signal.addEventListener('abort', finish, { once: true })
    document.addEventListener('visibilitychange', wake)
    window.addEventListener('online', wake)
    schedule(delay)
  })
}
