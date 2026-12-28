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
  beforeEach(() => api.listIssueRecordGroups.mockReset())

  it('counts unsnoozed triage issues locally when every issue is loaded', () => {
    const workspace = data()
    const { result } = renderHook(() => useTriageCounts(workspace, teams))
    expect([...result.current]).toEqual([['team-1', 1]])
    expect(api.listIssueRecordGroups).not.toHaveBeenCalled()
  })

  it('keeps no badges for teams without triage', () => {
    const workspace = data({ issueCollectionPaged: true, teamSettings: { 'team-1': { triageEnabled: false } } as never })
    const { result } = renderHook(() => useTriageCounts(workspace, teams))
    expect(result.current.size).toBe(0)
    expect(api.listIssueRecordGroups).not.toHaveBeenCalled()
  })

  it('fetches every enabled sidebar team in one request and coalesces triage refreshes', async () => {
    const workspace = data({ issueCollectionPaged: true, teamSettings: {
      'team-1': { triageEnabled: true }, 'team-2': { triageEnabled: true }, 'team-3': { triageEnabled: false },
    } as never })
    api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'team-1', count: 12 }, { value: 'team-2', count: 3 }] })
    const { result } = renderHook(() => useTriageCounts(workspace, teams))
    await waitFor(() => expect([...result.current]).toEqual([['team-1', 12], ['team-2', 3]]))
    expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(1)
    const query = api.listIssueRecordGroups.mock.calls[0][0]
    expect(query).toMatchObject({ teamId: 'team-1,team-2', archived: 'false', groupBy: 'team' })
    expect(JSON.stringify(query.filter)).toContain('snoozedUntil')
    api.listIssueRecordGroups.mockResolvedValue({ groups: [{ value: 'team-1', count: 11 }] })
    act(() => {
      window.dispatchEvent(new Event(TRIAGE_CHANGED_EVENT))
      window.dispatchEvent(new Event(TRIAGE_CHANGED_EVENT))
    })
    await waitFor(() => expect([...result.current]).toEqual([['team-1', 11]]))
    expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(2)
  })

  it('falls back to counting without the snooze filter on servers that reject it', async () => {
    const workspace = data({ issueCollectionPaged: true })
    api.listIssueRecordGroups.mockRejectedValueOnce(new ApiError('unsupported field snoozedUntil', 400))
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 4 }] })
    const { result } = renderHook(() => useTriageCounts(workspace, teams))
    await waitFor(() => expect(result.current.get('team-1')).toBe(4))
    expect(JSON.stringify(api.listIssueRecordGroups.mock.calls[1][0].filter)).not.toContain('snoozedUntil')
  })

  it('reconciles counts when a remote issue leaves triage outside the loaded page', async () => {
    const workspace = data({ issueCollectionPaged: true, issues: [] })
    api.listIssueRecordGroups.mockResolvedValueOnce({ groups: [{ value: 'team-1', count: 1 }] })
      .mockResolvedValue({ groups: [] })
    const { result, rerender } = renderHook(current => useTriageCounts(current, teams), { initialProps: workspace })
    await waitFor(() => expect(result.current.get('team-1')).toBe(1))
    rerender({ ...workspace, issues: [makeIssue({ id: 'off-screen', state: backlog, triagedAt: new Date().toISOString() })] })
    await waitFor(() => expect(result.current.size).toBe(0))
    expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(2)
  })

  it('rechecks after the last off-page issue moves to a team without triage during a count', async () => {
    vi.useFakeTimers()
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const workspace = data({ issueCollectionPaged: true, issues: [] })
    let finish!: () => void
    const read = api.listIssueRecordGroups.mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ groups: [{ value: 'team-1', count: 1 }] })
    })).mockResolvedValue({ groups: [] })
    const view = renderHook(current => useTriageCounts(current, teams), { initialProps: workspace })
    try {
      await advance(150)
      const issue = makeIssue({ team: { ...makeIssue().team, id: 'team-2' }, identifier: 'NEW-2', previousIdentifiers: ['TST-1'] })
      const patch = applyRealtimePatch(workspace, { type: 'issue.updated', actorId: teammate.id,
        id: 'move', aggregateId: issue.id, createdAt: issue.updatedAt, payload: { entity: issue } })
      if (!patch.handled) throw Error('Issue move missing')
      view.rerender(patch.data)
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
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const workspace = data({ issueCollectionPaged: true, issues: [], states: [backlog],
      teamSettings: { 'team-1': { triageEnabled: true }, 'team-2': { triageEnabled: true } } as never })
    let finish!: () => void
    const read = api.listIssueRecordGroups.mockImplementationOnce(() => new Promise(resolve => {
      finish = () => resolve({ groups: [{ value: 'team-1', count: 9 }] })
    })).mockResolvedValue({ groups: [{ value: 'team-2', count: 2 }] })
    const view = renderHook(({ current, visible }) => useTriageCounts(current, visible), { initialProps: { current: workspace, visible: teams } })
    try {
      await advance(150)
      const issue = makeIssue({ state: backlog })
      const patch = applyRealtimePatch(workspace, { type: 'issue.updated', actorId: teammate.id,
        id: 'edit', aggregateId: issue.id, createdAt: issue.updatedAt, payload: { entity: issue } })
      if (!patch.handled) throw Error('Issue edit missing')
      view.rerender({ current: patch.data, visible: teams })
      if (change === 'team') view.rerender({ current: patch.data, visible: [teams[1]] })
      if (change === 'filter') view.rerender({ current: { ...patch.data, states: [] }, visible: teams })
      if (change === 'access') act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
        detail: { workspaceKey: workspace.workspace.urlKey, force: true },
      })))
      expect(read.mock.calls[0][1].aborted).toBe(true)
      await advance(150)
      finish()
      await advance(5000)
      expect([...view.result.current]).toEqual([['team-2', 2]])
      expect(read).toHaveBeenCalledTimes(2)
    } finally { view.unmount(); vi.useRealTimers() }
  })

  it('refreshes after a same-workspace query invalidation with no loaded issue', async () => {
    const workspace = data({ issueCollectionPaged: true, issues: [] })
    api.listIssueRecordGroups.mockResolvedValueOnce({ groups: [{ value: 'team-1', count: 1 }] })
      .mockResolvedValue({ groups: [] })
    const { result } = renderHook(() => useTriageCounts(workspace, teams))
    await waitFor(() => expect(result.current.get('team-1')).toBe(1))
    act(() => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: workspace.workspace.urlKey } })))
    await waitFor(() => expect(result.current.size).toBe(0))
    expect(api.listIssueRecordGroups).toHaveBeenCalledTimes(2)
  })

  it('starts with no stale count when triage is re-enabled after a reset', async () => {
    const workspace = data({ issueCollectionPaged: true })
    api.listIssueRecordGroups.mockResolvedValueOnce({ groups: [{ value: 'team-1', count: 5 }] })
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 2 }] })
    const { result, rerender } = renderHook(current => useTriageCounts(current, teams), { initialProps: workspace })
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
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    const read = api.listIssueRecordGroups.mockResolvedValue({ groups: [] })
    let workspace = data({ issueCollectionPaged: true, issues: [] })
    const view = renderHook(current => useTriageCounts(current, teams), { initialProps: workspace })
    const change = (id: string, remote = true) => {
      const issue = makeIssue({ id })
      const patch = applyRealtimePatch(workspace, { type: 'issue.updated', actorId: remote ? teammate.id : viewer.id,
        id, aggregateId: id, createdAt: issue.updatedAt, payload: { entity: issue } })
      if (!patch.handled) throw Error('Issue edit missing')
      workspace = patch.data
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
    } finally { view.unmount(); visibility.mockRestore(); vi.useRealTimers() }
  })

  it('drops an in-flight count from a previous viewer', async () => {
    const workspace = data({ issueCollectionPaged: true })
    let finish!: (response: { groups: { value: string; count: number }[] }) => void
    api.listIssueRecordGroups.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
      .mockResolvedValue({ groups: [{ value: 'team-1', count: 2 }] })
    const { result, rerender } = renderHook(current => useTriageCounts(current, teams), { initialProps: workspace })
    await waitFor(() => expect(api.listIssueRecordGroups).toHaveBeenCalledOnce())
    const signal = api.listIssueRecordGroups.mock.calls[0][1] as AbortSignal
    rerender({ ...workspace, viewer: teammate })
    expect(signal.aborted).toBe(true)
    await waitFor(() => expect(result.current.get('team-1')).toBe(2))
    await act(async () => finish({ groups: [{ value: 'team-1', count: 12 }] }))
    expect(result.current.get('team-1')).toBe(2)
  })
})
