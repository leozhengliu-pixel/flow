import { useDepsSnapshot } from '@/hooks/use-deps-snapshot'
import { subscriberChoice } from '@/lib/labels'
import { useSubscriberPreview } from '@/lib/issue-label-choices'
import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import * as ContextMenu from '@radix-ui/react-context-menu'
import { useNavigate } from 'react-router-dom'
import { toast } from '@/lib/toast'
import { confirmAction } from '@/components/ui/action-dialog-service'
import { issueEditRefusals } from '@/lib/issue-edit-access'
import { createIssue, createIssueLink, createIssueReminder, createRelation, deleteRelation, fetchIssueRecord } from '@/lib/api'
import { settingsPath } from '@/lib/app-routes'
import { enabledCodingTools, renderCodingPrompt } from '@/lib/coding-tools'
import { findFavorite, toggleFavoriteFor } from '@/lib/favorites'
import { configuredIssueBranch, issueWorkPrompt, startIssueForWork } from '@/lib/issue-work-actions'
import { estimateLabel, estimateValues } from '@/lib/estimates'
import { EstimateIcon, EstimateValueIcon } from '@/components/issue/estimate-icon'
import { usePropertyCommand } from '@/components/property/use-property-command'
import { StatusIcon, TeamIcon } from '@/components/issue/issue-icons'
import { issueMoveTeams } from '@/lib/issue-team-move'
import { takeQueuedShortcut } from '@/components/ui/menu-shortcuts'
import { useI18n } from '@/i18n/i18n'
import { useIssueCandidates } from '@/components/issue/use-issue-candidates'
import { useIssuesById, useLinkedIssue } from '@/components/issue/use-issues-by-id'
import type { BootstrapData, Issue, IssueRelation, IssueRelationType, IssueUpdateInput } from '@/types/flow'
import type { MyIssuesCreateContext, MyIssuesRowData } from './my-issues-list'
import { RowDirectoryContext, rowDirectory, RowLabelsContext, useRowLabels, IssueEstimateContext, useEstimateResolver, IssueRowActionContext, useIssueRowActions, useTeamEstimateSettings, type IssueRowActionContextValue } from './use-issue-row-actions'
import styles from './my-issues-list.module.css'
import { ContextMenuIcon } from './context-menu-icon'
import { SubmenuChevron } from '@/components/ui/submenu-chevron'
import { useDesktopLayout } from '@/hooks/use-desktop-layout'
import { FlowCodingToolsIcon } from '@/components/issue/flow-header-icons'
import { MenuSubmenu } from '@/components/ui/menu-submenu'
import '@/components/issue/issue-team-picker.css'

export function IssueRowActionsProvider({ value, children }: { value: IssueRowActionContextValue; children: ReactNode }) {
  const { users, states, labels: issueLabels, cycles, projects, viewerRole, workspaceSettings } = value.data
  const directory = useDepsSnapshot([users, states, issueLabels, cycles, projects, viewerRole, workspaceSettings?.preventGuestAgents],
    () => rowDirectory(value.data))
  const estimates = useEstimateResolver(value.data.teamSettings)
  const labels = useRowLabels(value.data)
  return <IssueRowActionContext.Provider value={value}>
    <IssueEstimateContext.Provider value={estimates}>
      <RowLabelsContext.Provider value={labels}>
        <RowDirectoryContext.Provider value={directory}>{children}</RowDirectoryContext.Provider>
      </RowLabelsContext.Provider>
    </IssueEstimateContext.Provider>
  </IssueRowActionContext.Provider>
}

type MarkAs = { id: string; label: string; shortcut?: string; relation?: IssueRelationType }
const MARK_AS: MarkAs[] = [
  { id: 'parentOf', label: 'Parent of…' },
  { id: 'subIssueOf', label: 'Sub-issue of…', shortcut: '⌘ ⇧ P' },
  { id: 'related', label: 'Related to…', shortcut: 'M R', relation: 'related' },
  { id: 'blockedBy', label: 'Blocked by…', shortcut: 'M B', relation: 'blocked_by' },
  { id: 'blocking', label: 'Blocking…', shortcut: 'M X', relation: 'blocks' },
  { id: 'duplicate', label: 'Duplicate of…', shortcut: 'M M', relation: 'duplicate' },
]

