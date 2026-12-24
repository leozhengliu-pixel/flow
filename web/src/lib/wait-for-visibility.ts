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
