import type { BootstrapData, User } from '@/types/flow'

export function activeDocumentMembers({ users, members }: Pick<BootstrapData, 'users' | 'members'>) {
  const live = members?.length ? new Set(members.filter(member => member.status === 'active').map(member => member.user.id)) : undefined
  return users.filter(user => user.active && !user.app && !user.deleted && (!live || live.has(user.id)))
}

export function personName(user: Pick<User, 'name' | 'displayName'>) { return user.displayName || user.name }

/** Case-insensitive match of every word of the query against a person's name and email (an "@" matches the whole address). */
export function matchesPerson(user: Pick<User, 'name' | 'displayName' | 'email'>, query: string) {
  const words = query.toLowerCase().split(/\s+/).filter(Boolean)
  const email = query.includes('@') ? user.email : user.email.split('@')[0]
  const haystack = `${user.name} ${user.displayName} ${email}`.toLowerCase()
  return words.every(word => haystack.includes(word))
}

export type PersonResults = { members: User[]; invited: Array<{ user: User; note: string }>; guests: User[] }

/** Splits the people matching a query into those who can be added, those who already have access, and guests that cannot join. */
export function searchPeople(users: User[], guestIds: Set<string>, accessIds: Map<string, string>, picked: Set<string>, query: string): PersonResults {
  const results: PersonResults = { members: [], invited: [], guests: [] }
  for (const user of users) {
    if (!user.active || user.app || user.deleted || !matchesPerson(user, query)) continue
    const existing = accessIds.get(user.id)
    if (existing !== undefined) results.invited.push({ user, note: existing })
    else if (picked.has(user.id)) continue
    else if (guestIds.has(user.id)) results.guests.push(user)
    else results.members.push(user)
  }
  return { members: results.members.slice(0, 50), invited: results.invited.slice(0, 10), guests: results.guests.slice(0, 10) }
}
