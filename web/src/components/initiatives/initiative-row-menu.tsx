import { ApplicationStoreContext } from '@/store/application-store-contexts'
import { canChoosePerson } from '@/components/projects-page/project-people'
import { use, useRef, useState, type MouseEvent, type ReactElement } from 'react'
import { createPortal } from 'react-dom'
import { Check } from 'lucide-react'
import { toast } from '@/lib/toast'
import { IssueActionGlyph } from '@/components/issue/issue-action-glyphs'
import { NoAssigneeIcon, PriorityIcon } from '@/components/issue/issue-icons'
import { ProjectDatePicker } from '@/components/projects-page/project-target-date-picker'
import { FlowContextMenuPortal, FlowContextMenuRoot, FlowContextMenuTrigger, FlowMenuContent, FlowMenuItem, FlowMenuOptions, FlowMenuSeparator, FlowSubmenu, type FlowMenuOption } from '@/components/ui/row-context-menu'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { FlowReminderOptions } from '@/components/ui/reminder-options'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { useI18n } from '@/i18n/i18n'
import { personMatchesQuery, personSearchText } from '@/lib/people'
import { usePulseSubscription } from '@/lib/pulse-subscriptions'
import type { Initiative, InitiativeMutationInput, InitiativeStatus, IssueLabel, Team, User } from '@/types/flow'
import { formatTarget } from './initiative-model'
import { InitiativeStatusIcon } from './initiative-shared'
import { initiativeGraph } from './initiative-hierarchy'
import { showNestingLimitError } from './initiative-hierarchy-actions'


const STATUSES: Array<[InitiativeStatus, string]> = [['proposed', 'Proposed'], ['planned', 'Planned'], ['active', 'Active'], ['completed', 'Completed'], ['canceled', 'Canceled']]
const PRIORITIES = ['No priority', 'Urgent', 'High', 'Medium', 'Low']
const DEFAULT_RULES = { descriptionChanges: true, newUpdate: true, allProjectUpdates: false }

export type InitiativeRowMenuProps = {
  children: ReactElement
  initiative: Initiative
  /** The initiative's page, for the Copy URL / link items. */
  href: string
  initiatives: Initiative[]
  canParent: (child: string, parent: string) => boolean
  users: User[]
  teams: Team[]
  labels: IssueLabel[]
  onCreateLabel: (name: string) => Promise<IssueLabel>
  onCreateReminder: (remindAt: string) => Promise<unknown>
  onCreateSubInitiative: () => void
  onDelete: () => void
  onEdit: () => void
  onNewComment: () => void
  onNewUpdate: () => void
  onUpdate: (input: InitiativeMutationInput) => void | Promise<unknown>
  onUpdateInitiative: (id: string, input: InitiativeMutationInput) => void | Promise<unknown>
  onSelect?: () => void
  selected?: boolean
}

type DatePick = { kind: 'target' | 'reminder'; x: number; y: number }

