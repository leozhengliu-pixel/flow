import { applyRealtimePatch, linkRemoteIssues, onlyRemoteIssues } from '@/store/apply-realtime-patch'
import { RealtimeEventQueue } from '@/lib/realtime-event-queue'
import { ApiError } from '@/lib/api-client'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { Profiler } from 'react'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { listIssueRecordGroups } from '@/lib/api'
import type { SavedView } from '@/types/flow'
import { issueToExplorerRow } from './issue-explorer-model'
import { SavedViewDetailsPanel } from './saved-view-panels'
import { IssueRowActionContext } from '@/components/my-issues/use-issue-row-actions'
import type { BootstrapData } from '@/types/flow'

vi.mock('@/lib/api', async original => ({ ...await original<object>(), listIssueRecordGroups: vi.fn() }))
const data = makeBootstrap()
const view = { id: 'v', name: 'Review queue', scope: 'personal', ownerId: data.viewer.id } as SavedView
beforeEach(() => { localStorage.clear(); vi.clearAllMocks() })
afterEach(() => vi.restoreAllMocks())

it('shows real owner and visibility, includes unassigned issues, and drills into the selected assignee', () => {
  const select = vi.fn()
  const rows = [makeIssue({ id: 'a', assignee: undefined }), makeIssue({ id: 'b', assignee: data.viewer })].map(issue => issueToExplorerRow(issue, data.workspace.urlKey))
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={select} onToggleFavorite={vi.fn()} rows={rows} users={data.users} view={view} workspace={data.workspace}/></I18nProvider>)
  const panel = screen.getByRole('complementary', { name: 'View sidebar' })
  expect(within(panel).getByText('Visibility')).toBeVisible()
  expect(within(panel).getByText('Personal')).toBeVisible()
  expect(within(panel).getByText('Owner')).toBeVisible()
  fireEvent.click(within(panel).getByRole('button', { name: 'No assignee 1' }))
  expect(select).toHaveBeenCalledWith('assignee', '', 'No assignee', undefined)
  fireEvent.keyDown(within(panel).getByRole('tab', { name: 'Assignees' }), { key: 'ArrowRight' })
  expect(within(panel).getByRole('tab', { name: 'Labels' })).toHaveAttribute('aria-selected', 'true')
})

it('uses complete server counts instead of only the loaded rows and retries a failed summary', async () => {
  vi.mocked(listIssueRecordGroups).mockRejectedValueOnce(new Error('offline')).mockResolvedValue({ groups: [{ value: '', count: 250 }] })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users} view={view} workspace={data.workspace} summaryQuery={{ teamId: 'team-1', filter: { and: [] }, groupBy: 'status' }}/></I18nProvider>)
  fireEvent.click(await screen.findByRole('button', { name: 'Retry' }))
  expect(await screen.findByRole('button', { name: 'No assignee 250' })).toBeVisible()
  await waitFor(() => expect(listIssueRecordGroups).toHaveBeenLastCalledWith(expect.objectContaining({ teamId: 'team-1', groupBy: 'assignee', filter: { and: [] } }), expect.any(AbortSignal), data.workspace.urlKey))
})

it.each([false, true])('shows Teams even for a single team and drills into it (phone: %s)', phone => {
  const matchMedia = window.matchMedia.bind(window)
  vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ ...matchMedia(query), matches: phone && query === '(max-width: 767px)' }))
  const select = vi.fn()
  const issue = makeIssue({ id: 'one' })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={select} onToggleFavorite={vi.fn()} rows={[issueToExplorerRow(issue, data.workspace.urlKey)]} teams={[issue.team]} users={data.users} view={view} workspace={data.workspace}/></I18nProvider>)
  fireEvent.click(screen.getByRole('tab', { name: 'Teams' }))
  fireEvent.click(screen.getByRole('button', { name: `${issue.team.name} 1` }))
  expect(select).toHaveBeenCalledWith('team', issue.team.id, issue.team.name, undefined)
})

