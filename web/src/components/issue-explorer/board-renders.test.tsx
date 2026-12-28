import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import * as estimates from '@/components/issue/estimate-icon'
import * as icons from '@/components/ui/view-action-icons'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { backlog, makeBootstrap, makeIssue, started } from '@/test/fixtures'
import type { TeamSettings } from '@/types/flow'
import { IssueExplorerPage } from './issue-explorer-page'
import { clearPagedIssueListCache } from './paged-issue-list-cache'

afterEach(() => {
  vi.restoreAllMocks()
  clearPagedIssueListCache()
  localStorage.clear()
})

async function openBoard() {
  const first = makeIssue({ state: backlog, estimate: 3, title: 'First card' })
  const second = makeIssue({ state: started, estimate: 5, title: 'Second card', id: 'second', identifier: 'TST-2' })
  const page = (item: typeof first) => ({ items: [item], total: 1, hasMore: false })
  let release!: () => void
  const pending = new Promise<void>(resolve => { release = resolve })
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [backlog, started].map(state => ({ value: state.id, count: 1 })) })
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => query?.groupValue === started.id ? pending.then(() => page(second)) : page(first))
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true, favorites: [] })
  const board = (estimateType: TeamSettings['estimateType']) => <I18nProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 120 }}>
      <IssueExplorerPage data={{ ...data, teamSettings: {
        [first.team.id]: { inheritIssueEstimation: true, parentTeamId: 'parent' } as TeamSettings,
        parent: { estimateType } as TeamSettings,
      } }} scope={{ kind: 'workspace' }} view="all" boardRoute defaultDisplayOverrides={{ properties: new Set(['estimate']) }}
        viewHref={view => '#' + view} onNavigateView={vi.fn()} onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()}/>
    </VirtuosoMockContext.Provider>
  </I18nProvider>
  const { rerender } = render(board('fibonacci'))
  await screen.findByText('First card')
  await waitFor(() => expect(records).toHaveBeenCalledTimes(2))
  return {
    finish: async () => {
      await act(async () => release())
      await screen.findByText('Second card')
    },
    disableEstimates: () => rerender(board('notUsed')),
  }
}

it('renders only new card estimates when another column arrives and follows inherited changes', async () => {
  const chip = vi.spyOn(estimates, 'EstimateChip')
  const { finish, disableEstimates } = await openBoard()
  expect(screen.getByLabelText('Estimate 3')).toBeVisible()
  chip.mockClear()
  await finish()
  expect(chip.mock.calls.map(([props]) => props.value)).toEqual([5])
  disableEstimates()
  expect(screen.queryAllByLabelText(/^Estimate [35]$/)).toHaveLength(0)
})

it('keeps Display open without another render when only column records arrive', async () => {
  const icon = vi.spyOn(icons, 'DisplayIcon')
  const { finish } = await openBoard()
  fireEvent.click(screen.getByRole('button', { name: 'Display options' }))
  const board = await screen.findByRole('tab', { name: 'Board' })
  expect(icon).toHaveBeenCalled()
  icon.mockClear()
  await finish()
  expect(icon).not.toHaveBeenCalled()
  expect(board).toHaveAttribute('aria-selected', 'true')
  fireEvent.click(screen.getByRole('tab', { name: 'List' }))
  expect(icon).toHaveBeenCalled()
})