/** Right-click / "…" menu for an initiative row. */
export function InitiativeRowMenu({ children, ...props }: InitiativeRowMenuProps) {
  const { t } = useI18n()
  const point = useRef({ x: 0, y: 0 })
  const anchor = useRef<HTMLSpanElement>(null)
  const [date, setDate] = useState<DatePick | null>(null)
  // The picker opens once the menu has closed, so the menu's focus return can't dismiss it.
  const pendingDate = useRef<DatePick | null>(null)
  const openPendingDate = (event: Event) => { if (!pendingDate.current) return; event.preventDefault(); setDate(pendingDate.current); pendingDate.current = null }
  const { initiative } = props
  return <>
    <FlowContextMenuRoot>
      <FlowContextMenuTrigger asChild onContextMenu={(event: MouseEvent) => { point.current = { x: event.clientX, y: event.clientY } }}>{children}</FlowContextMenuTrigger>
      <FlowContextMenuPortal><InitiativeRowMenuContent {...props} onPickDate={kind => { pendingDate.current = { kind, ...point.current } }} onCloseAutoFocus={openPendingDate}/></FlowContextMenuPortal>
    </FlowContextMenuRoot>
    {date && createPortal(<span ref={anchor} aria-hidden="true" style={{ position: 'fixed', left: date.x, top: date.y, width: 1, height: 1, pointerEvents: 'none' }}/>, document.body)}
    {date && <ProjectDatePicker
      externalAnchor={anchor}
      label="Target date"
      align="start"
      side="bottom"
      open
      compactPeriods={date.kind === 'target'}
      defaultMode={date.kind === 'target' ? 'quarter' : 'day'}
      resolution={date.kind === 'target' ? initiative.targetDateResolution : undefined}
      value={date.kind === 'target' ? initiative.targetDate : undefined}
      onOpenChange={open => { if (!open) setDate(null) }}
      onChange={(value, resolution) => {
        if (date.kind === 'target') void props.onUpdate({ targetDate: value, targetDateResolution: resolution ?? '' })
        else if (value) void props.onCreateReminder(new Date(`${value}T09:00:00`).toISOString()).then(() => toast.success(t('Reminder set')))
        setDate(null)
      }}
    >{null}</ProjectDatePicker>}
  </>
}

