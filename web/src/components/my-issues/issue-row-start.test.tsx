import { act, fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, expect, it, vi } from 'vitest'
import * as ContextMenu from '@radix-ui/react-context-menu'
import { I18nProvider } from '@/i18n/i18n'
import { label, makeBootstrap, makeIssue } from '@/test/fixtures'
import { explorerPropertyOptions, issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import * as commands from '@/components/property/use-property-command'
import * as previews from '@/components/property/label-hover-preview'
import * as actions from './use-issue-row-actions'
import { MyIssuesList } from './my-issues-list'

vi.mock('@radix-ui/react-context-menu', async importOriginal => {
  const menu = await importOriginal<typeof ContextMenu>()
  return { ...menu, Root: vi.fn(menu.Root) }
})
afterEach(() => { vi.restoreAllMocks(); vi.clearAllMocks() })

const row = issueToExplorerRow(makeIssue({ labels: [label] }), 'flow')
const edited = { ...row, title: 'Edited elsewhere', version: 2 }
function list(issue: typeof row, action: () => void) {
  return <I18nProvider><MyIssuesList hideGroupHeaders groups={[{ id: 'all', label: 'All', issues: [issue] }]}
    onContextAction={action} onOpenIssue={action} onSelectIssue={action} onRetryMutation={action}/></I18nProvider>
}

it('skips retained rows when only list callbacks change and calls the latest action', async () => {
  const reads = vi.spyOn(actions, 'useTeamEstimateSettings')
  const old = vi.fn(), next = vi.fn()
  const view = render(list(row, old))
  expect(reads).toHaveBeenCalledOnce()
  view.rerender(list(row, next))
  expect.soft(reads).toHaveBeenCalledOnce()
  view.rerender(list(edited, old))
  view.rerender(list(edited, next))
  fireEvent.contextMenu(screen.getByText(edited.title))
  await userEvent.click(await screen.findByText('Delete'))
  expect(old).not.toHaveBeenCalled()
  expect(next).toHaveBeenCalledWith(edited, 'delete')
})

it('mounts no idle context menus and opens the latest issue on the first context click', async () => {
  const next = vi.fn()
  const view = render(list(row, vi.fn()))
  view.rerender(list(edited, next))
  expect.soft(ContextMenu.Root).not.toHaveBeenCalled()
  fireEvent.contextMenu(screen.getByText(edited.title))
  await userEvent.click(await screen.findByText('Delete'))
  expect(next).toHaveBeenCalledWith(edited, 'delete')
})

it('mounts no idle label previews and reads the current label on first hover and click', async () => {
  const preview = vi.spyOn(previews, 'LabelHoverPreview')
  const page = (name: string) => {
    const current = { ...label, name, description: name + ' description', groupId: undefined }
    const issue = makeIssue({ labels: [current] })
    const data = makeBootstrap({ issues: [issue], labels: [current] })
    return <I18nProvider><MyIssuesList hideGroupHeaders groups={[{ id: 'all', label: 'All', issues: [issueToExplorerRow(issue, 'flow')] }]}
      propertyOptions={explorerPropertyOptions(data)}/></I18nProvider>
  }
  const view = render(page('Original'))
  view.rerender(page('Renamed'))
  expect.soft(preview).not.toHaveBeenCalled()
  const badge = screen.getByText('Renamed')
  await userEvent.hover(badge)
  expect(await screen.findByRole('tooltip')).toHaveTextContent('Renamed description')
  await userEvent.click(badge)
  expect(await screen.findByRole('option', { name: /Renamed/ })).toBeVisible()
})

it.each(['empty', 'loading', 'error', 'return'])('measures the first visible identifier after %s', state => {
  const observed = new Map<Element, ResizeObserverCallback>()
  vi.stubGlobal('ResizeObserver', class {
    callback: ResizeObserverCallback
    constructor(callback: ResizeObserverCallback) { this.callback = callback }
    observe(node: Element) { observed.set(node, this.callback) }
    disconnect() { for (const [node, callback] of observed) if (callback === this.callback) observed.delete(node) }
  })
  try {
    const view = (phase: string) => <I18nProvider><MyIssuesList windowed hideGroupHeaders loading={phase === 'loading'}
      error={phase === 'error' ? 'Unavailable' : undefined}
      groups={[{ id: 'all', label: 'All', issues: phase === 'empty' ? [] : [{ ...row, identifier: 'LONGPREFIX-412' }] }]}/></I18nProvider>
    const { container, rerender } = render(view(state))
    if (state === 'return') {
      expect(observed.has(container.querySelector('[data-observe-width]')!)).toBe(true)
      rerender(view('empty'))
      expect(observed.size).toBe(0)
    }
    rerender(view('ready'))
    const probe = container.querySelector('[data-observe-width]')!
    expect(probe).toBeInTheDocument()
    expect(observed.has(probe)).toBe(true)
    observed.get(probe)!([{ contentRect: { width: 109.25 } } as ResizeObserverEntry], {} as ResizeObserver)
    expect(screen.getByRole('list').style.getPropertyValue('--issue-identifier-width')).toBe('109px')
  } finally { vi.unstubAllGlobals() }
})

it('shares one local midnight timer and redraws only the newly overdue row', () => {
  vi.useFakeTimers({ now: new Date('2026-08-03T23:40:00') })
  try {
    const reads = vi.spyOn(actions, 'useTeamEstimateSettings')
    const issues = ['2026-08-03', '2026-08-04'].map(date => ({ ...row, id: date, milestoneName: date, rawMilestoneDate: date }))
    const timer = vi.spyOn(window, 'setTimeout')
    const { container, unmount } = render(<I18nProvider><MyIssuesList hideGroupHeaders displayProperties={new Set(['milestone'])}
      groups={[{ id: 'all', label: 'All', issues }]}/></I18nProvider>)
    expect(timer.mock.calls.filter(([, delay]) => delay === 1200000)).toHaveLength(1)
    reads.mockClear()
    act(() => vi.advanceTimersByTime(19 * 60000))
    expect(reads).not.toHaveBeenCalled()
    act(() => vi.advanceTimersByTime(60000))
    expect(container.querySelectorAll('.is-overdue')).toHaveLength(1)
    expect(reads).toHaveBeenCalledOnce()
    unmount()
  } finally { vi.restoreAllMocks(); vi.useRealTimers() }
})

it('opens priority without binding the row context menu', async () => {
  render(list(row, vi.fn()))
  await userEvent.click(screen.getByRole('combobox', { name: /Priority/ }))
  expect(screen.getByRole('dialog')).toBeVisible()
  expect(ContextMenu.Root).not.toHaveBeenCalled()
})

it('starts property search only in the opened issue submenu', async () => {
  const data = makeBootstrap()
  render(<I18nProvider><MyIssuesList hideGroupHeaders groups={[{ id: 'all', label: 'All', issues: [row] }]}
    propertyOptions={explorerPropertyOptions(data)} onPropertyChange={vi.fn()}/></I18nProvider>)
  const search = vi.spyOn(commands, 'usePropertyCommand')
  fireEvent.contextMenu(screen.getByText(row.title))
  const assignee = await screen.findByRole('menuitem', { name: /^Assignee/ })
  expect(search).not.toHaveBeenCalled()
  fireEvent.keyDown(assignee, { key: 'ArrowRight' })
  expect(await screen.findByRole('textbox', { name: /Assign to/ })).toBeVisible()
  expect(search).toHaveBeenCalled()
})

it.each(['ContextMenu', 'F10'])('returns to the original issue after opening its first menu with %s', async key => {
  const action = vi.fn()
  render(list(row, action), { reactStrictMode: true })
  const link = screen.getByText(row.title).closest('a')!
  act(() => link.focus())
  if (fireEvent.keyDown(link, { key, shiftKey: key === 'F10' })) fireEvent.contextMenu(link)
  expect(screen.getByRole('menu')).toHaveTextContent('Delete')
  await userEvent.keyboard('{Escape}')
  await vi.waitFor(() => expect(link).toHaveFocus())
  expect(screen.queryByRole('menu')).toBeNull()
  expect(action).not.toHaveBeenCalled()
})

it.each(['touch', 'pen'])('cancels a pending %s row menu on movement and opens on the next hold', pointerType => {
  vi.useFakeTimers()
  try {
    const action = vi.fn()
    render(list(row, action), { reactStrictMode: true })
    const title = screen.getByText(row.title)
    fireEvent.pointerDown(title, { pointerType })
    fireEvent.pointerMove(title, { pointerType })
    act(() => vi.advanceTimersByTime(700))
    expect(screen.queryByRole('menu')).toBeNull()
    fireEvent.pointerUp(title, { pointerType })
    fireEvent.pointerDown(title, { pointerType })
    act(() => vi.advanceTimersByTime(700))
    expect(screen.getByRole('menu')).toHaveTextContent('Delete')
    expect(action).not.toHaveBeenCalled()
  } finally { vi.useRealTimers() }
})
