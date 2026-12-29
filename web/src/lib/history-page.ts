import { currentWorkspaceKey, request } from './api-client'

// The activity panels display the latest 200 entries, including on servers
// that return a shorter first page.
export async function readHistory<T>(url: string, signal?: AbortSignal, workspace = currentWorkspaceKey()) {
  const init = { signal, ...(workspace ? { headers: { 'X-Workspace-Key': workspace } } : {}) }
  const read = (suffix: string) => request<{ nodes: T[]; nextCursor: string; total: number }>(url + suffix, init)
  const first = await read('')
  const nodes = first.nodes ?? []
  let nextCursor = first.nextCursor
  const seen = new Set<string>()
  while (nextCursor && nodes.length < 200) {
    if (seen.has(nextCursor)) throw new Error('Repeated history cursor')
    seen.add(nextCursor)
    const page = await read('&cursor=' + encodeURIComponent(nextCursor))
    nodes.push(...page.nodes)
    nextCursor = page.nextCursor
  }
  return { nodes, nextCursor, total: first.total }
}
