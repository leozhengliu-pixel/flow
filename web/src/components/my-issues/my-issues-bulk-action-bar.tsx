import { memo, Suspense, useState, type ReactNode } from 'react'
import { NoAssigneeIcon } from '@/components/issue/issue-icons'
import { avatarColor } from '@/components/issue/avatar-color'
import { UserAvatar } from '@/components/ui/user-avatar'
import { useExitPresence } from '@/components/ui/motion'
import { useFlowHotkeys } from '@/components/ui/menu-shortcuts'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { assigneeShortcut } from '@/lib/agent-members'
import { openMemberInvite, viewerCanInvite } from '@/lib/invite-navigation'
import * as Dialog from '@radix-ui/react-dialog'
import { Command } from 'cmdk'
import { LabelCommandItems, REMOVE_ALL_LABELS } from '@/components/command/label-command-items'
import { ChevronLeft, ChevronRight, Command as CommandIcon, X } from 'lucide-react'
import type { MyIssuesRowData } from './my-issues-list'
import { AgentChatPanel } from '@/lib/route-pages'
import { AgentPointerIcon } from '@/components/agent/agent-icons'
import styles from './my-issues-bulk-action-bar.module.css'
import { PersonHover } from '@/components/property/person-info'
import { usePeopleDirectory } from '@/components/property/people-context'
import { directoryPerson, personMatchesQuery, personSearchText } from '@/lib/people'
import { useI18n } from '@/i18n/i18n'
import { matchesSearch, translatedKeywords } from '@/lib/search-match'
import { useRegisterCommandContext } from '@/components/command/command-context'

export type MyIssuesBulkAction = 'assign' | 'unassignMe' | 'status' | 'priority' | 'estimate' | 'project' | 'labels' | 'dueDate' | 'copyId' | 'copyUrl' | 'copyTitle' | 'copyTitleLink' | 'copyDescriptionMarkdown' | 'copyContentMarkdown' | 'copyBranch' | 'copyPrompt' | 'subscribers' | 'removeSubscribers' | 'markAs' | 'archive' | 'delete'
export interface MyIssuesBulkActionOption { id: string; label: string; color?: string; /** Labels: the label's scope and group, so the labels step lists groups as rows. */ scope?: string; groupId?: string; groupLabel?: string; groupColor?: string; avatarUrl?: string; /** Agent member: assigning delegates (the "Agent" pill lives in the hover card only). */ agent?: boolean; /** Leading glyph, e.g. the estimate icon of a "Set estimate…" row. */ icon?: ReactNode }

export interface MyIssuesBulkActionBarProps {
  selectedIssues: MyIssuesRowData[]
  loading?: boolean
  error?: string
  actionOptions?: (action: MyIssuesBulkAction) => MyIssuesBulkActionOption[] | undefined
  onAction: (action: MyIssuesBulkAction, issues: MyIssuesRowData[], value?: string) => void
  onAskFlow?: (issues: MyIssuesRowData[]) => void
  onClear: () => void
  /** Destructive actions are listed only when the host can perform them. */
  destructiveActions?: ('archive' | 'delete')[]
}

const actions: { id: MyIssuesBulkAction; label: string; shortcut?: string }[] = [
  { id: 'assign', label: 'Assign to...', shortcut: 'A' }, { id: 'unassignMe', label: 'Un-assign from me', shortcut: 'I' },
  { id: 'status', label: 'Change status...', shortcut: 'S' }, { id: 'priority', label: 'Change priority...', shortcut: 'P' },
  { id: 'estimate', label: 'Set estimate...', shortcut: '⇧ E' },
  { id: 'project', label: 'Add to project...', shortcut: '⇧ P' }, { id: 'labels', label: 'Change or add labels...', shortcut: 'L' },
  { id: 'dueDate', label: 'Set due date...', shortcut: '⇧ D' }, { id: 'copyId', label: 'Copy issue ID', shortcut: '⌘ .' },
  { id: 'copyUrl', label: 'Copy issue URL', shortcut: '⌘ ⇧ ,' }, { id: 'copyTitle', label: 'Copy issue title', shortcut: "⌘ ⇧ '" },
  { id: 'copyTitleLink', label: 'Copy title as link', shortcut: '⌘ C' }, { id: 'copyDescriptionMarkdown', label: 'Copy issue description as Markdown' },
  { id: 'copyContentMarkdown', label: 'Copy issue content as Markdown', shortcut: '⌘ ⌥ C' }, { id: 'copyBranch', label: 'Copy git branch name', shortcut: '⌘ ⇧ .' },
  { id: 'copyPrompt', label: 'Copy as prompt', shortcut: '⌘ ⌥ P' }, { id: 'subscribers', label: 'Change subscribers...', shortcut: '⌘ ⇧ S' },
  { id: 'removeSubscribers', label: 'Remove all subscribers' }, { id: 'markAs', label: 'Mark issue as...' },
  { id: 'archive', label: 'Archive' }, { id: 'delete', label: 'Delete', shortcut: '⌘ ⌫' },
]

