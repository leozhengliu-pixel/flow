import { act, render, renderHook, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { ApiError } from '@/lib/api-client'
import { applyRealtimePatch } from '@/store/apply-realtime-patch'
import { backlog, makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { TriageResponsibilityDialog } from './triage-responsibility-dialog'
import { useTriageCounts } from './use-triage-count'
import { TRIAGE_CHANGED_EVENT } from './triage-model'

const api = vi.hoisted(() => ({ listIssueRecordGroups: vi.fn(), updateStructuredTeamSettings: vi.fn() }))
vi.mock('@/lib/api', async importOriginal => ({ ...(await importOriginal<object>()), ...api }))

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }

function data(overrides: Partial<BootstrapData> = {}) {
  return makeBootstrap({
    issues: [makeIssue({ state: backlog, triagedAt: undefined }), makeIssue({ id: 'snoozed', state: backlog, snoozedUntil: new Date(Date.now() + 86_400_000).toISOString() })],
    teamSettings: { 'team-1': { triageEnabled: true, triageAction: 'none', triageActionUserIds: [] } } as never,
    teamMembers: [{ teamId: 'team-1', userId: viewer.id }, { teamId: 'team-1', userId: teammate.id }] as never,
    ...overrides,
  })
}

describe('triage responsibility', () => {
  beforeEach(() => {
    globalThis.ResizeObserver = TestResizeObserver as unknown as typeof ResizeObserver
    vi.clearAllMocks()
    api.updateStructuredTeamSettings.mockImplementation(async (_team: string, input: object) => input)
  })

  it('saves No action / Notify members / Assign a member', async () => {
    const user = userEvent.setup()
    const onSaved = vi.fn()
    const workspace = data()
    render(<I18nProvider><TooltipProvider><TriageResponsibilityDialog data={workspace} team={workspace.teams[0]} open onOpenChange={vi.fn()} onSaved={onSaved}/></TooltipProvider></I18nProvider>)
    const dialog = screen.getByRole('dialog', { name: 'Triage responsibility settings' })
    expect(within(dialog).getByText('Define how incoming issues and requests are handled in triage')).toBeInTheDocument()
    expect(within(dialog).getByText('When a new issue is added to triage, take the following action')).toBeInTheDocument()
    await user.click(within(dialog).getByRole('combobox', { name: 'Action' }))
    await user.click(await screen.findByRole('option', { name: 'Notify' }))
    await waitFor(() => expect(api.updateStructuredTeamSettings).toHaveBeenCalledWith('team-1', { triageAction: 'notify', triageActionUserIds: [] }))
    await user.click(within(dialog).getByRole('combobox', { name: 'Members to notify' }))
    await user.click(await screen.findByRole('option', { name: /Teammate/ }))
    await waitFor(() => expect(api.updateStructuredTeamSettings).toHaveBeenLastCalledWith('team-1', { triageAction: 'notify', triageActionUserIds: [teammate.id] }))
    expect(onSaved).toHaveBeenCalled()
  })
})

describe('useTriageCounts', () => {
  const teams = [{ id: 'team-1' }, { id: 'team-2' }, { id: 'team-3' }]
  const read = api.listIssueRecordGroups
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const counts = (initialProps: BootstrapData) => renderHook(current => useTriageCounts(current, teams), { initialProps })
  function edit(workspace: BootstrapData, issue: ReturnType<typeof makeIssue>, actorId = teammate.id) {
    const patch = applyRealtimePatch(workspace, { type: 'issue.updated', actorId, id: issue.id, aggregateId: issue.id, createdAt: issue.updatedAt, payload: { entity: issue } })
    if (!patch.handled) throw Error('Issue edit missing')
    return patch.data
  }
  function pendingCount(count: number, groups: { value: string; count: number }[] = []) {
    let finish!: () => void
    read.mockReturnValueOnce(new Promise(resolve => { finish = () => resolve({ groups: [{ value: 'team-1', count }] }) }))
    read.mockResolvedValue({ groups })
    return finish
  }
  beforeEach(() => read.mockReset())

  it('counts unsnoozed triage issues locally when every issue is loaded', () => {
    const { result } = counts(data())
    expect([...result.current]).toEqual([['team-1', 1]])
    expect(read).not.toHaveBeenCalled()
  })

  it('keeps no badges for teams without triage', () => {
    const { result } = counts(data({ issueCollectionPaged: true, teamSettings: { 'team-1': { triageEnabled: false } } as never }))
    expect(result.current.size).toBe(0)
    expect(read).not.toHaveBeenCalled()
  })

  it('fetches every enabled sidebar team in one request and coalesces triage refreshes', async () => {
    const workspace = data({ issueCollectionPaged: true, teamSettings: {
      'team-1': { triageEnabled: true }, 'team-2': { triageEnabled: true }, 'team-3': { triageEnabled: false },
    } as never })
    read.mockResolvedValue({ groups: [{ value: 'team-1', count: 12 }, { value: 'team-2', count: 3 }] })
    const { result } = counts(workspace)
    await waitFor(() => expect([...result.current]).toEqual([['team-1', 12], ['team-2', 3]]))
    expect(read).toHaveBeenCalledTimes(1)
    const query = read.mock.calls[0][0]
    expect(query).toMatchObject({ teamId: 'team-1,team-2', archived: 'false', groupBy: 'team' })
    expect(JSON.stringify(query.filter)).toContain('snoozedUntil')
    read.mockResolvedValue({ groups: [{ value: 'team-1', count: 11 }] })
    act(() => {
      window.dispatchEvent(new Event(TRIAGE_CHANGED_EVENT))
      window.dispatchEvent(new Event(TRIAGE_CHANGED_EVENT))
    })
    await waitFor(() => expect([...result.current]).toEqual([['team-1', 11]]))
    expect(read).toHaveBeenCalledTimes(2)
  })

  it('falls back to counting without the snooze filter on servers that reject it', async () => {
    const workspace = data({ issueCollectionPaged: true })
    read.mockRejectedValueOnce(new ApiError('unsupported field snoozedUntil', 400))
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 4 }] })
    const { result } = counts(workspace)
    await waitFor(() => expect(result.current.get('team-1')).toBe(4))
    expect(JSON.stringify(read.mock.calls[1][0].filter)).not.toContain('snoozedUntil')
  })

  it.each(['edit', 'invalidation'])('reconciles when a remote issue leaves triage outside the loaded page (%s)', async change => {
    const workspace = data({ issueCollectionPaged: true, issues: [] })
    read.mockResolvedValueOnce({ groups: [{ value: 'team-1', count: 1 }] })
      .mockResolvedValue({ groups: [] })
    const { result, rerender } = counts(workspace)
    await waitFor(() => expect(result.current.get('team-1')).toBe(1))
    if (change === 'invalidation') act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspace.workspace.urlKey } })))
    else rerender({ ...workspace, issues: [makeIssue({ id: 'off-screen', state: backlog, triagedAt: new Date().toISOString() })] })
    await waitFor(() => expect(result.current.size).toBe(0))
    expect(read).toHaveBeenCalledTimes(2)
  })

  it('rechecks after the last off-page issue moves to a team without triage during a count', async () => {
    vi.useFakeTimers()
    const workspace = data({ issueCollectionPaged: true, issues: [] })
    const finish = pendingCount(1)
    const view = counts(workspace)
    try {
      await advance(150)
      const issue = makeIssue({ team: { ...makeIssue().team, id: 'team-2' }, identifier: 'NEW-2', previousIdentifiers: ['TST-1'] })
      view.rerender(edit(workspace, issue))
      await advance(500)
      expect(read).toHaveBeenCalledOnce()
      finish()
      await advance(3000)
      expect(view.result.current.size).toBe(0)
      expect(read).toHaveBeenCalledTimes(2)
    } finally { view.unmount(); vi.useRealTimers() }
  })

  it.each(['team', 'filter', 'access'])('retires the running count and its pending edit on a %s change', async change => {
    vi.useFakeTimers()
    const workspace = data({ issueCollectionPaged: true, issues: [], states: [backlog],
      teamSettings: { 'team-1': { triageEnabled: true }, 'team-2': { triageEnabled: true } } as never })
    const finish = pendingCount(9, [{ value: 'team-2', count: 2 }])
    const view = renderHook(({ current, visible }) => useTriageCounts(current, visible), { initialProps: { current: workspace, visible: teams } })
    try {
      await advance(150)
      const current = edit(workspace, makeIssue({ state: backlog }))
      view.rerender({ current, visible: teams })
      if (change === 'team') view.rerender({ current, visible: [teams[1]] })
      if (change === 'filter') view.rerender({ current: { ...current, states: [] }, visible: teams })
      if (change === 'access') act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspace.workspace.urlKey, force: true } })))
      expect(read.mock.calls[0][1].aborted).toBe(true)
      await advance(150)
      finish()
      await advance(5000)
      expect([...view.result.current]).toEqual([['team-2', 2]])
      expect(read).toHaveBeenCalledTimes(2)
    } finally { view.unmount(); vi.useRealTimers() }
  })

  it('starts with no stale count when triage is re-enabled after a reset', async () => {
    const workspace = data({ issueCollectionPaged: true })
    read.mockResolvedValueOnce({ groups: [{ value: 'team-1', count: 5 }] })
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 2 }] })
    const { result, rerender } = counts(workspace)
    await waitFor(() => expect(result.current.get('team-1')).toBe(5))
    rerender({ ...workspace, teamSettings: {} })
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: 'workspace', force: true } })) })
    rerender(workspace)
    expect(result.current.size).toBe(0)
    await waitFor(() => expect(result.current.get('team-1')).toBe(2))
  })

  it('shares remote triage reads, finishes the running count and resumes on visibility', async () => {
    vi.useFakeTimers()
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible')
    read.mockResolvedValue({ groups: [] })
    let workspace = data({ issueCollectionPaged: true, issues: [] })
    const view = counts(workspace)
    const change = (id: string, remote = true) => {
      workspace = edit(workspace, makeIssue({ id }), remote ? teammate.id : viewer.id)
      view.rerender(workspace)
    }
    try {
      await advance(150)
      read.mockClear()
      let finish!: () => void
      read.mockImplementationOnce(() => new Promise(resolve => { finish = () => resolve({ groups: [] }) }))
      change('first')
      await advance(500)
      for (let i = 0; i < 20; i++) { change(String(i)); await advance(500) }
      expect(read).toHaveBeenCalledOnce()
      expect(read.mock.calls[0][1].aborted).toBe(false)
      visibility.mockReturnValue('hidden')
      finish()
      await advance(5000)
      expect(read).toHaveBeenCalledOnce()
      read.mockResolvedValue({ groups: [{ value: 'team-1', count: 3 }] })
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(200)
      expect(read).toHaveBeenCalledTimes(2)
      expect(view.result.current.get('team-1')).toBe(3)
      change('next')
      change('mine', false)
      await advance(150)
      expect(read).toHaveBeenCalledTimes(3)
      await advance(5000)
      expect(read).toHaveBeenCalledTimes(3)
      visibility.mockReturnValue('hidden')
      await advance(3_600_000)
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
      await advance(200)
      expect(read).toHaveBeenCalledTimes(4)
    } finally { view.unmount(); visibility.mockRestore(); vi.useRealTimers() }
  })

  it('drops an in-flight count from a previous viewer', async () => {
    const workspace = data({ issueCollectionPaged: true })
    const finish = pendingCount(12, [{ value: 'team-1', count: 2 }])
    const { result, rerender } = counts(workspace)
    await waitFor(() => expect(read).toHaveBeenCalledOnce())
    const signal = read.mock.calls[0][1] as AbortSignal
    rerender({ ...workspace, viewer: teammate })
    expect(signal.aborted).toBe(true)
    await waitFor(() => expect(result.current.get('team-1')).toBe(2))
    await act(async () => finish())
    expect(result.current.get('team-1')).toBe(2)
  })
})
