import type { BootstrapData, Team } from "@/types/flow";

type TeamAccessData = Pick<BootstrapData, "teams" | "teamMembers" | "teamSettings" | "viewer" | "viewerRole">;

export function isWorkspaceAdmin(data: Pick<BootstrapData, "viewerRole">) {
  return data.viewerRole === "admin" || data.viewerRole === "owner";
}

export const LAST_TEAM_OWNER_LEAVE_WARNING = "You're the last team owner. Workspace admins can still manage this team and appoint a new owner.";

export function isLastTeamOwner(data: Pick<BootstrapData, "teamMembers" | "viewer">, teamId: string) {
  const owners = data.teamMembers.filter(member => member.teamId === teamId && member.role === "owner");
  return owners.length === 1 && owners[0].userId === data.viewer.id;
}

/** Why the viewer cannot leave the team (the reference app's copy), or undefined when they can. */
export function teamLeaveDisabledReason(data: BootstrapData, team: Team) {
  const membership = data.teamMembers.find(item => item.teamId === team.id && item.userId === data.viewer.id)
  if (!membership) return 'You are not a member of this team'
  if (membership.managed || membership.managedSource) return 'Managed by SCIM'
  const active = new Set(data.teams.filter(item => !item.retiredAt).map(item => item.id))
  const memberships = data.teamMembers.filter(item => item.userId === data.viewer.id && active.has(item.teamId))
  if (memberships.length <= 1) return 'You should be a member of at least one active team'
  if (data.viewerRole !== 'guest' && memberships.some(item => {
    const seen = new Set<string>()
    for (let parent = data.teamSettings[item.teamId]?.parentTeamId ?? data.teamParents?.[item.teamId]; parent && !seen.has(parent); parent = data.teamSettings[parent]?.parentTeamId ?? data.teamParents?.[parent]) {
      if (parent === team.id) return true
      seen.add(parent)
    }
    return false
  })) return 'Leave the sub-teams before leaving this team'
  return undefined
}

/**
 * Whether it is certain that the server refuses the viewer when they join the
 * team on their own: the team or a parent team, which they would join with it,
 * requires an invitation. Where a parent team is missing from the data (it may
 * be hidden, retired or not loaded yet), only the server can tell, also because
 * the viewer may own a team above it.
 */
export function teamJoinRefused(data: TeamAccessData, team: Team) {
  if (data.viewerRole === "guest") return true;
  if (isWorkspaceAdmin(data)) return false;
  const chain: Team[] = [];
  for (let next: Team | undefined = team; !chain.some(({ id }) => id === next?.id);) {
    if (!next) return false;
    chain.push(next);
    const parentId: string | undefined = data.teamSettings?.[next.id]?.parentTeamId;
    if (!parentId) break;
    next = data.teams.find(({ id }) => id === parentId);
  }
  const role = (teamId: string) => data.teamMembers?.find((member) => member.teamId === teamId && member.userId === data.viewer.id)?.role;
  return chain.some(({ id, private: hidden }, index) => {
    // Nothing changes in a team they are in, and an owner adds people to the teams below.
    if (role(id) || (index > 0 && chain.slice(index).some((parent) => role(parent.id) === "owner"))) return false;
    const settings = data.teamSettings?.[id];
    return Boolean(hidden) || settings?.access === "private" || settings?.access === "restricted"
      || settings?.membershipRestriction === "members" || settings?.membershipRestriction === "owners";
  });
}

/** A private team, or a top-level team restricted to its members. */
export function isPrivateTeamBoundary(data: Pick<BootstrapData, "teamSettings">, team: Team) {
  const settings = data.teamSettings?.[team.id];
  return Boolean(team.private) || settings?.access === "private" || (settings?.access === "restricted" && !settings.parentTeamId);
}

/**
 * Whether the viewer may read a team's content (issues, projects, documents,
 * views). Workspace admins can manage team settings, but a private team's
 * content needs membership — of the team, or of
 * the private parent team it sits in. Non-admins only receive teams they can read.
 * Mirrors the server's store.TeamContentVisible.
 */
export function teamContentAccessible(data: TeamAccessData, team: Team) {
  const memberOf = (teamId: string) =>
    data.teamMembers.some((member) => member.teamId === teamId && member.userId === data.viewer.id);
  if (memberOf(team.id)) return true;
  if (isPrivateTeamBoundary(data, team)) return false;
  const seen = new Set([team.id]);
  for (let parentId = data.teamSettings?.[team.id]?.parentTeamId; parentId && !seen.has(parentId); parentId = data.teamSettings?.[parentId]?.parentTeamId) {
    seen.add(parentId);
    const parent = data.teams.find((item) => item.id === parentId);
    if (parent && isPrivateTeamBoundary(data, parent)) return memberOf(parentId);
  }
  return true;
}

export function teamIsPublic(data: Pick<BootstrapData, "teamSettings" | "teamParents" | "teams">, team: Team) {
  const seen = new Set<string>();
  for (let current = team; ; ) {
    if (seen.has(current.id) || isPrivateTeamBoundary(data, current)) return false;
    seen.add(current.id);
    const parentId = data.teamSettings?.[current.id]?.parentTeamId ?? data.teamParents?.[current.id];
    if (!parentId) return true;
    const parent = data.teams.find(item => item.id === parentId);
    if (!parent) return false;
    current = parent;
  }
}
