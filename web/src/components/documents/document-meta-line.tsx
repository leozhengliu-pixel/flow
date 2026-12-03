/**
 * The line under a document's title: the avatars of its owner and last editor, then "Updated 2min ago" ("Created …" while
 * the body is empty). The label counts up on its own. It opens the metadata popover: who owns the document (a picker) and
 * who edited it last (opens the history).
 */
import * as Popover from '@radix-ui/react-popover'
import { avatarColor } from '@/components/issue/avatar-color'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ViaApp } from '@/components/ui/via-app'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { useI18n } from '@/i18n/i18n'
import { attributedActorAvatar, attributedActorName } from '@/lib/actor-attribution'
import type { ActorBot, FlowDocument, User } from '@/types/flow'
import { documentOwner, type DocumentActionContext } from './document-actions'
import { DocumentOwnerPicker } from './document-owner-picker'
import { useRelativeLabel } from './use-relative-label'
import './document-meta-line.css'

export interface DocumentMetaLineProps {
  ctx: DocumentActionContext
  document: FlowDocument
  /** The person who last changed the document. */
  lastEditor: Pick<User, 'id' | 'name' | 'displayName'> & Partial<User>
  /** The latest edit's attribution ("Last edit by Dev User via Flow"); undefined when it had none. */
  lastEditorBot?: ActorBot
  /** When the last change happened. */
  lastEditedAt: string
  /** The body is empty: the line reads "Created" and names the creator. */
  empty: boolean
  open: boolean
  onOpenChange: (open: boolean) => void
  ownerOpen: boolean
  onOwnerOpenChange: (open: boolean) => void
  onShowHistory: () => void
  /** A deleted document: the owner is shown, not editable. */
  readOnly?: boolean
}

export function DocumentMetaLine({ ctx, document, lastEditor, lastEditorBot, lastEditedAt, empty, open, onOpenChange, ownerOpen, onOwnerOpenChange, onShowHistory, readOnly }: DocumentMetaLineProps) {
  const { formatDate, t } = useI18n()
  const phone = usePhoneLayout()
  const owner = documentOwner(document, ctx.data.users)
  const stamp = empty ? document.createdAt : lastEditedAt
  const label = useRelativeLabel(stamp)
  const person = empty ? document.creator : lastEditor
  const personBot = empty ? document.botActor : lastEditorBot
  const personName = attributedActorName(person, personBot)
  const ownerName = owner ? owner.displayName || owner.name : t('No owner')
  const phrase = (time: string) => t(empty ? 'Created {time}' : 'Updated {time}').replace('{time}', () => time)
  const showSecond = Boolean(owner) && person.id !== owner?.id
  const showPerson = showSecond || !owner
  const spoken = [
    t('Document metadata'),
    phrase(label.long),
    owner ? t('Owned by {name}').replace('{name}', () => ownerName) : '',
    showPerson ? t(empty ? 'Created by {name}' : 'Last edited by {name}').replace('{name}', () => personName) : '',
  ].filter(Boolean).join('; ')
  const ownerValue = <>
    {owner ? <UserAvatar avatarUrl={owner.avatarUrl} className="document-meta-line__avatar" color={avatarColor(owner.id)} name={ownerName}/> : null}
    <strong data-i18n-ignore>{ownerName}</strong>
  </>
  return <div className="document-meta-line">
    <Popover.Root open={open} onOpenChange={onOpenChange}>
      <Popover.Trigger asChild>
        <button aria-label={spoken} className="document-meta-trigger" type="button">
          <span aria-hidden="true" className="document-meta-trigger__avatars">
            {owner ? <UserAvatar avatarUrl={owner.avatarUrl} className="document-meta-line__avatar" color={avatarColor(owner.id)} name={ownerName}/> : null}
            {showPerson ? <UserAvatar avatarUrl={attributedActorAvatar(person, personBot)} className="document-meta-line__avatar" color={avatarColor(person.id)} name={personName}/> : null}
          </span>
          <span className="document-meta-trigger__text" data-i18n-ignore>{phrase(label.short)}</span>
        </button>
      </Popover.Trigger>
      <Popover.Portal>
        <Popover.Content align="start" className="document-meta-popover" data-popper-device-pixels="" collisionPadding={phone ? 6 : 10} data-flow-motion="floating" onCloseAutoFocus={event => event.preventDefault()} sideOffset={4}>
          <div className="document-meta-popover__row">
            <span className="document-meta-popover__label">{t('Owned by')}</span>
            {readOnly
              ? <span className="document-meta-popover__person">{ownerValue}</span>
              : <DocumentOwnerPicker ctx={ctx} document={document} trigger={<>{ownerValue}<svg aria-hidden="true" className="document-meta-popover__chevron" viewBox="0 0 9 5"><path d="M1.915.557a.667.667 0 0 0-.943.943l2.862 2.862a.942.942 0 0 0 1.333 0L8.028 1.5a.667.667 0 0 0-.943-.943L4.5 3.14 1.915.557Z"/></svg></>} triggerClassName="document-meta-popover__person document-meta-popover__person--button" tooltip={t(owner ? 'Change owner' : 'Set owner')} open={ownerOpen} onOpenChange={onOwnerOpenChange}/>}
          </div>
          <div className="document-meta-popover__row">
            <span className="document-meta-popover__label">{t(empty ? 'Created by' : 'Last edit by')}</span>
            <Popover.Close asChild>
              <button aria-label={`${t(empty ? 'Created by' : 'Last edit by')}: ${personName} ${formatDate(stamp, { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' })}. ${t('Open document history')}`} className="document-meta-popover__person document-meta-popover__person--button" onClick={onShowHistory} title={t('Open document history')} type="button">
                <UserAvatar avatarUrl={attributedActorAvatar(person, personBot)} className="document-meta-line__avatar" color={avatarColor(person.id)} name={personName}/>
                <strong data-i18n-ignore>{personName}</strong><ViaApp user={person} botActor={personBot}/>
                <time className="document-meta-popover__date" dateTime={stamp}>{formatDate(stamp, { month: 'short', day: 'numeric', hour: 'numeric', minute: '2-digit' })}</time>
              </button>
            </Popover.Close>
          </div>
        </Popover.Content>
      </Popover.Portal>
    </Popover.Root>
  </div>
}
