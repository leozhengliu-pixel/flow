import { act, render, renderHook } from '@testing-library/react'
import { useEffect, useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { WorkspaceStoreProvider } from '@/store/application-store-context'
import { listInitiativeUpdates, listProjectUpdates } from '@/lib/api'
import { mergeWorkspaceDirectory } from '@/lib/issue-detail-cache'
import { makeBootstrap, project } from '@/test/fixtures'
import type { BootstrapData, ProjectUpdate } from '@/types/flow'
import { entityUpdatesEventTarget, projectUpdatesSnapshot, rebaseBootstrapProjectUpdates, requestEntityUpdates, useEntityUpdatesLoader, useProjectHistory, useRequestEntityUpdates } from './entity-updates'
import { projectHasUpdates } from './project-has-updates'

vi.mock('@/lib/api', async original => ({
  ...(await original<typeof import('@/lib/api')>()),
  listProjectUpdates: vi.fn(),
  listInitiativeUpdates: vi.fn(),
}))

const update = { id: 'u1', projectId: project.id, body: 'Shipped', health: 'onTrack', createdAt: '2026-10-01T00:00:00Z', comments: [], reactions: {}, attachments: [] } as unknown as ProjectUpdate

let latest: BootstrapData | null = null
function Harness({ initial }: { initial: BootstrapData }) {
  const [data, setData] = useState<BootstrapData | null>(initial)
  useEffect(() => { latest = data })
  useEntityUpdatesLoader(data, setData)
  return null
}

afterEach(() => { vi.useRealTimers(); vi.mocked(listProjectUpdates).mockReset(); vi.mocked(listInitiativeUpdates).mockReset() })

describe('paged project/initiative updates', () => {
  it('loads requested entities in paged mode and refreshes them on realtime update events', async () => {
    vi.mocked(listProjectUpdates).mockResolvedValue([update])
    render(<Harness initial={makeBootstrap({ issueCollectionPaged: true, projectUpdates: {} })}/>)
    await act(async () => { requestEntityUpdates('project', [project.id, project.id]); await Promise.resolve() })
    await vi.waitFor(() => expect(latest?.projectUpdates[project.id]).toEqual([update]))
    expect(listProjectUpdates).toHaveBeenCalledTimes(1)
    // Already loaded: another request does not refetch, a realtime event does.
    await act(async () => { requestEntityUpdates('project', [project.id]) })
    expect(listProjectUpdates).toHaveBeenCalledTimes(1)
    await act(async () => { window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: { type: 'project.update_commented', aggregateId: project.id } })) })
    await vi.waitFor(() => expect(listProjectUpdates).toHaveBeenCalledTimes(2))
  })

  it('ignores requests outside paged mode', async () => {
    render(<Harness initial={makeBootstrap({ projectUpdates: {} })}/>)
    await act(async () => { requestEntityUpdates('project', [project.id]) })
    expect(listProjectUpdates).not.toHaveBeenCalled()
  })

  it('keeps loaded updates when a paged bootstrap (without updates) is merged', () => {
    const current = makeBootstrap({ issueCollectionPaged: true, projectUpdates: { [project.id]: [update], gone: [update] } })
    const next = makeBootstrap({ issueCollectionPaged: true, projectUpdates: {} })
    expect(mergeWorkspaceDirectory(current, next).projectUpdates).toEqual({ [project.id]: [update] })
  })

  it('keeps confirmed project update writes across an older full bootstrap', () => {
    const removed = { ...update, id: 'removed' }
    const before = makeBootstrap({ projectUpdates: { [project.id]: [removed] } })
    const current = { ...before, projectUpdates: { [project.id]: [update] } }
    expect(rebaseBootstrapProjectUpdates(projectUpdatesSnapshot(before), current, before).projectUpdates[project.id]).toEqual([update])
    const revoked = { ...before, projects: [], projectUpdates: {} }
    expect(rebaseBootstrapProjectUpdates(projectUpdatesSnapshot(before), current, revoked).projectUpdates).toEqual({})
  })

  it('reads the entity from realtime update events and falls back to health for "has updates"', () => {
    expect(entityUpdatesEventTarget({ type: 'initiative.update_created', aggregateId: 'i1' })).toEqual({ kind: 'initiative', id: 'i1' })
    expect(entityUpdatesEventTarget({ type: 'project.updated', aggregateId: 'p1' })).toBeUndefined()
    expect(projectHasUpdates({ id: 'p1', health: 'atRisk' }, {})).toBe(true)
    expect(projectHasUpdates({ id: 'p1', health: 'noUpdate' }, {})).toBe(false)
    expect(projectHasUpdates({ id: 'p1', health: 'atRisk' }, { p1: [] })).toBe(false)
  })
})

