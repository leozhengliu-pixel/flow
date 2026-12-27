// The browser shares this allowance across all outstanding keepalive request bodies.
let outstanding = 0
export async function fetchKeepalive(url: string, init: RequestInit) {
  const bytes = typeof init.body === 'string' ? new TextEncoder().encode(init.body).byteLength : 0
  if (outstanding + bytes > 64 * 1024) return fetch(url, { ...init, keepalive: false })
  outstanding += bytes
  try { return await fetch(url, init) } finally { outstanding -= bytes }
}
