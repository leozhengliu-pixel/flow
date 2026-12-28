import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { assigneeMenuOptions } from '@/components/issue/assignee-menu-options'
import { agentsAvailable } from '@/lib/agent-members'
import { estimateLabel, estimateShortLabel, NO_ESTIMATE } from '@/lib/estimates'
import { EstimateIcon } from '@/components/issue/estimate-icon'
import { estimateMenuProps } from '@/components/issue/estimate-menu'
import { CalendarDays, ChevronRight, MoreHorizontal, Paperclip } from 'lucide-react'
import { useMemo, useRef, useState } from 'react'
import type { Editor } from '@tiptap/react'
import { focusEditorStart } from '@/components/issue/editor/focus-editor-start'

import type { BootstrapData, Issue } from '@/types/flow'
import { useCycleIssueProgress } from '@/components/cycles/use-cycle-issue-progress'
import { Avatar } from '@/components/issue/issue-row'
import { CycleIcon, LabelIcon, NoAssigneeIcon, NoProjectIcon, PriorityIcon, ProjectIcon, StatusIcon, TeamIcon } from '@/components/issue/issue-icons'
import { PropertyMenu } from '@/components/property/property-menu'
import { IssueTitleEditor } from '@/components/issue/issue-title-editor'
import { IssueDescriptionEditor } from '@/components/issue/issue-description-editor'
import type { DescriptionSnapshot } from '@/components/issue/editor/editor-content'
import { DueDateCommand } from '@/components/issue/due-date-picker'
import { labelTeamScopeIds, labelsForResource, toggleGroupedLabelIds } from '@/lib/labels'
import { resolvedTeamSettings } from '@/lib/team-hierarchy'
import { useOptionalTranslate } from '@/i18n/i18n'
import { isBuiltInWorkflowState, teamSubIssueState, teamWorkflowStates, workflowStateName } from '@/lib/team-workflow'
import { ExistingDraftDiscardDialog } from '@/components/create-issue/create-issue-dialog'

export interface SubIssueInput {
  title: string
  description: string
  stateId: string
  priority: number
  estimate?: number
  assigneeId?: string
  projectId?: string
  cycleId?: string
  dueDate?: string
  labelIds: string[]
  attachments: File[]
}

