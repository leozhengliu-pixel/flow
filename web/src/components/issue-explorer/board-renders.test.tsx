import { Profiler } from 'react'
import { act, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import * as estimates from '@/components/issue/estimate-icon'
import * as icons from '@/components/ui/view-action-icons'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { backlog, makeBootstrap, makeIssue, started } from '@/test/fixtures'
import type { TeamSettings } from '@/types/flow'
import { editorViewport } from '@/test/editor-viewport'
import { IssueExplorerPage } from './issue-explorer-page'
import { clearPagedIssueListCache } from './paged-issue-list-cache'
import { PagedIssueList } from './paged-issue-list'

afterEach(() => {
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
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
  const now = vi.spyOn(Date, 'now').mockReturnValue(Date.parse('2026-09-01T12:00:30Z'))
  const chip = vi.spyOn(estimates, 'EstimateChip')
  const { finish, disableEstimates } = await openBoard()
  expect(screen.getByLabelText('Estimate 3')).toBeVisible()
  chip.mockClear()
  now.mockReturnValue(Date.now() + 60_000)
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

it('renders the first card and requests only intersecting columns before the observer reports', async () => {
  const show = editorViewport()
  const data = makeBootstrap({ issues: [], issueCollectionPaged: true })
  const items = data.states.map(state => makeIssue({ id: state.id, title: state.name + ' card', state }))
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: data.states.map(state => ({ value: state.id, count: 1 })) })
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => ({
    items: items.filter(item => item.state.id === query?.groupValue), total: 1, hasMore: false,
  }))
  const rect = HTMLElement.prototype.getBoundingClientRect
  vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
    if (this.matches('[aria-label="Issue board"]')) return new DOMRect(0, 0, 375, 500)
    if (this.matches('[data-board-column]')) return new DOMRect([...this.parentElement!.children].indexOf(this) * 348, 0, 348, 500)
    return rect.call(this)
  })
  const commits: number[] = []
  render(<I18nProvider><VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 120 }}>
    <Profiler id="columns" onRender={() => {
      if (document.querySelector('[data-board-column]')) commits.push(document.querySelectorAll('[data-board-card]').length)
    }}>
      <PagedIssueList data={data} query={{ groupBy: 'status' }} layout="board" onOpenIssueRecord={vi.fn()}/>
    </Profiler>
  </VirtuosoMockContext.Provider></I18nProvider>)
  const columns = await screen.findAllByRole('listitem')
  expect(columns).toHaveLength(3)
  expect(commits.slice(0, 2)).toEqual([0, 1])
  await screen.findByText(items[1].title)
  expect(records.mock.calls.map(([query]) => query?.groupValue)).toEqual(items.slice(0, 2).map(item => item.id))
  show(columns.slice(1))
  await screen.findByText(items[2].title)
  expect(records).toHaveBeenCalledTimes(3)
  expect(screen.queryByText(items[0].title)).toBeNull()
})
