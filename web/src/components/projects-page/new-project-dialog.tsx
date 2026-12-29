import { isBuiltInProjectStatus } from '@/lib/project-status'
import { useCallback, useEffect, useRef, useState, type FormEvent, type KeyboardEvent, type ReactNode } from 'react'
import { CalendarPlus, Flag, LayoutTemplate, X } from 'lucide-react'
import { PlusIcon } from './projects-page-icons'
import { PropertyMenu, type PropertyOption } from '@/components/property/property-menu'
import { ProjectTeamsPicker } from './project-teams-picker'
import { ViewGlyph, ViewIconPicker } from '@/components/views/view-icon-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import { CalendarIcon, LabelIcon, MembersIcon, PriorityIcon } from '@/components/issue/issue-icons'
import { MilestoneProgressIcon } from '@/components/issue/milestone-progress-icon'
import { PersonHoverPreview, PersonPicker } from '@/components/issue/core-property-pickers'
import { ProjectDependencyPicker, type ProjectDependencyPreviewData, type ProjectDependencyValue } from './project-dependency-picker'
import { ProjectStatusGlyph } from './project-property-picker'
import { ProjectDatePicker } from './project-target-date-picker'
import { formatProjectPropertyDate } from '@/components/project-detail/project-detail-helpers'
import { useI18n } from '@/i18n/i18n'
import { MentionTextField } from '@/components/editor/mention-text-field'
import { SyncedMentionField } from '@/components/ui/synced-mention-field'
import { viewerCanEditInitiatives } from '@/lib/initiative-permission'
import { markdownPlainText } from '@/lib/markdown-plain-text'
import type { PersonalAgentSkill, ProjectDependencyRelationInput } from '@/types/flow'
import { UserAvatar } from '@/components/ui/user-avatar'
import { ProjectCreationAgent } from './project-creation-agent'
import type { ProjectAgentDraft } from './project-agent-draft'
import { AgentPointerIcon } from '@/components/agent/agent-icons'
import './projects-page.css'
import '@/components/ui/create-pill.css'
import { GridLoader } from '@/components/ui/grid-loader'
import { useSnapshotWriteWait } from '@/hooks/use-snapshot-write-wait'
import { cancelSnapshotWrites } from '@/lib/snapshot-write-gate'

export type NewProjectDraft = {
  templateId?: string
  name: string
  icon?: string
  color?: string
  summary: string
  description: string
  status: string
  priority: string
  leadId?: string
  memberIds: string[]
  teamIds: string[]
  startDate?: string
  startDateResolution?: 'halfYear' | 'month' | 'quarter' | 'year'
  targetDate?: string
  targetDateResolution?: 'halfYear' | 'month' | 'quarter' | 'year'
  initiativeIds: string[]
  labelIds: string[]
  dependencyIds: string[]
  dependencyRelations: ProjectDependencyRelationInput[]
  milestones: string[]
  milestoneDetails?: NewProjectMilestoneDraft[]
}

export type NewProjectMilestoneDraft = {
  name: string
  description?: string
  targetDate?: string
  /** The project template milestone this one came from (template issues follow it). */
  templateMilestoneId?: string
}

export type NewProjectChoice = { id: string, label: string, statusType?: string, color?: string, teamKey?: string, teamIcon?: string, email?: string, name?: string, avatarUrl?: string, active?: boolean, online?: boolean, invited?: boolean, disabled?: boolean, end?: string, groupId?: string, groupLabel?: string, groupColor?: string, scope?: string, group?: 'your' | 'other', icon?: ReactNode, initials?: string, hoverContent?: ReactNode, hoverClassName?: string, previewData?: ProjectDependencyPreviewData }
export type NewProjectTemplateChoice = {
  id: string
  label: string
  description?: string
  name?: string
  summary?: string
  icon?: string
  color?: string
  status?: string
  priority?: string
  leadId?: string
  memberIds?: string[]
  teamIds?: string[]
  initiativeIds?: string[]
  labelIds?: string[]
  dependencyIds?: string[]
  dependencyRelations?: ProjectDependencyRelationInput[]
  milestones?: NewProjectMilestoneDraft[]
}

export type NewProjectDialogProps = {
  open: boolean
  initialTemplateId?: string
  teamLabel?: string
  /** The team a new project starts in (the team whose page or issue it is created from); the first team otherwise. */
  defaultTeamId?: string
  defaultStatus?: string
  teams?: NewProjectChoice[]
  leads?: NewProjectChoice[]
  members?: NewProjectChoice[]
  initiatives?: NewProjectChoice[]
  labels?: NewProjectChoice[]
  dependencies?: NewProjectChoice[]
  agentSkills?: PersonalAgentSkill[]
  workspaceName?: string
  statuses?: NewProjectChoice[]
  templates?: NewProjectTemplateChoice[]
  onClose: () => void
  onCreate: (draft: NewProjectDraft) => Promise<void> | void
}

const PRIORITY = ['No priority', 'Urgent', 'High', 'Medium', 'Low']
const DEFAULT_TEAMS: NewProjectChoice[] = []
const EMPTY_CHOICES: NewProjectChoice[] = []
const EMPTY_TEMPLATES: NewProjectTemplateChoice[] = []