const RELATION_LABEL: Record<IssueRelationType, string> = { blocked_by: 'Blocked by', blocks: 'Blocking', related: 'Related to', duplicate: 'Duplicate of', parent_of: 'Parent of', sub_issue_of: 'Sub-issue of' } as Record<IssueRelationType, string>
const INVERSE_LABEL: Partial<Record<IssueRelationType, string>> = { blocked_by: 'Blocking', blocks: 'Blocked by', related: 'Related to', duplicate: 'Duplicated by' }

function useRowHelpers(row: MyIssuesRowData) {
  const context = useIssueRowActions()!
  const { data } = context
  const issue = context.issuesById?.get(row.id) ?? data.issues.find(item => item.id === row.id)
  const update = (input: IssueUpdateInput, message?: string, issueId = row.id) => context.onUpdateIssue(issueId, input).then(() => { if (message) toast.success(message) }).catch(error => toast.error(error instanceof Error ? error.message : 'Could not update issue'))
  return { context, data, issue, update }
}

/** Estimate item, shown between Project and Cycle when the row's team uses estimates. */
export function IssueRowEstimateItem({ row }: { row: MyIssuesRowData }) {
  const context = useIssueRowActions()
  const settings = useTeamEstimateSettings()(row.teamId)
  if (!context) return null
  const values = estimateValues(settings)
  if (!values.length) return null
  const type = settings?.estimateType ?? 'notUsed'
  const current = row.estimate
  const update = (estimate: number) => void context.onUpdateIssue(row.id, { estimate }).catch(() => toast.error('Could not update issue'))
  return <Sub label="Estimate" shortcut="⇧ E">
    <Item label="No estimate" icon={<EstimateIcon none/>} checked={current === undefined || current === null || current < 0} onSelect={() => update(-1)}/>
    {values.map(value => <Item key={value} label={estimateLabel(value, type)} icon={<EstimateValueIcon value={value}/>} checked={current === value} onSelect={() => update(value)}/>)}
  </Sub>
}

/** "More properties" submenu: team, milestone and links. */
export function IssueRowMoreProperties({ row }: { row: MyIssuesRowData }) {
  const context = useIssueRowActions()
  if (!context) return null
  return <MoreProperties row={row}/>
}

function MoreProperties({ row }: { row: MyIssuesRowData }) {
  const { data, update } = useRowHelpers(row)
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [teamOpen, setTeamOpen] = useState(false)
  const shortcutPending = useRef(false)
  useEffect(() => {
    shortcutPending.current ||= takeQueuedShortcut() === '⌘ ⇧ M'
    if (!shortcutPending.current) return
    const frame = requestAnimationFrame(() => setOpen(true))
    return () => cancelAnimationFrame(frame)
  }, [])
  useEffect(() => {
    if (!open || !shortcutPending.current) return
    const frame = requestAnimationFrame(() => { shortcutPending.current = false; setTeamOpen(true) })
    return () => cancelAnimationFrame(frame)
  }, [open])
  const milestones = row.project ? data.projects.find(project => project.id === row.project!.id)?.milestones ?? [] : []
  return <Sub label="More properties" open={open} onOpenChange={setOpen}>
    <Sub label="Team" shortcut="⌘ ⇧ M" disabled={data.viewerRole === 'guest'} open={teamOpen} onOpenChange={setTeamOpen} issueSearch><RowTeamChoices data={data} teamId={row.teamId} onSelect={teamId => {
      if (teamId !== row.teamId) void update({ teamId }, t('Moved to {name}').replace('{name}', () => data.teams.find(team => team.id === teamId)!.name))
    }}/></Sub>
    {milestones.length > 0 && <Sub label="Milestone">{[{ id: '', name: 'No milestone' }, ...milestones].map(milestone => <Item key={milestone.id || 'none'} label={milestone.name} checked={(row.projectMilestoneId ?? '') === milestone.id} onSelect={() => void update({ projectMilestoneId: milestone.id })}/>)}</Sub>}
    <Sub label="Add link…" shortcut="Ctrl L" issueSearch><AddLink issueId={row.id}/></Sub>
  </Sub>
}

