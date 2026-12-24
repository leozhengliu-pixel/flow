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

  // The server leaves out the teams that the person may not see, and the ones that are retired, archived or
  // come from the directory; which of these a missing parent is, only its answer to the request tells.
  const invitation = { membershipRestriction: 'owners' }
  const top = { teamMembers: [{ teamId: 'top', userId: viewer.id, role: 'owner', joinedAt: '2026-01-01' }] } as Partial<BootstrapData>
  it.each([
    ['a parent team is missing', { child: { parentTeamId: 'parent' } }, ['child'], {}, false],
    ['a team above one that requires an invitation is missing', { child: { parentTeamId: 'parent' }, parent: { ...invitation, parentTeamId: 'top' } }, ['child', 'parent'], {}, false],
    ['a team above the missing one has the person as its owner', { child: { parentTeamId: 'parent' }, top: {} }, ['child', 'top'], top, false],
    ['the teams are not loaded yet', { child: {} }, [], {}, false],
    ['the settings are not loaded yet', {}, ['child'], {}, false],
    ['the team itself requires an invitation', { child: invitation }, [], {}, true],
    ['the highest team requires an invitation', { child: { parentTeamId: 'parent' }, parent: { parentTeamId: 'top' }, top: invitation }, ['child', 'parent', 'top'], {}, true],
  ] as [string, Record<string, Partial<TeamSettings>>, string[], Partial<BootstrapData>, boolean][])('is sure of a refusal only when every parent team is loaded: %s', (_, settings, loaded, more, expected) => {
    const team = (id: string) => ({ id, key: id.toUpperCase(), name: id, color: '#111' })
    const bootstrap = makeBootstrap({
      teams: loaded.map(team),
      teamSettings: Object.fromEntries(Object.entries(settings).map(([teamId, value]) => [teamId, { teamId, access: 'public', membershipRestriction: 'open', ...value } as never])),
      teamMembers: [], viewer, viewerRole: 'member', ...more,
    })
    expect(teamJoinRefused(bootstrap, team('child'))).toBe(expected)
  })
})
