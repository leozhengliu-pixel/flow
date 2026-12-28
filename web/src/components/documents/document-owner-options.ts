import type { PropertyOption } from '@/components/property/property-menu'
import type { FlowDocument, User } from '@/types/flow'
import { activeDocumentMembers } from './document-share-people'
import type { DocumentActionContext } from './document-actions'

export function documentOwnerOptions(ctx: DocumentActionContext, document: FlowDocument, owner: User | undefined): PropertyOption[] {
  const { t } = ctx
  const members = activeDocumentMembers(ctx.data)
  if (owner && !members.some(user => user.id === owner.id)) members.push(owner)
  const creator = members.find(user => user.id === document.creator.id)
  const membersLabel = t('Members')
  return [
    { id: '', label: t('No owner'), searchOnly: false },
    ...creator ? [{ id: creator.id, label: creator.displayName || creator.name, groupLabel: t('Creator'), person: creator }] : [],
    ...members.filter(user => user !== creator).map(user => ({ id: user.id, label: user.displayName || user.name, groupLabel: membersLabel, person: user })),
  ]
}
