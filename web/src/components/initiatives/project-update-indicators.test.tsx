import { useState } from 'react'
import { act, renderHook, waitFor } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { ProjectUpdateDates, useEntityUpdatesLoader } from '@/lib/entity-updates'
import { SyncClient } from '@/lib/sync-client'
import { makeBootstrap, project } from '@/test/fixtures'
import type { BootstrapData, ProjectUpdate } from '@/types/flow'
import { useProjectHasUpdates, useProjectUpdateIndicators } from './project-update-indicators'

afterEach(() => vi.unstubAllGlobals())

function page(ids: string[], latestUpdates = {}, nextCursor?: string, offset = 0, total = ids.length) {
  return Response.json({
    schema: 1, revision: '1', authzEpoch: 'epoch', items: ids.map(id => ({ id })), offset,
    total, hasMore: Boolean(nextCursor), nextCursor, latestUpdates,
    versions: Object.fromEntries(ids.map(id => [id, '1'])),
  })
}

const paged = makeBootstrap({ issueCollectionPaged: true })
const at = '2026-09-01T00:00:00Z'

it('keeps successful windows after a refusal and uses only returned, requested rows', async () => {
  const ids = Array.from({ length: 201 }, (_, i) => 'p' + i)
  const fetch = vi.fn()
    .mockResolvedValueOnce(page(['p0', 'p200'], { p0: at, p1: at, p200: at }))
    .mockResolvedValueOnce(Response.json({}, { status: 403 }))
    .mockResolvedValueOnce(page(['p200']))
  vi.stubGlobal('fetch', fetch)
  const { result } = renderHook(() => useProjectUpdateIndicators(paged, ids))
  await waitFor(() => expect(result.current).toEqual(new Map([['p0', true], ['p200', false]])))
  expect(fetch).toHaveBeenCalledTimes(3)
})

it('uses the cursor for a shortened page, with loaded histories taking precedence', async () => {
  const fetch = vi.fn().mockResolvedValueOnce(page(['one'], {}, 'second')).mockResolvedValueOnce(page(['two'], { two: at }))
  vi.stubGlobal('fetch', fetch)
  const { result } = renderHook(() => useProjectHasUpdates(useProjectUpdateIndicators(paged, ['one', 'two'])))
  const one = { ...project, id: 'one', health: 'onTrack' as const }
  const two = { ...project, id: 'two', health: 'noUpdate' as const }
  await waitFor(() => expect(result.current(two, {})).toBe(true))
  expect(fetch.mock.calls[1][0]).toContain('cursor=second')
  expect(result.current(one, {})).toBe(false)
  expect(result.current(one, { one: [{} as ProjectUpdate] })).toBe(true)
  expect(result.current(two, { two: [] })).toBe(false)
})

it('refreshes just changed projects and ignores a superseded response', async () => {
  let finish!: (response: Response) => void
  const first = new Promise<Response>(resolve => { finish = resolve })
  const fetch = vi.fn().mockReturnValueOnce(first).mockResolvedValueOnce(page(['one']))
  vi.stubGlobal('fetch', fetch)
  const { result } = renderHook(() => useProjectUpdateIndicators(paged, ['one', 'two']))
  await act(async () => {
    window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: { type: 'project.update_deleted', aggregateId: 'one' } }))
    finish(page(['one', 'two'], { one: at, two: at }))
  })
  expect(result.current).toEqual(new Map([['two', true], ['one', false]]))
  const query = JSON.parse(new URL(fetch.mock.calls[1][0], location.origin).searchParams.get('window')!)
  expect(query.filters[0].values).toEqual(['one'])
})

it('cancels on a viewer change and skips full bootstraps, hidden rows and loaded histories', async () => {
  const fetch = vi.fn().mockResolvedValue(page(['one'], { one: at }))
  vi.stubGlobal('fetch', fetch)
  const { result, rerender } = renderHook(({ data, ids }) => useProjectUpdateIndicators(data, ids), { initialProps: { data: paged, ids: ['one'] } })
  await waitFor(() => expect(result.current?.get('one')).toBe(true))
  rerender({ data: { ...paged, viewer: { ...paged.viewer, id: 'someone-else' }, projectUpdates: { one: [] } }, ids: ['one'] })
  expect(fetch.mock.calls[0][1].signal.aborted).toBe(true)
  expect(result.current?.has('one')).toBe(false)
  rerender({ data: paged, ids: [] })
  rerender({ data: makeBootstrap(), ids: ['one'] })
  expect(fetch).toHaveBeenCalledTimes(1)
})

