export function indexMemberships(members: readonly { userId: string, teamId: string }[]) {
  const byUser = new Map<string, { teams: Set<string>, count: number }>()
  for (const { userId, teamId } of members) {
    const entry = byUser.get(userId) ?? { teams: new Set<string>(), count: 0 }
    entry.teams.add(teamId)
    if (++entry.count === 1) byUser.set(userId, entry)
  }
  return byUser
}
