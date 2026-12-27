import { act, renderHook } from '@testing-library/react'
import { expect, it } from 'vitest'
import { issueToExplorerRow } from '@/components/issue-explorer/issue-explorer-model'
import { makeIssue } from '@/test/fixtures'
import { useMyIssuesSelection } from './use-my-issues-state'

it('keeps repeated rows in display order and previews the first occurrence', () => {
  const row = (id: string, title: string) => issueToExplorerRow(makeIssue({ id, title }), 'flow')
  const first = row('a', 'First'), middle = row('b', 'Middle'), last = row('a', 'Last')
  const groups = [{ id: 'one', label: 'One', issues: [first, middle] }, { id: 'two', label: 'Two', issues: [last] }]
  const { result, rerender } = renderHook(useGroups => useMyIssuesSelection(useGroups), { initialProps: groups })
  act(() => {
    result.current.setSelectedIds(['b', 'a'])
    result.current.openPreview(last)
  })
  expect(result.current.selectedIssues).toEqual([first, middle, last])
  expect(result.current.previewIssue).toBe(first)
  rerender([groups[1]])
  expect(result.current.selectedIssues).toEqual([last])
  expect(result.current.selectedIds).toEqual(new Set(['a']))
  expect(result.current.previewIssue).toBe(last)
  rerender([])
  expect(result.current.previewIssue).toBeUndefined()
})

it('adds a group to the latest selection and uses its last ID for the next range', () => {
  const issues = ['a', 'b', 'c', 'd'].map(id => issueToExplorerRow(makeIssue({ id }), 'flow'))
  const groups = [{ id: 'all', label: 'All', issues }]
  const { result } = renderHook(() => useMyIssuesSelection(groups, false))
  act(() => {
    result.current.selectIssue('earlier-page', true, false)
    result.current.selectIssues(['a', 'c'])
  })
  expect([...result.current.selectedIds]).toEqual(['earlier-page', 'a', 'c'])
  act(() => result.current.selectIssue('d', true, true))
  expect([...result.current.selectedIds]).toEqual(['earlier-page', 'a', 'c', 'd'])
})

it('clears and then selects exactly the failed rows in the same tick', () => {
  const issues = ['a', 'b', 'c'].map(id => issueToExplorerRow(makeIssue({ id }), 'flow'))
  const groups = [{ id: 'all', label: 'All', issues }]
  const { result } = renderHook(() => useMyIssuesSelection(groups))
  act(() => result.current.selectIssues(['a', 'b', 'c']))
  act(() => {
    result.current.clearSelection()
    result.current.setSelectedIds(['b', 'c'])
  })
  expect([...result.current.selectedIds]).toEqual(['b', 'c'])
})

it('retains only failed rows still selected after pruning', () => {
  const issues = ['a', 'b', 'c'].map(id => issueToExplorerRow(makeIssue({ id }), 'flow'))
  const groups = [{ id: 'all', label: 'All', issues }]
  const { result, rerender } = renderHook(rows => useMyIssuesSelection(rows), { initialProps: groups })
  act(() => result.current.selectIssues(['a', 'b', 'c']))
  const { finishBulk } = result.current
  rerender([{ ...groups[0], issues: issues.slice(1) }])
  act(() => finishBulk(['a', 'c']))
  expect([...result.current.selectedIds]).toEqual(['c'])
})

it('clears only the rows in the bulk request when another selected page is evicted', () => {
  const [a, b] = ['a', 'b'].map(id => issueToExplorerRow(makeIssue({ id }), 'flow'))
  const groups = (row: typeof a) => [{ id: 'all', label: 'All', issues: [row] }]
  const { result, rerender } = renderHook(rows => useMyIssuesSelection(rows, false), { initialProps: groups(a) })
  act(() => result.current.selectIssue('a', true, false))
  rerender(groups(b))
  act(() => result.current.selectIssue('b', true, false))
  expect(result.current.selectedIssues).toEqual([b])
  const { finishBulk } = result.current
  rerender(groups(a))
  act(() => finishBulk())
  expect([...result.current.selectedIds]).toEqual(['a'])
  expect(result.current.selectedIssues).toEqual([a])
})

it('leaves a new selection of the same row alone when a prior request finishes', () => {
  const groups = [{ id: 'all', label: 'All', issues: [issueToExplorerRow(makeIssue({ id: 'a' }), 'flow')] }]
  const { result } = renderHook(() => useMyIssuesSelection(groups, false))
  act(() => result.current.selectIssues(['a']))
  const { finishBulk } = result.current
  act(() => {
    result.current.clearSelection()
    result.current.selectIssues(['a'])
    finishBulk()
  })
  expect([...result.current.selectedIds]).toEqual(['a'])
})
