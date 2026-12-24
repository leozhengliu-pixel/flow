import { describe, expect, it } from 'vitest'
import type { BootstrapData } from '@/types/flow'
import { recentlyDeletedZhCN } from '@/i18n/translations-recently-deleted'
import { issueDeleteConfirmation, issueDeleteNotice } from './issue-delete-confirmation'
import { rememberTrashRetention } from './trash-retention'

const t = (value: string) => value

const zh = (value: string) => recentlyDeletedZhCN[value] ?? value
const data = {
  viewer: { id: 'me' }, viewerRole: 'member', teamMembers: [{ teamId: 'mine', userId: 'me' }],
  issues: [
    { id: 'a', team: { id: 'mine' } },
    { id: 'b', team: { id: 'other' }, permissions: [{ subjectType: 'user', subjectId: 'me', role: 'editor' }] },
    { id: 'c', team: { id: 'other' }, permissions: [{ subjectType: 'user', subjectId: 'me', role: 'viewer' }] },
  ],
} as unknown as BootstrapData

describe('issueDeleteConfirmation', () => {
  it('counts only known editable children and explains the others in both languages', () => {
    const issue = { identifier: 'ENG-1', title: 'Fix login', subIssueIds: ['a', 'c', 'unknown'] }
    expect(issueDeleteConfirmation(issue, t, data)).toMatchObject({
      title: 'Delete "ENG-1 – Fix login" and 1 sub-issue?',
      description: expect.stringContaining('Sub-issues you can’t edit will stay without a parent.'),
    })
    expect(issueDeleteConfirmation(issue, zh, data)).toMatchObject({
      title: '删除“ENG-1 – Fix login”及 1 个子议题？',
      description: expect.stringContaining('你无权编辑的子议题会保留，但不再有父议题。'),
    })
    expect(issueDeleteConfirmation(issue, t).title).toBe('Delete "ENG-1 – Fix login"?')
  })

  it('confirms completion without assuming a deletion count', () => {
    expect(issueDeleteNotice(t)).toBe('Deletion complete')
    expect(issueDeleteNotice(zh)).toBe('删除完成')
  })

  it("uses the reference app's title, naming the sub-issues deleted with the issue", () => {
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: [] }, t, data).title).toBe('Delete "ENG-1 – Fix login"?')
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: ['a'] }, t, data).title).toBe('Delete "ENG-1 – Fix login" and 1 sub-issue?')
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: ['a', 'b'] }, t, data).title).toBe('Delete "ENG-1 – Fix login" and 2 sub-issues?')
  })

  it('says the issue stays restorable for 30 days', () => {
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: [] }, t)).toMatchObject({ description: expect.stringContaining('30 days'), confirmLabel: 'Delete' })
  })

  it('follows the trash retention the server reported', () => {
    rememberTrashRetention({ trashRetentionDays: 14 })
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: [] }, t).description).toBe('Sub-issues you can’t edit will stay without a parent. Deleted issues are available in the "Recently deleted" view for 14 days, before they are permanently deleted.')
  })
})
