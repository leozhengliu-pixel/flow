import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { aiIssueFilter } from '@/lib/api'
import { makeBootstrap, makeIssue, project } from '@/test/fixtures'
import { BulkActionBar } from '@/components/issue/bulk-action-bar'
import { createIssueDisplayOptions } from '@/components/my-issues/my-issues-display-defaults'
import { dateFilterThreshold } from '@/components/issue-explorer/issue-date-filter'
import { filterToQueryNode } from '@/components/issue-explorer/issue-filter-query'
import { explorerDueDateOptions, issueToExplorerRow, matchesExplorerFilter } from '@/components/issue-explorer/issue-explorer-model'
import { ProjectIssues } from './project-issues'
import * as paged from '@/components/issue-explorer/paged-issue-list'
import type { ComponentProps } from 'react'

vi.mock('@/components/issue-explorer/paged-issue-list', () => ({ PagedIssueList: vi.fn(() => null) }))
afterEach(() => { vi.restoreAllMocks(); vi.useRealTimers(); vi.unstubAllGlobals() })

// Project each instant into the named time zone without changing the worker's time zone.
function clock(zone: string, instant: string) {
  vi.setSystemTime(new Date(instant))
  const format = new Intl.DateTimeFormat('en-CA', { timeZone: zone, year: 'numeric', month: 'numeric', day: 'numeric' })
  const part = (date: Date, type: string) => Number(format.formatToParts(date).find(p => p.type === type)!.value)
  vi.spyOn(Date.prototype, 'getFullYear').mockImplementation(function (this: Date) { return part(this, 'year') })
  vi.spyOn(Date.prototype, 'getMonth').mockImplementation(function (this: Date) { return part(this, 'month') - 1 })
  vi.spyOn(Date.prototype, 'getDate').mockImplementation(function (this: Date) { return part(this, 'day') })
}

it.each([
  ['Pacific/Auckland', '2026-12-23T11:30:00Z', '2026-12-24', '2026-12-25', '2026-12-31'],
  ['America/Los_Angeles', '2026-03-08T07:30:00Z', '2026-03-07', '2026-03-08', '2026-03-14'],
  ['America/Los_Angeles', '2026-11-01T07:30:00Z', '2026-11-01', '2026-11-02', '2026-11-08'],
])('uses local days in project choices and filters in %s at %s', (zone, instant, today, tomorrow, week) => {
  clock(zone, instant)
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [] })
  const props = { ...data, project, projectIssues: [], issueData: data, workflowStates: [], filters: [],
    display: createIssueDisplayOptions({ layout: 'list', grouping: 'status' }), onFiltersChange: vi.fn() } as unknown as ComponentProps<typeof ProjectIssues>
  render(<I18nProvider><ProjectIssues {...props}/></I18nProvider>)
  expect.soft(vi.mocked(paged.PagedIssueList).mock.lastCall![0].propertyOptions!.dueDate.map(row => row.id)).toEqual(['', today, tomorrow])
  expect.soft(explorerDueDateOptions().map(row => row.id)).toEqual(['', today, tomorrow, week])
  expect.soft(dateFilterThreshold({ kind: 'due', days: 1 }, Date.now())).toBe(tomorrow)
  const filter = { id: 'due', field: 'dates', fieldLabel: 'Dates', operator: 'is', value: 'next-week', valueLabel: 'Next week' } as const
  expect.soft(filterToQueryNode(filter, { data })).toMatchObject({ and: [{ values: [today] }, { values: [week] }] })
  expect(matchesExplorerFilter(issueToExplorerRow(makeIssue({ dueDate: week }), 'flow'), filter)).toBe(true)
})

it('uses the same local day for Due today and the issue filter request', async () => {
  clock('Pacific/Auckland', '2026-12-23T11:30:00Z')
  const change = vi.fn()
  const user = userEvent.setup()
  render(<I18nProvider><BulkActionBar count={1} data={makeBootstrap()} onUpdate={change} onToggleLabel={vi.fn()} onDelete={vi.fn()} onClear={vi.fn()}/></I18nProvider>)
  await user.click(screen.getByText('Actions'))
  await user.click(await screen.findByText('Due today'))
  expect.soft(change).toHaveBeenCalledWith({ dueDate: '2026-12-24' })
  const fetch = vi.fn(async (_url: unknown, _init: RequestInit) => Response.json({ filters: [] }))
  vi.stubGlobal('fetch', fetch)
  await aiIssueFilter('due today', {})
  expect(JSON.parse(String(fetch.mock.lastCall![1].body)).today).toBe('2026-12-24')
})
