import type { BootstrapData, Issue } from '@/types/flow'

type EditAccessData = Pick<BootstrapData, 'viewer' | 'viewerRole' | 'teamMembers'>

/**
 * Whether the viewer may change an issue (edit its description, add, edit or remove its attachments and links). It
 * mirrors the server's rule, which still decides: a workspace admin or owner, the issue's creator, a member of its team
 * or someone it was explicitly shared with as editor or owner. Anyone else only reads and comments (a workspace member
 * outside the team of a public team's issue). When the data does not say who is in which team, the controls stay
 * available and the server refuses what is not allowed.
 */
export function viewerCanEditIssue(issue: Pick<Issue, 'creator' | 'team' | 'permissions'>, data: EditAccessData, assumeMembership = true): boolean {
  const viewerId = data.viewer.id
  if (data.viewerRole === 'admin' || data.viewerRole === 'owner') return true
  if (issue.creator?.id === viewerId) return true
  const teams = data.teamMembers ?? []
  if (!teams.length && assumeMembership) return true
  if (teams.some(member => member.teamId === issue.team.id && member.userId === viewerId)) return true
  return grantsEditing(issue, data)
}

function grantsEditing(issue: Pick<Issue, 'permissions'>, data: EditAccessData): boolean {
  const viewerId = data.viewer.id
  const viewerTeams = new Set((data.teamMembers ?? []).filter(member => member.userId === viewerId).map(member => member.teamId))
  return (issue.permissions ?? []).some(grant => {
    const role = (grant.role ?? '').toLowerCase()
    if (role !== 'editor' && role !== 'owner') return false
    return grant.subjectType === 'workspace' || (grant.subjectType === 'user' && grant.subjectId === viewerId) || (grant.subjectType === 'team' && viewerTeams.has(grant.subjectId))
  })
}

/**
 * Tells of an issue whether the server is certain to refuse an edit. The viewer's role can also come from a grant on an
 * issue above or from owning a team above. Where the loaded data does not show these (an ancestor or team settings that
 * are not loaded, a list row that may leave its grants out) the answer is no, and the server decides.
 */
export function issueEditRefusals(data: EditAccessData & Pick<BootstrapData, 'issues'> & Partial<Pick<BootstrapData, 'teamSettings'>>): (issue: Issue) => boolean {
  const owned = new Set((data.teamMembers ?? []).filter(member => member.userId === data.viewer.id && member.role === 'owner').map(member => member.teamId))
  let byId: Map<string, Issue> | undefined
  return issue => {
    if (viewerCanEditIssue(issue, data)) return false
    const teams = new Set<string>()
    for (let team: string | undefined = issue.team.id; owned.size && team && !teams.has(team);) {
      teams.add(team)
      const settings: BootstrapData['teamSettings'][string] | undefined = data.teamSettings?.[team]
      if (!settings || owned.has(settings.parentTeamId ?? '')) return false
      team = settings.parentTeamId
    }
    const seen = new Set<string>()
    for (let current = issue; !seen.has(current.id);) {
      seen.add(current.id)
      if (grantsEditing(current, data) || current.isSummary && !current.permissions) return false
      if (!current.parentId) return true
      byId ??= new Map(data.issues.map(item => [item.id, item]))
      const parent = byId.get(current.parentId)
      if (!parent) return false
      current = parent
    }
    return true
  }
}
