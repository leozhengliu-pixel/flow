import { act, fireEvent, render, screen } from '@testing-library/react'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap } from '@/test/fixtures'
import { listIssueRecordGroups } from '@/lib/api'
import type { SavedView } from '@/types/flow'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { SavedViewDetailsPanel } from '@/components/issue-explorer/saved-view-panels'

vi.mock('@/lib/api', async original => ({ ...await original<object>(), listIssueRecordGroups: vi.fn() }))
const data = makeBootstrap()
const view = { id: 'v', name: 'Review queue', scope: 'personal', ownerId: data.viewer.id } as SavedView
afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks() })

const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const announce = (detail: object) => act(() => { window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, {
  detail: { workspaceKey: data.workspace.urlKey, ...detail },
})) })
const summary = (epoch = '1') => <I18nProvider><SavedViewDetailsPanel inline favorite={false} menu={null}
  authzEpoch={epoch} onClose={vi.fn()} onSummaryItemSelect={vi.fn()} onToggleFavorite={vi.fn()} rows={[]}
  users={data.users} view={view} workspace={data.workspace} summaryQuery={{}}/></I18nProvider>

async function delayedSummary() {
  let edits = 0, aborted = 0
  const read = vi.mocked(listIssueRecordGroups).mockReset().mockResolvedValueOnce({ groups: [{ value: '', count: 99 }] })
    .mockImplementation(async (_, signal) => {
      const count = edits + 1
      await new Promise(resolve => setTimeout(resolve, 500))
      if (signal?.aborted) aborted++
      return { groups: [{ value: '', count }] }
    })
  const panel = render(summary())
  await act(async () => {})
  expect(screen.getByRole('button', { name: 'No assignee 99' })).toBeVisible()
  read.mockClear()
  announce({ removedIssueIds: ['gone'] })
  expect(screen.getByRole('tabpanel')).toHaveAttribute('aria-busy', 'true')
  return { ...panel, read, aborted: () => aborted, edit: () => announce({ issueId: 'other-' + ++edits }) }
}

it('shows the replacement during ordinary edits and follows them with one fresh count', async () => {
  vi.useFakeTimers()
  const { read, edit } = await delayedSummary()
  await advance(300)
  await advance(50)
  edit()
  await advance(350)
  edit()
  await advance(200)
  expect(read.mock.calls[0][1]?.aborted).toBe(false)
  expect(screen.getByRole('button', { name: 'No assignee 1' })).toBeVisible()
  await advance(350)
  await advance(550)
  expect(screen.getByRole('button', { name: 'No assignee 3' })).toBeVisible()
  expect(read).toHaveBeenCalledTimes(2)
})

it.each(['edits', 'removals'])('counts requests across 120 %s with delayed replies', async mode => {
  vi.useFakeTimers()
  const { read, edit, aborted } = await delayedSummary()
  const tick = async (ms: number) => { for (let i = 0; i < ms; i += 50) await advance(50) }
  const editing = mode === 'edits'
  const interval = editing ? 350 : 100
  let visible = false
  for (let i = 0; i < 120; i++) {
    if (editing || i) await tick(interval)
    if (i === 19) visible = Boolean(screen.queryByRole('button', { name: 'No assignee 1' }) || screen.queryByText('See issues'))
    if (editing) edit()
    else if (i) announce({ removedIssueIds: ['gone-' + i] })
  }
  const during = read.mock.calls.length
  await tick(2000)
  const total = read.mock.calls.length
  expect(visible).toBe(editing)
  expect(total - during).toBe(1)
  expect(aborted()).toBe(0)
  expect(total).toBeLessThanOrEqual(editing ? 85 : 2)
  expect(screen.getByRole('button', { name: editing ? 'No assignee 121' : 'No assignee 1' })).toBeVisible()
})

it.each(['removal', 'access', 'tab', 'force', 'unmount'])('retires the pending replacement immediately on %s', async reason => {
  vi.useFakeTimers()
  const { read, rerender, unmount, edit } = await delayedSummary()
  await advance(300)
  await advance(50)
  edit()
  await advance(200)
  if (reason === 'removal') announce({ removedIssueIds: ['second'] })
  if (reason === 'access') rerender(summary('2'))
  if (reason === 'tab') fireEvent.click(screen.getByRole('tab', { name: 'Teams' }))
  if (reason === 'force') announce({ force: true })
  if (reason === 'unmount') unmount()
  expect(read.mock.calls[0][1]?.aborted).toBe(true)
  await advance(300)
  expect(screen.queryByRole('button', { name: 'No assignee 1' })).toBeNull()
  await advance(500)
  await advance(1500)
  expect(read).toHaveBeenCalledTimes(reason === 'unmount' ? 1 : 2)
})
