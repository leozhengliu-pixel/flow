import { listDrafts } from '@/lib/api'
import type { BootstrapData } from '@/types/flow'

/**
 * Sync surfaces and the local issue store carry no drafts, so the sidebar's Drafts row would be
 * missing on a page opened by URL. This starts the viewer's drafts request beside the page's own
 * load; the returned function adds them to the loaded data, which it leaves as is when the request
 * failed. It returns the same object, never a copy: the local issue store finds the checkpoint of a
 * loaded workspace by that object, and without it the page stops following later changes.
 */
export function loadViewerDrafts(workspaceKey: string, signal?: AbortSignal) {
  const drafts = listDrafts(workspaceKey, signal).catch(() => undefined)
  return async (data: BootstrapData): Promise<BootstrapData> => {
    const loaded = await drafts
    if (loaded) data.drafts = loaded
    return data
  }
}
