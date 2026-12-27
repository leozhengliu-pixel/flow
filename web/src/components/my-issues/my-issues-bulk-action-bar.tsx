import { useLabelPreview } from '@/lib/issue-label-choices'
import { memo, Suspense, useLayoutEffect, useMemo, useRef, useState, type KeyboardEventHandler, type ReactNode } from 'react'
import { NoAssigneeIcon } from '@/components/issue/issue-icons'
import { avatarColor } from '@/components/issue/avatar-color'
import { UserAvatar } from '@/components/ui/user-avatar'
import { useExitPresence } from '@/components/ui/motion'
import { useFlowHotkeys } from '@/components/ui/menu-shortcuts'
import { FlowGlyph } from '@/components/ui/menu-glyphs'
import { assigneeShortcut } from '@/lib/agent-members'
import { openMemberInvite, viewerCanInvite } from '@/lib/invite-navigation'
import * as Dialog from '@radix-ui/react-dialog'
import { Command, defaultFilter } from 'cmdk'
import { Virtuoso, type VirtuosoHandle } from 'react-virtuoso'
import { LabelCommandItems, REMOVE_ALL_LABELS, type LabelCommandSection } from '@/components/command/label-command-items'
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

type Choice = { key: string; value: string; score: (query: string) => number; select: () => void; render: () => ReactNode }
type Section = { heading?: string; items: Choice[] }

// cmdk sorts matching nodes in place. Clearing search restores each hidden run
// immediately before its next surviving sibling, leaving ranked matches in order.
function restoreChoices(sections: Section[], search: string, labels: boolean): Section[] {
  const [options, invite] = sections
  if (!labels && invite && !invite.items[0].score(search)) {
    // The hidden invite group precedes the matching ungrouped people.
    const split = options.items.findLastIndex(item => item.score(search)) + 1
    return [{ items: options.items.slice(split) }, invite, { items: options.items.slice(0, split) }]
  }
  const groups = sections.map(({ heading, items }) => {
    let start = 0
    const runs = items.flatMap((item, index) => {
      const score = item.score(search)
      if (!score) return []
      const run = { score, items: items.slice(start, index + 1) }
      start = index + 1
      return [run]
    }).sort((a, b) => b.score - a.score)
    return { heading, score: runs[0]?.score ?? Infinity, items: runs.flatMap(run => run.items).concat(items.slice(start)) }
  })
  return groups.sort((a, b) => b.score - a.score)
}