function RowTeamChoices({ data, teamId, onSelect }: { data: BootstrapData; teamId?: string; onSelect: (id: string) => void }) {
  const { t } = useI18n()
  const options = issueMoveTeams(data).map(({ team, path }) => ({ id: team.id, label: `${path} ${team.key}`, team }))
  const { inputRef, ...command } = usePropertyCommand({ open: true, options, selectedIds: [teamId ?? ''], closeOnSelect: false, onOpenChange: () => undefined, onSelect: option => {
    document.querySelector<HTMLElement>(`[data-team-choice="${option.id}"]`)?.click()
  } })
  return <div className="issue-row-team-choices">
    <h3 className="sr-only">{t('Showing all items')}</h3>
    <div className={command.query ? 'property-command-search' : 'issue-team-filter'}><input ref={inputRef} aria-label={t('Move to team…')} placeholder={t('Move to team…')} value={command.query} onChange={event => command.onQueryChange(event.target.value)} onKeyDown={event => { if (event.key !== 'Escape') { event.stopPropagation(); command.onKeyDown(event) } }}/></div>
    {command.filteredOptions.map(option => <ContextMenu.Item key={option.id} data-team-choice={option.id} className={styles.submenuItem} onSelect={() => onSelect(option.id)}><TeamIcon team={option.team}/><span data-i18n-ignore>{option.label}</span>{teamId === option.id && <span aria-label={t('Current')}>✓</span>}</ContextMenu.Item>)}
    {!command.filteredOptions.length && <div className={styles.issueEmpty}>{t('No results')}</div>}
  </div>
}

/** Everything after the property items: create related, mark as, copy, open in, subscribe, remind and delete. */
export function IssueRowActionGroups({ row, onDelete }: { row: MyIssuesRowData; onDelete?: () => void }) {
  const context = useIssueRowActions()
  if (!context) return null
  return <ActionGroups row={row} onDelete={onDelete}/>
}

