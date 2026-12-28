import { act, renderHook } from '@testing-library/react'
import { expect, it, vi } from 'vitest'
import * as api from '@/lib/api'
import { makeBootstrap, makeIssue, teammate, viewer } from '@/test/fixtures'
import type { CycleSettings } from '@/types/flow'
import { usePreviewCycleProgress } from './use-cycle-issue-progress'

it('drops preview progress immediately across team, viewer and workspace changes', async () => {
  const read = vi.spyOn(api, 'listIssueRecordGroups').mockImplementation(async query => ({
    groups: [{ value: 'current', count: query.filter ? 1 : 4 }],
  }))
  try {
    const setup = (teamId: string, user = viewer, workspaceId = 'original') => {
      const issue = makeIssue({ team: { ...makeIssue().team, id: teamId }, cycleId: 'current' })
      const data = makeBootstrap({
        viewer: user, workspace: { ...makeBootstrap().workspace, id: workspaceId }, issues: [issue], issueCollectionPaged: true,
        cycleSettings: { [teamId]: { enabled: true } as CycleSettings },
        cycles: [{ id: 'current', number: 1, name: 'Sprint', description: '', teamId, status: 'current',
          startsAt: issue.createdAt, endsAt: issue.updatedAt, capacity: 4, favorite: false, resources: [],
          createdAt: issue.createdAt, updatedAt: issue.updatedAt }],
      })
      return { issue, data }
    }
    const view = renderHook(({ data, issue }) => usePreviewCycleProgress(data, issue), { initialProps: setup('one') })
    await act(async () => {})
    for (const props of [setup('two'), setup('two', teammate), setup('two', teammate, 'other')]) {
      expect(view.result.current?.progress('current')).toBe(25)
      view.rerender(props)
      expect(view.result.current?.progress('current')).toBeUndefined()
      await act(async () => {})
      expect(read.mock.calls.at(-1)?.[0].teamId).toBe('two')
    }
    expect(read).toHaveBeenCalledTimes(8)
  } finally { read.mockRestore() }
})
