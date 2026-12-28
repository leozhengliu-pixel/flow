import { useDropdownActivation } from '@/components/ui/use-dropdown-activation'
import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { useStableCallback, useOptionalAction } from '@/hooks/use-latest-ref'
import { useServerDraft } from '@/hooks/use-server-draft'
import { useEffect, useInsertionEffect, useRef, useState, type ReactNode } from 'react'
import { UserAvatar } from '@/components/ui/user-avatar'
import { AgentBadge } from '@/components/agent/agent-badge'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { Building2, Check, LockKeyhole } from 'lucide-react'
import { SlackIcon, TeamIcon } from '@/components/issue/issue-icons'
import { IssueActionGlyph } from '@/components/issue/issue-action-glyphs'
import { AddViewIcon, SubscriptionIcon } from '@/components/ui/view-action-icons'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { AppLink } from '@/components/ui/app-link'
import { useChatPlatform } from '@/lib/chat-platform'
import { DEFAULT_VIEW_COLOR, DEFAULT_VIEW_ICON, ViewGlyph, ViewIconPicker, type ViewVisual } from '@/components/views/view-icon-picker'
import type { SavedView, SavedViewMutationInput, Team, User } from '@/types/flow'
import styles from './saved-view-editor.module.css'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import { DropdownMenuContent } from '@/components/ui/dropdown-menu'
import { useI18n } from '@/i18n/i18n'

export type SavedViewTarget = { scope: SavedView['scope']; label: string; teamId?: string; team?: Pick<Team, 'icon' | 'color'>; labelIsEntityName?: boolean }
export type SavedViewDraft = { name: string; description: string; visual: ViewVisual }

/**
 * The reference app's view card (new view and "Edit…"): icon, name, description, "Save to" scope, Cancel and
 * Save / Create view, and a bottom section (filter chips + filter / display buttons) passed as `actions`.
 * Suggestions from the filters fill the name placeholder, an empty description and a default icon.
 */