export function NewProjectDialog({
  open,
  initialTemplateId,
  teamLabel = 'Team',
  defaultTeamId: requestedTeamId,
  defaultStatus,
  teams = DEFAULT_TEAMS,
  leads = EMPTY_CHOICES,
  members = EMPTY_CHOICES,
  initiatives = EMPTY_CHOICES,
  labels = EMPTY_CHOICES,
  dependencies = EMPTY_CHOICES,
  agentSkills = [],
  workspaceName,
  statuses = EMPTY_CHOICES,
  templates = EMPTY_TEMPLATES,
  onClose,
  onCreate,
}: NewProjectDialogProps) {
  const { t } = useI18n()
  const resolvedDefaultStatus = defaultStatus ?? statuses[0]?.id ?? ''
  const panelRef = useRef<HTMLFormElement>(null)
  const nameRef = useRef<HTMLInputElement>(null)
  const defaultTeamId = requestedTeamId && teams.some(team => team.id === requestedTeamId) ? requestedTeamId : teams[0]?.id
  const templateSignature = templates
    .map(template => [template.id, template.name, template.icon, template.color].join(':'))
    .join('|')
  const labelSignature = labels.map(label => label.id).join('|')
  const [draft, setDraft] = useState<NewProjectDraft>(() => emptyDraft(resolvedDefaultStatus, defaultTeamId))
  const [submitting, setSubmitting] = useState(false)
  // A submit held until the cached workspace is confirmed has not been sent: it says so and can be cancelled.
  const heldWrites = useSnapshotWriteWait().waiting.length
  const awaitingWorkspace = submitting && heldWrites > 0
  const [error, setError] = useState<string | null>(null)
  const [nameError, setNameError] = useState(false)
  const [agentOpen, setAgentOpen] = useState(false)
  const [discardOpen, setDiscardOpen] = useState(false)
  const [initialDraft, setInitialDraft] = useState<NewProjectDraft>()
  const dirty = initialDraft ? JSON.stringify(draft) !== JSON.stringify(initialDraft) : false
  const requestClose = useCallback(() => {
    if (submitting) return
    if (dirty) setDiscardOpen(true)
    else onClose()
  }, [dirty, onClose, submitting])

  // Defaults and templates can arrive after the person starts editing the draft.
  const resetKey = open ? [defaultTeamId, initialTemplateId, labelSignature, resolvedDefaultStatus, templateSignature].join('\u0000') : undefined
  const [resetFor, setResetFor] = useState<string>()
  if (resetKey !== resetFor) {
    setResetFor(resetKey)
    if (resetKey !== undefined) {
      const baseDraft = emptyDraft(resolvedDefaultStatus, defaultTeamId)
      const nextDraft = applyProjectTemplateDraft(baseDraft, initialTemplateId, templates, { labels, leads, members, dependencies }, baseDraft)
      setInitialDraft(nextDraft)
      if (resetFor !== undefined && initialDraft) {
        setDraft(mergeDraftDefaults(draft, initialDraft, nextDraft))
      } else {
        setDraft(nextDraft)
        setError(null)
        setNameError(false)
        setAgentOpen(false)
        setDiscardOpen(false)
      }
    }
  }
  useEffect(() => {
    if (!open) return
    // The name takes focus once the dialog shows, unless the person already
    // moved into another of its fields.
    const from = document.activeElement
    const frame = requestAnimationFrame(() => {
      const active = document.activeElement
      if (!active || active === document.body || active === from || !panelRef.current?.contains(active)) nameRef.current?.focus()
    })
    return () => cancelAnimationFrame(frame)
  }, [open])

  useEffect(() => {
    if (!open) return
    const keydown = (event: globalThis.KeyboardEvent) => {
      if (event.defaultPrevented) return
      if (event.key === 'Escape' && document.querySelector('[data-radix-popper-content-wrapper]')) return
      if (event.key === 'Escape' && discardOpen) { setDiscardOpen(false); return }
      if (event.key === 'Escape' && !submitting) requestClose()
    }
    document.addEventListener('keydown', keydown)
    return () => document.removeEventListener('keydown', keydown)
  }, [discardOpen, onClose, open, requestClose, submitting])

  const present = useExitPresence(open);
  const createMotionRef = useCreateMotion(open);
  if (!present) return null

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (!draft.name.trim()) {
      setNameError(true)
      setError('The project name cannot be empty.')
      nameRef.current?.focus()
      return
    }
    setSubmitting(true)
    setError(null)
    try {
      await onCreate({ ...draft, name: draft.name.trim() })
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : 'Something went wrong while creating the project.')
    } finally {
      setSubmitting(false)
    }
  }

  const set = <K extends keyof NewProjectDraft>(key: K, value: NewProjectDraft[K]) => setDraft(current => {
    const next = { ...current, [key]: value }
    if (key === 'teamIds') next.labelIds = next.labelIds.filter(id => labels.some(label => label.id === id && projectLabelInTeams(label, next.teamIds)))
    return next
  })
  const applyTemplate = (templateId: string) => {
    setDraft(current => applyProjectTemplateDraft(current, templateId, templates, { labels, leads, members, dependencies }, emptyDraft(resolvedDefaultStatus, defaultTeamId)))
  }

  return <div data-flow-write-wait-surface="" aria-label={t('Create project')} aria-modal={open || undefined} aria-hidden={!open || undefined} inert={!open || undefined} className={`lp-new-project${agentOpen ? ' lp-new-project--agent-open' : ''}`} onKeyDown={event => { if (open) trapFocus(event, discardOpen ? '.lp-new-project__discard-dialog' : undefined) }} role="dialog">
    <div data-flow-motion="backdrop" data-state={open ? 'open' : 'closed'} className="lp-new-project__backdrop" />
    <div ref={createMotionRef} data-flow-motion="create" data-state={open ? 'open' : 'closed'} aria-hidden={discardOpen || undefined} className="lp-new-project__panel" inert={discardOpen || undefined}>
    <form className="lp-new-project__form" onSubmit={submit} ref={panelRef}>
      <header className="lp-new-project__header">
        {teams.length<2?<button aria-label="Change project teams" className="lp-new-project__team" disabled type="button">{teams[0]?.icon ?? <ViewIconPickerGlyph color={teams[0]?.color} icon="Team"/>}<span>{teamLabel}</span></button>:<ProjectTeamsPicker ariaLabel="Change project teams" fallbackLabel={teamLabel} onChange={teamIds=>set('teamIds',teamIds)} teamIds={draft.teamIds} teams={teams.map(team=>({id:team.id,name:team.label,key:team.teamKey,color:team.color,icon:team.teamIcon}))} triggerClassName="lp-new-project__team" alignOffset={1} searchShortcut="P, then T"/>}
        <span>›</span><span>New project</span>
        {!agentOpen && <button aria-expanded={agentOpen} aria-label={t('Create with Agent')} className="lp-new-project__agent-toggle" onClick={() => setAgentOpen(true)} type="button"><AgentPointerIcon size={14}/><span>{t('Create with Agent')}</span></button>}
        <button aria-label="Discard project" className="lp-new-project__discard" disabled={submitting} onClick={requestClose} type="button"><X size={16}/></button>
      </header>
      <div className="lp-new-project__scroll">
        <div className="lp-new-project__identity">
          <ProjectIconPicker color={draft.color} icon={draft.icon} onChange={(icon, color) => setDraft(current => ({ ...current, icon, color }))} />
          <div>
            <input
              aria-invalid={nameError}
              aria-label="Project name"
              className="lp-new-project__name"
              onChange={event => {
                set('name', event.target.value)
                if (event.target.value.trim()) setNameError(false)
              }}
              placeholder="Project name"
              ref={nameRef}
              value={draft.name}
            />
            <input aria-label="Project summary" className="lp-new-project__summary" onChange={event => set('summary', event.target.value)} placeholder="Add a short summary…" value={draft.summary} />
          </div>
        </div>
        <div className="lp-new-project__properties create-pill-row">
          {templates.length > 0 && <ProjectDraftProperty icon={<LayoutTemplate size={14}/>} label="Apply project template" options={[{ id: '', label: 'No template' }, ...templates]} placeholder="Template" value={draft.templateId ?? ''} onChange={applyTemplate} />}
          <ProjectDraftProperty icon={statuses.find(status=>status.id===draft.status)?.icon??<ProjectStatusGlyph name={draft.status} type="planned"/>} label="Change project status" options={statuses} value={draft.status} onChange={value => set('status', value)} />
          <ProjectDraftProperty icon={<PriorityIcon priority={Math.max(0, PRIORITY.indexOf(draft.priority))} size={14}/>} label="Change project priority" options={PRIORITY.map((value, priority) => ({ id: value, icon: <PriorityIcon priority={priority} size={14}/>, label: value }))} translateValue value={draft.priority} onChange={value => set('priority', value)} />
          <PersonPicker ariaLabel="Set project lead" emptyOptionLabel="No lead" emptyOptionShortcut="0" emptyTriggerLabel="Lead" label="Lead" onChange={value => set('leadId', value || undefined)} optionHoverClassName="lp-new-project-person-hover" optionHoverContent={person => <PersonHoverPreview person={person} workspaceName={teamLabel}/>} people={leads.map(lead => ({ id: lead.id, label: lead.label, name: lead.name, email: lead.email, avatarUrl: lead.avatarUrl, color: lead.color, active: lead.active, online: lead.online, disabled: lead.disabled, end: lead.end, groupId: lead.groupId, groupLabel: lead.groupLabel, hoverContent: lead.hoverContent, hoverClassName: lead.hoverClassName }))} searchPlaceholder="Set lead…" searchShortcut="P, then A" selectedId={draft.leadId} showUnselectedGroupWhenEmpty surfaceClassName="lp-new-project-picker__surface lp-new-project-person-picker__surface lp-new-project-person-picker__lead" triggerClassName={`lp-new-project-picker__trigger create-pill${draft.leadId ? '' : ' is-placeholder'}`} unselectedGroupLabel="Users from the project team" />
          <PersonPicker ariaLabel="Change project members" closeOnSelect emptyTriggerLabel="Members" icon={<MembersIcon size={14}/>} label="Members" multiple onChange={id => setDraft(current => ({ ...current, memberIds: current.memberIds.includes(id) ? current.memberIds.filter(value => value !== id) : [...current.memberIds, id] }))} optionHoverClassName="lp-new-project-person-hover" optionHoverContent={person => <PersonHoverPreview person={person} workspaceName={teamLabel}/>} people={members.map(member => ({ id: member.id, label: member.label, name: member.name, email: member.email, avatarUrl: member.avatarUrl, color: member.color, active: member.active, online: member.online, disabled: member.disabled && !draft.memberIds.includes(member.id), end: member.end, groupId: member.groupId, groupLabel: member.groupLabel, hoverContent: member.hoverContent, hoverClassName: member.hoverClassName }))} searchPlaceholder="Change members…" searchShortcut="P, then M" selectedIds={draft.memberIds} surfaceClassName="lp-new-project-picker__surface lp-new-project-person-picker__surface lp-new-project-person-picker__members" trigger={<>{members.find(member => member.id === draft.memberIds[0]) ? <UserAvatar avatarUrl={members.find(member => member.id === draft.memberIds[0])?.avatarUrl} className="avatar core-person-picker-avatar" color={members.find(member => member.id === draft.memberIds[0])?.color} userId={draft.memberIds[0]} name={members.find(member => member.id === draft.memberIds[0])?.label ?? ''}/> : <MembersIcon size={14}/>}<span>{draft.memberIds.length ? t(`${draft.memberIds.length} member${draft.memberIds.length === 1 ? '' : 's'}`) : t('Members')}</span></>} triggerClassName={`lp-new-project-picker__trigger create-pill${draft.memberIds.length ? '' : ' is-placeholder'}`} unselectedGroupLabel="Users from the project team" />
          <DateChip kind="start" max={draft.targetDate} placeholder="Start" resolution={draft.startDateResolution} value={draft.startDate} onChange={(value, resolution) => setDraft(current => ({ ...current, startDate: value || undefined, startDateResolution: resolution }))} />
          <DateChip kind="target" min={draft.startDate} placeholder="Target" resolution={draft.targetDateResolution} value={draft.targetDate} onChange={(value, resolution) => setDraft(current => ({ ...current, targetDate: value || undefined, targetDateResolution: resolution }))} />
          {viewerCanEditInitiatives() && <ProjectDraftProperty icon={<Flag size={14}/>} label="Change project initiatives" multiple options={initiatives} placeholder="Initiatives" value={draft.initiativeIds} onChange={value => set('initiativeIds', value)} />}
          <ProjectDraftProperty icon={<LabelIcon size={14}/>} label="Change labels" multiple options={labels.filter(label => projectLabelInTeams(label, draft.teamIds))} placeholder="Labels" value={draft.labelIds} onChange={value => set('labelIds', value)} />
          <ProjectDependencyPicker ariaLabel="Add dependencies" onChange={value => setDraft(current => ({ ...current, dependencyIds: value.filter(item => item.type === 'blocked_by').map(item => item.projectId), dependencyRelations: value }))} projects={dependencies.filter(project => !project.id.startsWith('__')).map(project => ({ id: project.id, label: project.label, icon: typeof project.icon === 'string' ? project.icon : undefined, color: project.color, group: project.group, keywords: [project.name, project.email].filter(Boolean).join(' '), disabled: project.disabled, previewData: project.previewData }))} triggerClassName={`lp-new-project-picker__trigger lp-new-project-dependency-trigger create-pill${draft.dependencyRelations.length ? '' : ' is-placeholder'}`} value={draft.dependencyRelations as ProjectDependencyValue[]} />
        </div>
        <SyncedMentionField ariaLabel="Project description" className="lp-new-project__description" onChange={value => set('description', value)} placeholder="Write a description, a project brief, or collect ideas…" value={draft.description} />
        <MilestonesEditor
          milestones={draft.milestoneDetails ?? draft.milestones.map(name => ({ name }))}
          onChange={milestones => setDraft(current => ({ ...current, milestoneDetails: milestones, milestones: milestones.map(item => item.name) }))}
        />
      </div>
      <footer className="lp-new-project__footer">
        {awaitingWorkspace ? <span className="lp-new-project__wait" role="status">{t('The workspace is still being confirmed. The project has not been sent yet.')}</span> : null}
        <button disabled={submitting && !awaitingWorkspace} onClick={awaitingWorkspace ? cancelSnapshotWrites : requestClose} type="button">{t('Cancel')}</button>
        <button className="is-primary" disabled={submitting} type="submit">{submitting ? <GridLoader className="lp-new-project__spinner" size={12} /> : null}{awaitingWorkspace ? t('Waiting for workspace…') : submitting ? 'Creating…' : 'Create project'}</button>
      </footer>
    </form>
    <ProjectCreationAgent agentSkills={agentSkills} draft={draft} hidden={!agentOpen} onApplyDraft={patch => setDraft(current => mergeAgentDraft(current, patch, statuses, { dependencies, initiatives, labels, leads, members, teams }))} onClose={requestClose} onHide={() => setAgentOpen(false)} workspaceName={workspaceName ?? teamLabel} />
    </div>
    {error && <div className="lp-new-project__toast" role="alert"><span>!</span><div><strong>{nameError ? 'Project name required' : 'Could not create project'}</strong><p>{error}</p></div></div>}
    {discardOpen && <DiscardProjectDialog onCancel={() => setDiscardOpen(false)} onDiscard={() => { setDiscardOpen(false); onClose() }} />}
  </div>
}

