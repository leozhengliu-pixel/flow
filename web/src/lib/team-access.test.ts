import { describe, expect, it } from 'vitest'

import { makeBootstrap, viewer } from '@/test/fixtures'
import type { BootstrapData, TeamMember, TeamSettings, WorkspaceRole } from '@/types/flow'

import { teamContentAccessible, teamJoinRefused } from './team-access'

const teams = [
  { id: 'public', key: 'PUB', name: 'Public', color: '#111' },
  { id: 'private', key: 'PRV', name: 'Private', color: '#222', private: true },
  { id: 'child', key: 'SUB', name: 'Sub', color: '#333' },
]

function data(viewerRole: WorkspaceRole, joined: string[] = []): BootstrapData {
  return makeBootstrap({
    teams,
    teamSettings: {
      public: { teamId: 'public', access: 'public' } as never,
      private: { teamId: 'private', access: 'private' } as never,
      child: { teamId: 'child', access: 'public', parentTeamId: 'private' } as never,
    },
    teamMembers: joined.map((teamId): TeamMember => ({ teamId, userId: viewer.id, role: 'member', joinedAt: '2026-01-01' })),
    viewer,
    viewerRole,
  })
}

const readable = (bootstrap: BootstrapData) => bootstrap.teams.filter(team => teamContentAccessible(bootstrap, team)).map(team => team.id)

describe('teamContentAccessible', () => {
  it('keeps a private team’s content from an admin who has not joined it', () => {
    expect(readable(data('admin'))).toEqual(['public'])
    expect(readable(data('owner'))).toEqual(['public'])
  })

  it('opens the private team and its sub-teams to members, admins included', () => {
    expect(readable(data('admin', ['private']))).toEqual(['public', 'private', 'child'])
    expect(readable(data('member', ['private']))).toEqual(['public', 'private', 'child'])
  })

  it('lets a direct member of a sub-team read it', () => {
    expect(readable(data('admin', ['child']))).toEqual(['public', 'child'])
  })
})

describe('teamJoinRefused', () => {
  const joinData = (parent: Partial<TeamSettings>, members: Partial<TeamMember>[] = [], viewerRole: WorkspaceRole = 'member') => makeBootstrap({
    teams: [{ id: 'child', key: 'SUB', name: 'Sub', color: '#111' }, { id: 'parent', key: 'PAR', name: 'Parent', color: '#222' }],
    teamSettings: {
      child: { teamId: 'child', access: 'public', membershipRestriction: 'open', parentTeamId: 'parent' } as never,
      parent: { teamId: 'parent', access: 'public', membershipRestriction: 'open', ...parent } as never,
    },
    teamMembers: members.map((member): TeamMember => ({ teamId: 'parent', userId: viewer.id, role: 'member', joinedAt: '2026-01-01', ...member })),
    viewer,
    viewerRole,
  })
  const refused = (bootstrap: BootstrapData) => teamJoinRefused(bootstrap, bootstrap.teams[0])

  it('lets a person join a team whose parent teams are open', () => {
    expect(refused(joinData({}))).toBe(false)
    expect(refused(joinData({}, [], 'guest'))).toBe(true)
  })

  it.each([{ membershipRestriction: 'owners' }, { membershipRestriction: 'members' }, { access: 'restricted' }, { access: 'private' }] as Partial<TeamSettings>[])('refuses a team below one that requires an invitation: %j', parent => {
    expect(refused(joinData(parent))).toBe(true)
    // Its members and workspace admins join.
    expect(refused(joinData(parent, [{}]))).toBe(false)
    expect(refused(joinData(parent, [], 'admin'))).toBe(false)
  })

  it('refuses a team whose parent team the server does not show', () => {
    // A member who is not in a team that requires an invitation gets neither the team nor its settings.
    const hidden = (viewerRole: WorkspaceRole) => {
      const bootstrap = joinData({}, [], viewerRole)
      delete bootstrap.teamSettings.parent
      return { ...bootstrap, teams: bootstrap.teams.slice(0, 1) }
    }
    expect(refused(hidden('member'))).toBe(true)
    expect(refused(hidden('admin'))).toBe(false)
  })
})