export function SavedViewEditor({ actions, settingsChanged, ariaLabel = 'New view', mode = 'create', initialName = '', namePlaceholder = 'All issues', suggestedName, suggestedDescription, suggestedIcon, initialDescription = '', initialIcon = DEFAULT_VIEW_ICON, initialColor = DEFAULT_VIEW_COLOR, initialTarget, saveTargets = [], saving = false, onCancel, onDraftChange, onSave }: {
  actions?: ReactNode
  settingsChanged?: () => boolean
  ariaLabel?: string
  mode?: 'create' | 'edit'
  initialName?: string
  namePlaceholder?: string
  /** Shown as the name placeholder only; used as the name when it is left empty. */
  suggestedName?: string
  /** Filled in as the real description while the description is empty. */
  suggestedDescription?: string
  /** Applied while the icon is still the default. */
  suggestedIcon?: string
  initialDescription?: string
  initialIcon?: string
  initialColor?: string
  initialTarget?: SavedViewTarget
  saveTargets?: SavedViewTarget[]
  saving?: boolean
  onCancel: () => void
  /** Live draft for the breadcrumb and details panel (the reference app updates them as you type). */
  onDraftChange?: (draft: SavedViewDraft) => void
  onSave: (name: string, description: string, target: SavedViewTarget | undefined, visual: ViewVisual) => void
}) {
  const { t } = useI18n()
  const [name, setName] = useServerDraft(initialName, 'until-close'), [description, setDescription] = useServerDraft(initialDescription, 'until-close')
  const [descriptionTouched, setDescriptionTouched] = useState(Boolean(initialDescription))
  const [icon, setIcon] = useServerDraft(initialIcon, 'until-close')
  const [color, setColor] = useServerDraft(initialColor, 'until-close')
  const [iconTouched, setIconTouched] = useState(false)
  const [destination, setDestination] = useState<string>()
  const selected = saveTargets.find(option => targetKey(option) === destination)
  if (destination && !selected) setDestination(undefined)
  const target = selected ?? initialTarget ?? saveTargets[0]
  const shownDescription = descriptionTouched ? description : (description || suggestedDescription || '')
  const shownIcon = iconTouched || icon !== DEFAULT_VIEW_ICON || !suggestedIcon ? icon : suggestedIcon, shownColor = color
  const shownVisual = { icon: shownIcon, color: shownColor }
  const draftRef = useRef(onDraftChange)
  useInsertionEffect(() => { draftRef.current = onDraftChange })
  useEffect(() => { draftRef.current?.({ name, description: shownDescription, visual: { icon: shownIcon, color: shownColor } }) }, [name, shownDescription, shownIcon, shownColor])
  const placeholder = suggestedName || t(namePlaceholder)
  const resolvedName = name.trim() || (mode === 'edit' ? initialName.trim() : placeholder)
  const save = () => {
    if (saving) return
    if (mode === 'edit' && !settingsChanged?.() && (!selected || destination === (initialTarget && targetKey(initialTarget))) &&
      resolvedName.trim() === initialName.trim() && description.trim() === initialDescription.trim() && icon === initialIcon && color.toLowerCase() === initialColor.toLowerCase()) return onCancel()
    if (mode === 'edit') return onSave(resolvedName, description.trim(), target, { icon, color: color.toLowerCase() })
    onSave(resolvedName, shownDescription.trim(), target, shownVisual)
  }
  // Escape (with no popover open) leaves the editor and discards the draft.
  const cancelRef = useRef(onCancel)
  useInsertionEffect(() => { cancelRef.current = onCancel })
  useEffect(() => {
    const onKey = (event: KeyboardEvent) => {
      if (event.key !== 'Escape' || event.defaultPrevented || event.isComposing) return
      if (document.querySelector('[data-radix-popper-content-wrapper], [role="dialog"], [role="alertdialog"]')) return
      event.preventDefault()
      cancelRef.current()
    }
    addEventListener('keydown', onKey, true)
    return () => removeEventListener('keydown', onKey, true)
  }, [])
  const targetLabel = (option: SavedViewTarget) => option.scope === 'team' || option.labelIsEntityName || !['Personal', 'Workspace'].includes(option.label) ? option.label : t(option.label)
  return <div className={styles.card}><section className={styles.editor} data-mode={mode} aria-label={t(ariaLabel)}>
    <div className={styles.header}>
      <ViewIconPicker disabled={saving} ariaLabel={t('Choose icon')} color={shownVisual.color} icon={shownVisual.icon} triggerClassName={styles.icon}
        onIconSelect={next => { setIconTouched(true); setIcon(next) }}
        onChange={next => { if (next.color.toLowerCase() !== color.toLowerCase()) setColor(next.color) }}/>
      <div className={styles.fields}>
        <input readOnly={saving} className={styles.name} aria-label={t('View name')} autoFocus={mode === 'create'} placeholder={placeholder} value={name} onChange={event => setName(event.target.value)} onKeyDown={event => { if (event.key === 'Enter' && !event.nativeEvent.isComposing) save() }}/>
        <input readOnly={saving} className={styles.description} aria-label={t('Description (optional)')} placeholder={t('Description (optional)')} value={shownDescription} onChange={event => { setDescriptionTouched(true); setDescription(event.target.value) }}/>
      </div>
      <div className={styles.commands}>
        {target && saveTargets.length > 0 && <div data-i18n-ignore className={styles.saveTo}>
          <span>{t('Save to')}</span>
          <DropdownMenu.Root>
            <DropdownMenu.Trigger asChild>
              <button type="button" disabled={saving} aria-label={`${t('Save to')} ${targetLabel(target)}`}>
                {target.scope === 'personal' ? <LockKeyhole size={12}/> : target.scope === 'team' ? <TeamIcon team={target.team} size={12}/> : <Building2 size={12}/>}
                <span>{targetLabel(target)}</span>
              </button>
            </DropdownMenu.Trigger>
            <DropdownMenuContent data-i18n-ignore className={styles.targetMenu} align="end" collisionPadding={8} sideOffset={4}>
              <DropdownMenu.RadioGroup value={targetKey(target)} onValueChange={setDestination}>
                {saveTargets.map((option, index) => <div key={targetKey(option)}>
                  {option.scope === 'team' && saveTargets[index - 1]?.scope !== 'team' && <DropdownMenu.Separator className={styles.separator}/>}
                  <DropdownMenu.RadioItem disabled={saving} value={targetKey(option)} textValue={targetLabel(option)} className={styles.targetItem}>
                    {option.scope === 'personal' ? <LockKeyhole size={13}/> : option.scope === 'team' ? <TeamIcon team={option.team} size={13}/> : <Building2 size={13}/>}
                    <span className={styles.targetName}>{targetLabel(option)}</span>
                    <span className={styles.targetCheck}><DropdownMenu.ItemIndicator><CheckboxMark/></DropdownMenu.ItemIndicator></span>
                  </DropdownMenu.RadioItem>
                </div>)}
              </DropdownMenu.RadioGroup>
            </DropdownMenuContent>
          </DropdownMenu.Root>
        </div>}
        <span className={styles.saveActions}>
          <button className={styles.cancel} type="button" onClick={onCancel}>{t('Cancel')}</button>
          <button className={styles.save} type="button" disabled={saving} onClick={save}>{t(saving ? 'Saving...' : mode === 'edit' ? 'Save' : 'Create view')}</button>
        </span>
      </div>
    </div>
    {actions && <div inert={saving} className={styles.actions}>{actions}</div>}
  </section></div>
}

