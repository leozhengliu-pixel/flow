import { describe, expect, it } from 'vitest'
import type { BootstrapData } from '@/types/flow'
import { recentlyDeletedZhCN } from '@/i18n/translations-recently-deleted'
import { issueDeleteConfirmation } from './issue-delete-confirmation'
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
  const description = 'Deleted issues are available in the "Recently deleted" view for 30 days, before they are permanently deleted.'
  const warning = 'Sub-issues you can’t edit will stay without a parent.'
  const parent = (subIssueIds: string[]) => ({ identifier: 'ENG-1', title: 'Fix login', subIssueIds })

  it.each([
    ['no sub-issues', [], 'Delete "ENG-1 – Fix login"?'],
    ['none loaded', ['unknown'], 'Delete "ENG-1 – Fix login" and 1 sub-issue?'],
    ['all editable', ['a', 'b'], 'Delete "ENG-1 – Fix login" and 2 sub-issues?'],
  ] as const)('keeps the original question with %s', (_, ids, title) => {
    expect(issueDeleteConfirmation(parent([...ids]), t, data)).toEqual({ title, description, confirmLabel: 'Delete' })
  })

  it('counts inherited editors, owners of a parent team and summaries with unknown grants', () => {
    const child = data.issues[2]
    const inherited = { ...child, parentId: 'b' }
    const summary = { ...child, isSummary: true, permissions: undefined }
    const owner = { ...data.teamMembers[0], role: 'owner' as const }
    const teamSettings = { other: { parentTeamId: 'mine' } } as unknown as BootstrapData['teamSettings']
    for (const view of [
      { ...data, issues: [data.issues[1], inherited] },
      { ...data, issues: [summary] },
      { ...data, teamMembers: [owner], teamSettings },
    ]) {
      expect(issueDeleteConfirmation(parent(['c']), t, view)).toMatchObject({ title: 'Delete "ENG-1 – Fix login" and 1 sub-issue?', description })
    }
  })

  it('subtracts only the known read-only child and explains what happens in both languages', () => {
    const issue = parent(['a', 'c', 'unknown'])
    expect(issueDeleteConfirmation(issue, t, data)).toMatchObject({
      title: 'Delete "ENG-1 – Fix login" and 2 sub-issues?',
      description: warning + ' ' + description,
    })
    expect(issueDeleteConfirmation(issue, zh, data)).toMatchObject({
      title: '删除“ENG-1 – Fix login”及 2 个子议题？',
      description: '你无权编辑的子议题会保留，但不再有父议题。 已删除的议题会在“最近删除”视图中保留 30 天，之后将被永久删除。',
    })
    expect(issueDeleteConfirmation(issue, t).title).toBe('Delete "ENG-1 – Fix login" and 3 sub-issues?')
    expect(issueDeleteConfirmation(parent(['c']), t, data)).toMatchObject({ title: 'Delete "ENG-1 – Fix login"?', description: warning + ' ' + description })
  })

  it('keeps the question for an administrator or when membership is unknown', () => {
    for (const view of [{ ...data, viewerRole: 'admin' as const }, { ...data, teamMembers: [] }]) {
      expect(issueDeleteConfirmation(parent(['c']), t, view)).toMatchObject({ title: 'Delete "ENG-1 – Fix login" and 1 sub-issue?', description })
    }
  })

  it('warns once for several selected issues only when a known child will stay', () => {
    const selected = [parent(['a']), parent(['unknown'])]
    const title = 'Delete 2 issues?'
    expect(issueDeleteConfirmation({ title, issues: selected, description }, zh, data).description).toBe(description)
    expect(issueDeleteConfirmation({ title, issues: selected }, t, data)).toEqual({ title, description, confirmLabel: 'Delete' })
    expect(issueDeleteConfirmation({ title, issues: [selected[0], parent(['c'])] }, t, data)).toEqual({ title, description: warning + ' ' + description, confirmLabel: 'Delete' })
  })

  it('says the issue stays restorable for 30 days', () => {
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: [] }, t)).toMatchObject({ description: expect.stringContaining('30 days'), confirmLabel: 'Delete' })
  })

  it('follows the trash retention the server reported', () => {
    rememberTrashRetention({ trashRetentionDays: 14 })
    expect(issueDeleteConfirmation({ identifier: 'ENG-1', title: 'Fix login', subIssueIds: [] }, t).description).toBe('Deleted issues are available in the "Recently deleted" view for 14 days, before they are permanently deleted.')
  })
})