function summaryWithEstimates(epoch = '1', role: BootstrapData['viewerRole'] = 'member', revision = 0, issues = data.issues) {
  const team = data.teams[0]
  const withEstimates = { ...data, viewerRole: role, teamSettings: { ...data.teamSettings, [team.id]: { teamId: team.id, estimateType: 'fibonacci' } } } as BootstrapData
  return <I18nProvider><IssueRowActionContext.Provider value={{ data: withEstimates, onUpdateIssue: vi.fn() }}>
    <SavedViewDetailsPanel inline viewerId={data.viewer.id} viewerRole={role} authzEpoch={epoch} favorite={false}
      menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} teams={data.teams}
      users={data.users} view={view} workspace={data.workspace} summaryRevision={revision} summaryIssues={issues} summaryQuery={{}}/>
  </IssueRowActionContext.Provider></I18nProvider>
}

const summaryEvent = (detail: object) => new CustomEvent(ISSUE_QUERY_INVALIDATED, {
  detail: { workspaceKey: data.workspace.urlKey, ...detail },
})
const announceSummary = (detail: object) => fireEvent(window, summaryEvent(detail))
const advanceSummary = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })

it.each([false, true])('shares saved breakdown reads for 600 paired revisions (batch %s)', async batch => {
  vi.useFakeTimers()
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockImplementation(async query => {
      await new Promise(resolve => setTimeout(resolve, 500))
      return { groups: [{ value: query.groupBy === 'estimate' ? '5' : '', count: 7 }] }
    })
    const tick = async (ms: number) => {
      const end = Date.now() + ms
      setTimeout(() => {}, ms)
      while (Date.now() < end) await act(async () => { await vi.advanceTimersToNextTimerAsync() })
    }
    const { rerender } = render(summaryWithEstimates())
    await tick(1100)
    read.mockClear()
    for (let i = 1; i <= 600; i++) {
      if (i > 1) await tick(350)
      announceSummary({ issueIds: batch ? [String(i), 'other'] : [String(i)] })
      rerender(summaryWithEstimates('1', 'member', i))
      if (i === 32) expect.soft(read.mock.calls.length).toBeGreaterThan(0)
    }
    const during = read.mock.calls.filter(([query]) => query.groupBy === 'assignee').length
    await tick(12000)
    const counts = read.mock.calls.filter(([query]) => query.groupBy === 'assignee').length
    expect(counts).toBeLessThanOrEqual(21)
    expect(counts).toBe(during + 1)
    expect(read).toHaveBeenCalledTimes(2 * counts)
    expect(screen.getByRole('button', { name: 'No assignee 7' }).querySelector('b')).toHaveTextContent('35')
  } finally { vi.useRealTimers() }
})

it.each(['invalidation', 'revision', 'patch', 'deadline'])('finishes counts and estimates before one follow-up for %s', async mode => {
  vi.useFakeTimers()
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockImplementation(async query => {
      await new Promise(resolve => setTimeout(resolve, mode === 'deadline' ? 12_000 : 900))
      return { groups: [{ value: query.groupBy === 'estimate' ? '5' : '', count: 7 }] }
    })
    const { rerender } = render(summaryWithEstimates())
    let issues = data.issues
    const change = (i: number) => {
      if (mode === 'invalidation') return announceSummary({ issueId: String(i) })
      if (mode === 'revision') return rerender(summaryWithEstimates('1', 'member', i))
      const next = [makeIssue({ version: i })]
      linkRemoteIssues(issues, next)
      issues = next
      rerender(summaryWithEstimates('1', 'member', 0, issues))
    }
    const steps = mode === 'deadline' ? 120 : 9
    for (let i = 0; i < 2 * steps; i++) {
      if (i === steps) expect(read.mock.calls.map(([q]) => q.groupBy)).toEqual(['assignee', 'estimate'])
      if (i === 0 || (mode !== 'patch' && i % 4 === 0)) change(i + 1)
      await advanceSummary(100)
    }
    expect(screen.getByRole('button', { name: 'No assignee 7' }).querySelector('b')).toHaveTextContent('35')
    for (let i = 0; i < 4; i++) await advanceSummary(12_000)
    expect(read.mock.calls.map(([q]) => q.groupBy)).toEqual(['assignee', 'estimate', 'assignee', 'estimate'])
  } finally { vi.useRealTimers() }
})

