import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { useState, type ReactNode } from 'react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, expect, it, vi } from 'vitest'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { IssueExplorerPage } from './issue-explorer-page'
import { clearPagedIssueListCache } from './paged-issue-list-cache'

// Give the virtualizer one visible slot. Keep the real page keys, loading probes, rows and cards.
vi.mock('react-virtuoso', async importOriginal => ({
  ...await importOriginal<typeof import('react-virtuoso')>(),
  Virtuoso({ totalCount, computeItemKey, itemContent }: {
    totalCount: number; computeItemKey: (i: number) => string; itemContent: (i: number) => ReactNode
  }) {
    const [start, setStart] = useState(0)
    const index = Math.min(start, totalCount - 1)
    return <div data-testid="viewport" data-size={totalCount} onScroll={e => setStart(e.currentTarget.scrollTop / 44)}>
      <div key={computeItemKey(index)}>{itemContent(index)}</div>
    </div>
  },
}))

afterEach(() => {
  clearPagedIssueListCache()
  localStorage.clear()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
const settle = async () => { for (let i = 0; i < 4; i++) await advance(3) }

const cases = ['list', 'board'].flatMap(layout => [true, false].map(preview => ({ layout, preview })))

it.each(cases)('keeps page ten through a local day change in the $layout (preview=$preview)', async ({ layout, preview }) => {
  vi.useFakeTimers({ now: new Date(2026, 10, 2, 23, 48) })
  vi.stubGlobal('matchMedia', (query: string) => ({ matches: query === '(min-width: 801px)' || query.startsWith('(width >'), addEventListener: vi.fn(), removeEventListener: vi.fn() }))
  const key = 'workspace:issue-explorer:workspace'
  localStorage.setItem(key + ':details', 'true')
  localStorage.setItem(key + ':all:display', JSON.stringify({ layout, grouping: 'none', ordering: 'priority', nestedSubIssues: false, completedWindow: 'pastWeek', properties: ['id', 'status'] }))
  const later = () => new Promise<void>(resolve => setTimeout(resolve, 1))
  const groups = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => {
    await later()
    return { groups: [{ value: 'all', count: 4000 }] }
  })
  const records = vi.spyOn(api, 'listIssueRecords').mockImplementation(async query => {
    await later()
    const start = Number(query?.cursor ?? 0)
    const items = Array.from({ length: 100 }, (_, i) => makeIssue({ id: String(start + i), title: 'Issue ' + (start + i), identifier: 'TST-' + (start + i), version: 1 }))
    return { items, total: -1, hasMore: start < 3900, nextCursor: String(start + 100) }
  })
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  render(<MemoryRouter><I18nProvider><TooltipProvider>
    <IssueExplorerPage data={data} scope={{ kind: 'workspace' }} view="all" viewHref={view => '#' + view} onNavigateView={vi.fn()}
      onOpenIssue={vi.fn()} onUpdateIssue={vi.fn()} onUpdateIssues={vi.fn()} onDeleteIssues={vi.fn()} renderIssuePreview={issue => <b>Preview {issue.id}</b>}/>
  </TooltipProvider></I18nProvider></MemoryRouter>)
  await settle()
  expect(records).toHaveBeenCalledTimes(1)
  if (preview) {
    fireEvent.click(screen.getByText('Issue 0').closest('a')!)
    await settle()
  }
  const openingReads = records.mock.calls.length
  const viewport = screen.getByTestId('viewport')
  for (let i = 1; i < 10; i++) {
    fireEvent.scroll(viewport, { target: { scrollTop: i * 100 * 44 } })
    await settle()
  }
  const row = within(viewport).getByText('Issue 900').closest('a')!
  if (layout === 'board') fireEvent.click(row, { shiftKey: true })
  else fireEvent.click(within(row).getByRole('checkbox'))
  fireEvent.click(within(row).getByLabelText(/Change status/))
  await settle()
  const picker = screen.getByPlaceholderText(/Change status/)
  const check = () => {
    expect(viewport).toHaveAttribute('data-size', '1001')
    expect(viewport.scrollTop).toBe(900 * 44)
    expect(row).toHaveAttribute('data-selected', 'true')
    expect(row).toBeInTheDocument()
    if (preview) expect(screen.getByText('Preview 0')).toBeVisible()
    expect(picker).toBeVisible()
  }
  check()
  expect(records).toHaveBeenCalledTimes(openingReads + 9)
  const initial = groups.mock.calls.length
  for (let minute = 0; minute < 10; minute++) await advance(60000)
  for (const hidden of [true, false]) {
    vi.spyOn(document, 'hidden', 'get').mockReturnValue(hidden)
    fireEvent(document, new Event('visibilitychange'))
  }
  await settle()
  expect(groups).toHaveBeenCalledTimes(initial)
  expect(records).toHaveBeenCalledTimes(openingReads + 9)
  check()
  await advance(new Date().setHours(24, 0, 0, 0) - Date.now())
  check()
  await settle()
  expect(groups).toHaveBeenCalledTimes(initial + (preview ? 1 : 5))
  expect(records).toHaveBeenCalledTimes(openingReads + 10)
  expect(records.mock.calls.at(-1)?.[0]?.cursor).toBe('900')
  expect(records.mock.calls.at(-1)?.[0]?.filter).not.toEqual(records.mock.calls[openingReads][0]?.filter)
  check()
  fireEvent.change(picker, { target: { value: 'back' } })
  expect(picker).toHaveValue('back')
})