function ActionGroups({ row, onDelete }: { row: MyIssuesRowData; onDelete?: () => void }) {
  const { context, data, issue: cached, update } = useRowHelpers(row)
  // A fully hydrated local issue list can still contain summary records.
  const needsIssueRecord = cached?.isSummary || (!cached && data.issueCollectionPaged)
  const issue = useLinkedIssue(needsIssueRecord ? row.id : undefined, data, true) ?? cached
  const { t } = useI18n()
  const viewerId = data.viewer.id
  const subscribers = useSubscriberPreview(row.id)
  const subscribed = Boolean(issue && subscribers(issue).includes(viewerId))
  const favorite = Boolean(findFavorite(data.favorites, viewerId, 'issue', row.id))
  const url = `${location.origin}${row.href ?? `/${data.workspace.urlKey}/issue/${row.identifier}`}`
  const settings = data.userSettings?.[viewerId]
  const tools = enabledCodingTools(settings)
  const branch = issue ? configuredIssueBranch(issue, data) : `${row.identifier.toLowerCase()}-${row.title.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-|-$/g, '').slice(0, 50)}`
  const prompt = () => issue ? issueWorkPrompt(issue, data, url) : renderCodingPrompt(settings?.codingPromptTemplate, { identifier: row.identifier, title: row.title, description: row.description, branchName: branch, url }, { omitBranchName: data.workspaceSettings?.featureFlags?.['suggest-branch-name'] === false })
  const startWork = (kind: 'branch' | 'prompt') => {
    if (issue) void startIssueForWork(kind, issue, data, input => context.onUpdateIssue(row.id, input))
  }
  const copy = async (text: string, message?: string, kind?: 'branch' | 'prompt') => {
    try { await navigator.clipboard.writeText(text) }
    catch { if (message) toast.error('Could not copy'); return }
    if (message) toast.success(message)
    if (kind) startWork(kind)
  }
  const copyLink = () => {
    const html = `<a href="${url}">${row.identifier} ${row.title.replace(/</g, '&lt;')}</a>`
    const item = typeof ClipboardItem === 'undefined' ? undefined : new ClipboardItem({ 'text/html': new Blob([html], { type: 'text/html' }), 'text/plain': new Blob([`${row.identifier} ${row.title}`], { type: 'text/plain' }) })
    void (item ? navigator.clipboard.write([item]) : navigator.clipboard.writeText(url)).then(() => toast.success('Link copied')).catch(() => toast.error('Could not copy'))
  }
  const remind = (at: Date) => void createIssueReminder(row.id, at.toISOString()).then(() => toast.success('Reminder set')).catch(() => toast.error('Could not set reminder'))
  const at = (days: number, hour = 9) => { const date = new Date(); date.setDate(date.getDate() + days); date.setHours(hour, 0, 0, 0); return date }
  const nextMonday = () => { const date = at(((8 - new Date().getDay()) % 7) || 7); return date }
  const resolveIssue = () => issue && !issue.isSummary ? Promise.resolve(issue) : fetchIssueRecord(row.id, undefined, data.workspace.urlKey)
  const makeCopy = () => void resolveIssue().then(issue => createIssue({ title: `${issue.title} (copy)`, description: issue.description, teamId: issue.team.id, stateId: issue.state.id, priority: issue.priority, estimate: issue.estimate, assigneeId: issue.assignee?.id, projectId: issue.project?.id, projectMilestoneId: issue.projectMilestoneId, cycleId: issue.cycleId, dueDate: issue.dueDate, labelIds: issue.labels.map(label => label.id), parentId: issue.parentId }))
    .then(created => { toast.success(`Created ${created.identifier}`); context.onOpenIssue?.(created) }).catch(() => toast.error('Could not copy issue'))
  const createRelated = (extra: MyIssuesCreateContext) => context.onCreateIssue?.({ teamId: row.teamId, ...extra })
  const markAs = (mark: MarkAs, target: Issue) => {
    if (mark.id === 'parentOf') return void update({ parentId: row.id }, `${target.identifier} is now a sub-issue`, target.id)
    if (mark.id === 'subIssueOf') return void update({ parentId: target.id }, `Sub-issue of ${target.identifier}`)
    void createRelation(row.id, mark.relation!, target.id).then(() => toast.success(`${mark.label.replace('…', '')} ${target.identifier}`)).catch(() => toast.error('Could not add relation'))
  }
  const relations = (issue?.relations ?? []).filter(relation => relation.issueId === row.id || relation.relatedIssueId === row.id)
  const relatedIssueId = (relation: IssueRelation) => relation.issueId === row.id ? relation.relatedIssueId : relation.issueId
  const relatives = useIssuesById([row.parentId, ...relations.map(relatedIssueId)], data)
  const parent = relatives.get(row.parentId ?? '')
  const removeRelation = (relation: IssueRelation) => void deleteRelation(relation.issueId, relation.id).then(() => toast.success('Relation removed')).catch(error => toast.error('Could not remove relation', { description: error instanceof Error ? error.message : undefined }))
  // The parent belongs to the sub-issue: no removal where editing that one is certain to be refused.
  const editRefused = issueEditRefusals(data)
  const removableRelations = relations.filter(relation => {
    if (relation.type !== 'parent_of' && relation.type !== 'sub_issue_of') return true
    const childId = relation.type === 'parent_of' ? relation.relatedIssueId : relation.issueId
    const child = childId === row.id ? issue : relatives.get(childId)
    return !child || !editRefused(child)
  })
  const relationName = (relation: IssueRelation) => {
    const outgoing = relation.issueId === row.id
    const other = relatives.get(relatedIssueId(relation))
    return `${(outgoing ? RELATION_LABEL[relation.type] : INVERSE_LABEL[relation.type]) ?? 'Related to'} ${other?.identifier ?? ''}`.trim()
  }
  const remove = onDelete ?? (context.onDeleteIssues ? () => void context.onDeleteIssues!([row.id]).catch(() => toast.error('Could not delete issue')) : undefined)
  const moveTeams = issueMoveTeams(data).map(item => item.team).filter(team => team.id !== row.teamId)
  const onConvertIssue = context.onConvertIssue
  const convert = onConvertIssue ? (kind: 'project' | 'template') => {
    const runConvert = () => void resolveIssue().then(target => onConvertIssue(target, kind)).catch(error => toast.error(error instanceof Error ? error.message : 'Could not convert issue'))
    if (kind === 'project') {
      void confirmAction(`Convert ${row.identifier} to a project?`, { description: 'The original issue will be deleted.', confirmLabel: 'Convert' }).then(confirmed => {
        if (confirmed) runConvert()
      })
      return
    }
    runConvert()
  } : undefined
  const bodyPending = Boolean(needsIssueRecord && (!issue || issue.isSummary))

  return <>
    <Separator/>
    {context.onCreateIssue && <Sub label="Create related">
      <Item label="Issue…" onSelect={() => createRelated({ related: { issueId: row.id, kind: 'related' } })}/>
      <Item label="Sub-issue…" shortcut="⌘ ⇧ O" onSelect={() => createRelated({ parentId: row.id })}/>
      <Item label="Parent issue…" onSelect={() => createRelated({ related: { issueId: row.id, kind: 'parent' } })}/>
      <Item label="Blocked issue…" onSelect={() => createRelated({ related: { issueId: row.id, kind: 'blocked' } })}/>
      <Item label="Blocking issue…" onSelect={() => createRelated({ related: { issueId: row.id, kind: 'blocking' } })}/>
    </Sub>}
    <Sub label="Mark as">{MARK_AS.map(mark => <Sub key={mark.id} label={mark.label} shortcut={mark.shortcut} issueSearch><IssueSearch data={data} exclude={row.id} onPick={target => markAs(mark, target)}/></Sub>)}</Sub>
    {(parent || row.parentId || removableRelations.length > 0) && <Sub label="Remove">
      {row.parentId && <Item label={`Parent issue${parent ? ` ${parent.identifier}` : ''}`} onSelect={() => void update({ parentId: '' }, 'Parent removed')}/>}
      {removableRelations.map(relation => <Item key={relation.id} label={relationName(relation)} onSelect={() => removeRelation(relation)}/>)}
    </Sub>}
    <Separator/>
    <Sub label="Copy">
      <Item label="Copy ID" shortcut="⌘ ." onSelect={() => copy(row.identifier, 'ID copied')}/>
      <Item label="Copy URL" shortcut="⌘ ⇧ ," onSelect={() => copy(url, 'URL copied')}/>
      <Item label="Copy title" shortcut="⌘ ⇧ '" onSelect={() => copy(row.title, 'Title copied')}/>
      <Item label="Copy title as link" shortcut="⌘ C" onSelect={copyLink}/>
      <Item label="Copy issue as Markdown" disabled={bodyPending} onSelect={() => copy(`# [${row.identifier} ${row.title}](${url})\n\n${issue?.description ?? row.description ?? ''}`.trim(), 'Copied as Markdown')}/>
      <Item label="Copy git branch name" shortcut="⌘ ⇧ ." onSelect={() => copy(branch, 'Branch name copied', 'branch')}/>
      <Item label="Copy as prompt" shortcut="⌘ ⌥ P" disabled={bodyPending} onSelect={() => copy(prompt(), 'Prompt copied', 'prompt')}/>
    </Sub>
    {convert && <Sub label="Convert to">
      <Item label="Project…" onSelect={() => convert('project')}/>
      <Item label="Template…" onSelect={() => convert('template')}/>
    </Sub>}
    <Item top label="Make a copy…" onSelect={() => makeCopy()}/>
    {moveTeams.length > 0 && <Sub label="Move">
      <Sub label="Team" shortcut="⌘ ⇧ M" issueSearch><RowTeamChoices data={data} teamId={row.teamId} onSelect={teamId => {
        if (teamId !== row.teamId) void update({ teamId }, t('Moved to {name}').replace('{name}', () => data.teams.find(team => team.id === teamId)!.name))
      }}/></Sub>
    </Sub>}
    <Sub label="Open in">
      {tools.map(tool => <Item key={tool.id} label={tool.name} disabled={bodyPending} onSelect={() => {
        const text = prompt(), link = tool.link(text, settings ?? {})
        if (!link) return void toast.error(`${tool.name} is not configured`)
        window.open(link, /^https?:/i.test(link) ? '_blank' : '_self', 'noopener')
        void copy(text, undefined, 'prompt')
      }}/>)}
      <ConfigureCodingToolsItem path={`${settingsPath(data.workspace.urlKey, 'code-and-reviews')}/coding-tools`}/>
    </Sub>
    <Separator/>
    <Item top label={favorite ? 'Unfavorite' : 'Favorite'} shortcut="⌥ F" onSelect={() => void toggleFavoriteFor(data, 'issue', row.id, !favorite, favorite)}/>
    <Item top label={subscribed ? 'Unsubscribe' : 'Subscribe'} shortcut="⇧ S" onSelect={() => issue && void update(subscriberChoice(viewerId, !subscribed), subscribed ? 'Unsubscribed' : 'Subscribed')}/>
    <Sub label="Remind me" shortcut="⇧ H">
      <Item label="An hour from now" onSelect={() => remind(new Date(Date.now() + 3600_000))}/>
      <Item label="Tomorrow" onSelect={() => remind(at(1))}/>
      <Item label="Next week" onSelect={() => remind(nextMonday())}/>
      <Item label="A month from now" onSelect={() => { const date = at(0); date.setMonth(date.getMonth() + 1); remind(date) }}/>
    </Sub>
    {remove && <><Separator/><Item top label="Delete" shortcut="⌘ ⌫" onSelect={remove}/></>}
  </>
}