function InitiativeRowMenuContent({ initiative, href, initiatives, canParent, users, teams, labels, onCreateLabel, onCreateReminder, onCreateSubInitiative, onDelete, onEdit, onNewComment, onNewUpdate, onUpdate, onUpdateInitiative, onSelect, selected, onPickDate, onCloseAutoFocus }: Omit<InitiativeRowMenuProps, 'children'> & { onPickDate: (kind: DatePick['kind']) => void; onCloseAutoFocus: (event: Event) => void }) {
  const { t } = useI18n()
  const directory = use(ApplicationStoreContext)?.data
  const people: FlowMenuOption[] = [{ id: '', label: 'No owner', icon: <NoAssigneeIcon size={16}/> }, ...users.filter(user => canChoosePerson(user, directory?.invitations, directory?.members) || user.id === initiative.owner?.id).map(user => ({ id: user.id, disabled: !canChoosePerson(user, directory?.invitations, directory?.members), label: user.displayName || user.name, translate: false, keywords: personSearchText(user), icon: <UserAvatar className="flow-menu__avatar" avatarUrl={user.avatarUrl} userId={user.id} name={user.displayName || user.name}/> }))]
  const matchesPerson = (option: FlowMenuOption, query: string) => {
    const user = users.find(item => item.id === option.id)
    return user ? personMatchesQuery(user, query) : `${option.label} ${t(option.label)}`.toLocaleLowerCase().includes(query)
  }
  const toggleLabel = (id: string) => void onUpdate({ labelIds: initiative.labelIds.includes(id) ? initiative.labelIds.filter(item => item !== id) : [...initiative.labelIds, id] })
  return <FlowMenuContent label={t('Initiative actions')} onCloseAutoFocus={onCloseAutoFocus}>
    <FlowMenuItem icon={<FlowGlyph name="edit"/>} label="Edit" onSelect={onEdit}/>
    <FlowSubmenu icon={<span className="flow-menu__mono"><InitiativeStatusIcon status={initiative.status}/></span>} label="Status" shortcut="S" search>
      <FlowMenuOptions placeholder="Change status…" selected={new Set([initiative.status])} onChoose={status => void onUpdate({ status: status as InitiativeStatus })}
        options={STATUSES.map(([id, label], index) => ({ id, label, shortcut: String(index + 1), icon: <InitiativeStatusIcon status={id}/> }))}/>
    </FlowSubmenu>
    <FlowSubmenu icon={<FlowGlyph name="priority"/>} label="Priority" search>
      <FlowMenuOptions placeholder="Change priority…" selected={new Set([String(initiative.priority)])} onChoose={priority => void onUpdate({ priority: Number(priority) })}
        options={PRIORITIES.map((label, priority) => ({ id: String(priority), label, shortcut: String(priority), icon: <PriorityIcon priority={priority} size={16}/> }))}/>
    </FlowSubmenu>
    <FlowSubmenu icon={<FlowGlyph name="owner"/>} label="Owner" shortcut="N then O" search>
      <FlowMenuOptions placeholder="Set owner…" selected={new Set([initiative.owner?.id ?? ''])} matches={matchesPerson} options={people} onChoose={ownerId => void onUpdate({ ownerId })}/>
    </FlowSubmenu>
    <FlowSubmenu icon={<FlowGlyph name="leadTeam"/>} label="Lead team" search>
      <FlowMenuOptions placeholder="Set lead team…" selected={new Set([initiative.leadTeamId ?? ''])} onChoose={leadTeamId => void onUpdate({ leadTeamId })}
        options={[{ id: '', label: 'No lead team', icon: <FlowGlyph name="leadTeam"/> }, ...teams.map(team => ({ id: team.id, label: team.name, translate: false, keywords: team.key, icon: <ViewGlyph color={team.color} icon={team.icon || 'Team'}/> }))]}/>
    </FlowSubmenu>
    <FlowMenuItem icon={<FlowGlyph name="dateAdd"/>} label="Target date…" detail={formatTarget(initiative.targetDate, initiative.targetDateResolution) || undefined} shortcut="Ctrl ⌥ D" onSelect={() => onPickDate('target')}/>
    <InitiativeHierarchySubmenus initiative={initiative} initiatives={initiatives} canParent={canParent} onCreateSubInitiative={onCreateSubInitiative} onUpdate={onUpdate} onUpdateInitiative={onUpdateInitiative}/>
    <FlowSubmenu icon={<FlowGlyph name="labels"/>} label="Labels" shortcut="N then L" search>
      {({ close }) => <InitiativeLabelOptions labels={labels} selected={initiative.labelIds} onToggle={toggleLabel} onCreate={async name => { const label = await onCreateLabel(name); await onUpdate({ labelIds: [...initiative.labelIds, label.id] }); close() }}/>}
    </FlowSubmenu>
    <FlowMenuSeparator/>
    <InitiativeCopySubmenu initiative={initiative} url={new URL(href, location.origin).href}/>
    <FlowMenuSeparator/>
    <FlowMenuItem icon={<FlowGlyph name="favorite"/>} label={initiative.favorite ? 'Unfavorite' : 'Favorite'} shortcut="⌥ F" onSelect={() => void onUpdate({ favorite: !initiative.favorite })}/>
    <InitiativeSubscribeSubmenu initiative={initiative} onUpdate={onUpdate}/>
    <InitiativeRemindSubmenu onCreateReminder={onCreateReminder} onCustom={() => onPickDate('reminder')}/>
    <FlowMenuSeparator/>
    <FlowMenuItem icon={<FlowGlyph name="initiativeUpdate"/>} label="New initiative update" shortcut="N then U" onSelect={onNewUpdate}/>
    <FlowMenuItem icon={<FlowGlyph name="newComment"/>} label="New comment…" shortcut="N then C" onSelect={onNewComment}/>
    <FlowMenuSeparator/>
    <FlowMenuItem icon={<FlowGlyph name="delete"/>} label="Delete" onSelect={onDelete}/>
    {onSelect && <><FlowMenuSeparator/><FlowMenuItem icon={<Check size={16}/>} label={selected ? 'Deselect initiative' : 'Select initiative'} onSelect={onSelect}/></>}
  </FlowMenuContent>
}

