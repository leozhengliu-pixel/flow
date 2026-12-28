import * as api from '@/lib/api'
import { applyRealtimePatch } from '@/store/apply-realtime-patch'
import { ISSUE_QUERY_INVALIDATED } from '@/components/issue-explorer/paged-issue-invalidation'
import { act, fireEvent, render, screen, within } from '@testing-library/react'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { I18nProvider } from '@/i18n/i18n'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import { customerFilterOptions } from '@/components/issue-explorer/issue-explorer-model'
import { MyIssuesFilterMenu } from './my-issues-filter-menu'
import type { MyIssuesFilterKey } from './my-issues-surface'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })
beforeEach(() => localStorage.setItem('flow:locale', 'en-US'))

const data = makeBootstrap({ customers: [{ id: 'c1', name: 'Acme', status: 'active', domains: [], createdAt: '', updatedAt: '' }] })
data.workspaceSettings.featureSettings = { ...data.workspaceSettings.featureSettings, customerRevenueFormat: 'monthly', customerRevenueCurrency: 'EUR' }
const options = (field: MyIssuesFilterKey) => field === 'customers' ? customerFilterOptions(data) : undefined

describe('Customers filter sub-menu', () => {
  it("lists the reference app's eight customer blocks with their icons and no search band", async () => {
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} options={options} onOpenChange={vi.fn()} onToggle={vi.fn()}/></I18nProvider>)
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Customers/ }))
    const menu = await screen.findByRole('listbox', { name: 'Customers' })
    const rows = within(menu).getAllByRole('option')
    expect(rows.map(row => row.textContent?.replace('▶', ''))).toEqual(['Customer name', 'Customer count', 'Important customer count', 'Customer owner', 'Customer status', 'Customer tier', 'Customer revenue', 'Customer size'])
    for (const row of rows) expect(row.querySelector('svg, .customer-status-icon'), row.textContent ?? '').not.toBeNull()
    expect(menu.closest('[data-level="1"]')?.querySelector('[data-hidden]')).not.toBeNull()
  })

  it('offers the four comparisons for a typed customer count and applies one', async () => {
    const onToggle = vi.fn()
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} options={options} onOpenChange={vi.fn()} onToggle={onToggle}/></I18nProvider>)
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Customers/ }))
    fireEvent.pointerMove(within(await screen.findByRole('listbox', { name: 'Customers' })).getByRole('option', { name: /Customer count/ }), { pointerType: 'mouse' })
    const input = await screen.findByRole('searchbox', { name: 'Enter customer count…' })
    expect(screen.queryByRole('listbox', { name: 'Customer count' })).not.toBeInTheDocument()
    fireEvent.change(input, { target: { value: '3' } })
    const rows = within(screen.getByRole('listbox', { name: 'Customer count' })).getAllByRole('option')
    expect(rows.map(row => row.textContent)).toEqual(['greater than or equals 3', 'less than or equals 3', 'equals 3', 'not equals 3'])
    fireEvent.click(rows[0])
    expect(onToggle).toHaveBeenCalledWith('customers', expect.objectContaining({ id: 'customer-count:3', filterLabel: 'Customer count', comparison: 'gte' }))
  })

  it('stores revenue typed in the monthly unit as annual revenue, labelled in the workspace currency', async () => {
    const onToggle = vi.fn()
    render(<I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} options={options} onOpenChange={vi.fn()} onToggle={onToggle}/></I18nProvider>)
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Customers/ }))
    fireEvent.pointerMove(within(await screen.findByRole('listbox', { name: 'Customers' })).getByRole('option', { name: /Customer revenue/ }), { pointerType: 'mouse' })
    fireEvent.change(await screen.findByRole('searchbox', { name: 'Enter customer revenue…' }), { target: { value: '1K' } })
    fireEvent.click(within(screen.getByRole('listbox', { name: 'Customer revenue' })).getAllByRole('option')[2])
    expect(onToggle).toHaveBeenCalledWith('customers', expect.objectContaining({ id: 'customer-revenue:12000', comparison: 'eq', label: expect.stringContaining('1,000') }))
    expect(onToggle.mock.calls[0][1].label).toMatch(/€/)
  })
})