it.each(['duplicate force', 'Retry'])('keeps exactly one ordinary refresh around %s', async mode => {
  vi.useFakeTimers()
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: '', count: 7 }] })
    if (mode === 'Retry') read.mockRejectedValueOnce(new ApiError('Denied', 403))
    render(summaryWithEstimates())
    const force = { force: true, eventId: '12' }
    await advanceSummary()
    if (mode === 'duplicate force') announceSummary(force)
    await advanceSummary()
    read.mockClear()
    announceSummary({ issueId: 'edited' })
    if (mode === 'Retry') fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    else announceSummary(force)
    await advanceSummary()
    await advanceSummary(1000)
    expect(read.mock.calls.map(([q]) => q.groupBy)).toEqual(['assignee', 'estimate'])
  } finally { vi.useRealTimers() }
})

it.each(['access', 'removal', 'tab'])('retires the running estimate and queued edits on %s', async mode => {
  vi.useFakeTimers()
  try {
    const groups = { groups: [{ value: '', count: 7 }] }
    let finish!: (value: typeof groups) => void
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValueOnce(groups)
      .mockReturnValueOnce(new Promise(resolve => { finish = resolve })).mockResolvedValue(groups)
    const { rerender } = render(summaryWithEstimates())
    await advanceSummary()
    announceSummary({ issueId: 'edited' })
    rerender(summaryWithEstimates('1', 'member', 1))
    expect(read).toHaveBeenCalledTimes(2)
    if (mode === 'access') rerender(summaryWithEstimates('2', 'member', 1))
    if (mode === 'removal') announceSummary({ removedIssueIds: ['gone'] })
    if (mode === 'tab') fireEvent.click(screen.getByRole('tab', { name: 'Labels' }))
    expect(read.mock.calls[1][1]?.aborted).toBe(true)
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
    await act(async () => finish({ groups: [{ value: '5', count: 7 }] }))
    await advanceSummary(300)
    await advanceSummary(12_000)
    expect(read).toHaveBeenCalledTimes(4)
    expect(screen.queryByText('35')).toBeNull()
  } finally { vi.useRealTimers() }
})

it('reloads when a removal arrives between showing counts and starting estimates', async () => {
  vi.useFakeTimers()
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset()
      .mockResolvedValueOnce({ groups: [{ value: '', count: 7 }] })
      .mockResolvedValueOnce({ groups: [{ value: '', count: 6 }] })
      .mockResolvedValueOnce({ groups: [{ value: '5', count: 6 }] })
    // The commit callback sees the new button before the estimate effect runs.
    render(<Profiler id="summary" onRender={() => {
      const item = screen.queryByRole('button', { name: 'No assignee 7' })
      if (!item) return
      item.focus()
      window.dispatchEvent(summaryEvent({ removedIssueIds: ['other'] }))
    }}>{summaryWithEstimates()}</Profiler>)
    await advanceSummary()
    expect(screen.getByRole('tab', { selected: true })).toHaveFocus()
    await advanceSummary(299)
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
    await advanceSummary(1)
    expect(read.mock.calls.map(([query]) => query.groupBy)).toEqual(['assignee', 'assignee', 'estimate'])
    expect(screen.getByRole('button', { name: 'No assignee 6' }).querySelector('b')).toHaveTextContent('30')
  } finally { vi.useRealTimers() }
})

it('returns focus to the selected tab only when the focused bucket disappears', async () => {
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: '', count: 7 }] })
  const { rerender } = render(summaryWithEstimates())
  const item = await screen.findByRole('button', { name: 'No assignee 7' })
  item.focus()
  announceSummary({ removedIssueIds: ['other'] })
  expect(screen.getByRole('tab', { selected: true })).toHaveFocus()
  await screen.findByRole('button', { name: 'No assignee 7' })
  const close = screen.getByRole('button', { name: 'Close' })
  close.focus()
  read.mockResolvedValue({ groups: [] })
  rerender(summaryWithEstimates('1', 'member', 1))
  await screen.findByText('No matching data')
  expect(close).toHaveFocus()
})