export function SubIssueEditor({ parent, data, onCancel, onCreate }: { parent: Issue; data: BootstrapData; onCancel: () => void; onCreate: (input: SubIssueInput) => Promise<void> }) {
  const teamStates = useMemo(() => teamWorkflowStates(data, parent.team.id), [data, parent.team.id])
  const t = useOptionalTranslate()
  const defaultState = teamSubIssueState(data, parent.team.id, teamStates) ?? parent.state
  const [title, setTitle] = useState('')
  const [description, setDescription] = useState<DescriptionSnapshot | null>(null)
  const [saving, setSaving] = useState(false)
  const [stateId, setStateId] = useState(defaultState.id)
  const [priority, setPriority] = useState(parent.priority)
  const [estimate, setEstimate] = useState(parent.estimate ?? NO_ESTIMATE)
  const [assigneeId, setAssigneeId] = useState(parent.assignee?.id ?? '')
  const [projectId, setProjectId] = useState(parent.project?.id ?? '')
  const [cycleId, setCycleId] = useState('')
  const [dueDate, setDueDate] = useState('')
  const [labelIds, setLabelIds] = useState<string[]>([])
  const [attachments, setAttachments] = useState<File[]>([])
  const fileRef = useRef<HTMLInputElement>(null)
  // Enter in the title moves to the body, as in the full composer.
  const descriptionEditorRef = useRef<Editor | null>(null)
  const [discardOpen, setDiscardOpen] = useState(false)
  // Like the full composer, only ask before throwing away something the user typed.
  const cancel = () => { if (title.trim() || description?.markdown.trim() || attachments.length) setDiscardOpen(true); else onCancel() }
  const state = teamStates.find(item => item.id === stateId) ?? defaultState
  const assignee = data.users.find(user => user.id === assigneeId)
  const project = data.projects.find(item => item.id === projectId)
  const cycle = data.cycles.find(item => item.id === cycleId)
  const cycles = data.cycles.filter(item => item.teamId === parent.team.id && item.status !== 'completed')
  const cycleIssueProgress = useCycleIssueProgress(data, parent.team.id, data.issues, Boolean(cycleId || cycles.length))
  const nextUpcomingCycleId = [...cycles].filter(item => item.status === 'upcoming').sort((left,right)=>left.startsAt.localeCompare(right.startsAt))[0]?.id
  const labelScopes = new Set(labelTeamScopeIds(parent.team.id, data.teams, data.teamSettings))
  const labels = labelsForResource(data.labels, 'issue', data.labelGroups).filter(label => !label.scope || label.scope === 'Workspace' || labelScopes.has(label.scope))
  const labelGroupNames = useMemo(() => new Map(data.labelGroups.map(group => [group.id, group.name])), [data.labelGroups])
  const labelGroupColors = useMemo(() => new Map(data.labelGroups.map(group => [group.id, group.color])), [data.labelGroups])
  const estimateSettings = resolvedTeamSettings(data.teamSettings, parent.team.id)
  const estimateType = estimateSettings?.estimateType ?? 'notUsed'
  const toggleLabel = (id: string) => setLabelIds(current => toggleGroupedLabelIds(current, id, labels))
  const submit = async () => {
    if (!title.trim() || saving) return
    setSaving(true)
    try {
      await onCreate({ title: title.trim(), description: description?.markdown.trim() ?? '', stateId, priority, estimate: estimate >= 0 ? estimate : undefined, assigneeId: assigneeId || undefined, projectId: projectId || undefined, cycleId: cycleId || undefined, dueDate: dueDate || undefined, labelIds, attachments })
    } catch {
      // The create action already reported the error. Keep the draft editable.
    } finally { setSaving(false) }
  }
  return <form className="sub-issue-editor" onSubmit={event => { event.preventDefault(); void submit() }}>
    <div className="sub-issue-title-row">
      <PropertyMenu ariaLabel={t('Change status. {name} is selected').replace('{name}', () => workflowStateName(state, t))} compact label="Status" value={state.name} selectedId={stateId} icon={<StatusIcon state={state}/>} options={teamStates.map(item => ({ id: item.id, label: item.name, i18nIgnore: !isBuiltInWorkflowState(item), icon: <StatusIcon state={item}/> }))} onChange={setStateId} trigger={<StatusIcon state={state} size={14}/>} triggerClassName="sub-issue-status-trigger"/>
      <IssueTitleEditor readOnly={saving} autoFocus value={title} onChange={setTitle} onEnter={() => focusEditorStart(descriptionEditorRef.current)} onSubmit={() => void submit()} className="sub-issue-title-editor"/>
    </div>
    <IssueDescriptionEditor readOnly={saving} users={data.users} value={description?.markdown ?? ''} state={description?.documentJSON} onChange={setDescription} onSubmit={() => void submit()} className="sub-issue-description-editor" editorRef={editor => { descriptionEditorRef.current = editor }}/>
    <div className="sub-issue-actions"><div className="sub-issue-properties">
      <button type="button" className="sub-issue-team" aria-label="Set team" disabled><TeamIcon team={parent.team} /><span data-i18n-ignore>{parent.team.key}</span></button>
      <PropertyMenu compact label="Priority" value={priority ? ['', 'Urgent', 'High', 'Medium', 'Low'][priority] : 'Priority'} selectedId={String(priority)} icon={<PriorityIcon priority={priority}/>} options={['No priority', 'Urgent', 'High', 'Medium', 'Low'].map((label, id) => ({ id: String(id), label, icon: <PriorityIcon priority={id}/> }))} onChange={id => setPriority(Number(id))}/>
      {estimateType!=='notUsed'&&<PropertyMenu compact {...estimateMenuProps(estimate, estimateSettings)} value={estimate >= 0 ? estimateShortLabel(estimate, estimateType) : 'Estimate'} ariaLabel={estimate >= 0 ? `Change estimate. Current estimate is ${estimateLabel(estimate, estimateType)}` : 'Set estimate'} icon={<EstimateIcon size={14}/>} onChange={id=>setEstimate(Number(id))}/>}
      <PropertyMenu compact label="Assignee" value={assignee?.displayName ?? 'Assignee'} selectedId={assigneeId} icon={assignee ? <Avatar id={assignee.id} name={assignee.displayName}/> : <NoAssigneeIcon size={14}/>} options={assigneeMenuOptions(data.users.filter(user => user.active), { teamId: parent.team.id, allowAgents: agentsAvailable(data), emptyIconSize: 14 })} searchPlaceholder="Assign to…" onChange={setAssigneeId}/>
      <PropertyMenu compact multiple label="Labels" value={labelIds.length ? `${labelIds.length} labels` : 'Labels'} selectedIds={labelIds} icon={<LabelIcon size={14}/>} options={labels.map(label => ({ id: label.id, label: label.name, color: label.color, description: label.description, issueCount: label.issueCount, scope: label.scope, resourceType: label.resourceType, groupId: label.groupId, groupLabel: label.groupId ? labelGroupNames.get(label.groupId) : undefined, groupColor: label.groupId ? labelGroupColors.get(label.groupId) : undefined }))} onChange={toggleLabel}/>
      <PropertyMenu compact label="Cycle" value={cycle?.name ?? ''} valueIsEntityName={Boolean(cycle)} selectedId={cycleId} icon={<CycleIcon size={14}/>} options={[{ id: '', label: 'No cycle', icon: <CycleIcon noCycle size={14}/> }, ...cycles.map(item => ({ id: item.id, label: item.name, icon: <CycleIcon cycle={item} nextUpcomingId={nextUpcomingCycleId} progress={cycleIssueProgress(item.id)} size={14}/>, i18nIgnore: true }))]} onChange={setCycleId} trigger={cycle ? <><CycleIcon cycle={cycle} nextUpcomingId={nextUpcomingCycleId} progress={cycleIssueProgress(cycle.id)} size={14}/><span data-i18n-ignore>{cycle.name}</span></> : <CycleIcon size={14}/>} triggerClassName="sub-issue-cycle-trigger" ariaLabel="Add to cycle"/>
      <SubIssueMoreMenu data={data} dueDate={dueDate} project={project} onDueDate={setDueDate} onProject={setProjectId}/>
      <button type="button" className="sub-issue-attach" aria-label="Attach images, files, or videos" title={attachments.length ? `${attachments.length} file${attachments.length === 1 ? '' : 's'} selected` : undefined} onClick={() => fileRef.current?.click()}><Paperclip/>{attachments.length > 0 && <span>{attachments.length}</span>}</button>
      <input ref={fileRef} type="file" disabled={saving} multiple hidden onChange={event => { setAttachments(Array.from(event.target.files ?? [])); event.target.value = '' }}/>
    </div><button type="button" className="sub-issue-cancel" aria-label="Discard sub-issue" onClick={cancel}>Cancel</button><button type="submit" className="sub-issue-create" disabled={!title.trim() || saving}>{saving ? 'Creating…' : 'Create'}</button></div>
    <ExistingDraftDiscardDialog primary description="Confirm that you want to discard this draft." open={discardOpen} onCancel={() => setDiscardOpen(false)} onDiscard={() => { setDiscardOpen(false); onCancel() }}/>
  </form>
}