// Search and move through the complete command model. Only the visible options join the DOM.
function CommandWindow({ sections, query, input, windowed, label, shortcut, labels, filtered }: {
  sections: Section[]; query: string; input: ReactNode; windowed: boolean; label: string; shortcut: KeyboardEventHandler<HTMLDivElement>; labels: boolean; filtered: boolean
}) {
  const list = useRef<VirtuosoHandle>(null)
  const [scroller, setScroller] = useState<HTMLDivElement | null>(null)
  // An unfiltered action keeps the parent command marked until the first move.
  const [cursor, setCursor] = useState<{ query: string; value?: string; restore?: string }>({ query, value: filtered ? '' : undefined })
  if (cursor.query !== query) setCursor({ query, value: '', restore: query ? undefined : cursor.query })
  const rows = useMemo(() => {
    const source = cursor.restore ? restoreChoices(sections, cursor.restore, labels) : sections
    const groups = source.map(({ heading, items }) => {
      const matches = items.map(item => ({ item, score: query ? item.score(query) : 1 })).filter(match => match.score > 0)
      if (query) matches.sort((a, b) => b.score - a.score)
      return { heading, matches }
    }).filter(group => group.matches.length)
    if (query && labels) groups.sort((a, b) => b.matches[0].score - a.matches[0].score)
    return groups.flatMap(({ heading, matches }) => matches.map(({ item }, i) => ({ item, heading: i === 0 ? heading : undefined })))
  }, [cursor.restore, labels, query, sections])
  const first = rows[0]?.item.value
  const index = cursor.value === '' && first !== 'Remove all labels' && first !== 'none' ? 0 : rows.findIndex(row => row.item.key === cursor.value)
  if (cursor.query === query && cursor.value === '' && index === 0 && rows.length) setCursor({ ...cursor, value: rows[0].item.key })
  const move = (value: string) => setCursor({ ...cursor, value: rows.find(row => row.item.value === value)?.item.key })
  useLayoutEffect(() => {
    const input = scroller?.parentElement?.querySelector('input')
    if (!input || !scroller) return
    input.id = scroller.parentElement!.querySelector('label')!.htmlFor
    input.setAttribute('aria-controls', scroller.id)
    const active = Array.from(scroller.querySelectorAll<HTMLElement>('[cmdk-item]')).find(item => item.dataset.value === rows[index]?.item.value)
    if (active && index >= 0) input.setAttribute('aria-activedescendant', active.id)
    else input.removeAttribute('aria-activedescendant')
  })
  useLayoutEffect(() => { scroller?.scrollTo?.({ top: 0 }) }, [query, scroller])
  const keyDown: KeyboardEventHandler<HTMLDivElement> = event => {
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    shortcut(event)
    if (!rows.length || event.defaultPrevented) return
    const down = event.key === 'ArrowDown' || (event.ctrlKey && ['n', 'j'].includes(event.key))
    const up = event.key === 'ArrowUp' || (event.ctrlKey && ['p', 'k'].includes(event.key))
    if (event.key === 'Enter') { event.preventDefault(); rows[index]?.item.select(); return }
    if (!down && !up && !['Home', 'End'].includes(event.key)) return
    event.preventDefault()
    const next = event.key === 'Home' || (event.metaKey && up) ? 0 : event.key === 'End' || (event.metaKey && down) || (up && index < 0) ? rows.length - 1
      : (index + (down ? 1 : -1) + rows.length) % rows.length
    move(rows[next].item.value)
    if (windowed) list.current?.scrollIntoView({ index: next })
    else scroller?.querySelectorAll<HTMLElement>('[cmdk-item]')[next]?.scrollIntoView({ block: 'nearest' })
  }
  return <Command shouldFilter={false} label={label} className={styles.command} onKeyDown={keyDown} value={rows[index]?.item.value ?? ''} onValueChange={move}>
    {input}
    <Command.List ref={setScroller} className={styles.commandList}>
      {!rows.length ? <Command.Empty className={styles.commandEmpty}>No commands found</Command.Empty> :
        !windowed ? rows.map(row => <Command.Group key={row.item.key} forceMount className={labels ? 'label-command-group' : undefined} heading={row.heading}>{row.item.render()}</Command.Group>) :
        <Virtuoso ref={list} customScrollParent={scroller ?? undefined} data={rows} initialItemCount={Math.min(12, rows.length)}
          heightEstimates={rows.map(row => 46 + (row.heading ? labels ? 30 : 34 : 0))}
          computeItemKey={(_, row) => row.item.key} itemContent={(_, row) =>
            <Command.Group forceMount className={labels ? 'label-command-group' : undefined} heading={row.heading}>{row.item.render()}</Command.Group>}/>}
    </Command.List></Command>
}

// Keep the last command page during the fade without mounting and focusing the root list again.
const CommandPage = memo(function CommandPage({ children }: { open: boolean; children: ReactNode }) {
  return children
}, (_, next) => !next.open)