describe('an open filter sub-menu across list updates', () => {
  it('reuses inactive choices when a priority changes and searches the latest values without local counts', async () => {
    const projects = [{ id: 'one', label: 'First project', count: 52 }]
    const copies = vi.spyOn(projects, 'map')
    const menu = (priority: number, choices = projects) => <I18nProvider><MyIssuesFilterMenu open
      trigger={<button type="button">Filter</button>} onOpenChange={vi.fn()} onToggle={vi.fn()}
      issueCountScope={{ data: { ...data, issueCollectionPaged: true }, query: {} }}
      options={field => field === 'project' ? choices : field === 'priority' ? [{ id: String(priority), label: 'Priority' }] : undefined}
    /></I18nProvider>
    const view = render(menu(2))
    await screen.findByRole('option', { name: /^Project$/ })
    copies.mockClear()
    view.rerender(menu(1))
    expect(copies).not.toHaveBeenCalled()
    view.rerender(menu(1, [{ ...projects[0], label: 'Renamed project' }]))
    fireEvent.change(screen.getByRole('combobox'), { target: { value: 'Renamed' } })
    const result = await screen.findByRole('option', { name: /Renamed project/ })
    expect(result).not.toHaveTextContent('52 issues')
  })

  it('stays open when an unrelated invalidation re-renders the list with the same options', async () => {
    const menu = (props: { options: typeof options; optionsPending?: boolean }) => <I18nProvider><MyIssuesFilterMenu open trigger={<button type="button">Filter</button>} onOpenChange={vi.fn()} onToggle={vi.fn()} {...props}/></I18nProvider>
    const { rerender } = render(menu({ options }))
    fireEvent.mouseMove(await screen.findByRole('option', { name: /^Customers/ }))
    expect(await screen.findByRole('listbox', { name: 'Customers' })).toBeInTheDocument()
    // A skipped document write commits no rows: the list re-renders with equal options and no refresh.
    rerender(menu({ options: field => options(field) }))
    expect(screen.getByRole('listbox', { name: 'Customers' })).toBeInTheDocument()
    // A real authorization refresh replaces the options, and only then the sub-menu closes.
    rerender(menu({ options: field => options(field), optionsPending: true }))
    expect(screen.queryByRole('listbox', { name: 'Customers' })).not.toBeInTheDocument()
  })
})

it('refreshes an open priority filter during live patches at most once per second', async () => {
  let current = makeBootstrap({ issueCollectionPaged: true, issues: [makeIssue()] })
  let edits = 0
  const read = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => ({
    groups: [{ value: '2', count: 20000 - edits }, { value: '1', count: edits }],
  }))
  const onToggle = vi.fn()
  const menu = (open: boolean) => <I18nProvider><MyIssuesFilterMenu open={open}
    trigger={<button>Filter</button>} onOpenChange={vi.fn()} onToggle={onToggle}
    issueCountScope={{ data: current, query: {} }} availableFields={['priority']}
    options={() => [{ id: '2', label: 'High' }, { id: '1', label: 'Urgent' }]}/>
  </I18nProvider>
  try {
    const view = render(menu(true))
    vi.useFakeTimers()
    const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Priority/ }))
    await advance(0)
    const high = () => screen.getByRole('option', { name: /^High/ })
    expect(high()).toHaveTextContent('20000 issues')
    const patch = () => {
      const issue = makeIssue({ id: String(++edits), priority: 1, priorityLabel: 'Urgent' })
      const result = applyRealtimePatch(current, { type: 'issue.updated', id: issue.id, actorId: 'other', createdAt: issue.updatedAt, payload: { issue } })
      if (!result.handled) throw new Error('Expected an issue patch')
      current = result.data
      view.rerender(menu(true))
    }
    patch()
    await advance(999)
    expect(read).toHaveBeenCalledTimes(1)
    await advance(1)
    expect(high()).toHaveTextContent('19999 issues')
    for (let i = 0; i < 10; i++) {
      patch()
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: current.workspace.urlKey, issueId: String(edits) } }))
      await advance(100)
    }
    expect(read).toHaveBeenCalledTimes(3)
    const urgent = screen.getByRole('option', { name: /^Urgent/ })
    expect(urgent).toHaveTextContent('11 issues')
    fireEvent.click(urgent)
    expect(onToggle).toHaveBeenCalledWith('priority', expect.objectContaining({ id: '1' }))
    patch()
    view.rerender(menu(false))
    await advance(2000)
    expect(read).toHaveBeenCalledTimes(3)
  } finally { read.mockRestore(); vi.useRealTimers() }
})