function targetKey(target: SavedViewTarget) { return `${target.scope}:${target.teamId ?? ''}` }

function SavedViewOptionsIcon() {
  return <svg aria-hidden="true" width="14" height="14" viewBox="0 0 16 16" fill="currentColor"><path d="M3 6.5a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Zm5 0a1.5 1.5 0 1 1 0 3 1.5 1.5 0 0 1 0-3Z"/></svg>
}

export function SavedViewMenu({ view, users = [], teams = [], subscriptionEvents = [], ...actions }: { view: SavedView; users?: User[]; teams?: Team[]; subscriptionEvents?: string[]; onEdit: () => void; onDuplicate?: () => void; onUpdate?: (input: SavedViewMutationInput) => void; onSetSubscriptionEvents?: (events: string[]) => void; onCopy?: () => void; onExport?: () => void; onDelete: () => void }) {
  const [open, setOpen, onClick] = useDropdownActivation()
  const onEdit = useStableCallback(actions.onEdit)
  const onDelete = useStableCallback(actions.onDelete)
  const onDuplicate = useOptionalAction(actions.onDuplicate)
  const onUpdate = useOptionalAction(actions.onUpdate)
  const onSetSubscriptionEvents = useOptionalAction(actions.onSetSubscriptionEvents)
  const onCopy = useOptionalAction(actions.onCopy)
  const onExport = useOptionalAction(actions.onExport)
  const { t } = useI18n()
  // Custom view notifications are a Slack integration feature; Lark and Feishu deployments do not offer them.
  const slackPlatform = useChatPlatform().platform === 'slack'
  const owner = users.find(user => user.id === view.ownerId) ?? users[0]
  const events = new Set(subscriptionEvents)
  const entity = view.resource === 'projects' ? 'A project' : 'An issue'
  const workspaceSlug = typeof location === 'undefined' ? '' : location.pathname.split('/').filter(Boolean)[0] ?? ''
  const toggleEvent = (value: string) => {
    const next = new Set(events)
    if (next.has(value)) next.delete(value); else next.add(value)
    onSetSubscriptionEvents?.([...next])
  }
  // The reference app's view menu: Edit… · Duplicate… · Owner ▸ · Move to ▸ | Subscribe ▸ · Configure custom view Slack notifications… | Copy link · Export … as CSV… | Delete.
  return useDepsSnapshot([view, open, t, slackPlatform, workspaceSlug, onEdit, onDelete, onDuplicate, onUpdate,
    onSetSubscriptionEvents, onCopy, onExport, users.length, ...users, teams.length, ...teams, ...subscriptionEvents], () =>
    <DropdownMenu.Root open={open} onOpenChange={setOpen}><DropdownMenu.Trigger asChild onClick={onClick}><button data-view-options="" className={styles.menuTrigger} type="button" aria-label={t(view.resource === 'projects' ? 'Project view options' : 'Issue view options')}><SavedViewOptionsIcon/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" data-i18n-ignore className={styles.menu} align="end" collisionPadding={8} sideOffset={4}>
    <DropdownMenu.Item className={styles.menuItem} onSelect={onEdit}><MenuRow icon={<IssueActionGlyph label="Edit" fallback={null}/>} label={t('Edit…')}/></DropdownMenu.Item>
    {onDuplicate && <DropdownMenu.Item className={styles.menuItem} onSelect={onDuplicate}><MenuRow icon={<AddViewIcon/>} label={t('Duplicate…')}/></DropdownMenu.Item>}
    {onUpdate && <DropdownMenu.Sub><DropdownMenu.SubTrigger className={styles.menuItem}><MenuRow icon={<FlowGlyph name="owner"/>} label={t('Owner')} submenu/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={`${styles.menu} ${styles.subMenu} ${styles.ownerMenu}`} sideOffset={SUBMENU_SIDE_OFFSET} alignOffset={SUBMENU_ALIGN_OFFSET} collisionPadding={8}>{users.map(user => <DropdownMenu.Item key={user.id} className={styles.menuItem} onSelect={() => onUpdate({ ownerId: user.id })}><span className={styles.menuIcon} aria-hidden="true"><UserAvatar className={`people-menu-avatar ${styles.avatar}`} avatarUrl={user.avatarUrl} name={user.displayName || user.name} userId={user.id}/></span><span className={styles.menuLabel} data-i18n-ignore>{user.displayName || user.name}</span>{user.app && <AgentBadge/>}{owner?.id === user.id && <Check className={styles.menuCheck} size={16} aria-hidden="true"/>}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>}
    {onUpdate && <DropdownMenu.Sub><DropdownMenu.SubTrigger className={styles.menuItem}><MenuRow icon={<FlowGlyph name="moveTo"/>} label={t('Move to')} submenu/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={`${styles.menu} ${styles.subMenu}`} sideOffset={SUBMENU_SIDE_OFFSET} alignOffset={SUBMENU_ALIGN_OFFSET} collisionPadding={8}>
      <DropdownMenu.Item className={styles.menuItem} onSelect={() => onUpdate({ scope: 'personal', teamId: '' })}><MenuRow icon={<ViewGlyph icon="Lock" color="currentColor"/>} label={t('Personal')}/></DropdownMenu.Item>
      <DropdownMenu.Item className={styles.menuItem} onSelect={() => onUpdate({ scope: 'workspace', teamId: '' })}><MenuRow icon={<FlowGlyph name="workspace"/>} label={t('Workspace')}/></DropdownMenu.Item>
      {teams.length > 0 && <DropdownMenu.Separator className={styles.separator}/>}
      {teams.map(team => <DropdownMenu.Item className={styles.menuItem} key={team.id} onSelect={() => onUpdate({ scope: 'team', teamId: team.id })}><MenuRow icon={<span className={styles.teamIcon}><TeamIcon team={team} size={14}/></span>} label={team.name}/></DropdownMenu.Item>)}
    </DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>}
    <DropdownMenu.Separator className={styles.separator}/>
    {onSetSubscriptionEvents && <DropdownMenu.Sub><DropdownMenu.SubTrigger className={styles.menuItem}><MenuRow icon={<SubscriptionIcon/>} label={t('Subscribe')} submenu/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className={`${styles.menu} ${styles.subMenu}`} sideOffset={SUBMENU_SIDE_OFFSET} alignOffset={SUBMENU_ALIGN_OFFSET} collisionPadding={8}><SubscriptionItem checked={events.has('issue-added')} label={t(`${entity} is added to the view`)} onSelect={() => toggleEvent('issue-added')}/><SubscriptionItem checked={events.has('issue-completed')} label={t(`${entity} is marked completed or canceled`)} onSelect={() => toggleEvent('issue-completed')}/></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>}
    {slackPlatform && <DropdownMenu.Item className={styles.menuItem} asChild><AppLink href={`/${workspaceSlug}/settings/integrations/slack`}><MenuRow icon={<SlackIcon/>} label={t('Configure custom view Slack notifications…')}/></AppLink></DropdownMenu.Item>}
    {(onCopy || onExport) && <DropdownMenu.Separator className={styles.separator}/>}
    {onCopy && <DropdownMenu.Item className={styles.menuItem} onSelect={onCopy}><MenuRow icon={<IssueActionGlyph label="Copy link" fallback={null}/>} label={t('Copy link')}/></DropdownMenu.Item>}
    {onExport && <DropdownMenu.Item className={styles.menuItem} onSelect={onExport}><MenuRow icon={<FlowGlyph name="exportCsv"/>} label={t(view.resource === 'projects' ? 'Export projects as CSV…' : 'Export issues as CSV…')}/></DropdownMenu.Item>}
    <DropdownMenu.Separator className={styles.separator}/>
    <DropdownMenu.Item className={styles.menuItem} onSelect={onDelete}><MenuRow icon={<IssueActionGlyph label="Delete" fallback={null}/>} label={t('Delete')}/></DropdownMenu.Item>
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>)
}

/** Submenus overlap their parent's edge by 2px and line their first row up with the trigger row. */
const SUBMENU_SIDE_OFFSET = -1.5, SUBMENU_ALIGN_OFFSET = -6.5

/** Icon slot, label and the reference app's ▶ submenu marker. Labels are always wrapped so the highlight never covers them. */
function MenuRow({ icon, label, submenu = false }: { icon?: ReactNode; label: string; submenu?: boolean }) {
  return <>{icon && <span className={styles.menuIcon} aria-hidden="true">{icon}</span>}<span className={styles.menuLabel}>{label}</span>{submenu && <span className={styles.submenuMarker} aria-hidden="true">▶</span>}</>
}

function SubscriptionItem({ checked, label, onSelect }: { checked: boolean; label: string; onSelect: () => void }) { return <DropdownMenu.CheckboxItem checked={checked} className={`${styles.menuItem} ${styles.checkItem}`} onSelect={event => { event.preventDefault(); onSelect() }}><span className={styles.checkbox} aria-hidden="true">{checked && <CheckboxMark/>}</span><span className={styles.menuLabel}>{label}</span></DropdownMenu.CheckboxItem> }