it.each(['epoch rollback', 'role', 'removal'])('retires saved summary groups and points on %s', async reason => {
  const groups = { groups: [{ value: '', count: 7 }] }
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValueOnce(groups)
    .mockResolvedValueOnce({ groups: [{ value: '5', count: 7 }] })
  const { rerender } = render(summaryWithEstimates())
  const button = await screen.findByRole('button', { name: 'No assignee 7' })
  await waitFor(() => expect(button.querySelector('b')).toHaveTextContent('35'))
  if (reason === 'epoch rollback') {
    read.mockImplementationOnce(() => new Promise(() => {}))
    rerender(summaryWithEstimates('2'))
    expect(button).not.toBeInTheDocument()
  }
  let finish!: (value: typeof groups) => void
  read.mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce({ groups: [{ value: '3', count: 7 }] })
  if (reason === 'removal') act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
    detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: ['gone'] },
  })) })
  else rerender(summaryWithEstimates('1', reason === 'role' ? 'guest' : 'member'))
  expect(screen.queryByRole('button', { name: 'No assignee 7' })).toBeNull()
  expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
  await act(async () => finish(groups))
  await waitFor(() => expect(screen.getByRole('button', { name: 'No assignee 7' }).querySelector('b')).toHaveTextContent('21'))
  expect(read).toHaveBeenCalledTimes(reason === 'epoch rollback' ? 5 : 4)
})

it('ignores a late summary during the quiet period after removal', async () => {
  const groups = { groups: [{ value: '', count: 7 }] }
  let finish!: (value: typeof groups) => void
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockReturnValueOnce(new Promise(resolve => { finish = resolve }))
    .mockResolvedValueOnce({ groups: [] })
  render(summaryWithEstimates())
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
    detail: { workspaceKey: data.workspace.urlKey, removedIssueIds: ['gone'] },
  })) })
  await act(async () => finish(groups))
  expect(read.mock.calls[0][1]?.aborted).toBe(true)
  expect(screen.queryByRole('button', { name: 'No assignee 7' })).toBeNull()
  expect(read).toHaveBeenCalledOnce()
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
})

it.each([true, false])('reads the summary again when a refresh is announced around a removal (%s)', async removal => {
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValueOnce({ groups: [{ value: '', count: 7 }] })
    .mockResolvedValue({ groups: [] })
  render(summaryWithEstimates())
  await screen.findByRole('button', { name: 'No assignee 7' })
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2))
  read.mockClear()
  const announce = (detail: object) => window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
    detail: { workspaceKey: data.workspace.urlKey, ...detail },
  }))
  vi.useFakeTimers()
  try {
    act(() => { announce({ force: true, eventId: '12' }) })
    await advanceSummary()
    expect(screen.getByRole('tabpanel')).not.toHaveAttribute('aria-busy', 'true')
    expect(read).toHaveBeenCalledOnce()
    act(() => {
      if (removal) announce({ removedIssueIds: ['gone'] })
      announce({ force: true, eventId: '12' })
    })
    for (const delay of [300, 1100]) {
      await advanceSummary(delay)
      expect(screen.getByRole('tabpanel')).not.toHaveAttribute('aria-busy', 'true')
      expect(read).toHaveBeenCalledTimes(removal ? 2 : 1)
    }
  } finally { vi.useRealTimers() }
})

it.each(['revision', 'new force'])('reads groups and estimates once when a %s covers a removal', async mode => {
  vi.useFakeTimers()
  const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: '', count: 7 }] })
    const { rerender } = render(summaryWithEstimates())
    const announce = (detail: object) => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: data.workspace.urlKey, ...detail },
    })) })
    await advance()
    announce({ force: true, eventId: '12' })
    await advance()
    read.mockClear()
    announce({ removedIssueIds: ['gone'] })
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
    if (mode === 'revision') rerender(summaryWithEstimates('1', 'member', 1))
    else announce({ force: true, eventId: '13' })
    await advance()
    expect(screen.getByRole('tabpanel')).not.toHaveAttribute('aria-busy', 'true')
    await advance(1000)
    expect(read.mock.calls.map(([query]) => query.groupBy)).toEqual(['assignee', 'estimate'])
  } finally { vi.useRealTimers() }
})