function ProjectDraftProperty(props: {
  icon?: ReactNode
  label: string
  multiple?: false
  onChange: (value: string) => void
  options: NewProjectChoice[]
  placeholder?: string
  /** Translate the chosen value (fixed choices such as priorities, not workspace data). */
  translateValue?: boolean
  value: string
} | {
  icon?: ReactNode
  label: string
  multiple: true
  onChange: (value: string[]) => void
  options: NewProjectChoice[]
  placeholder: string
  translateValue?: boolean
  value: string[]
}) {
  const { icon, label, options, placeholder, value } = props
  const multiple = props.multiple === true
  const selected = Array.isArray(value) ? options.filter(option => value.includes(option.id)) : options.find(option => option.id === value)
  const hasValue = Array.isArray(selected) ? selected.length > 0 : Boolean(selected)
  const builtInStatus = (option?: NewProjectChoice) => Boolean(option?.statusType && isBuiltInProjectStatus(option.label, option.statusType))
  const valueIsEntityName = hasValue && !props.translateValue && (Array.isArray(selected) || !builtInStatus(selected))
  const selectedIds = Array.isArray(value) ? value : [value]
  const display = Array.isArray(selected) ? selected.length ? `${placeholder} · ${selected.length}` : placeholder : selected?.label ?? placeholder ?? label
  const propertyOptions: PropertyOption[] = options.map(option => ({ id: option.id, label: option.label, color: option.color, groupId: option.groupId, groupLabel: option.groupLabel, groupColor: option.groupColor, icon: option.icon ?? (placeholder === 'Initiatives' ? <ViewGlyph color={option.color} icon="Initiative"/> : undefined), i18nIgnore: Boolean(option.id) && !builtInStatus(option) }))
  const choose = (id: string) => {
    if (Array.isArray(value)) {
      if (props.multiple) { const target = options.find(option => option.id === id); const next = target?.groupId ? value.filter(selectedId => options.find(option => option.id === selectedId)?.groupId !== target.groupId) : value; props.onChange(value.includes(id) ? value.filter(item => item !== id) : [...next, id]) }
    } else if (!props.multiple) props.onChange(id)
  }
  return <PropertyMenu
    ariaLabel={label}
    compact
    label={placeholder ?? label}
    kind={placeholder === 'Labels' ? 'project-labels' : undefined}
    multiple={multiple}
    onChange={choose}
    options={propertyOptions}
    searchPlaceholder={placeholder === 'Initiatives' ? 'Change initiatives…' : `${label.replace(/^(Change|Set|Add) /, '')}…`}
    selectedId={Array.isArray(value) ? undefined : value}
    selectedIds={selectedIds}
    surfaceClassName={`lp-new-project-picker__surface${placeholder === 'Initiatives' ? ' lp-new-project-picker__initiatives' : ''}`}
    trigger={<>{icon ?? <span className="lp-new-project-picker__dot" style={{ background: Array.isArray(selected) ? selected[0]?.color : selected?.color }}/>}<span data-i18n-ignore={valueIsEntityName || undefined}>{display}</span></>}
    triggerClassName={`lp-new-project-picker__trigger create-pill${hasValue ? '' : ' is-placeholder'}`}
    value={display}
    valueIsEntityName={valueIsEntityName}
  />
}