/** Mounted only while the "Open in" submenu is open, so the menu itself does not need a router. */
function ConfigureCodingToolsItem({ path }: { path: string }) {
  const navigate = useNavigate()
  return <Item label="Configure coding tools…" icon={<FlowCodingToolsIcon/>} onSelect={() => navigate(path)}/>
}

function AddLink({ issueId }: { issueId: string }) {
  const [url, setUrl] = useState('')
  const valid = /^https?:\/\/\S+$/i.test(url.trim())
  const save = () => {
    if (!valid) { toast.error('Enter a link starting with http:// or https://'); return }
    void createIssueLink(issueId, { url: url.trim() }).then(() => { toast.success('Link added'); setUrl('') }).catch(() => toast.error('Could not add link'))
  }
  return <div onKeyDown={event => { event.stopPropagation(); if (event.key === 'Enter') { event.preventDefault(); save() } }}>
    <div className={styles.issueSearch}><input autoFocus aria-label="Link URL" placeholder="Paste a link…" value={url} onChange={event => setUrl(event.target.value)}/></div>
  </div>
}

function Separator() {
  return <ContextMenu.Separator className={styles.menuSeparator}/>
}

function Item({ label, icon, shortcut, checked, disabled, top = false, onSelect }: { label: string; icon?: ReactNode; shortcut?: string; checked?: boolean; disabled?: boolean; top?: boolean; onSelect: () => void }) {
  return <ContextMenu.Item className={top ? styles.menuItem : styles.submenuItem} disabled={disabled} onSelect={onSelect}>{top ? <ContextMenuIcon label={label}/> : icon}<span>{label}</span>{checked ? <span aria-label="Selected">✓</span> : shortcut ? <kbd>{shortcut}</kbd> : null}</ContextMenu.Item>
}