it('reads the summary soon after a removal while other edits keep arriving', async () => {
  vi.useFakeTimers()
  const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValue({ groups: [{ value: '', count: 7 }] })
    render(summaryWithEstimates())
    await advance()
    read.mockClear()
    const announce = (detail: object) => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: data.workspace.urlKey, ...detail },
    })) })
    announce({ removedIssueIds: ['gone'] })
    expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
    for (let edit = 0; edit < 5; edit++) {
      announce({ issueIds: [`edited-${edit}`] })
      await advance(200)
    }
    expect(screen.getByRole('tabpanel')).not.toHaveAttribute('aria-busy', 'true')
    expect(read).toHaveBeenCalledTimes(2)
  } finally { vi.useRealTimers() }
})

it.each([500, 503, 403])('shows the fresh count and retries just the estimate after a %i with unchanged buckets', async status => {
  vi.useFakeTimers()
  const advance = (ms = 0) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  let points = '5'
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockImplementation(async query => {
    if (query.groupBy !== 'estimate') return { groups: [{ value: '', count: 7 }] }
    if (!points) throw new ApiError('Estimate unavailable', status)
    return { groups: [{ value: points, count: 7 }] }
  })
  const value = () => screen.getByRole('button', { name: 'No assignee 7' }).querySelector('b')
  try {
    const { rerender } = render(summaryWithEstimates())
    await advance()
    expect(value()).toHaveTextContent('35')
    points = ''
    if (status === 500) rerender(summaryWithEstimates('1', 'member', 1))
    else act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
      detail: { workspaceKey: data.workspace.urlKey, issueId: 'other' },
    })) })
    await advance(310)
    await advance(4000)
    expect(value()).toHaveTextContent('7')
    expect(value()?.querySelector('.estimate-icon')).toBeNull()
    const retry = screen.getByRole('button', { name: 'Retry' })
    const attempts = read.mock.calls.length
    expect(attempts).toBe(status === 503 ? 6 : 4)
    points = '3'
    fireEvent.click(retry)
    await advance(180000)
    expect(value()).toHaveTextContent('21')
    expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
    expect(read).toHaveBeenCalledTimes(attempts + 1)
    expect(read.mock.calls.filter(([query]) => query.groupBy !== 'estimate')).toHaveLength(2)
  } finally { vi.useRealTimers() }
})

it('uses complete server estimate buckets, including unestimated issues, for breakdown totals', async () => {
  const team = data.teams[0]
  const withEstimates = { ...data, teamSettings: { ...data.teamSettings, [team.id]: { teamId: team.id, estimateType: 'fibonacci', estimateCountUnestimated: true } } } as BootstrapData
  vi.mocked(listIssueRecordGroups).mockImplementation(async query => ({ groups: query.groupBy === 'estimate' ? [{ value: '5', count: 20 }, { value: '', count: 3 }] : [{ value: '', count: 23 }] }))
  render(<I18nProvider><IssueRowActionContext.Provider value={{ data: withEstimates, onUpdateIssue: vi.fn() }}><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} teams={data.teams} users={data.users} view={view} workspace={data.workspace} summaryQuery={{ teamId: team.id, filter: { and: [] } }}/></IssueRowActionContext.Provider></I18nProvider>)
  const item = await screen.findByRole('button', { name: 'No assignee 23' })
  await waitFor(() => expect(item.querySelector('b')).toHaveTextContent('103'))
  expect(item.querySelector('b .estimate-icon')).not.toBeNull()
  expect(listIssueRecordGroups).toHaveBeenCalledWith(expect.objectContaining({ groupBy: 'estimate', filter: { and: [{ and: [] }, { field: 'assignee', operator: 'isEmpty', values: [''] }, { field: 'teamId', operator: 'in', values: [team.id] }] } }), expect.any(AbortSignal), data.workspace.urlKey)
})

