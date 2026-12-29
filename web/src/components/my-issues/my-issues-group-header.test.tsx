import * as menus from './issue-group-context-menu'
import { fireEvent, render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { TooltipProvider } from '@/components/ui/tooltip'
import { MyIssuesGroupHeader, type MyIssuesGroupData } from './my-issues-list'

const group: MyIssuesGroupData = { id: 'started', label: 'In Progress', issues: [], stateType: 'started' }

function renderHeader(props: Partial<Parameters<typeof MyIssuesGroupHeader>[0]> = {}) {
  const onGroupCollapsedChange = vi.fn()
  const onCollapseAll = vi.fn()
  const onCreateIssue = vi.fn()
  render(<I18nProvider><TooltipProvider delayDuration={0}><MyIssuesGroupHeader collapsed={false} createIssueLabel="Create new issue" group={group} onCollapseAll={onCollapseAll} onCreateIssue={onCreateIssue} onGroupCollapsedChange={onGroupCollapsedChange} {...props}/></TooltipProvider></I18nProvider>)
  return { onGroupCollapsedChange, onCollapseAll, onCreateIssue }
}

describe('issue group header', () => {
  it('keeps the group menu idle when the rows change but the count stays equal', () => {
    const draw = vi.spyOn(menus, 'IssueGroupContextMenu')
    try {
      const tree = () => <I18nProvider><TooltipProvider><MyIssuesGroupHeader collapsed={false} createIssueLabel="Create"
        group={{ ...group, issues: [], totalCount: 5 }} onSelectAll={vi.fn()} onGroupCollapsedChange={vi.fn()}/></TooltipProvider></I18nProvider>
      const view = render(tree())
      expect(draw).toHaveBeenCalled()
      draw.mockClear()
      view.rerender(tree())
      expect(draw).not.toHaveBeenCalled()
    } finally { draw.mockRestore() }
  })

  it('shows renamed groups and changed estimates and selects the latest rows on first menu use', async () => {
    const tree = (label: string, points: number, select: () => void) => <I18nProvider><TooltipProvider>
      <MyIssuesGroupHeader collapsed={false} createIssueLabel="Create" group={{ ...group, label }}
        estimateSum={points} onSelectAll={select} onGroupCollapsedChange={vi.fn()}/>
    </TooltipProvider></I18nProvider>
    const old = vi.fn(), current = vi.fn()
    const view = render(tree('Original', 2, old))
    view.rerender(tree('Renamed', 8, old))
    view.rerender(tree('Renamed', 8, current))
    expect(screen.getByRole('button', { name: '8 estimate points' })).toBeVisible()
    fireEvent.contextMenu(screen.getByText('Renamed'))
    fireEvent.click(await screen.findByRole('menuitem', { name: 'Select all in group' }))
    expect(current).toHaveBeenCalledOnce()
    expect(old).not.toHaveBeenCalled()
  })

  it('hints T and Option-click on the chevron and "Add issue…" on the plus, in the raised tooltip palette', async () => {
    renderHeader()
    await userEvent.hover(screen.getByRole('button', { name: 'Collapse group' }))
    const tooltip = await screen.findByRole('tooltip')
    expect(tooltip).toHaveTextContent('to collapse group')
    expect(tooltip).toHaveTextContent('to collapse all')
    expect(tooltip.className).toContain('flow-tooltip-content--raised')
    expect([...tooltip.querySelectorAll('kbd')].map(key => key.textContent)).toEqual(['T', '⌥', 'Click'])
  })

  it('hints "Add issue…" on the plus', async () => {
    renderHeader()
    await userEvent.hover(screen.getByRole('button', { name: 'Create new issue' }))
    expect(await screen.findByRole('tooltip')).toHaveTextContent('Add issue…')
  })

  it('collapses with a plain click, collapses every group with Option-click and toggles with T while hovered', async () => {
    const { onGroupCollapsedChange, onCollapseAll } = renderHeader()
    const chevron = screen.getByRole('button', { name: 'Collapse group' })
    await userEvent.click(chevron)
    expect(onGroupCollapsedChange).toHaveBeenCalledWith('started', true)
    fireEvent.click(chevron, { altKey: true })
    expect(onCollapseAll).toHaveBeenCalledTimes(1)
    expect(onGroupCollapsedChange).toHaveBeenCalledTimes(1)
    const header = document.querySelector('[data-my-issues-group-header]') as HTMLElement
    fireEvent.pointerLeave(header)
    fireEvent.keyDown(document, { key: 't' })
    expect(onGroupCollapsedChange).toHaveBeenCalledTimes(1)
    fireEvent.pointerEnter(header)
    fireEvent.keyDown(document, { key: 't' })
    expect(onGroupCollapsedChange).toHaveBeenCalledTimes(2)
    fireEvent.pointerLeave(header)
    fireEvent.keyDown(document, { key: 't' })
    expect(onGroupCollapsedChange).toHaveBeenCalledTimes(2)
  })

  it('says to expand a collapsed group', async () => {
    renderHeader({ collapsed: true })
    await userEvent.hover(screen.getByRole('button', { name: 'Expand group' }))
    expect(await screen.findByRole('tooltip')).toHaveTextContent('to expand group')
  })
})

it('keeps first keyboard creation with the latest group when its rows change', async () => {
  const previous = vi.fn(), current = vi.fn()
  const page = (create: (value: MyIssuesGroupData) => void, id: string) => <I18nProvider>
    <MyIssuesGroupHeader collapsed={false} createIssueLabel="Create" group={{ ...group, id }} onCreateIssue={create}/>
  </I18nProvider>
  const view = render(page(previous, 'old'), { reactStrictMode: true })
  const trigger = screen.getByRole('button', { name: 'Create' })
  trigger.focus()
  view.rerender(page(current, 'current'))
  expect(trigger).toHaveFocus()
  await userEvent.keyboard('{Enter}')
  expect(current).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ id: 'current' }))
  expect(previous).not.toHaveBeenCalled()
})

it('names the group estimate in Chinese', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  renderHeader({ estimateSum: 8 })
  expect(screen.getByRole('button', { name: '8 个估算点' })).toBeVisible()
})

it('preserves a custom workflow name in the Chinese list', ({ onTestFinished }) => {
  localStorage.setItem('flow:locale', 'zh-CN')
  onTestFinished(() => localStorage.removeItem('flow:locale'))
  renderHeader({ group: { ...group, label: 'Review', state: { id: 'custom', type: 'started', name: 'Review', color: '#555' } } })
  expect(screen.queryByText('Review')).toBeVisible()
})

it('uses singular labels for one point and one issue on the list toggle', () => {
  renderHeader({ group: { ...group, totalCount: 1 }, estimateSum: 1 })
  const points = document.querySelector('[data-my-issues-group-count="points"]')!
  expect.soft(points).toHaveAccessibleName('1 estimate point')
  fireEvent.click(points)
  expect(document.querySelector('[data-my-issues-group-count="issues"]')).toHaveAccessibleName('1 issue')
})
