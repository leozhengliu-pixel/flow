import { listDrafts } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'

/**
 * Sync surfaces and the local issue store carry no drafts, so the sidebar's Drafts row would be
 * missing on a page opened by URL. This starts the viewer's drafts request beside the page's own
 * load; the returned function adds them to the loaded data, which it leaves as is when the request
 * failed.
 */
export function loadViewerDrafts(workspaceKey: string, signal?: AbortSignal) {
  const drafts = listDrafts(workspaceKey, signal).catch(() => undefined)
  return async (data: BootstrapData): Promise<BootstrapData> => {
    const loaded = await drafts
    return loaded ? { ...data, drafts: loaded } : data
  }
}