it('keeps a plain count when the summary bucket contains no estimate-enabled team issues', async () => {
  const team = data.teams[0]
  const withEstimates = { ...data, teamSettings: { ...data.teamSettings, [team.id]: { teamId: team.id, estimateType: 'fibonacci' } } } as BootstrapData
  vi.mocked(listIssueRecordGroups).mockImplementation(async query => ({ groups: query.groupBy === 'estimate' ? [] : [{ value: '', count: 7 }] }))
  render(<I18nProvider><IssueRowActionContext.Provider value={{ data: withEstimates, onUpdateIssue: vi.fn() }}><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} teams={data.teams} users={data.users} view={view} workspace={data.workspace} summaryQuery={{ filter: { and: [] } }}/></IssueRowActionContext.Provider></I18nProvider>)
  const item = await screen.findByRole('button', { name: 'No assignee 7' })
  await waitFor(() => expect(listIssueRecordGroups).toHaveBeenCalledWith(expect.objectContaining({ groupBy: 'estimate' }), expect.any(AbortSignal), data.workspace.urlKey))
  expect(item.querySelector('b')).toHaveTextContent('7')
  expect(item.querySelector('b .estimate-icon')).toBeNull()
})

it('names deactivated, SCIM-provisioned and unknown assignees instead of showing their IDs', async () => {
  const suspended = { ...data.users[1], id: 'usr_1789976810279757001', displayName: 'Dana Former', name: 'Dana Former', active: false, avatarUrl: 'https://img.example.test/dana.png' }
  const scim = { ...data.users[1], id: 'usr_1789976810279757002', displayName: '', name: '', email: 'sam@example.test', username: undefined }
  const users = [...data.users, suspended, scim]
  vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: suspended.id, count: 5 }, { value: scim.id, count: 4 }, { value: 'usr_1789976810279757008', count: 3 }] })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} summaryOptions={{ assignee: [] } as never} users={users} view={view} workspace={data.workspace} summaryQuery={{ filter: { and: [] } }}/></I18nProvider>)
  const panel = screen.getByRole('complementary', { name: 'View sidebar' })
  const dana = await within(panel).findByRole('button', { name: 'Dana Former 5' })
  expect(dana.querySelector('img')).toHaveAttribute('src', 'https://img.example.test/dana.png')
  expect(within(panel).getByRole('button', { name: 'sam@example.test 4' })).toBeVisible()
  expect(within(panel).getByRole('button', { name: 'Unknown user 3' })).toBeVisible()
  expect(panel.textContent).not.toContain('usr_')
})

it('keeps the saved view counts until a busy refresh succeeds', async () => {
  vi.mocked(listIssueRecordGroups).mockResolvedValueOnce({ groups: [{ value: '', count: 4 }] })
    .mockRejectedValueOnce(new ApiError('busy', 503)).mockResolvedValue({ groups: [{ value: '', count: 5 }] })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users} view={view} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>)
  await screen.findByRole('button', { name: 'No assignee 4' })
  vi.useFakeTimers()
  try {
    await act(async () => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } })) })
    await act(async () => { await vi.advanceTimersByTimeAsync(300) })
    expect(screen.getByRole('button', { name: 'No assignee 4' })).toBeVisible()
    await act(async () => { await vi.advanceTimersByTimeAsync(1000) })
    expect(screen.getByRole('button', { name: 'No assignee 5' })).toBeVisible()
  } finally { vi.useRealTimers() }
})

it.each(['automatic', 'manual', 'hidden'])('reports the third summary failure and recovers once (%s)', async mode => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  const read = vi.mocked(listIssueRecordGroups).mockRejectedValue(new ApiError('busy', 503))
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users} view={view} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>)
    await advance(2249)
    expect(read).toHaveBeenCalledTimes(2)
    expect(screen.queryByText('Could not load view summary')).toBeNull()
    if (mode === 'hidden') {
      const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden')
      await advance(60_000)
      expect(read).toHaveBeenCalledTimes(2)
      visibility.mockReturnValue('visible')
      document.dispatchEvent(new Event('visibilitychange'))
    }
    await advance(mode === 'hidden' ? 1000 : 1)
    expect(read).toHaveBeenCalledTimes(3)
    expect(screen.getByText('Could not load view summary')).toBeVisible()
    const retry = screen.getByRole('button', { name: 'Retry' })
    read.mockResolvedValue({ groups: [{ value: '', count: 9 }] })
    if (mode === 'manual') fireEvent.click(retry)
    await advance(mode === 'manual' ? 0 : 30_000)
    expect(screen.getByRole('button', { name: 'No assignee 9' })).toBeVisible()
    expect(screen.queryByText('Could not load view summary')).toBeNull()
    await advance(60_000)
    expect(read).toHaveBeenCalledTimes(4)
  } finally { vi.useRealTimers() }
})

