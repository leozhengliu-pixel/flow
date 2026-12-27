import { avatarColor } from '@/lib/avatar-color'
import type { Invitation, User, WorkspaceMember } from '@/types/flow'

export type ProjectPersonChoice = {
  id: string
  userId?: string
  label: string
  color?: string
  name?: string
  email?: string
  avatarUrl?: string
  active?: boolean
  online?: boolean
  invited?: boolean
  disabled?: boolean
  end?: string
}

const INVITATION_PREFIX = 'invitation:'

export function projectPeopleChoices(users: User[], invitations: Invitation[] = [], onlineUserIds?: ReadonlySet<string>, members?: WorkspaceMember[]): ProjectPersonChoice[] {
  const knownEmails = new Set(users.map(user => user.email.trim().toLowerCase()))
  const choices: ProjectPersonChoice[] = users.map(user => ({
    id: user.id,
    userId: user.userId,
    label: user.displayName || user.name || user.email,
    name: user.name,
    email: user.email,
    avatarUrl: user.avatarUrl,
    color: avatarColor(user.id),
    active: user.active,
    disabled: !canChoosePerson(user, invitations, members),
    // Account activity controls eligibility; live presence controls the status dot.
    online: pendingInvitation(invitations, user.email) ? false : onlineUserIds ? user.active && onlineUserIds.has(user.id) : undefined,
    end: pendingInvitation(invitations, user.email) ? 'Invited' : undefined,
  }))
  for (const invitation of invitations) {
    const email = invitation.email.trim()
    if (invitation.status !== 'pending' || !email || knownEmails.has(email.toLowerCase())) continue
    choices.push({
      id: `${INVITATION_PREFIX}${invitation.id}`,
      label: email,
      name: email,
      email,
      active: false,
      invited: true,
      end: 'Invited',
      disabled: true,
    })
  }
  return choices
}

function pendingInvitation(invitations: Invitation[], email: string) {
  const normalized = email.trim().toLowerCase()
  return invitations.some(invitation => invitation.status === 'pending' && invitation.email.trim().toLowerCase() === normalized)
}

export function canChoosePerson(user: User, invitations: Invitation[] = [], members: WorkspaceMember[] = []) {
  return user.active !== false || Boolean(user.email && pendingInvitation(invitations, user.email) && !members.some(member => member.user.id === user.id))
}