function DateChip({ kind, max, min, onChange, placeholder, resolution, value }: { kind: 'start' | 'target', max?: string, min?: string, onChange: (value: string, resolution?: 'halfYear' | 'month' | 'quarter' | 'year') => void, placeholder: string, resolution?: 'halfYear' | 'month' | 'quarter' | 'year', value?: string }) {
  const label = kind === 'start' ? 'Start date' : 'Target date'
  const { locale, formatDate, t } = useI18n()
  // "Target" alone translates to 目标 (the Initiatives word), so zh shows the full date label.
  const emptyLabel = locale === 'zh-CN' ? t(label) : placeholder
  const displayValue = value ? formatProjectPropertyDate(value, resolution, placeholder, locale, formatDate) : emptyLabel
  return <ProjectDatePicker align="start" buttonClassName={`lp-new-project-date create-pill${value ? '' : ' is-placeholder'}`} contentClassName="lp-new-project-date__surface" label={label} max={max} min={min} onChange={onChange} resolution={resolution} value={value}><CalendarIcon size={14} variant={kind}/><span data-i18n-ignore>{displayValue}</span></ProjectDatePicker>
}

function ProjectIconPicker({ color = '#5e6ad2', icon = 'Project', onChange }: { color?: string, icon?: string, onChange: (icon: string, color: string) => void }) {
  return <ViewIconPicker color={color} icon={normalizeProjectIcon(icon)} onChange={visual => onChange(visual.icon, visual.color)} triggerClassName="lp-new-project-icon-trigger"/>
}