it.each([false, true])('discards a first preview response superseded by deletion (older report remains: %s)', async older => {
  const remaining = older ? [{ ...update, id: 'older' }] : []
  let release!: (rows: ProjectUpdate[]) => void
  vi.mocked(listProjectUpdates).mockReturnValueOnce(new Promise(resolve => { release = resolve })).mockResolvedValue(remaining)
  render(<Harness initial={makeBootstrap({ issueCollectionPaged: true, projectUpdates: {} })}/>)
  await act(async () => {
    requestEntityUpdates('project', [project.id])
    window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: {
      type: 'project.update_deleted', aggregateId: project.id, payload: { updates: remaining },
    } }))
    release([update, ...remaining])
  })
  expect(latest?.projectUpdates[project.id]).toEqual(remaining)
  expect(listProjectUpdates).toHaveBeenCalledTimes(2)
})

it('loads both Team Updates reports from project 61 in bounded requests', async () => {
  const ids = Array.from({ length: 61 }, (_, i) => 'team-' + i)
  const reports = [update, { ...update, id: 'older' }].map(row => ({ ...row, projectId: ids[60] }))
  vi.mocked(listProjectUpdates).mockImplementation(async id => id === ids[60] ? reports : [])
  render(<Harness initial={makeBootstrap({ issueCollectionPaged: true, projectUpdates: {} })}/>)
  const batches: number[] = []
  const record = (event: Event) => batches.push((event as CustomEvent).detail.ids.length)
  window.addEventListener('flow:entity-updates-request', record)
  await act(async () => { requestEntityUpdates('project', ids) })
  window.removeEventListener('flow:entity-updates-request', record)
  expect(latest?.projectUpdates[ids[60]]).toEqual(reports)
  expect(batches).toEqual([60, 1])
})

it('accepts the first answer when activity precedes dispatch of a queued read', async () => {
  let release!: (rows: ProjectUpdate[]) => void
  const gate = new Promise<ProjectUpdate[]>(resolve => { release = resolve })
  let attempts = 0
  vi.mocked(listProjectUpdates).mockImplementation(id => id !== project.id ? gate :
    ++attempts === 1 ? Promise.resolve([update]) : Promise.reject(Error('offline')))
  render(<Harness initial={makeBootstrap({ issueCollectionPaged: true, projectUpdates: {} })}/>)
  await act(async () => {
    requestEntityUpdates('project', ['1', '2', '3', '4', project.id])
    window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: { type: 'project.update_updated', aggregateId: project.id } }))
    expect(listProjectUpdates).toHaveBeenCalledTimes(4)
    release([])
  })
  expect(latest?.projectUpdates[project.id]).toEqual([update])
  expect(attempts).toBe(1)
})