it('keeps saved counts through three busy refresh attempts and clears them on refusal', async () => {
  const read = vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: '', count: 4 }] })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users} view={view} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>)
  await screen.findByRole('button', { name: 'No assignee 4' })
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  try {
    read.mockRejectedValue(new ApiError('busy', 503))
    act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey } })) })
    await act(async () => { await vi.advanceTimersByTimeAsync(300) })
    await act(async () => { await vi.advanceTimersByTimeAsync(2250) })
    expect(read).toHaveBeenCalledTimes(4)
    expect(screen.getByRole('button', { name: 'No assignee 4' })).toBeVisible()
    expect(screen.queryByText('Could not load view summary')).toBeNull()
    read.mockRejectedValue(new ApiError('refused', 403))
    await act(async () => { await vi.advanceTimersByTimeAsync(60_000) })
    expect(screen.queryByRole('button', { name: 'No assignee 4' })).toBeNull()
    expect(read).toHaveBeenCalledTimes(5)
  } finally { vi.useRealTimers() }
})

it('hides the saved summary until reconnect confirms access and retries failed reads', async () => {
  const read = vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: '', count: 4 }] })
  const page = (epoch: string, viewerId = data.viewer.id, id = view.id, workspace = data.workspace) =>
    <I18nProvider><SavedViewDetailsPanel inline viewerId={viewerId} authzEpoch={epoch} favorite={false} menu={null}
      onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users}
      view={{ ...view, id }} workspace={workspace} summaryQuery={{}}/></I18nProvider>
  const force = (reconnect: boolean) => act(() => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true, reconnect } }))
  })
  vi.useFakeTimers()
  const advance = () => act(async () => { await vi.advanceTimersByTimeAsync(2100) })
  try {
    const { rerender } = render(page('1'))
    await advance()
    const frame = screen.getByRole('tabpanel')
    const button = screen.getByRole('button', { name: 'No assignee 4' })
    button.focus()
    read.mockResolvedValue({ groups: [{ value: '', count: 7 }] })
    force(true)
    expect.soft(button).not.toBeInTheDocument()
    expect(screen.getByRole('tabpanel')).toBe(frame)
    await advance()
    expect(screen.getByRole('button', { name: 'No assignee 7' })).toBeVisible()
    expect(read).toHaveBeenCalledTimes(2)
    const fresh = () => screen.queryByRole('button', { name: 'No assignee 7' })
    for (const next of [page('2'), page('2', 'other'), page('2', 'other', 'v2'), page('2', 'other', 'v2', { ...data.workspace, id: 'different' })]) {
      rerender(next)
      expect(screen.getByRole('tabpanel')).toBe(frame)
      expect(fresh()).toBeNull()
      await advance()
      expect(fresh()).toBeVisible()
    }
    force(false)
    expect(fresh()).toBeNull()
    await advance()
    read.mockRejectedValueOnce(new ApiError('Denied', 403))
    force(true)
    expect.soft(fresh()).toBeNull()
    await advance()
    expect(fresh()).toBeNull()
    expect(screen.getByText('Could not load view summary')).toBeVisible()
    expect(read).toHaveBeenCalledTimes(8)
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await advance()
    expect(fresh()).toBeVisible()
    read.mockRejectedValue(new ApiError('Busy', 503))
    force(true)
    await act(async () => { await vi.advanceTimersByTimeAsync(180000) })
    expect(fresh()).toBeNull()
    expect(read).toHaveBeenCalledTimes(15)
    read.mockResolvedValue({ groups: [{ value: '', count: 9 }] })
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await act(async () => { await vi.advanceTimersByTimeAsync(60000) })
    expect(screen.getByRole('button', { name: 'No assignee 9' })).toBeVisible()
    expect(read).toHaveBeenCalledTimes(16)
  } finally { vi.useRealTimers() }
})

