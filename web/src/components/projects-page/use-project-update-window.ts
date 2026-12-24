import { useCallback, useContext, useEffect, useRef, useState } from 'react'
import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { fetchSyncManifest } from '@/lib/api'
import { ApiError, currentReadSession, singleReadAttempt } from '@/lib/api-client'
import { readRefused, retryAfter, transientReadFailure } from '@/lib/read-retry'
import { waitForRead, waitForVisibility } from '@/lib/wait-for-visibility'
import { initiativeWindowsEnabled, queryWindowManifestMatches, projectWindowsEnabled } from '@/lib/query-window-surfaces'
import { cacheStringBytes } from '@/lib/realtime-cache-limits'
import { releaseQueryWindowBytes, retainQueryWindowBytes } from '@/lib/query-window-budget'
import { syncClientFor } from '@/lib/sync-client'
import { fallBackFromProjectWindows, PROJECT_WINDOW_RETRIES, projectWindowRetryDelay, useProjectWindowsFellBack } from '@/lib/project-window-fallback'
import type { InitiativeUpdate, ProjectUpdate } from '@/types/flow'
import { readUpdateWindow, type UpdateWindowPage } from '@/lib/query-window-api'

function useUpdateWindow<T extends ProjectUpdate | InitiativeUpdate>(projectId: string, legacy: T[], kind: 'project' | 'initiative') {
  const context = useContext(ApplicationStoreContext)
  const client = syncClientFor(context?.data)
  const fellBack = useProjectWindowsFellBack(kind === 'project' ? client : undefined)
  const enabled = Boolean(client) && Boolean(projectId) && (kind === 'project' ? projectWindowsEnabled(context?.data) && !fellBack : initiativeWindowsEnabled(context?.data))
  // Projects switch to their directory reads in place; initiatives keep their compatibility reload.
  const legacyReads = useCallback(() => { if (kind === 'project') fallBackFromProjectWindows(client); else client?.requestReset(true) }, [client, kind])
  const [state, setState] = useState<{ client: typeof client; id: string; items: T[]; loading: boolean; page?: Omit<UpdateWindowPage, 'items'> & { items: T[] }; index: number; error?: string }>({ client, id: projectId, items: [], loading: enabled, index: 0 })
  const cursors = useRef(new Map<number, string | undefined>([[0, undefined]]))
  const request = useRef<AbortController | undefined>(undefined)
  const owner = useRef({})
  const [session] = useState(currentReadSession)
  const retry = useRef<{ client?: typeof client; id?: string; attempts: number; deadline: number }>({ attempts: 0, deadline: 0 })
  useEffect(() => { const token = owner.current; return () => releaseQueryWindowBytes(token) }, [])
  const load = useCallback(async function read(index = 0) {
    if (!enabled || !client || session.aborted) return
    const opening = retry.current.client !== client || retry.current.id !== projectId
    if (opening) retry.current = { client, id: projectId, attempts: 0, deadline: 0 }
    request.current?.abort()
    const controller = request.current = new AbortController()
    const signal = client.requestSignal(AbortSignal.any([controller.signal, session]))
    const workspace = client.manifest.core.workspace.urlKey
    try {
      if (!opening) {
        const remaining = retry.current.deadline - Date.now()
        if (remaining > 0) await waitForRead(signal, remaining, remaining)
        else if (document.visibilityState === 'hidden') await waitForVisibility(signal)
      }
      const page = await singleReadAttempt(signal, () => readUpdateWindow<T>(workspace, projectId, cursors.current.get(index), signal, kind === 'project' ? 'projects' : 'initiatives'))
      const items = page.items
      if (signal.aborted) return
      if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
      const manifest = await singleReadAttempt(signal, () => fetchSyncManifest(workspace, signal))
      if (signal.aborted) return
      if (!queryWindowManifestMatches(client.manifest, manifest)) { client.requestReset(); return }
      if (!Array.isArray(items) || !retainQueryWindowBytes(owner.current, cacheStringBytes(JSON.stringify(items)))) { legacyReads(); return }
      if (page.authzEpoch !== client?.manifest.authzEpoch) { client?.requestReset(); return }
      if (page.hasMore) cursors.current.set(index + 1, page.nextCursor)
      retry.current.attempts = 0
      setState({ client, id: projectId, items, page, index, loading: false })
    } catch (error) {
      if (!client.disposed && readRefused(signal.reason)) client.requestReset()
      if (signal.aborted || error instanceof DOMException && error.name === 'AbortError') return
      // Revoked access reloads the workspace.
      if (error instanceof ApiError && [401, 403].includes(error.status)) { client?.requestReset(); return }
      // Updates that changed while loading restart from the first page a few
      // times with backoff, then show this panel's error; the workspace stays.
      const changed = error instanceof ApiError && error.status === 409
      if (changed || transientReadFailure(error)) {
        const delay = retryAfter(error)
        retry.current.deadline = Date.now() + delay
        if (retry.current.attempts < PROJECT_WINDOW_RETRIES) {
          if (changed) cursors.current = new Map([[0, undefined]])
          void waitForRead(signal, projectWindowRetryDelay(retry.current.attempts++), delay).then(() => {
            if (!signal.aborted) void read(changed ? 0 : index)
          }, () => undefined)
          return
        }
        retry.current.attempts = 0
      }
      if (error instanceof ApiError && [400, 404, 405, 501].includes(error.status)) { legacyReads(); return }
      setState({ client, id: projectId, items: [], index, loading: false, error: error instanceof Error ? error.message : 'Could not load projects' })
    }
  }, [client, enabled, projectId, kind, legacyReads, session])
  useEffect(() => { cursors.current = new Map([[0, undefined]]); void load(); return () => request.current?.abort() }, [load, context?.data?.sync?.head])
  const current = state.client === client && state.id === projectId && !client?.disposed
  return { enabled, page: current && state.page ? { ...state.page, index: state.index } : undefined, onPage: (index: number) => { setState(current => ({ ...current, loading: true })); return load(index) }, items: enabled ? current ? state.items : [] : legacy, loading: enabled && (!current || state.loading), error: enabled ? state.error : undefined, reload: () => { cursors.current = new Map([[0, undefined]]); retry.current.attempts = 0; if (enabled) setState(current => ({ ...current, loading: true })); return load() } }
}

export function useProjectUpdateWindow(id: string, legacy: ProjectUpdate[]) { return useUpdateWindow(id, legacy, 'project') }
export function useInitiativeUpdateWindow(id: string, legacy: InitiativeUpdate[]) { return useUpdateWindow(id, legacy, 'initiative') }