export function MyIssuesBulkActionBar({ selectedIssues, loading = false, error, actionOptions, onAction, onAskFlow, onClear, destructiveActions = [] }: MyIssuesBulkActionBarProps) {
  selectedIssues = [...new Map(selectedIssues.map(row => [row.id, row])).values()]
  const directory = usePeopleDirectory()
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const preview = useLabelPreview(undefined, open)
  const [pendingAction, setPendingAction] = useState<MyIssuesBulkAction>()
  const commandInput = useRef<HTMLInputElement>(null)
  // Label commands clear the parent search. Other command pages inherit it.
  const [filtered, setFiltered] = useState(false)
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
  useRegisterCommandContext(selectedIssues.length ? { kind: 'issues', source: 'selection', issues: selectedIssues.map(issue => ({ id: issue.id, identifier: issue.identifier, title: issue.title, version: issue.version, labels: issue.labels, teamId: issue.teamId })) } : undefined)
  const present = useExitPresence(open)
  if (!open && (pendingAction || labelGroup || labelQuery)) { setPendingAction(undefined); setLabelGroup(undefined); setLabelQuery('') }
  useFlowHotkeys({ Escape: onClear }, selectedIssues.length > 0 && !loading)
  if (!selectedIssues.length && !present) return null
  const count = selectedIssues.length
  // "Set estimate…" is listed only when a selected issue's team uses estimates (the host returns its scale).
  const availableActions = open && !pendingAction ? actions.filter(action => ((action.id !== 'archive' && action.id !== 'delete') || destructiveActions.includes(action.id)) && (action.id !== 'estimate' || Boolean(actionOptions?.('estimate')?.length))) : []
  const options = open && pendingAction ? actionOptions?.(pendingAction) ?? [] : []
  const windowed = options.length >= 80
  const people = pendingAction && ['assign', 'subscribers', 'removeSubscribers'].includes(pendingAction)
  const title = pendingAction ? `Search ${actions.find(action => action.id === pendingAction)?.label}` : 'Command menu'
  const shortcut: KeyboardEventHandler<HTMLDivElement> = event => { if (pendingAction !== 'assign' || event.metaKey || event.ctrlKey || event.altKey || !/^\d$/.test(event.key)) return; const index = options.findIndex((_option, position) => assigneeShortcut(position) === event.key); if (index >= 0) { event.preventDefault(); onAction('assign', selectedIssues, options[index].id); setOpen(false) } }
  const input = <div className={styles.commandInput}>{pendingAction
    ? <input cmdk-input="" role="combobox" aria-expanded="true" autoComplete="off" value={labelQuery} onChange={event => setLabelQuery(event.target.value)} aria-label={title} placeholder={pendingAction === 'assign' ? 'Assign to…' : pendingAction === 'estimate' ? 'Set estimate to…' : 'Search...'} autoFocus/>
    : <><Command.Input ref={commandInput} aria-label={title} placeholder="Type a command..." autoFocus/><span>Ask Flow</span><kbd>Tab</kbd></>}</div>
  const personScore = (value: string, name: string, q: string) => {
    const person = directoryPerson(directory.users, value)
    return Number(person ? personMatchesQuery(person, q) : matchesSearch(q, [name], t))
  }
  const renderWindow = (groups: LabelCommandSection[], first: Choice[] = []) => {
    const sections: Section[] = groups.map(({ heading, items }) => ({ heading, items: items.map(item => {
      const { value = '', keywords, onSelect } = item.props
      return { key: String(item.key), value, score: q => people ? personScore(value, value, q) : defaultFilter(value, q, keywords), select: () => onSelect?.(value), render: () => item }
    }) }))
    if (first.length) sections.unshift({ items: first })
    return <CommandWindow key={labelGroup?.id} sections={sections} query={labelQuery} windowed={windowed} label={title} input={input} shortcut={shortcut} filtered={filtered} labels={pendingAction === 'labels'}/>
  }
  const labelItems = pendingAction === 'labels' && <LabelCommandItems renderSections={renderWindow} labels={options.map(option => ({ id: option.id, name: option.label, color: option.color, scope: option.scope, groupId: option.groupId, groupLabel: option.groupLabel, groupColor: option.groupColor }))} state={labelId => { const count = selectedIssues.filter(issue => preview(issue).some(label => label.id === labelId)).length; return count > 0 && count === selectedIssues.length ? true : count > 0 ? 'mixed' : false }} query={labelQuery} groupId={labelGroup?.id} itemClassName={styles.commandItem} onOpenGroup={group => { setLabelGroup(group); setLabelQuery('') }} onToggle={labelId => { onAction('labels', selectedIssues, labelId); setOpen(false) }} onRemoveAll={() => { onAction('labels', selectedIssues, REMOVE_ALL_LABELS); setOpen(false) }}/>
  const select = (option: MyIssuesBulkActionOption) => { if (pendingAction) onAction(pendingAction, selectedIssues, option.id); setOpen(false) }
  const renderOption = (option: MyIssuesBulkActionOption, position: number) => {
    const person = people ? directoryPerson(directory.users, option.id) : undefined
    return <PersonHover key={option.id || 'none'} person={person}><Command.Item value={option.id || 'none'} keywords={[option.label, ...translatedKeywords([option.label], t), ...(person ? [personSearchText(person)] : [])]} className={styles.commandItem} onSelect={() => select(option)}><span className={styles.optionLabel}>{people && (option.id ? <UserAvatar avatarUrl={option.avatarUrl ?? person?.avatarUrl} className={`avatar core-person-picker-avatar ${styles.optionAvatar}`} color={avatarColor(option.id)} name={option.label}/> : <NoAssigneeIcon size={16}/>)}{option.icon}{option.color && <i style={{ backgroundColor: option.color }}/>}<span>{option.label}</span></span>{pendingAction === 'assign' && assigneeShortcut(position) && <kbd>{assigneeShortcut(position)}</kbd>}</Command.Item></PersonHover>
  }
  const invite = open && pendingAction === 'assign' && viewerCanInvite() && <Command.Item value="Invite and assign…" keywords={['invite']} className={styles.commandItem} onSelect={() => { setOpen(false); openMemberInvite() }}><span className={styles.optionLabel}><FlowGlyph name="invitePlane" size={16} className={styles.inviteIcon}/><span>Invite and assign…</span></span></Command.Item>
  const choices: Choice[] = pendingAction && pendingAction !== 'labels' ? options.map((option, i) => ({
    key: option.id || 'none', value: option.id || 'none', select: () => select(option), render: () => renderOption(option, i),
    score: q => people ? personScore(option.id, option.label, q) : defaultFilter(option.id || 'none', q, [option.label, ...translatedKeywords([option.label], t)]),
  })) : []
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
      {pendingAction && <button type="button" className={styles.commandBack} aria-label="Back to actions" onClick={() => { if (labelGroup) { setLabelGroup(undefined); setLabelQuery('') } else { setPendingAction(undefined); setLabelQuery('') } }}><ChevronLeft size={13}/>Back</button>}
      <Dialog.Close className={styles.commandClose} aria-label="Close command menu"><span>Backspace</span><kbd>⌫</kbd></Dialog.Close>
      {pendingAction ? pendingAction === 'labels' ? labelItems : renderWindow(invite ? [{ heading: 'New user', items: [invite] }] : [], choices)
        : <Command label={title} className={styles.command} loop>
          {input}
          <Command.List className={styles.commandList}><Command.Empty className={styles.commandEmpty}>No commands found</Command.Empty>{availableActions.map(action => <Command.Item key={action.id} value={action.label} keywords={translatedKeywords([action.label], t)} className={styles.commandItem} onSelect={() => { const options = actionOptions?.(action.id); if (options?.length) {
              const search = commandInput.current?.value ?? ''
              setFiltered(Boolean(search))
              setLabelQuery(action.id === 'labels' ? '' : search)
              setPendingAction(action.id)
            } else { onAction(action.id, selectedIssues); setOpen(false) } }}><span>{action.label}</span>{action.shortcut && <kbd>{action.shortcut}</kbd>}</Command.Item>)}</Command.List>
        </Command>}
      </>}</CommandPage>}
    </Dialog.Content></Dialog.Portal></Dialog.Root>
    {count > 0 && agentOpen !== undefined && <Suspense fallback={null}>
      <AgentChatPanel issues={agentIssues} onClose={()=>{setAgentOpen(false);setAgentIssues([])}} open={agentOpen}/>
    </Suspense>}
  </>
}