function ViewIconPickerGlyph({ color = '#8a8f98', icon }: { color?: string, icon: string }) {
  return <svg aria-hidden="true" className="lp-new-project-team-icon" fill="currentColor" style={{ color }} viewBox="0 0 16 16"><use href={`#${icon}`}/></svg>
}

function MilestonesEditor({ milestones, onChange }: { milestones: NewProjectMilestoneDraft[], onChange: (value: NewProjectMilestoneDraft[]) => void }) {
  const [collapsed, setCollapsed] = useState(false)
  const { formatDate, locale, t } = useI18n()
  const sectionRef = useRef<HTMLElement>(null)
  const [adding, setAdding] = useState(false)
  const [name, setName] = useState('')
  const [description, setDescription] = useState('')
  const [targetDate, setTargetDate] = useState('')
  const [dateOpen, setDateOpen] = useState(false)
  useEffect(() => {
    if (!adding) return
    requestAnimationFrame(() => sectionRef.current?.scrollIntoView({ block: 'end' }))
  }, [adding])
  const add = () => {
    if (!name.trim()) return
    onChange([...milestones, { name: name.trim(), description: description.trim() || undefined, targetDate: targetDate || undefined }])
    setName('')
    setDescription('')
    setTargetDate('')
    setAdding(false)
  }
  const cancel = () => { setName(''); setDescription(''); setTargetDate(''); setAdding(false) }
  if (adding) return <section className="lp-new-project__milestones lp-new-project__milestones--creating" ref={sectionRef}>
    <header><span>{t('Create milestone')}</span></header>
    <div className="lp-new-project__milestone-editor">
      <div className="lp-new-project__milestone-fields">
        <MilestoneProgressIcon className="lp-new-project__milestone-outline" empty />
        <input autoFocus aria-label={t('Milestone name')} className="lp-new-project__milestone-name" onChange={event => setName(event.target.value)} onKeyDown={event => { if (event.key === 'Escape') cancel(); if (event.key === 'Enter' && name.trim()) { event.preventDefault(); add() } }} placeholder={t('Milestone name')} value={name} />
        <ProjectDatePicker align="end" ariaLabel="Choose date" buttonClassName={`lp-new-project__milestone-date${dateOpen || targetDate ? ' has-value' : ''}`} compactCalendar contentClassName="lp-new-project__milestone-calendar" label="Target date" onChange={value => setTargetDate(value)} onOpenChange={setDateOpen} side="top" value={targetDate}>
          {targetDate ? <span>{locale === 'en-US' ? new Intl.DateTimeFormat('en-US', { month: 'short', day: 'numeric' }).format(new Date(`${targetDate}T00:00:00`)) : formatDate(`${targetDate}T00:00:00`, { month: 'short', day: 'numeric' })}</span> : dateOpen ? <span>{t('Target date')}</span> : <CalendarPlus size={16}/>}
        </ProjectDatePicker>
        <MentionTextField ariaLabel={t('Milestone description')} className="lp-new-project__milestone-description" onChange={setDescription} placeholder={t('Add a description…')} value={description}/>
      </div>
      <footer><button aria-label={t('Discard changes')} onClick={cancel} type="button">{t('Cancel')}</button><button aria-label={t('Add milestone')} className="is-primary" onClick={add} type="button">{t('Add milestone')}</button></footer>
    </div>
  </section>
  return <section className="lp-new-project__milestones" ref={sectionRef}>
    <header><button aria-expanded={!collapsed} onClick={() => setCollapsed(value => !value)} className="lp-new-project__milestone-toggle" type="button"><ViewIconPickerGlyph icon="MilestoneNone"/><strong>{t('Milestones')}</strong></button><button aria-label={t('Add')} onClick={() => setAdding(true)} type="button"><PlusIcon /></button></header>
    <AnimatedCollapse open={!collapsed}>
    {milestones.map((item, index) => <div className="lp-new-project__milestone-row" key={`${item.name}-${index}`}><MilestoneProgressIcon className="lp-new-project__milestone-outline" empty/><span><strong>{item.name}</strong>{item.description && <small>{markdownPlainText(item.description)}</small>}</span>{item.targetDate && <time dateTime={item.targetDate}>{formatDate(`${item.targetDate}T00:00:00`, { month: 'short', day: 'numeric' })}</time>}<button aria-label={`${t('Remove')} ${item.name}`} onClick={() => onChange(milestones.filter((_, itemIndex) => itemIndex !== index))} type="button"><X size={13}/></button></div>)}
    </AnimatedCollapse>
  </section>
}