function InitiativeLabelOptions({ labels, selected, onToggle, onCreate }: { labels: IssueLabel[]; selected: string[]; onToggle: (id: string) => void; onCreate: (name: string) => Promise<void> }) {
  const { t } = useI18n()
  const chosen = new Set(selected)
  // The reference app lists applied labels first.
  const options = [...labels].sort((left, right) => Number(chosen.has(right.id)) - Number(chosen.has(left.id))).map(label => ({ id: label.id, label: label.name, translate: false, icon: <span className="flow-menu__swatch" style={{ background: label.color }}/> }))
  return <FlowMenuOptions multiple placeholder={selected.length ? 'Change or add labels…' : 'Add labels…'} selected={chosen} options={options} onChoose={onToggle} emptyLabel="Start typing to create a new label"
    footer={query => query.length >= 2 && !labels.some(label => label.name.toLocaleLowerCase() === query.toLocaleLowerCase()) ? <FlowMenuItem icon={<FlowGlyph name="labels"/>} label={`${t('Create new label')}: "${query}"`} translate={false} onSelect={() => void onCreate(query)}/> : null}/>
}

const initiativeOption = (item: Initiative): FlowMenuOption => ({ id: item.id, label: item.name, translate: false, icon: <ViewGlyph color={item.color} icon={item.icon || 'Initiative'}/> })

/** Parent initiatives (⌘ ⇧ P) and Sub-initiatives ▸ Create new… / Add existing…, shared by the row and header menus. */
export function InitiativeHierarchySubmenus({ initiative, initiatives, canParent, onCreateSubInitiative, onUpdate, onUpdateInitiative }: { initiative: Initiative; initiatives: Initiative[]; canParent: (child: string, parent: string) => boolean; onCreateSubInitiative: () => void; onUpdate: (input: InitiativeMutationInput) => void | Promise<unknown>; onUpdateInitiative: (id: string, input: InitiativeMutationInput) => void | Promise<unknown> }) {
  const { t } = useI18n()
  const parents = new Set(initiative.parentInitiativeIds ?? [])
  const current = initiatives.filter(item => item.parentInitiativeIds?.includes(initiative.id))
  const candidates = initiatives.filter(item => item.id !== initiative.id && !item.parentInitiativeIds?.includes(initiative.id) && canParent(item.id, initiative.id))
  return <>
    <FlowSubmenu icon={<FlowGlyph name="parentInitiatives"/>} label="Parent initiatives" shortcut="⌘ ⇧ P" search>
      <FlowMenuOptions multiple placeholder="Change parent initiatives…" emptyLabel="No matching initiatives" selected={parents}
        options={initiatives.filter(item => parents.has(item.id) || canParent(initiative.id, item.id)).map(initiativeOption)}
        onChoose={id => { const next = new Set(parents); if (next.has(id)) next.delete(id); else next.add(id); void onUpdate({ parentInitiativeIds: [...next] }) }}/>
    </FlowSubmenu>
    <FlowSubmenu icon={<FlowGlyph name="subInitiatives"/>} label="Sub-initiatives">
      <FlowMenuItem icon={<FlowGlyph name="subInitiatives"/>} label="Create new…" onSelect={() => initiativeGraph(initiatives).canCreateChild(initiative.id) ? onCreateSubInitiative() : showNestingLimitError(t)}/>
      <FlowSubmenu icon={<ViewGlyph icon="Initiative" color="currentColor"/>} label="Add existing…" search>
        <FlowMenuOptions multiple placeholder="Add existing sub-initiative…" emptyLabel="No matching initiatives" selected={new Set(current.map(item => item.id))}
          options={[...current, ...candidates].map(initiativeOption)}
          onChoose={id => { const child = initiatives.find(item => item.id === id); if (!child) return; const ids = child.parentInitiativeIds ?? []; void onUpdateInitiative(id, { parentInitiativeIds: ids.includes(initiative.id) ? ids.filter(item => item !== initiative.id) : [...ids, initiative.id] }) }}/>
      </FlowSubmenu>
    </FlowSubmenu>
  </>
}

function initiativeOverviewMarkdown(initiative: Initiative) {
  return `# ${initiative.name}\n\n${initiative.summary ? `${initiative.summary}\n\n` : ''}${initiative.description ?? ''}`.trim()
}

