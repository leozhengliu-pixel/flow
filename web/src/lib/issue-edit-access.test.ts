import { describe, expect, it } from 'vitest'
import { issueEditRefusals, viewerCanEditIssue } from './issue-edit-access'

const issue = { creator: { id: 'creator' }, team: { id: 'team-a' }, permissions: undefined } as never
const data = (viewerRole: string, teamMembers: { teamId: string; userId: string }[]) => ({ viewer: { id: 'me' }, viewerRole, teamMembers }) as never

describe('viewerCanEditIssue', () => {
  it('lets admins, owners, the creator and team members edit', () => {
    expect(viewerCanEditIssue(issue, data('admin', [{ teamId: 'x', userId: 'someone' }]))).toBe(true)
    expect(viewerCanEditIssue(issue, data('owner', [{ teamId: 'x', userId: 'someone' }]))).toBe(true)
    expect(viewerCanEditIssue({ ...(issue as object), creator: { id: 'me' } } as never, data('member', [{ teamId: 'x', userId: 'someone' }]))).toBe(true)
    expect(viewerCanEditIssue(issue, data('guest', [{ teamId: 'team-a', userId: 'me' }]))).toBe(true)
  })
  it('keeps a workspace member outside the team to reading', () => {
    expect(viewerCanEditIssue(issue, data('member', [{ teamId: 'team-a', userId: 'someone' }]))).toBe(false)
  })
  it('honours explicit shares and stays open when team membership is unknown', () => {
    const shared = { ...(issue as object), permissions: [{ subjectType: 'user', subjectId: 'me', role: 'editor' }] } as never
    expect(viewerCanEditIssue(shared, data('member', [{ teamId: 'team-a', userId: 'someone' }]))).toBe(true)
    const viewerOnly = { ...(issue as object), permissions: [{ subjectType: 'user', subjectId: 'me', role: 'viewer' }] } as never
    expect(viewerCanEditIssue(viewerOnly, data('member', [{ teamId: 'team-a', userId: 'someone' }]))).toBe(false)
    expect(viewerCanEditIssue(issue, data('member', []))).toBe(true)
  })
})

describe('issueEditRefusals', () => {
  type Item = { id: string; team: { id: string }; creator: { id: string }; parentId?: string; isSummary?: boolean; permissions?: object[] }
  const item = (id: string, rest: Partial<Item> = {}): Item => ({ id, team: { id: 'team-a' }, creator: { id: 'creator' }, ...rest })
  const editor = [{ subjectType: 'user', subjectId: 'me', role: 'editor' }]
  const refused = (issue: Item, { above = [], role = 'member', settings }: { above?: Item[]; role?: string; settings?: Record<string, { parentTeamId?: string }> } = {}) => issueEditRefusals({
    viewer: { id: 'me' }, viewerRole: 'member', teamMembers: [{ teamId: 'team-b', userId: 'me', role }], issues: [issue, ...above], teamSettings: settings,
  } as never)(issue as never)

  it('is certain when neither the issue, the issues above it nor the teams above its team give the role', () => {
    expect(refused(item('own'))).toBe(true)
    expect(refused(item('child', { parentId: 'top' }), { above: [item('top')] })).toBe(true)
    expect(refused(item('own'), { role: 'owner', settings: { 'team-a': { parentTeamId: 'team-c' }, 'team-c': {} } })).toBe(true)
    expect(refused(item('loop', { parentId: 'top' }), { above: [item('top', { parentId: 'loop' })] })).toBe(true)
  })
  it('is not certain when an issue or a team above gives the role', () => {
    expect(refused(item('child', { parentId: 'middle' }), { above: [item('middle', { parentId: 'top' }), item('top', { permissions: editor })] })).toBe(false)
    expect(refused(item('own'), { role: 'owner', settings: { 'team-a': { parentTeamId: 'team-c' }, 'team-c': { parentTeamId: 'team-b' } } })).toBe(false)
  })
  it('is not certain when the loaded data does not show it', () => {
    expect(refused(item('child', { parentId: 'not-loaded' }))).toBe(false)
    expect(refused(item('row', { isSummary: true }))).toBe(false)
    expect(refused(item('child', { parentId: 'top' }), { above: [item('top', { isSummary: true })] })).toBe(false)
    expect(refused(item('own'), { role: 'owner' })).toBe(false)
  })
})