function DiscardProjectDialog({ onCancel, onDiscard }: { onCancel: () => void; onDiscard: () => void }) {
  const { t } = useI18n()
  return <>
    <div aria-hidden="true" className="lp-new-project__discard-overlay" />
    <section aria-describedby="discard-project-description" aria-labelledby="discard-project-title" aria-modal="true" className="lp-new-project__discard-dialog" role="alertdialog">
      <h2 id="discard-project-title">{t('Discard changes?')}</h2>
      <p id="discard-project-description">{t('Are you sure you want to discard the changes you’ve made to this project?')}</p>
      <footer>
        <button onClick={onCancel} type="button">{t('Cancel')}</button>
        <button autoFocus className="is-danger" onClick={onDiscard} type="button">{t('Discard')}</button>
      </footer>
    </section>
  </>
}

function trapFocus(event: KeyboardEvent<HTMLDivElement>, scopeSelector?: string) {
  if (event.key !== 'Tab') return
  const scope = scopeSelector ? event.currentTarget.querySelector<HTMLElement>(scopeSelector) ?? event.currentTarget : event.currentTarget
  const focusables = [...scope.querySelectorAll<HTMLElement>('button:not(:disabled), input:not(:disabled), textarea:not(:disabled), [tabindex="0"]')].filter(element => element.offsetParent !== null)
  if (!focusables.length) return
  const index = focusables.indexOf(document.activeElement as HTMLElement)
  if (!event.shiftKey && index === focusables.length - 1) {
    event.preventDefault()
    focusables[0].focus()
  } else if (event.shiftKey && index <= 0) {
    event.preventDefault()
    focusables[focusables.length - 1].focus()
  }
}