it('delivers all 300 Team Updates in bounded renders and flushes the tail on drain', async () => {
  vi.useFakeTimers()
  const ids = Array.from({ length: 300 }, (_, i) => 'project-' + i)
  const pending: (() => void)[] = []
  vi.mocked(listProjectUpdates).mockImplementation(id => new Promise(resolve => {
    pending.push(() => resolve([{ ...update, projectId: id }]))
  }))
  let calls = 0
  const { result } = renderHook(() => {
    calls++
    const [data, setData] = useState<BootstrapData | null>(() => makeBootstrap({ issueCollectionPaged: true }))
    useEntityUpdatesLoader(data, setData)
    return data!.projectUpdates
  })
  await act(async () => { requestEntityUpdates('project', ids, 'team') })
  for (let i = 0; i < 75; i++) {
    expect(pending).toHaveLength(4)
    await act(async () => {
      pending.splice(0).forEach(finish => finish())
      await vi.advanceTimersByTimeAsync(5)
    })
  }
  expect(Object.keys(result.current)).toHaveLength(300)
  expect(result.current[ids[299]][0].projectId).toBe(ids[299])
  expect(calls).toBeLessThanOrEqual(20)
})

it('flushes at 100 ms and serves preview reads immediately during team loading', async () => {
  vi.useFakeTimers()
  let finish!: (updates: ProjectUpdate[]) => void
  vi.mocked(listProjectUpdates).mockImplementation(id => id === 'held'
    ? new Promise(resolve => { finish = resolve }) : Promise.resolve([update]))
  render(<Harness initial={makeBootstrap({ issueCollectionPaged: true })}/>)
  await act(async () => { requestEntityUpdates('project', ['a', 'b', 'held'], 'team') })
  await act(async () => {
    requestEntityUpdates('project', ['a'])
    requestEntityUpdates('project', ['preview'])
    await vi.advanceTimersByTimeAsync(99)
  })
  expect(latest?.projectUpdates.a).toEqual([update])
  expect(latest?.projectUpdates.preview).toEqual([update])
  expect(latest?.projectUpdates.b).toBeUndefined()
  await act(async () => { await vi.advanceTimersByTimeAsync(1) })
  expect(latest?.projectUpdates.b).toEqual([update])
  await act(async () => finish([]))
  expect(latest?.projectUpdates.held).toEqual([])
  expect(listProjectUpdates).toHaveBeenCalledTimes(4)
})

it('drops a collected team answer on activity before the next flush', async () => {
  vi.useFakeTimers()
  let release!: (rows: ProjectUpdate[]) => void
  vi.mocked(listProjectUpdates).mockResolvedValueOnce([update])
    .mockReturnValueOnce(new Promise(resolve => { release = resolve })).mockRejectedValueOnce(Error('offline'))
  render(<Harness initial={makeBootstrap({ issueCollectionPaged: true })}/>)
  await act(async () => { requestEntityUpdates('project', [project.id, 'held'], 'team') })
  await act(async () => {
    window.dispatchEvent(new CustomEvent('flow:pulse-activity', { detail: { type: 'project.update_deleted', aggregateId: project.id } }))
    await vi.advanceTimersByTimeAsync(100)
    release([])
  })
  expect(latest?.projectUpdates[project.id]).toBeUndefined()
  expect(listProjectUpdates).toHaveBeenCalledTimes(3)
})

it.each(['sign-out', 'switch'])('discards collected team answers at workspace %s', async change => {
  vi.useFakeTimers()
  const data = makeBootstrap({ issueCollectionPaged: true })
  const setData = vi.fn()
  vi.mocked(listProjectUpdates).mockResolvedValueOnce([update]).mockReturnValueOnce(new Promise(() => {}))
  const { rerender } = renderHook((value: BootstrapData | null) => useEntityUpdatesLoader(value, setData), { initialProps: data as BootstrapData | null })
  await act(async () => { requestEntityUpdates('project', ['a', 'b'], 'team') })
  rerender(change === 'switch' ? { ...data, workspace: { ...data.workspace, urlKey: 'other' } } : null)
  await act(async () => { await vi.advanceTimersByTimeAsync(100) })
  expect(setData).not.toHaveBeenCalled()
})

const reconnect = () => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true, reconnect: true } }))

