import { readRefused, retryAfter, stopWithReadSession } from '@/lib/read-retry'
import { waitForVisibility } from '@/lib/wait-for-visibility'
import { useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { ApplicationStoreContext, EntityStoreContext } from '@/store/application-store-contexts'
import { queryWindowManifestMatches, projectWindowsEnabled } from '@/lib/query-window-surfaces'
import { ProjectQueryWindow, type ProjectWindowPage, type ProjectWindowQuery } from '@/lib/project-query-window'
import { abortableDelay, ApiError, currentReadSession, isConnectivityError, singleReadAttempt } from '@/lib/api-client'
import { fetchSyncBatch, fetchSyncManifest, listProjectRecords, type ProjectQueryPage } from '@/lib/api'
import { compareSyncVersions, syncClientFor, SyncResetRequired, type SyncClient } from '@/lib/sync-client'
import { fallBackFromProjectWindows, projectWindowRetryDelay, useProjectWindowsFellBack } from '@/lib/project-window-fallback'
import type { Project, SyncRecord } from '@/types/flow'
import type { ProjectFilterField, ProjectFilterOption } from './projects-filter-model'
import { releaseQueryWindowBytes, retainQueryWindowBytes, retainQueryWindowCore } from '@/lib/query-window-budget'
import { cacheStringBytes } from '@/lib/realtime-cache-limits'
import { projectWindowSummary } from '@/lib/project-window-summary'
import { readQueryWindow, QUERY_WINDOWS_CAPABILITY, type ProjectServerWindowPage } from '@/lib/query-window-api'

const recordsForPage = Symbol('query-window-records')
type VersionedPage = ProjectQueryPage & { [recordsForPage]?: SyncRecord[] }

// Counts belong to the directory read, even when a pinned detail has the
// same version or a newer partial summary arrives during the read.
function directoryRow(project: Project, overlay?: Partial<Project>) {
  return projectWindowSummary({ ...project, ...overlay, issueCount: project.issueCount })
}

function watchProjectWindow(client: SyncClient, read: (index: number | undefined, refresh: boolean) => Promise<boolean | undefined>) {
  const revision = () => client.surface === 'projects-page' ? client.projectWindowRevision : client.head
  let edit = revision()
  let nextEdit = 0
  let pendingEdit = false
  let issue = client.projectIssueRevision
  let covered = issue
  let nextAllowed = 0
  let due = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  let generation = 0
  let running = false
  let manualRetry = false

  function schedule() {
    clearTimeout(timer)
    if (running || manualRetry || !due || client.disposed || document.visibilityState === 'hidden') return
    const delay = Math.max(nextEdit, due) - Date.now()
    if (delay > 0) timer = setTimeout(schedule, delay)
    else void run(undefined, !pendingEdit)
  }

  function mark() {
    if (due) return
    due = Math.max(nextAllowed, Date.now() + 2000)
    schedule()
  }

  async function run(index?: number, fromTimer = false) {
    const attempt = ++generation
    const through = issue
    const refresh = index === undefined || due !== 0 || covered !== through
    running = true
    clearTimeout(timer)
    due = 0
    pendingEdit = false
    if (fromTimer) nextAllowed = Date.now() + 30_000
    const success = await read(index, refresh)
    if (generation !== attempt || client.disposed) return
    running = false
    nextEdit = Math.max(nextEdit, Date.now() + 2000)
    manualRetry = success === undefined && index !== undefined
    if (success === undefined) return schedule()
    // A mark received during this read belongs to the next one.
    if (success) covered = through
    // The first retry of a project edit bypasses the issue cooldown. Once
    // the timer fires, subsequent failures use the normal 30-second limit.
    else if (index === undefined && !fromTimer) due = Math.min(due || Infinity, Date.now() + 2000)
    else if (!due) return mark()
    schedule()
  }

  const unsubscribe = client.subscribe(() => {
    if (client.disposed) { clearTimeout(timer); return }
    const changed = issue !== client.projectIssueRevision
    issue = client.projectIssueRevision
    if (edit !== revision()) {
      edit = revision()
      pendingEdit = true
      due = Date.now()
      schedule()
    } else if (changed) mark()
  })
  document.addEventListener('visibilitychange', schedule)
  return {
    mark,
    defer(delay: number) { nextEdit = Math.max(nextEdit, Date.now() + delay) },
    navigate: (index: number) => run(index),
    stop() {
      generation++
      clearTimeout(timer)
      unsubscribe()
      document.removeEventListener('visibilitychange', schedule)
      return due !== 0 || covered !== issue
    },
  }
}

export function useProjectQueryWindow(workspace: string, query: ProjectWindowQuery, active = true) {
  const context = useContext(ApplicationStoreContext)
  const entityStore = useContext(EntityStoreContext)
  const client = syncClientFor(context?.data)
  const fellBack = useProjectWindowsFellBack(client)
  const enabled = active && Boolean(client) && projectWindowsEnabled(context?.data) && !fellBack
  const key = JSON.stringify(query)
  const stableQuery = useMemo<ProjectWindowQuery>(() => JSON.parse(key), [key])
  // The opening read includes the page, its summaries and both manifest checks.
  const opened = useRef<ProjectQueryWindow | undefined>(undefined)
  const window = useMemo(() => {
    const retained = new Map<string, { count: number; release: () => void }>()
    return new ProjectQueryWindow(workspace, (query, signal, workspace, opening) => singleReadAttempt(signal, async () => {
      if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
      if (query.window) {
        if (!client?.manifest.capabilities.includes(QUERY_WINDOWS_CAPABILITY)) throw new ApiError('Query windows unavailable', 501)
        const page = await readQueryWindow<ProjectServerWindowPage>(workspace, 'projects', query.window, query.cursor, client.requestSignal(signal))
        if (page.authzEpoch !== client.manifest.authzEpoch) { client.requestReset(); throw new DOMException('Authorization changed', 'AbortError') }
        signal.throwIfAborted()
        if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
        const manifest = await fetchSyncManifest(workspace, client.requestSignal(signal))
        if (!queryWindowManifestMatches(client.manifest, manifest)) { client.requestReset(); throw new DOMException('Authorization changed', 'AbortError') }
        const result: VersionedPage = { ...page, items: page.items.map(project => {
          const current = client.get({ kind: 'project', id: project.id })
          if (current?.completeness === 'deleted' && compareSyncVersions(current.version, page.versions[project.id]) >= 0) throw new ApiError('Project window changed while loading', 409)
          return directoryRow(project, current?.value && compareSyncVersions(current.version, page.versions[project.id]) > 0 ? current.value : undefined)
        }) }
        Object.defineProperty(result, recordsForPage, { value: page.items.map(value => ({ key: { kind: 'project', id: value.id }, version: page.versions[value.id], completeness: 'summary', value: { ...projectWindowSummary(value), creator: value.creator, previousSlugIds: value.previousSlugIds } })) })
        return result
      }
      const page = await listProjectRecords(query, client?.requestSignal(signal) ?? signal, workspace)
      signal.throwIfAborted()
      if (!client) return page
      const records: SyncRecord[] = []
      for (let offset = 0; offset < page.items.length; offset += 50) {
        if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
        const batch = await fetchSyncBatch(workspace, page.items.slice(offset, offset + 50).map(item => ({ kind: 'project', id: item.id })), 'summary', client.requestSignal(signal))
        if (batch.authzEpoch !== client.manifest.authzEpoch) { client.requestReset(); throw new DOMException('Authorization changed', 'AbortError') }
        signal.throwIfAborted()
        for (const item of batch.items) {
          // The summary projection marks omitted detail while retaining the row value.
          if (item.key.kind !== 'project' || !page.items.some(project => project.id === item.key.id) || !item.value || typeof item.value.name !== 'string' || !Array.isArray(item.value.teamIds) || !item.value.status) throw new ApiError('Project summary unavailable', 501)
          records.push({ ...item, completeness: 'summary' })
        }
      }
      if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
      const manifest = await fetchSyncManifest(workspace, client.requestSignal(signal), undefined, 'projects-page')
      if (!queryWindowManifestMatches(client.manifest, manifest)) { client.requestReset(); throw new DOMException('Authorization changed', 'AbortError') }
      if (!manifest.capabilities.includes('sync-v2')) throw new ApiError('Sync unavailable', 501)
      const byId = new Map(records.map(record => [record.key.id, record]))
      const result: VersionedPage = { ...page, items: page.items.map(item => {
        const record = byId.get(item.id), current = client.get({ kind: 'project', id: item.id })
        if (!record || current?.completeness === 'deleted' && compareSyncVersions(current.version, record.version) >= 0) throw new ApiError('Project window changed while loading', 409)
        const value = current?.value && compareSyncVersions(current.version, record.version) > 0 ? current.value : record.value!
        return projectWindowSummary(value as unknown as Project)
      }) }
      Object.defineProperty(result, recordsForPage, { value: records })
      return result
    }), undefined, {
      commit(page) {
        if (!client) return
        for (const project of page.items) {
          const previous = retained.get(project.id)
          if (previous) previous.count++
          else retained.set(project.id, { count: 1, release: client.retainDetail({ kind: 'project', id: project.id }) })
        }
        client.install((page as VersionedPage)[recordsForPage] ?? [])
      },
      evict(page) {
        const keys = []
        for (const project of page.items) {
          const previous = retained.get(project.id)
          if (!previous || --previous.count > 0) continue
          previous.release(); retained.delete(project.id)
          keys.push({ kind: 'project', id: project.id })
        }
        client?.releaseSummaries(keys)
      },
    })
  }, [workspace, client])
  const [state, setState] = useState<{ owner?: ProjectQueryWindow; key?: string; page?: ProjectWindowPage; loading: boolean; error?: string }>({ loading: enabled })
  const mounted = useRef(false)
  const request = useRef<AbortController | undefined>(undefined)
  const requestedPage = useRef(0)
  const initialized = useRef<{ window: ProjectQueryWindow; key: string } | undefined>(undefined)
  const live = client?.surface === 'projects-page' && Boolean(stableQuery.window)
  const watcher = useRef<ReturnType<typeof watchProjectWindow> | undefined>(undefined)
  const [refreshRevision, setRefreshRevision] = useState(0)
  const groupRefresh = useMemo(() => live && enabled ? {
    revision: refreshRevision,
    onError(error: unknown) {
      if (client?.disposed) return
      if (error instanceof ApiError && [401, 403].includes(error.status)) client?.requestReset()
      else if (isConnectivityError(error) || error instanceof ApiError && (error.status === 429 || error.status >= 500 && error.status < 600)) watcher.current?.mark()
    },
  } : undefined, [client, enabled, live, refreshRevision])
  const load = useCallback(async (index: number, background = false): Promise<boolean | undefined> => {
    if (client && !retainQueryWindowCore(client, client.manifest.core)) { fallBackFromProjectWindows(client); return }
    request.current?.abort()
    window.cancel()
    const operation = request.current = new AbortController()
    const signal = client?.requestSignal(operation.signal) ?? operation.signal
    requestedPage.current = index
    if (!background) setState(current => ({ owner: window, key, page: current.owner === window && current.key === key ? current.page : undefined, loading: true }))
    try {
      let page: ProjectWindowPage
      for (let attempt = 0; ; attempt++) {
        const opening = attempt === 0 && opened.current !== window
        if (!opening && document.visibilityState === 'hidden') await waitForVisibility(signal)
        if (client) {
          const manifest = await singleReadAttempt(signal, () => fetchSyncManifest(workspace, signal))
          if (!queryWindowManifestMatches(client.manifest, manifest)) { client.requestReset(); return }
        }
        if (signal.aborted || !mounted.current) return
        try {
          page = await window.readThrough(stableQuery, index, signal, opening)
          break
        } catch (error) {
          if (signal.aborted || !(error instanceof ApiError) || error.status !== 409) throw error
          // A changed order can move unseen rows onto the first page.
          if (stableQuery.window) {
            index = 0
            requestedPage.current = 0
          }
          // Rebuild once immediately. If the revision keeps changing, space out fresh reads.
          if (attempt > 0) await abortableDelay(projectWindowRetryDelay(attempt - 1), signal)
          window.restartCursors()
        }
      }
      if (!signal.aborted && mounted.current) {
        requestedPage.current = page.index
        setState({ owner: window, key, page, loading: false })
        return true
      }
    } catch (error) {
      if (mounted.current && !client?.disposed && readRefused(operation.signal.reason)) client?.requestReset()
      if (operation.signal.aborted || !mounted.current || error instanceof DOMException && error.name === 'AbortError') return
      // Revoked access reloads the workspace, as does a reset the sync client already started itself.
      if (error instanceof ApiError && [401, 403].includes(error.status)) { client?.requestReset(); return }
      if (client?.disposed) return
      if (error instanceof SyncResetRequired) { client?.requestReset(); return }
      if (error instanceof ApiError && [404, 405, 501].includes(error.status)) { fallBackFromProjectWindows(client); return }
      if (!background) setState({ owner: window, key, loading: false, error: error instanceof Error ? error.message : 'Could not load projects' })
      if (error instanceof ApiError && error.status === 400) return
      watcher.current?.defer(retryAfter(error))
      return false
    } finally {
      if (!operation.signal.aborted) opened.current = window
    }
  }, [client, key, stableQuery, window, workspace])
  useEffect(() => {
    mounted.current = true
    return () => { mounted.current = false; request.current?.abort(); window.invalidate(); window.select([], []) }
  }, [window])
  useEffect(() => {
    if (!enabled) return
    if (initialized.current?.window === window && initialized.current.key === key) window.refresh()
    else { window.invalidate(); requestedPage.current = 0 }
    initialized.current = { window, key }
    if (!client) return
    watcher.current = watchProjectWindow(client, (index, refresh) => {
      if (refresh) {
        window.refresh()
        setRefreshRevision(value => value + 1)
      }
      return load(index ?? requestedPage.current, index === undefined)
    })
    void watcher.current.navigate(requestedPage.current)
    return stopWithReadSession((sessionEnded, reason) => {
      request.current?.abort(reason)
      window.cancel()
      // The next query loads its own page, but may show the same milestones.
      if (watcher.current?.stop() && mounted.current && !sessionEnded) setRefreshRevision(value => value + 1)
      watcher.current = undefined
    })
  }, [client, enabled, key, load, window])
  const navigate = (index: number) => watcher.current?.navigate(index) ?? load(index)
  const favoriteIds = JSON.stringify(context?.data?.favorites?.filter(item => item.resourceType === 'project').map(item => item.resourceId) ?? [])
  useEffect(() => {
    if (!enabled || !client) return
    const releases = (JSON.parse(favoriteIds) as string[]).map(id => client.retainDetail({ kind: 'project', id }))
    return () => releases.forEach(release => release())
  }, [client, enabled, favoriteIds])
  const current = state.owner === window && state.key === key && !client?.disposed
  const metadata = current ? state.page as (ProjectWindowPage & Partial<ProjectServerWindowPage>) | undefined : undefined
  const page = useMemo(() => current && state.page ? { ...state.page, items: state.page.items.flatMap(project => {
    const record = client?.get({ kind: 'project', id: project.id })
    if (record?.completeness === 'deleted') return []
    const version = metadata?.versions?.[project.id]
    const value = entityStore?.getById('project', project.id) as Project | undefined
    const held = record?.value as unknown as Project | undefined
    if (live && version && (!record || compareSyncVersions(record.version, version) <= 0)) {
      // The store normally shares the sync record. Apply only local edits to it.
      if (!value || !held || value === held) return [project]
      const edits = Object.fromEntries(Object.entries(value).filter(([key, field]) => field !== held[key as keyof Project]))
      return [directoryRow(project, edits)]
    }
    const overlay = value ?? held
    return [live ? directoryRow(project, overlay) : projectWindowSummary(overlay ?? project)]
  }) } : undefined, [client, current, entityStore, live, metadata, state.page])
  const selectedProjects = client?.disposed ? [] : window.selectedProjects.flatMap(project => {
    const record = client?.get({ kind: 'project', id: project.id })
    if (record?.completeness === 'deleted') return []
    const value = entityStore?.getById('project', project.id) as Project | undefined
    const name = value?.name ?? record?.value?.name
    return [{ id: project.id, name: typeof name === 'string' ? name : project.name }]
  })
  return { client, enabled, page, metadata, selectedProjects, error: current ? state.error : undefined, loading: enabled && (!current || state.loading), window, groupRefresh, load: navigate, retry: () => navigate(requestedPage.current), legacy: () => fallBackFromProjectWindows(client), select: (ids: string[], projects: Project[]) => window.select(ids.filter(id => client?.get({ kind: 'project', id })?.completeness !== 'deleted'), [...selectedProjects, ...projects]) }
}

export function useProjectWindowFilterCounts(enabled: boolean, workspace: string, query: ProjectWindowQuery, options: Partial<Record<ProjectFilterField, ProjectFilterOption[]>>, active = true, serverCounts?: Record<string, Record<string, number>>, revision?: number) {
  const context = useContext(ApplicationStoreContext)
  const client = syncClientFor(context?.data)
  const definitions = Object.entries(options).flatMap(([field, values]) => field === 'project' ? [] : values!.map(value => ({ field, id: value.id })))
  const key = JSON.stringify([workspace, query, definitions, context?.data?.sync?.authzEpoch, revision ?? context?.data?.sync?.head])
  const [state, setState] = useState<{ key: string; counts: Map<string, number> }>()
  const owner = useRef({})
  useEffect(() => {
    const token = owner.current
    if (enabled && state && !retainQueryWindowBytes(token, cacheStringBytes(JSON.stringify([...state.counts])) + state.counts.size * 64)) fallBackFromProjectWindows(client)
    return () => releaseQueryWindowBytes(token)
  }, [client, enabled, state])
  useEffect(() => {
    if (!enabled || !active || serverCounts || state?.key === key) return
    const [scope, query, definitions] = JSON.parse(key) as [string, ProjectWindowQuery, Array<{ field: string; id: string }>]
    const controller = new AbortController()
    const signal = AbortSignal.any([client?.requestSignal(controller.signal) ?? controller.signal, currentReadSession()])
    let index = 0
    const counts = new Map<string, number>()
    const run = async () => {
      while (!signal.aborted && index < definitions.length) {
        const { field, id } = definitions[index++]
        if (document.visibilityState === 'hidden') await waitForVisibility(signal)
        const page = await listProjectRecords({ ...query, limit: 1, includeTotal: true, filter: [...query.filter ?? [], { field, operator: 'is', values: [id] }] }, signal, scope)
        if (!Number.isSafeInteger(page.total) || page.total < 0) throw new ApiError('Project counts unavailable', 501)
        counts.set(JSON.stringify([field, id]), page.total)
      }
    }
    void Promise.all(Array.from({ length: Math.min(4, definitions.length) }, run)).then(async () => {
      if (signal.aborted) return
      if (client) {
        if (document.visibilityState === 'hidden') await waitForVisibility(signal)
        const manifest = await fetchSyncManifest(scope, signal, undefined, 'projects-page')
        if (!queryWindowManifestMatches(client.manifest, manifest)) { client.requestReset(); return }
        if (!manifest.capabilities.includes('sync-v2')) { fallBackFromProjectWindows(client); return }
      }
      if (!signal.aborted) setState({ key, counts })
    }).catch(error => {
      if (signal.aborted) return
      if (error instanceof ApiError && [401, 403].includes(error.status)) client?.requestReset()
      else if (!client?.disposed) fallBackFromProjectWindows(client)
    })
    return () => controller.abort()
  }, [active, client, enabled, key, state?.key, serverCounts])
  if (!enabled) return options
  return Object.fromEntries(Object.entries(options).map(([field, values]) => [field, values!.map(option => ({ ...option, count: field === 'project' ? 1 : serverCounts ? serverCounts[field]?.[option.id] ?? 0 : state?.key === key ? state.counts.get(JSON.stringify([field, option.id])) : undefined }))])) as typeof options
}
