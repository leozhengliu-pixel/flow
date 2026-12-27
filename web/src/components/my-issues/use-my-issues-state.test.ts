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