it('expires closed histories on reconnect and refreshes only open histories without clearing the preview', async () => {
  vi.useFakeTimers()
  let release!: (rows: ProjectUpdate[]) => void
  vi.mocked(listProjectUpdates).mockResolvedValueOnce([]).mockReturnValueOnce(new Promise(resolve => { release = resolve })).mockResolvedValue([])
  vi.mocked(listInitiativeUpdates).mockResolvedValue([])
  const data = makeBootstrap({ issueCollectionPaged: true, projectUpdates: { open: [update] }, initiativeUpdates: { away: [] } })
  const { result } = renderHook(() => {
    const [current, setData] = useState<BootstrapData | null>(data)
    useEntityUpdatesLoader(current, setData)
    useRequestEntityUpdates('initiative', ['shown'])
    return { data: current!, setData }
  })
  const preview = renderHook(() => useProjectHistory('open'), {
    wrapper: ({ children }) => <WorkspaceStoreProvider data={result.current.data} session={null} account={null}>{children}</WorkspaceStoreProvider>,
  })
  await act(async () => { requestEntityUpdates('project', [project.id]) })
  expect(result.current.data.projectUpdates[project.id]).toEqual([])
  await act(async () => { reconnect(); reconnect(); reconnect() })
  expect(listProjectUpdates).toHaveBeenCalledTimes(2)
  expect(vi.mocked(listProjectUpdates).mock.calls[1][0]).toBe('open')
  expect(listInitiativeUpdates).toHaveBeenCalledTimes(2)
  expect(result.current.data.projectUpdates).toEqual({ open: [update] })
  expect(result.current.data.initiativeUpdates).toEqual({ shown: [] })
  await act(async () => { release([]) })
  expect(result.current.data.projectUpdates.open).toEqual([])
  preview.unmount()
  await act(async () => { await vi.advanceTimersByTimeAsync(5000) })
  expect(listInitiativeUpdates).toHaveBeenCalledTimes(3)
  expect(listProjectUpdates).toHaveBeenCalledTimes(2)
  await act(async () => {
    result.current.setData(current => mergeWorkspaceDirectory(current, makeBootstrap({ issueCollectionPaged: true })))
  })
  expect(result.current.data.projectUpdates[project.id]).toBeUndefined()
  await act(async () => { requestEntityUpdates('project', [project.id]) })
  expect(listProjectUpdates).toHaveBeenCalledTimes(3)
})

it('supersedes an outstanding read on reconnect even if its reply arrives last', async () => {
  let release!: (rows: ProjectUpdate[]) => void
  vi.mocked(listProjectUpdates).mockReturnValueOnce(new Promise(resolve => { release = resolve })).mockResolvedValue([update])
  const { result } = renderHook(() => {
    const [current, setData] = useState<BootstrapData | null>(() => makeBootstrap({ issueCollectionPaged: true }))
    useEntityUpdatesLoader(current, setData)
    useRequestEntityUpdates('project', [project.id])
    return current?.projectUpdates[project.id]
  })
  await act(async () => {
    reconnect()
    expect(vi.mocked(listProjectUpdates).mock.calls[0][1]?.aborted).toBe(true)
  })
  await act(async () => { release([]) })
  expect(result.current).toEqual([update])
})

function openTeam(ids: string[]) {
  return renderHook(({ team }) => {
    const [data, setData] = useState<BootstrapData | null>(() => makeBootstrap({ issueCollectionPaged: true }))
    useEntityUpdatesLoader(data, setData)
    useRequestEntityUpdates('project', team, 'team')
    return data!.projectUpdates
  }, { initialProps: { team: ids } })
}

function summaries(ids: string[], latestUpdates?: Record<string, string>, authzEpoch = 'a') {
  return Response.json({ schema: 1, revision: '9', authzEpoch, offset: 0, total: ids.length, hasMore: false,
    versions: Object.fromEntries(ids.map(id => [id, '1'])), items: ids.map(id => ({ id })), latestUpdates })
}

