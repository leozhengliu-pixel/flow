import { transientReadFailure } from '@/lib/read-retry'
import { listDrafts } from '@/lib/api'
import type { BootstrapData, Draft } from '@/types/flow'

// Local startup loads the viewer’s drafts in the background.
export const pendingViewerDrafts = new WeakMap<Draft[], { loading?: boolean; deleted: Set<string>; retry?: unknown; attempt?: number }>()
export const deferViewerDrafts = (data: BootstrapData) => pendingViewerDrafts.set(data.drafts ??= [], { deleted: new Set() })

/**
 * Sync surfaces and the local issue store carry no drafts, so the sidebar's Drafts row would be
 * missing on a page opened by URL. This starts the viewer's drafts request beside the page's own
 * load; the returned function adds them to the loaded data, which it leaves as is when the request
 * failed. It returns the same object, never a copy: the local issue store finds the checkpoint of a
 * loaded workspace by that object, and without it the page stops following later changes.
 */
export function loadViewerDrafts(workspaceKey: string, signal?: AbortSignal) {
  let retry: unknown
  const drafts = listDrafts(workspaceKey, signal, error => { retry = error }).catch(error => { retry = error; return undefined })
  return async (data: BootstrapData): Promise<BootstrapData> => {
    const loaded = await drafts
    const pending = pendingViewerDrafts.get(data.drafts)
    if (Array.isArray(loaded)) data.drafts = loaded.filter(draft => draft.userId === data.viewer.id)
    else if (pending && (pending.retry || transientReadFailure(retry))) data.drafts = data.drafts.slice()
    if (transientReadFailure(retry)) pendingViewerDrafts.set(data.drafts ??= [], { deleted: new Set(), retry })
    return data
  }
}
