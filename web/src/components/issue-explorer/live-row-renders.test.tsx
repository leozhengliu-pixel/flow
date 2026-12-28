import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { VirtuosoMockContext } from 'react-virtuoso'
import { afterEach, expect, it, vi } from 'vitest'
import { MyIssuesPage } from '@/components/my-issues/my-issues-page'
import * as menu from '@/components/property/property-menu'
import { TooltipProvider } from '@/components/ui/tooltip'
import { I18nProvider } from '@/i18n/i18n'
import * as api from '@/lib/api'
import { completed, makeBootstrap, makeIssue } from '@/test/fixtures'
import type { BootstrapData } from '@/types/flow'
import { clearPagedIssueListCache } from './paged-issue-list-cache'

afterEach(() => {
  clearPagedIssueListCache()
  localStorage.clear()
  vi.restoreAllMocks()
})

const pages = ['Assigned'] as const

async function liveRows() {
  const first = makeIssue({ version: 1 })
  const second = makeIssue({ id: 'other', identifier: 'TST-2', title: 'Second issue', version: 1 })
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [], issueSlas: [], teamSettings: {} })
  vi.spyOn(api, 'listIssueRecordGroups').mockResolvedValue({ groups: [{ value: 'all', count: 2 }] })
  vi.spyOn(api, 'listIssueRecords').mockResolvedValue({ items: [first, second], total: 2, hasMore: false })
  const menus = vi.spyOn(menu, 'PropertyMenu')
  const priorityCalls = () => menus.mock.calls.filter(([props]) => props.label === 'Priority').length
  const onUpdateIssue = vi.fn().mockResolvedValue({ ...second, state: completed, version: 2 })
  const props = { onOpenIssue: vi.fn(), onUpdateIssue, onUpdateIssues: vi.fn(), onDeleteIssues: vi.fn() }
  const display = { layout: 'list', grouping: 'none', nestedSubIssues: false, properties: ['priority', 'status'] }
  localStorage.setItem('workspace:my-issues:assigned:display', JSON.stringify({ ...display, orderCompletedByRecency: true }))
  const content = (data: BootstrapData) => {
    return <MyIssuesPage {...props} data={data} initialView="assigned"/>
  }
  const page = (data: BootstrapData) => <MemoryRouter><I18nProvider><TooltipProvider>
    <VirtuosoMockContext.Provider value={{ viewportHeight: 440, itemHeight: 44 }}>{content(data)}</VirtuosoMockContext.Provider>
  </TooltipProvider></I18nProvider></MemoryRouter>
  const view = render(page(data))
  await screen.findByText(second.title)
  expect(priorityCalls()).toBeGreaterThanOrEqual(2)
  menus.mockClear()
  const edited = { ...first, title: 'Edited by teammate', version: 2 }
  view.rerender(page({ ...data, issues: [edited] }))
  await screen.findByText(edited.title)
  return { priorityCalls, onUpdateIssue }
}

it.each(pages)('updates only one closed priority picker after a teammate edit in %s', async () => {
  const { priorityCalls } = await liveRows()
  expect(priorityCalls()).toBe(1)
})

it.each(pages)('shows a teammate edit and handles the first status selection on another row in %s', async () => {
  const { onUpdateIssue } = await liveRows()
  const row = screen.getByText('Second issue').closest<HTMLElement>('[data-issue-row-id]')!
  fireEvent.click(within(row).getByLabelText(/Change status/))
  fireEvent.click(await screen.findByRole('option', { name: /Done/ }))
  const target = 'other'
  await waitFor(() => expect(onUpdateIssue).toHaveBeenCalledWith(target, { stateId: completed.id }))
})