function projectLabelInTeams(label: NewProjectChoice, teamIds: string[]) {
  return !label.scope || label.scope.toLowerCase() === 'workspace' || teamIds.includes(label.scope)
}

function emptyDraft(status: string, teamId?: string): NewProjectDraft {
  return { name: '', icon: 'Project', color: '#5e6ad2', summary: '', description: '', status, priority: 'No priority', memberIds: [], teamIds: teamId ? [teamId] : [], initiativeIds: [], labelIds: [], dependencyIds: [], dependencyRelations: [], milestones: [] }
}

type ProjectTemplateDraftChoices = { labels: NewProjectChoice[], leads?: NewProjectChoice[], members?: NewProjectChoice[], dependencies?: NewProjectChoice[] }

const TEMPLATE_DRAFT_FIELDS = ['name', 'summary', 'description', 'icon', 'color', 'status', 'priority', 'leadId', 'memberIds', 'teamIds', 'initiativeIds', 'labelIds', 'dependencyIds', 'dependencyRelations'] as const satisfies ReadonlyArray<keyof NewProjectDraft>

/** The draft values a template sets (fields it leaves empty are left out). */
function projectTemplateDraftValues(template: NewProjectTemplateChoice, choices: ProjectTemplateDraftChoices): Partial<NewProjectDraft> {
  const known = (options: NewProjectChoice[] | undefined, id: string) => !options?.length || options.some(option => option.id === id)
  const labelOptionIds = new Set(choices.labels.map(label => label.id))
  const values: Partial<NewProjectDraft> = {
    name: template.name ?? template.label,
    summary: template.summary ?? '',
    description: template.description ?? '',
    icon: normalizeProjectIcon(template.icon),
  }
  if (template.color) values.color = template.color
  if (template.status) values.status = template.status
  if (template.priority) values.priority = template.priority
  if (template.leadId && known(choices.leads, template.leadId)) values.leadId = template.leadId
  const memberIds = (template.memberIds ?? []).filter(id => known(choices.members, id))
  if (memberIds.length) values.memberIds = memberIds
  if (template.teamIds?.length) values.teamIds = [...template.teamIds]
  // The server leaves a template's initiatives out as well when the viewer may not edit them.
  if (template.initiativeIds?.length && viewerCanEditInitiatives()) values.initiativeIds = [...template.initiativeIds]
  if (template.labelIds) values.labelIds = template.labelIds.filter(id => labelOptionIds.has(id))
  const dependencyOptions = choices.dependencies?.filter(option => !option.id.startsWith('__'))
  const relations = (template.dependencyRelations ?? (template.dependencyIds ?? []).map(projectId => ({ projectId, type: 'blocked_by' as const })))
    .filter(relation => known(dependencyOptions, relation.projectId))
  if (relations.length) {
    values.dependencyRelations = relations.map(relation => ({ ...relation }))
    values.dependencyIds = relations.filter(relation => relation.type === 'blocked_by').map(relation => relation.projectId)
  }
  return values
}

function sameDraftValue(left: unknown, right: unknown) {
  return JSON.stringify(left) === JSON.stringify(right)
}

function mergeDraftDefaults(draft: NewProjectDraft, previous: NewProjectDraft, defaults: NewProjectDraft): NewProjectDraft {
  const fields = Object.keys({ ...previous, ...draft }) as (keyof NewProjectDraft)[]
  const edited = fields.filter(field => !sameDraftValue(draft[field], previous[field]))
  return { ...defaults, ...Object.fromEntries(edited.map(field => [field, draft[field]])) }
}

/**
 * Applies a project template to the draft. Values the previous template set
 * and the user left alone go back to the empty draft first, so picking another
 * template (or "No template") never leaves stale template values behind.
 */