it('finishes a slow count read while edits continue and refreshes again', async () => {
  const current = makeBootstrap({ issueCollectionPaged: true })
  const read = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => {
    const count = read.mock.calls.length
    await new Promise(resolve => setTimeout(resolve, 1400))
    return { groups: [{ value: '2', count }] }
  })
  const menu = () => <I18nProvider><MyIssuesFilterMenu open trigger={<button>Filter</button>}
    onOpenChange={vi.fn()} onToggle={vi.fn()} issueCountScope={{ data: { ...current, issues: [makeIssue()] }, query: {} }}
    availableFields={['priority']} options={() => [{ id: '2', label: 'High' }]}/></I18nProvider>
  try {
    const view = render(menu())
    vi.useFakeTimers()
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Priority/ }))
    for (let i = 0; i < 8; i++) {
      view.rerender(menu())
      await act(async () => { await vi.advanceTimersByTimeAsync(500) })
    }
    expect(screen.getByRole('option', { name: /^High/ })).toHaveTextContent('2 issues')
  } finally { read.mockRestore(); vi.useRealTimers() }
})

it.each(['patch', 'revision'])('keeps the last count refresh for a %s between two deliveries of one event', async mode => {
  const data = makeBootstrap({ issueCollectionPaged: true, issues: [makeIssue()] })
  let count = 5
  const read = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async () => ({ groups: [{ value: '2', count }] }))
  const menu = (current: typeof data) => <I18nProvider><MyIssuesFilterMenu open trigger={<button>Filter</button>}
    onOpenChange={vi.fn()} onToggle={vi.fn()} issueCountScope={{ data: current, query: {} }}
    availableFields={['priority']} options={() => [{ id: '2', label: 'High' }]}/></I18nProvider>
  const send = (detail: object) => act(() => {
    window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: data.workspace.urlKey, ...detail } }))
  })
  const force = { force: true, eventId: 'membership1' }
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  try {
    const view = render(menu(data))
    vi.useFakeTimers()
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Priority/ }))
    await advance(0)
    send(force)
    await advance(20)
    count = 4
    if (mode === 'revision') {
      send({ removedIssueIds: ['outside'] })
      view.rerender(menu({ ...data, issueCollectionRevision: 1 }))
    } else {
      const issue = makeIssue({ id: '2', priority: 1 })
      const result = applyRealtimePatch(data, { type: 'issue.updated', id: issue.id, actorId: 'other', createdAt: issue.updatedAt, payload: { issue } })
      if (!result.handled) throw new Error('Expected an issue patch')
      view.rerender(menu(result.data))
    }
    await advance(20)
    send(force)
    await advance(4000)
    expect(screen.getByRole('option', { name: /^High/ })).toHaveTextContent('4 issues')
    expect(read).toHaveBeenCalledTimes(3)
  } finally { read.mockRestore(); vi.useRealTimers() }
})

it.each(['full patch', 'invalidations'])('refreshes subscriber counts once for %s', async mode => {
  let current = makeBootstrap({ issueCollectionPaged: true, issues: [makeIssue({ id: '1', subscriberIds: [] })] })
  const reads = vi.spyOn(api, 'listIssueRecords').mockImplementation(async () => ({
    items: current.issues, hasMore: false, total: current.issues.length,
  }))
  const advance = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms) })
  const menu = () => <I18nProvider><MyIssuesFilterMenu open trigger={<button>Filter</button>}
    onOpenChange={vi.fn()} onToggle={vi.fn()} issueCountScope={{ data: current, query: {} }}
    availableFields={['subscribers']} options={() => [{ id: '', label: 'No subscribers' }]}/></I18nProvider>
  try {
    const view = render(menu())
    vi.useFakeTimers()
    fireEvent.mouseMove(screen.getByRole('option', { name: /^Subscribers/ }))
    await advance(0)
    const label = () => screen.getByRole('option', { name: /^No subscribers/ })
    expect(label()).toHaveTextContent('1 issue')
    const issue = makeIssue({ id: '2', subscriberIds: [] })
    const result = applyRealtimePatch(current, { type: 'issue.updated', id: issue.id, actorId: 'other', createdAt: issue.updatedAt, payload: { issue } })
    if (!result.handled) throw new Error('Expected an issue patch')
    current = result.data
    if (mode === 'full patch') view.rerender(menu())
    else for (let n = 0; n < 3; n++) {
      window.dispatchEvent(new CustomEvent(ISSUE_QUERY_INVALIDATED, { detail: { workspaceKey: current.workspace.urlKey, issueId: String(n) } }))
      await advance(400)
    }
    await advance(5000)
    expect(label()).toHaveTextContent('2 issues')
    expect(reads).toHaveBeenCalledTimes(2)
  } finally { reads.mockRestore(); vi.useRealTimers() }
})