function Sub({ label, shortcut, issueSearch = false, children, disabled, open, onOpenChange }: { label: string; shortcut?: string; issueSearch?: boolean; children: ReactNode; disabled?: boolean; open?: boolean; onOpenChange?: (open: boolean) => void }) {
  const desktop = useDesktopLayout()
  const { t } = useI18n()
  return <MenuSubmenu label={t(label)} open={open} onOpenChange={onOpenChange} triggerProps={{ className: styles.menuItem, disabled, title: disabled ? t('Guests cannot move issues to another team') : undefined }} trigger={<><ContextMenuIcon label={label}/><span>{t(label)}</span>{shortcut && <kbd>{shortcut}</kbd>}<span className={styles.menuChevron} aria-hidden="true"><SubmenuChevron/></span></>} contentProps={{ 'data-flow-motion': 'floating', className: issueSearch ? `${styles.contextSubmenu} ${styles.issueSubmenu}` : styles.contextSubmenu, sideOffset: desktop ? 4.5 : 3, alignOffset: desktop ? -6.5 : -5 }}>{issueSearch ? children : <div className={styles.contextMenuList}>{children}</div>}</MenuSubmenu>
}

function IssueSearch({ data, exclude, onPick }: { data: BootstrapData; exclude: string; onPick: (issue: Issue) => void }) {
  const [open, setOpen] = useState(true)
  const [query, setQuery] = useState('')
  const candidates = useIssueCandidates(data, open, query)
  const options = useMemo(() => candidates.filter(item => item.id !== exclude).map(item => ({ id: item.id, label: `${item.identifier} ${item.title}` })), [candidates, exclude])
  const { inputRef: commandInputRef, ...command } = usePropertyCommand({ open, options, onOpenChange: setOpen, closeOnSelect: false, onSelect: option => { const target = candidates.find(item => item.id === option.id); if (target) onPick(target) } })
  return <div onKeyDown={event => { event.stopPropagation(); command.onKeyDown(event) }}>
    <div className={styles.issueSearch}><input ref={commandInputRef} aria-label="Search issues" placeholder="Search issues…" value={command.query} onChange={event => { command.onQueryChange(event.target.value); setQuery(event.target.value) }}/></div>
    <div className={styles.issueResults}>
      {command.filteredOptions.slice(0, 8).map(option => { const target = candidates.find(item => item.id === option.id); return <ContextMenu.Item key={option.id} className={styles.submenuItem} onSelect={() => command.choose(option)}>{target && <StatusIcon state={target.state} size={14}/>}<span className={styles.issueIdentifier} data-i18n-ignore>{target?.identifier}</span><span data-i18n-ignore>{target?.title}</span></ContextMenu.Item> })}
      {!command.filteredOptions.length && <div className={styles.issueEmpty}>No matching issues</div>}
    </div>
  </div>
}