function applyProjectTemplateDraft(current: NewProjectDraft, templateId: string | undefined, templates: NewProjectTemplateChoice[], choices: ProjectTemplateDraftChoices, base: NewProjectDraft): NewProjectDraft {
  const template = templateId ? templates.find(item => item.id === templateId) : undefined
  if (templateId && !template) return current
  let next: NewProjectDraft = { ...current }
  const previous = current.templateId ? templates.find(item => item.id === current.templateId) : undefined
  if (previous) {
    const previousValues = projectTemplateDraftValues(previous, choices)
    const reset = next as Record<string, unknown>
    for (const key of TEMPLATE_DRAFT_FIELDS) {
      if (key in previousValues && sameDraftValue(next[key], previousValues[key])) reset[key] = base[key]
    }
  }
  if (current.templateId || template) {
    const kept = (next.milestoneDetails ?? next.milestones.map((name): NewProjectMilestoneDraft => ({ name }))).filter(milestone => !milestone.templateMilestoneId)
    const milestoneDetails = [...(template?.milestones ?? []).map(milestone => ({ ...milestone })), ...kept]
    next = { ...next, milestoneDetails: milestoneDetails.length || next.milestoneDetails ? milestoneDetails : undefined, milestones: milestoneDetails.map(milestone => milestone.name) }
  }
  if (!template) return { ...next, templateId: undefined }
  next = { ...next, ...projectTemplateDraftValues(template, choices), templateId }
  if (next.color === undefined) next.color = base.color
  return next
}


function mergeAgentDraft(current: NewProjectDraft, patch: ProjectAgentDraft, statuses: NewProjectChoice[], choices: Pick<NewProjectDialogProps, 'dependencies' | 'initiatives' | 'labels' | 'leads' | 'members' | 'teams'>) {
  const next = { ...current }
  if (patch.name?.trim()) next.name = patch.name.trim()
  if (patch.summary?.trim()) next.summary = patch.summary.trim()
  if (patch.description?.trim()) next.description = patch.description.trim()
  if (patch.status?.trim()) {
    const match = statuses.find(option => option.id.toLowerCase() === patch.status!.trim().toLowerCase() || option.label.toLowerCase() === patch.status!.trim().toLowerCase())
    if (match) next.status = match.id
  }
  if (patch.priority?.trim()) {
    const priority = patch.priority.trim().toLowerCase()
    const normalizedPriority = priority === 'none' || priority === 'no priority' ? 'No priority' : patch.priority.trim()
    const match = PRIORITY.find(value => value.toLowerCase() === normalizedPriority.toLowerCase())
    if (match) next.priority = match
  }
  if (isIsoDate(patch.startDate)) next.startDate = patch.startDate
  if (isIsoDate(patch.targetDate)) next.targetDate = patch.targetDate
  if (patch.milestones?.length) {
    const milestoneDetails = current.milestoneDetails ?? current.milestones.map(name => ({ name }))
    const existingNames = new Set(milestoneDetails.map(item => item.name.toLocaleLowerCase()))
    const additions: NewProjectMilestoneDraft[] = []
    for (const value of patch.milestones) {
      const name = value.trim()
      const key = name.toLocaleLowerCase()
      if (!name || existingNames.has(key)) continue
      existingNames.add(key)
      additions.push({ name })
    }
    next.milestoneDetails = [...milestoneDetails, ...additions]
    next.milestones = next.milestoneDetails.map(item => item.name)
  }
  if (patch.team?.trim()) {
    const team = findChoice(patch.team, choices.teams ?? [])
    if (team) next.teamIds = [team.id]
  }
  if (patch.lead?.trim()) {
    if (/^(none|no lead|unassigned)$/i.test(patch.lead.trim())) next.leadId = undefined
    else {
      const lead = findChoice(patch.lead, choices.leads ?? [])
      if (lead) next.leadId = lead.id
    }
  }
  const memberIds = resolveChoices(patch.members, choices.members ?? [])
  if (memberIds.length) next.memberIds = memberIds
  const initiativeIds = viewerCanEditInitiatives() ? resolveChoices(patch.initiatives, choices.initiatives ?? []) : []
  if (initiativeIds.length) next.initiativeIds = initiativeIds
  const labelIds = resolveChoices(patch.labels, choices.labels ?? [])
  if (labelIds.length) next.labelIds = labelIds
  const dependencyIds = resolveChoices(patch.dependencies, choices.dependencies ?? [])
  if (dependencyIds.length) {
    next.dependencyIds = dependencyIds
    next.dependencyRelations = dependencyIds.map(projectId => ({ projectId, type: 'blocked_by' as const }))
  }
  return next
}

function resolveChoices(values: string[] | undefined, options: NewProjectChoice[]) {
  return [...new Set((values ?? []).map(value => findChoice(value, options)?.id).filter((id): id is string => Boolean(id)))]
}

function findChoice(value: string, options: NewProjectChoice[]) {
  const needle = value.trim().toLocaleLowerCase()
  return options.find(option => [option.id, option.label, option.name, option.email].some(candidate => candidate?.trim().toLocaleLowerCase() === needle))
}

function isIsoDate(value: string | undefined): value is string {
  return Boolean(value && /^\d{4}-\d{2}-\d{2}$/.test(value) && !Number.isNaN(Date.parse(`${value}T00:00:00`)))
}
import { useCreateMotion, useExitPresence, AnimatedCollapse } from '@/components/ui/motion';
