import { act, render } from '@testing-library/react'
import { useEffect, useState } from 'react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { listInitiativeUpdates, listProjectUpdates } from '@/lib/api'
import { mergeWorkspaceDirectory } from '@/lib/issue-detail-cache'
import { makeBootstrap, project } from '@/test/fixtures'
import type { BootstrapData, ProjectUpdate } from '@/types/flow'
import { entityUpdatesEventTarget, projectUpdatesSnapshot, rebaseBootstrapProjectUpdates, requestEntityUpdates, useEntityUpdatesLoader } from './entity-updates'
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

afterEach(() => { vi.mocked(listProjectUpdates).mockReset(); vi.mocked(listInitiativeUpdates).mockReset() })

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