it('clears saved counts on a forced reset', async () => {
  const read = vi.mocked(listIssueRecordGroups).mockResolvedValue({ groups: [{ value: '', count: 4 }] })
  render(<I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]} users={data.users} view={view} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>)
  await screen.findByRole('button', { name: 'No assignee 4' })
  read.mockRejectedValue(new ApiError('busy', 503))
  act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, force: true } })) })
  expect(screen.queryByRole('button', { name: 'No assignee 4' })).toBeNull()
})

it.each(['mixed', 'batch'])('refreshes one breakdown for %s replacements and ignores page fills', async mode => {
  vi.useFakeTimers()
  try {
    const issue = makeIssue({ version: 1, assignee: undefined })
    const initial = makeBootstrap({ issueCollectionPaged: true, issues: [issue] })
    const assigned = { ...issue, version: 3, assignee: initial.viewer }
    const queue = new RealtimeEventQueue()
    const event = { id: '2', actorId: 'a', aggregateId: issue.id, createdAt: issue.updatedAt, type: 'issue.updated' }
    if (mode === 'mixed') {
      queue.push({ ...event, payload: { issue: { ...issue, version: 2, title: 'Changed' } } }, 1)
      queue.push({ ...event, id: '3', actorId: 'b', payload: { issue: assigned } }, 1)
    } else queue.push({ ...event, type: 'issue.batch_updated', payload: { issueIds: [issue.id], issues: [assigned] } }, 1)
    expect(queue.length).toBe(1)
    const patch = applyRealtimePatch(initial, queue.shift()!)
    if (!patch.handled) throw Error('Expected issue patch')
    const next = patch.data.issues
    expect(onlyRemoteIssues(initial.issues, next)).toBe(false)
    let count = 1
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockImplementation(async () => ({ groups: [{ value: '', count }] }))
    const page = (issues: BootstrapData['issues']) => summaryWithEstimates('1', 'member', 0, issues)
    const { rerender } = render(page(initial.issues))
    await advanceSummary()
    read.mockClear()
    count = 2
    rerender(page(next))
    await advanceSummary(1099)
    expect(read).not.toHaveBeenCalled()
    await advanceSummary(1)
    expect(read.mock.calls.map(([q]) => q.groupBy)).toEqual(['assignee', 'estimate'])
    expect(screen.getByRole('button', { name: 'No assignee 2' })).toBeVisible()
    rerender(page([...next, makeIssue({ id: 'page' })]))
    await advanceSummary(11000)
    expect(read).toHaveBeenCalledTimes(2)
  } finally { vi.useRealTimers() }
})

it.each(['queued', 'later', 'revision', 'none'])('releases one refresh after three estimate failures, edit %s', async mode => {
  vi.useFakeTimers()
  vi.spyOn(Math, 'random').mockReturnValue(0.5)
  try {
    let counts = 0, estimates = 0
    const read = vi.mocked(listIssueRecordGroups).mockReset().mockImplementation(async query => {
      if (query.groupBy !== 'estimate') return { groups: [{ value: '', count: ++counts }] }
      if (++estimates <= 3 || mode !== 'none') throw new ApiError('Busy', 503)
      return { groups: [{ value: '5', count: 1 }] }
    })
    const { rerender } = render(summaryWithEstimates())
    await advanceSummary()
    if (mode === 'queued') announceSummary({ issueId: 'edited' })
    await advanceSummary(2249)
    expect([counts, estimates]).toEqual([1, 2])
    await advanceSummary(1)
    expect(screen.getByText('Could not load estimates')).toBeVisible()
    if (mode === 'later') announceSummary({ issueId: 'edited' })
    if (mode === 'revision') rerender(summaryWithEstimates('1', 'member', 1))
    if (mode === 'none') {
      await advanceSummary(29999)
      expect([counts, estimates]).toEqual([1, 3])
      await advanceSummary(1)
      expect(screen.getByRole('button', { name: 'No assignee 1' }).querySelector('b')).toHaveTextContent('5')
      expect([counts, estimates]).toEqual([1, 4])
      return
    }
    await advanceSummary(300)
    expect([counts, estimates]).toEqual([2, 4])
    expect(read.mock.calls[1][1]?.aborted).toBe(true)
    await advanceSummary(180000)
    expect(counts).toBe(2)
    expect(screen.getByRole('button', { name: 'No assignee 2' })).toBeVisible()
  } finally { vi.useRealTimers() }
})