describe('team history summaries', () => {
  afterEach(() => vi.unstubAllGlobals())

  it('checks 100 projects per request and reads populated histories again after edits and deletions', async () => {
    vi.useFakeTimers()
    const ids = Array.from({ length: 150 }, (_, i) => 'p' + i)
    let reports = [update, { ...update, id: 'older' }]
    const fetch = vi.fn(async (url: string) => {
      const values: string[] = JSON.parse(new URL(url, location.origin).searchParams.get('window')!).filters[0].values
      return summaries(values, values.includes('p149') && reports.length ? { p149: update.createdAt } : undefined)
    })
    vi.stubGlobal('fetch', fetch)
    vi.mocked(listProjectUpdates).mockImplementation(async id => id === 'p149' ? reports : [])
    const { result } = openTeam(ids)
    await act(async () => {})
    expect(result.current.p149).toEqual(reports)
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(listProjectUpdates).toHaveBeenCalledTimes(1)
    reports = [update, { ...reports[1], body: 'Edited' }]
    await act(async () => { reconnect() })
    expect(result.current.p149[1].body).toBe('Edited')
    expect(listProjectUpdates).toHaveBeenCalledTimes(2)
    reports = []
    await act(async () => { await vi.advanceTimersByTimeAsync(5000); reconnect() })
    expect(result.current.p149).toEqual([])
  })

  it('aborts the old summary on a team switch and opens the next team immediately', async () => {
    const fetch = vi.fn().mockReturnValueOnce(new Promise(() => {}))
      .mockResolvedValueOnce(summaries(['x', 'y'], { y: update.createdAt }))
    vi.stubGlobal('fetch', fetch)
    vi.mocked(listProjectUpdates).mockResolvedValue([update])
    const { result, rerender } = openTeam(['a', 'b'])
    await act(async () => rerender({ team: ['x', 'y'] }))
    expect(fetch.mock.calls[0][1].signal.aborted).toBe(true)
    expect(result.current.y).toEqual([update])
    expect(listProjectUpdates).toHaveBeenCalledTimes(1)
  })

  it('reads a populated project again after closing and reopening the team', async () => {
    const ids = ['a', 'b']
    vi.stubGlobal('fetch', vi.fn(async () => summaries(ids, { a: update.createdAt })))
    vi.mocked(listProjectUpdates).mockResolvedValueOnce([update]).mockResolvedValue([{ ...update, body: 'Changed' }])
    const { result, rerender } = openTeam(ids)
    await act(async () => {})
    expect(result.current.a[0].body).toBe('Shipped')
    rerender({ team: [] })
    await act(async () => rerender({ team: ids }))
    expect(result.current.a[0].body).toBe('Changed')
  })

  it.each(['scope change', 'error', 'invalid date'])('reads the whole team after a second page %s', async reason => {
    const ids = Array.from({ length: 101 }, (_, i) => 'p' + i)
    vi.stubGlobal('fetch', vi.fn().mockResolvedValueOnce(summaries(ids.slice(0, 100), { p0: update.createdAt }))
      .mockResolvedValueOnce(reason === 'error' ? Response.json({}, { status: 500 })
        : reason === 'invalid date' ? summaries(['p100'], { p100: '' })
        : summaries(['p100'], { p100: update.createdAt }, 'b')))
    vi.mocked(listProjectUpdates).mockResolvedValue([])
    openTeam(ids)
    await act(async () => {})
    expect(listProjectUpdates).toHaveBeenCalledTimes(101)
  })

  it.each(['unsupported', 'denied', 'incomplete', 'no dates'])('reads all projects when the summary is %s', async reason => {
    const ids = ['a', 'b']
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue(reason === 'no dates' ? summaries(ids)
      : reason === 'incomplete' ? summaries(['a'], { a: update.createdAt })
      : Response.json({}, { status: reason === 'unsupported' ? 404 : 403 })))
    vi.mocked(listProjectUpdates).mockResolvedValue([update])
    const { result } = openTeam(ids)
    await act(async () => {})
    expect(result.current.b).toEqual([update])
    expect(listProjectUpdates).toHaveBeenCalledTimes(2)
  })
})