/** Copy ▸ (the reference app's initiative copy actions), shared by the row and header menus. */
export function InitiativeCopySubmenu({ initiative, url }: { initiative: Initiative; url: string }) {
  const copy = useCopy()
  return <FlowSubmenu icon={<FlowGlyph name="copy"/>} label="Copy">
    <FlowMenuItem icon={<IssueActionGlyph label="Copy ID" fallback={null}/>} label="Copy ID" shortcut="⌘ ." onSelect={() => copy(initiative.slugId || initiative.id)}/>
    <FlowMenuItem icon={<IssueActionGlyph label="Copy URL" fallback={null}/>} label="Copy URL" shortcut="⌘ ⇧ ," onSelect={() => copy(url)}/>
    <FlowMenuItem icon={<IssueActionGlyph label="Copy title" fallback={null}/>} label="Copy title" shortcut="⌘ ⇧ '" onSelect={() => copy(initiative.name)}/>
    <FlowMenuItem icon={<IssueActionGlyph label="Copy title as link" fallback={null}/>} label="Copy title as link" shortcut="⌘ C" onSelect={() => copy(`[${initiative.name}](${url})`)}/>
    <FlowMenuItem icon={<IssueActionGlyph label="Copy content as Markdown" fallback={null}/>} label="Copy overview as Markdown" shortcut="⌘ ⌥ C" onSelect={() => copy(initiativeOverviewMarkdown(initiative))}/>
  </FlowSubmenu>
}

function useCopy() {
  const { t } = useI18n()
  return (value: string) => void navigator.clipboard?.writeText(value).then(() => toast.success(t('Copied to clipboard')), () => toast.error(t('Could not copy to clipboard')))
}

/** Subscribe ▸ inbox rules plus the Pulse subscription, shared by the row and header menus. */
export function InitiativeSubscribeSubmenu({ initiative, pulseSubscribed = false, onUpdate }: { initiative: Initiative; pulseSubscribed?: boolean; onUpdate: (input: InitiativeMutationInput) => void | Promise<unknown> }) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const pulse = usePulseSubscription('initiative', initiative.id, pulseSubscribed, open)
  const rules = initiative.notificationRules ?? DEFAULT_RULES
  return <FlowSubmenu icon={<FlowGlyph name="subscribe"/>} label="Subscribe" onOpenChange={setOpen}>
    <FlowMenuOptions multiple selected={new Set([...(rules.descriptionChanges ? ['descriptionChanges'] : []), ...(rules.newUpdate ? ['newUpdate'] : []), ...(pulse.subscribed ? ['pulse'] : [])])}
      options={[{ id: 'descriptionChanges', label: 'Comments and changes to initiative description' }, { id: 'newUpdate', label: 'New initiative update is posted' }, { id: 'pulse', label: 'Subscribe to initiative updates', group: 'Pulse updates', disabled: pulse.saving }]}
      onChoose={id => {
        if (id === 'pulse') { void pulse.toggle(!pulse.subscribed).catch(error => toast.error(t('Could not update Pulse subscription'), { description: error instanceof Error ? error.message : undefined })); return }
        if (id === 'newUpdate') void onUpdate({ notificationRules: { ...rules, newUpdate: !rules.newUpdate }, subscribed: !rules.newUpdate })
        else void onUpdate({ notificationRules: { ...rules, descriptionChanges: !rules.descriptionChanges } })
      }}/>
  </FlowSubmenu>
}

/** Remind me ▸ (⇧ H), shared by the row and header menus. */
export function InitiativeRemindSubmenu({ onCreateReminder, onCustom }: { onCreateReminder: (remindAt: string) => Promise<unknown>; onCustom: () => void }) {
  const { t } = useI18n()
  const remind = (value: Date) => void onCreateReminder(value.toISOString()).then(() => toast.success(t('Reminder set')), error => toast.error(error instanceof Error ? error.message : t('Could not set reminder')))
  return <FlowSubmenu icon={<ViewGlyph icon="Alarm" color="currentColor"/>} label="Remind me" shortcut="⇧ H" search>
    {({ close }) => <FlowReminderOptions onChoose={date => { close(); remind(date) }} onCustom={onCustom}/>}
  </FlowSubmenu>
}