it('follows every shortened page until all 100 independently rated projects are counted', async () => {
  const ids = Array.from({ length: 100 }, (_, i) => 'p' + i)
  const fetch = vi.fn()
  const ends = [25, 43, 71, 100]
  let start = 0
  for (const end of ends) {
    fetch.mockResolvedValueOnce(page(ids.slice(start, end), {}, end < 100 ? String(end) : undefined, start, 100))
    start = end
  }
  vi.stubGlobal('fetch', fetch)
  const { result } = renderHook(() => useProjectHasUpdates(useProjectUpdateIndicators(paged, ids)))
  await waitFor(() => expect(result.current({ ...project, id: 'p42', health: 'atRisk' }, {})).toBe(false))
  expect(ids.filter(id => !result.current({ ...project, id, health: 'atRisk' }, {}))).toHaveLength(100)
  expect(fetch).toHaveBeenCalledTimes(4)
})

it('runs two groups at once and drains the final linked project while the first is pending', async () => {
  const ids = Array.from({ length: 301 }, (_, i) => 'p' + i)
  let finish!: (response: Response) => void
  const fetch = vi.fn().mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce(page(['p100'])).mockResolvedValueOnce(page(['p200'])).mockResolvedValueOnce(page(['p300']))
  vi.stubGlobal('fetch', fetch)
  const { result } = renderHook(() => useProjectUpdateIndicators(paged, ids))
  expect(fetch).toHaveBeenCalledTimes(2)
  await waitFor(() => expect(result.current?.get('p300')).toBe(false))
  await act(async () => finish(page(['p0'])))
  expect(result.current?.size).toBe(4)
})

it('retries just the failed middle group on reconnect with unchanged directory IDs', async () => {
  const ids = Array.from({ length: 201 }, (_, i) => 'p' + i)
  const fetch = vi.fn().mockResolvedValueOnce(page(ids.slice(0, 100))).mockRejectedValueOnce(new TypeError('offline'))
    .mockResolvedValueOnce(page(['p200'])).mockResolvedValueOnce(page(ids.slice(100, 200)))
  vi.stubGlobal('fetch', fetch)
  const { result, rerender } = renderHook(data => useProjectUpdateIndicators(data, ids), { initialProps: paged })
  await waitFor(() => expect(result.current?.get('p200')).toBe(false))
  await act(async () => {
    window.dispatchEvent(new Event('online'))
    rerender({ ...paged, projects: [...paged.projects] })
  })
  expect(fetch).toHaveBeenCalledTimes(4)
  expect(JSON.parse(new URL(fetch.mock.calls[3][0], location.origin).searchParams.get('window')!).filters[0].values).toEqual(ids.slice(100, 200))
  expect(result.current?.size).toBe(201)
})

it('keeps known and empty indicators across visits until the project changes', async () => {
  const data = { ...paged, projects: [project, { ...project, id: 'two' }], projectUpdates: {} }
  const fetch = vi.fn().mockResolvedValueOnce(page([project.id, 'two'], { [project.id]: at }))
    .mockResolvedValueOnce(page(['two'], { two: at }))
  vi.stubGlobal('fetch', fetch)
  const { result: dates } = renderHook(() => useEntityUpdatesLoader(data, vi.fn()))
  const visit = () => renderHook(input => useProjectHasUpdates(useProjectUpdateIndicators(input, [project.id, 'two'])), {
    initialProps: data,
    wrapper: ({ children }) => <ProjectUpdateDates.Provider value={dates.current}>{children}</ProjectUpdateDates.Provider>,
  })
  const first = visit()
  await waitFor(() => expect(dates.current.size).toBe(2))
  first.unmount()
  const second = visit()
  expect(fetch).toHaveBeenCalledTimes(1)
  expect(second.result.current(project, {})).toBe(true)
  expect(second.result.current(data.projects[1], {})).toBe(false)
  second.rerender({ ...data, projects: [project, { ...data.projects[1], updatedAt: '2026-12-27T12:00:00Z' }] })
  await waitFor(() => expect(second.result.current(data.projects[1], {})).toBe(true))
  expect(fetch).toHaveBeenCalledTimes(2)
  expect(JSON.parse(new URL(fetch.mock.calls[1][0], location.origin).searchParams.get('window')!).filters[0].values).toEqual(['two'])
})

