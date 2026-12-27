import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it, vi } from 'vitest'

import { I18nProvider } from '@/i18n/i18n'
import { simulateMenuExit } from '@/test/menu-exit'
import { makeBootstrap, makeIssue } from '@/test/fixtures'
import type { Issue, IssueUpdateInput, TeamSettings } from '@/types/flow'
import { executeExplorerBulkAction, explorerEstimateBulkOptions } from '@/components/issue-explorer/issue-explorer-model'
import { MyIssuesBulkActionBar } from './my-issues-bulk-action-bar'
import type { MyIssuesRowData } from './my-issues-list'

class TestResizeObserver { observe() {} unobserve() {} disconnect() {} }
Object.defineProperty(globalThis, 'ResizeObserver', { configurable: true, value: TestResizeObserver })

const row = (id: string, teamId: string) => ({ id, identifier: id.toUpperCase(), title: id, href: '#', priority: 0, teamId, state: { id: 's', name: 'Todo', type: 'unstarted', color: '#999' }, createdAt: '', updatedAt: '' }) as MyIssuesRowData
const team = (teamId: string, settings: Partial<TeamSettings>) => ({ teamId, ...settings }) as TeamSettings
const data = makeBootstrap({
  teamSettings: {
    fib: team('fib', { estimateType: 'fibonacci' }),
    exp: team('exp', { estimateType: 'exponential' }),
    off: team('off', { estimateType: 'notUsed' }),
    child: team('child', { estimateType: 'notUsed', inheritIssueEstimation: true, parentTeamId: 'fib' }),
  },
})

function bar(issues: MyIssuesRowData[], onAction = vi.fn()) {
  render(<I18nProvider><MyIssuesBulkActionBar selectedIssues={issues} onAction={onAction} onClear={vi.fn()} actionOptions={action => action === 'estimate' ? explorerEstimateBulkOptions(data, issues.map(issue => issue.teamId)) : undefined}/></I18nProvider>)
  return onAction
}

describe('bulk "Set estimate…"', () => {
  it('lists the team scale with estimate icons, like the estimate picker', async () => {
    const user = userEvent.setup()
    const issues = [row('a', 'fib'), row('b', 'off')]
    const onAction = bar(issues)
    await user.click(screen.getByRole('button', { name: 'Open command menu' }))
    await user.click(await screen.findByRole('option', { name: /Set estimate/ }))
    expect(await screen.findByPlaceholderText('Set estimate to…')).toBeInTheDocument()
    const options = screen.getAllByRole('option')
    expect(options.map(option => option.textContent)).toEqual(['No estimate', '1 Point', '2 Points', '3 Points', '5 Points', '8 Points'])
    const paths = options.map(option => option.querySelector('.estimate-icon path')?.getAttribute('d'))
    expect(paths[0]).toBeTruthy()
    expect(paths[0]).not.toBe(paths[1])
    expect(paths.slice(1)).toEqual(Array(5).fill(paths[1]))
    await user.click(screen.getByRole('option', { name: '3 Points' }))
    expect(onAction).toHaveBeenCalledWith('estimate', issues, '3')
  })

  it('is not offered when no selected team uses estimates', async () => {
    const user = userEvent.setup()
    bar([row('a', 'off')])
    expect(screen.getByRole('toolbar', { name: '1 selected issue' })).toBeVisible()
    await user.click(screen.getByRole('button', { name: 'Open command menu' }))
    await screen.findByRole('option', { name: /Change priority/ })
    expect(screen.queryByRole('option', { name: /Set estimate/ })).toBeNull()
  })

  it('merges the scales of several teams', () => {
    expect(explorerEstimateBulkOptions(data, ['fib', 'exp'])?.map(option => option.label)).toEqual(['No estimate', '1 Point', '2 Points', '3 Points', '4 Points', '5 Points', '8 Points', '16 Points'])
    expect(explorerEstimateBulkOptions(data, ['off', undefined])).toBeUndefined()
  })

  it('applies the value on each team scale and skips teams without estimates', async () => {
    const issues = [
      makeIssue({ id: 'a', team: { ...makeIssue().team, id: 'fib' } }),
      makeIssue({ id: 'b', team: { ...makeIssue().team, id: 'exp' } }),
      makeIssue({ id: 'c', team: { ...makeIssue().team, id: 'off' } }),
      makeIssue({ id: 'd', team: { ...makeIssue().team, id: 'child' } }),
    ] as Issue[]
    const onUpdateIssues = vi.fn(async (ids: string[], _input: IssueUpdateInput) => ids.map(id => issues.find(issue => issue.id === id)!))
    await executeExplorerBulkAction({ action: 'estimate', ids: issues.map(issue => issue.id), value: '3', data, issuesById: new Map(issues.map(issue => [issue.id, issue])), onUpdateIssue: vi.fn(), onUpdateIssues })
    expect(onUpdateIssues.mock.calls.map(([ids, input]) => [ids, input])).toEqual([[['a', 'd'], { estimate: 3 }], [['b'], { estimate: 4 }]])
    onUpdateIssues.mockClear()
    await executeExplorerBulkAction({ action: 'estimate', ids: ['a', 'c'], value: '-1', data, issuesById: new Map(issues.map(issue => [issue.id, issue])), onUpdateIssue: vi.fn(), onUpdateIssues })
    expect(onUpdateIssues.mock.calls.map(([ids, input]) => [ids, input])).toEqual([[['a'], { estimate: -1 }]])
  })
})

it('closes the bulk command immediately and keeps its last choices during exit without preparing another menu', async () => {
  const user = userEvent.setup()
  const issues = Array.from({ length: 30 }, (_, i) => row(String(91 + i), 'fib'))
  const onAction = vi.fn()
  const options = vi.fn((action: string) => action === 'status' ? [{ id: 'done', label: 'Done' }] : undefined)
  const styles = simulateMenuExit('dialog')
  try {
    const bar = (selectedIssues: MyIssuesRowData[]) => <I18nProvider><MyIssuesBulkActionBar selectedIssues={selectedIssues} onAction={onAction} onClear={vi.fn()} actionOptions={options}/></I18nProvider>
    const view = render(bar(issues))
    const trigger = screen.getByRole('button', { name: 'Open command menu' })
    await user.click(trigger)
    await user.click(await screen.findByRole('option', { name: /Change status/ }))
    const done = await screen.findByRole('option', { name: 'Done' })
    options.mockClear()
    await user.click(done)
    expect(onAction).toHaveBeenCalledExactlyOnceWith('status', issues, 'done')
    expect(trigger).toHaveAttribute('aria-expanded', 'false')
    expect(options).not.toHaveBeenCalled()
    expect(done).toBeInTheDocument()
    expect(done.closest('[data-state="closed"]')).toHaveAttribute('inert')
    expect(screen.queryByRole('option')).toBeNull()
    expect(trigger.closest('[role="toolbar"]')).toHaveAccessibleName('30 selected issues')
    view.rerender(bar([]))
    expect(trigger).not.toBeInTheDocument()
    expect(done).toBeInTheDocument()
    expect(options).not.toHaveBeenCalled()
  } finally { styles.mockRestore() }
})