function SubIssueMoreMenu({ data, dueDate, project, onDueDate, onProject }: { data: BootstrapData; dueDate: string; project?: BootstrapData['projects'][number]; onDueDate: (value: string) => void; onProject: (id: string) => void }) {
  return <DropdownMenu.Root><DropdownMenu.Trigger asChild><button className="sub-issue-more" type="button" role="combobox" aria-label="More actions"><MoreHorizontal/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" className="sub-issue-more-menu" sideOffset={4} align="start">
    <DropdownMenu.Sub><DropdownMenu.SubTrigger><ProjectIcon/><span>Project</span><kbd>⇧ P</kbd><ChevronRight/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="sub-issue-more-menu" sideOffset={4}><DropdownMenu.Item onSelect={() => onProject('')}><NoProjectIcon/><span>No project</span></DropdownMenu.Item>{data.projects.map(item => <DropdownMenu.Item key={item.id} onSelect={() => onProject(item.id)}><ProjectIcon style={{ color: item.color }}/><span data-i18n-ignore>{item.name}</span>{item.id === project?.id && <span className="sub-issue-selected">✓</span>}</DropdownMenu.Item>)}</DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
    <DropdownMenu.Sub><DropdownMenu.SubTrigger><CalendarDays/><span>{dueDate || 'Set due date'}</span><kbd>D</kbd><ChevronRight/></DropdownMenu.SubTrigger><DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" className="sub-issue-due-menu" sideOffset={4}><DueDateCommand value={dueDate} onSelect={async value => onDueDate(value)}/></DropdownMenu.SubContent></DropdownMenu.Portal></DropdownMenu.Sub>
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
}