it('checks known indicators again on the next visit after a reconnect', async () => {
  const data = { ...paged, projectUpdates: {} }
  const fetch = vi.fn().mockResolvedValueOnce(page([project.id])).mockResolvedValueOnce(page([project.id], { [project.id]: at }))
  vi.stubGlobal('fetch', fetch)
  const { result: dates } = renderHook(() => useEntityUpdatesLoader(data, vi.fn()))
  const visit = () => renderHook(() => useProjectHasUpdates(useProjectUpdateIndicators(data, [project.id])), {
    wrapper: ({ children }) => <ProjectUpdateDates.Provider value={dates.current}>{children}</ProjectUpdateDates.Provider>,
  })
  const first = visit()
  await waitFor(() => expect(dates.current.has(project.id)).toBe(true))
  first.unmount()
  window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true, reconnect: true } }))
  const next = visit()
  await waitFor(() => expect(next.result.current(project, {})).toBe(true))
  expect(fetch).toHaveBeenCalledTimes(2)
})

it('refreshes a known indicator after creation and deletion, including while away', async () => {
  const data = { ...paged, projectUpdates: {} }
  const fetch = vi.fn().mockResolvedValueOnce(page([project.id])).mockResolvedValueOnce(page([project.id], { [project.id]: at }))
    .mockResolvedValueOnce(page([project.id]))
  vi.stubGlobal('fetch', fetch)
  const { result: dates } = renderHook(() => useEntityUpdatesLoader(data, vi.fn()))
  const visit = () => renderHook(() => useProjectHasUpdates(useProjectUpdateIndicators(data, [project.id])), {
    wrapper: ({ children }) => <ProjectUpdateDates.Provider value={dates.current}>{children}</ProjectUpdateDates.Provider>,
  })
  const activity = (type: string) => window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: { type, aggregateId: project.id } }))
  const first = visit()
  await waitFor(() => expect(dates.current.has(project.id)).toBe(true))
  await act(async () => { activity('project.update_created') })
  await waitFor(() => expect(first.result.current(project, {})).toBe(true))
  first.unmount()
  await act(async () => { activity('project.update_deleted') })
  const next = visit()
  await waitFor(() => expect(next.result.current(project, {})).toBe(false))
  expect(fetch).toHaveBeenCalledTimes(3)
})

it('checks again when a synced project version advances without a new timestamp', async () => {
  const client = new SyncClient({
    schema: 2, workspaceId: paged.workspace.id, viewerId: paged.viewer.id, core: paged,
    authzEpoch: 'epoch', head: '0', capabilities: ['sync-v2'], collections: {},
  }, paged.workspace.urlKey)
  const install = (version: string) => client.install([{ key: { kind: 'project', id: project.id }, version, completeness: 'summary', value: { ...project } }])
  install('1')
  const data = client.adapt()
  const fetch = vi.fn().mockResolvedValueOnce(page([project.id])).mockResolvedValueOnce(page([project.id], { [project.id]: at }))
  vi.stubGlobal('fetch', fetch)
  const { result: dates } = renderHook(() => useEntityUpdatesLoader(data, vi.fn()))
  const { result, rerender } = renderHook(input => useProjectHasUpdates(useProjectUpdateIndicators(input, [project.id])), {
    initialProps: data,
    wrapper: ({ children }) => <ProjectUpdateDates.Provider value={dates.current}>{children}</ProjectUpdateDates.Provider>,
  })
  await waitFor(() => expect(result.current(project, {})).toBe(false))
  install('2')
  rerender(client.adapt(data))
  await waitFor(() => expect(result.current(project, {})).toBe(true))
  expect(fetch).toHaveBeenCalledTimes(2)
  client.dispose()
})

it('reads a visible indicator again after reconnect even with a retained empty history', async () => {
  const fetch = vi.fn().mockResolvedValue(page([project.id], { [project.id]: at }))
  vi.stubGlobal('fetch', fetch)
  const loader = renderHook(() => {
    const [data, setData] = useState<BootstrapData | null>({ ...paged, projectUpdates: { [project.id]: [] } })
    return { data: data!, dates: useEntityUpdatesLoader(data, setData) }
  })
  const indicator = renderHook(() => {
    const { data } = loader.result.current
    return useProjectHasUpdates(useProjectUpdateIndicators(data, [project.id]))(project, data.projectUpdates)
  }, { wrapper: ({ children }) => <ProjectUpdateDates.Provider value={loader.result.current.dates}>{children}</ProjectUpdateDates.Provider> })
  expect(indicator.result.current).toBe(false)
  expect(fetch).not.toHaveBeenCalled()
  await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', reconnect: true } })) })
  indicator.rerender()
  expect(fetch).toHaveBeenCalledTimes(1)
  await waitFor(() => expect(indicator.result.current).toBe(true))
})