// Keep the last command page during the fade without mounting and focusing the root list again.
const CommandPage = memo(function CommandPage({ children }: { open: boolean; children: ReactNode }) {
  return children
}, (_, next) => !next.open)

export function MyIssuesBulkActionBar({ selectedIssues, loading = false, error, actionOptions, onAction, onAskFlow, onClear, destructiveActions = [] }: MyIssuesBulkActionBarProps) {
  const directory = usePeopleDirectory()
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [pendingAction, setPendingAction] = useState<MyIssuesBulkAction>()
  // The labels step: its search (it lists "Group › Label" rows) and the label group whose own step is open.
  const [labelQuery, setLabelQuery] = useState('')
  const [labelGroup, setLabelGroup] = useState<{ id: string; name: string }>()
  const [agentIssues, setAgentIssues] = useState<MyIssuesRowData[]>([])
  const [agentOpen, setAgentOpen] = useState<boolean>()
  const [seenSelectionCount, setSeenSelectionCount] = useState(selectedIssues.length)
  if (seenSelectionCount !== selectedIssues.length) {
    setSeenSelectionCount(selectedIssues.length)
    if (!selectedIssues.length) setOpen(false)
  }
  // ⌘K acts on the selection too: it lists issue actions for these rows first.
  useRegisterCommandContext(selectedIssues.length ? { kind: 'issues', source: 'selection', issues: selectedIssues.map(issue => ({ id: issue.id, identifier: issue.identifier, title: issue.title, version: issue.version })) } : undefined)
  const present = useExitPresence(open)
  if (!open && (pendingAction || labelGroup || labelQuery)) { setPendingAction(undefined); setLabelGroup(undefined); setLabelQuery('') }
  useFlowHotkeys({ Escape: onClear }, selectedIssues.length > 0 && !loading)
  if (!selectedIssues.length && !present) return null
  const count = selectedIssues.length
  // "Set estimate…" is listed only when a selected issue's team uses estimates (the host returns its scale).
  const availableActions = open && !pendingAction ? actions.filter(action => ((action.id !== 'archive' && action.id !== 'delete') || destructiveActions.includes(action.id)) && (action.id !== 'estimate' || Boolean(actionOptions?.('estimate')?.length))) : []
  const options = open && pendingAction ? actionOptions?.(pendingAction) ?? [] : []
  return <>
    {count > 0 && <div className={styles.bar} role="toolbar" aria-label={t(`${count} selected ${count === 1 ? 'issue' : 'issues'}`)} data-my-issues-bulk-bar="true" data-error={Boolean(error)}>
      <span className={styles.count}>{loading ? t('Updating...') : <><span className={styles.countNumber}>{count}</span>{' '}{t('selected')}</>}</span>
      <button className={styles.actionsButton} aria-label={t('Open command menu')} aria-expanded={open} disabled={loading} onClick={() => setOpen(true)}>{t('Actions')}<span className={styles.desktopShortcut} aria-hidden="true"><CommandIcon size={14}/></span><ChevronRight className={styles.phoneChevron} size={12}/></button>
      <button className={styles.iconButton} aria-label="Ask Flow" tabIndex={-1} disabled={loading} onClick={() => { setAgentIssues([...selectedIssues]); setAgentOpen(true); onAskFlow?.(selectedIssues) }}><AgentPointerIcon/></button>
      <button className={styles.clearButton} aria-label="Clear selected" disabled={loading} onClick={onClear}><X size={15}/></button>
      {error && <span className={styles.error} role="alert">{t(error)}</span>}
    </div>}
    <Dialog.Root open={open} onOpenChange={setOpen}><Dialog.Portal><Dialog.Overlay data-flow-motion="backdrop" className={styles.overlay}/><Dialog.Content inert={!open} aria-hidden={!open || undefined} data-flow-motion="dialog" className={styles.commandDialog} aria-describedby={undefined}>
      {present && <CommandPage open={open}>{open && <>
      <Dialog.Title className={styles.commandTitle}>{pendingAction === 'labels' && labelGroup ? labelGroup.name : pendingAction ? actions.find(action => action.id === pendingAction)?.label : count === 1 ? `${selectedIssues[0].identifier} · ${selectedIssues[0].title}` : `${count} selected issues`}</Dialog.Title>
      {pendingAction && <button type="button" className={styles.commandBack} aria-label="Back to actions" onClick={() => { if (labelGroup) { setLabelGroup(undefined); setLabelQuery('') } else setPendingAction(undefined) }}><ChevronLeft size={13}/>Back</button>}
      <Dialog.Close className={styles.commandClose} aria-label="Close command menu"><span>Backspace</span><kbd>⌫</kbd></Dialog.Close>
      <Command onKeyDown={event => { if (pendingAction !== 'assign' || event.metaKey || event.ctrlKey || event.altKey || !/^\d$/.test(event.key)) return; const index = options.findIndex((_option, position) => assigneeShortcut(position) === event.key); if (index >= 0) { event.preventDefault(); onAction('assign', selectedIssues, options[index].id); setOpen(false) } }} label={pendingAction ? `Search ${actions.find(action => action.id === pendingAction)?.label}` : 'Command menu'} className={styles.command} loop filter={pendingAction && ['assign','subscribers','removeSubscribers'].includes(pendingAction) ? (value, query) => { const person = directoryPerson(directory.users, value); return person ? Number(personMatchesQuery(person, query)) : Number(matchesSearch(query, [actionOptions?.(pendingAction)?.find(option => (option.id || 'none') === value)?.label ?? value], t)) } : undefined}>
        <div className={styles.commandInput}><Command.Input key={`${pendingAction ?? 'actions'}:${labelGroup?.id ?? ''}`} {...(pendingAction === 'labels' ? { value: labelQuery, onValueChange: setLabelQuery } : {})} aria-label={pendingAction ? `Search ${actions.find(action => action.id === pendingAction)?.label}` : 'Command menu'} placeholder={pendingAction === 'assign' ? 'Assign to…' : pendingAction === 'estimate' ? 'Set estimate to…' : pendingAction ? 'Search...' : 'Type a command...'} autoFocus/>{!pendingAction && <><span>Ask Flow</span><kbd>Tab</kbd></>}</div>
        <Command.List className={styles.commandList}><Command.Empty className={styles.commandEmpty}>No commands found</Command.Empty>{pendingAction === 'labels'
          ? <LabelCommandItems labels={options.map(option => ({ id: option.id, name: option.label, color: option.color, scope: option.scope, groupId: option.groupId, groupLabel: option.groupLabel, groupColor: option.groupColor }))} state={labelId => { const count = selectedIssues.filter(issue => issue.labels?.some(label => label.id === labelId)).length; return count > 0 && count === selectedIssues.length ? true : count > 0 ? 'mixed' : false }} query={labelQuery} groupId={labelGroup?.id} itemClassName={styles.commandItem} onOpenGroup={group => { setLabelGroup(group); setLabelQuery('') }} onToggle={labelId => { onAction('labels', selectedIssues, labelId); setOpen(false) }} onRemoveAll={() => { onAction('labels', selectedIssues, REMOVE_ALL_LABELS); setOpen(false) }}/>
          : pendingAction
          ? <>{options.map((option, position) => { const person = ['assign','subscribers','removeSubscribers'].includes(pendingAction) ? directoryPerson(directory.users, option.id) : undefined; return <PersonHover key={option.id || 'none'} person={person}><Command.Item value={option.id || 'none'} keywords={[option.label, ...translatedKeywords([option.label], t), ...(person ? [personSearchText(person)] : [])]} className={styles.commandItem} onSelect={() => { onAction(pendingAction, selectedIssues, option.id); setOpen(false) }}><span className={styles.optionLabel}>{['assign','subscribers','removeSubscribers'].includes(pendingAction) && (option.id ? <UserAvatar avatarUrl={option.avatarUrl ?? person?.avatarUrl} className={`avatar core-person-picker-avatar ${styles.optionAvatar}`} color={avatarColor(option.id)} name={option.label}/> : <NoAssigneeIcon size={16}/>)}{option.icon}{option.color && <i style={{ backgroundColor: option.color }}/>}<span>{option.label}</span></span>{pendingAction === 'assign' && assigneeShortcut(position) && <kbd>{assigneeShortcut(position)}</kbd>}</Command.Item></PersonHover> })}
            {pendingAction === 'assign' && viewerCanInvite() && <Command.Group heading="New user"><Command.Item value="Invite and assign…" keywords={['invite']} className={styles.commandItem} onSelect={() => { setOpen(false); openMemberInvite() }}><span className={styles.optionLabel}><FlowGlyph name="invitePlane" size={16} className={styles.inviteIcon}/><span>Invite and assign…</span></span></Command.Item></Command.Group>}</>
          : availableActions.map(action => <Command.Item key={action.id} value={action.label} keywords={translatedKeywords([action.label], t)} className={styles.commandItem} onSelect={() => { const options = actionOptions?.(action.id); if (options?.length) setPendingAction(action.id); else { onAction(action.id, selectedIssues); setOpen(false) } }}><span>{action.label}</span>{action.shortcut && <kbd>{action.shortcut}</kbd>}</Command.Item>)}</Command.List>
      </Command>
      </>}</CommandPage>}
    </Dialog.Content></Dialog.Portal></Dialog.Root>
    {count > 0 && agentOpen !== undefined && <Suspense fallback={null}>
      <AgentChatPanel issues={agentIssues} onClose={()=>{setAgentOpen(false);setAgentIssues([])}} open={agentOpen}/>
    </Suspense>}
  </>
}
