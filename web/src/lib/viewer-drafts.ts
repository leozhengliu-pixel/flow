import { listDrafts } from '@/lib/api'
import type { BootstrapData, Draft } from '@/types/flow'

// An empty directory is not yet proof that a new comment needs a new server draft.
export const pendingViewerDrafts = new WeakMap<Draft[], { loading?: boolean; waiting?: Set<(drafts: Draft[]) => void> }>()
export const deferViewerDrafts = (data: BootstrapData) => pendingViewerDrafts.set(data.drafts ??= [], { waiting: new Set() })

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
    if (Array.isArray(loaded)) data.drafts = loaded.filter(draft => draft.userId === data.viewer.id)
    return data
  }
}
