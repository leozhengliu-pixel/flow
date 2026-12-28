import type { PropertyOption } from '@/components/property/property-menu'
import type { FlowDocument, User } from '@/types/flow'
import type { DocumentActionContext } from './document-actions'

export function documentOwnerOptions(ctx: DocumentActionContext, document: FlowDocument, owner: User | undefined): PropertyOption[] {
  const { t } = ctx
  const live = ctx.data.members?.length ? new Set(ctx.data.members.filter(member => member.status === 'active').map(member => member.user.id)) : undefined
  const members = ctx.data.users.filter(user => user.active && !user.deleted && !user.app && (!live || live.has(user.id)))
  if (owner && !members.some(user => user.id === owner.id)) members.push(owner)
  const creator = members.find(user => user.id === document.creator.id)
  const membersLabel = t('Members')
  return [
    { id: '', label: t('No owner'), searchOnly: false },
    ...creator ? [{ id: creator.id, label: creator.displayName || creator.name, groupLabel: t('Creator'), person: creator }] : [],
    ...members.filter(user => user !== creator).map(user => ({ id: user.id, label: user.displayName || user.name, groupLabel: membersLabel, person: user })),
  ]
}
