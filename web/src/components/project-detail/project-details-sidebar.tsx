import { useProjectMemberOptions } from './project-member-options'
import { firstWeekday, useUserPreferences } from '@/lib/runtime-preferences'
import { unestimatedPageIds } from '@/components/issue-explorer/paged-issue-list-cache'
import { AppLink } from '@/components/ui/app-link'
import { matchesSearch } from '@/lib/search-match'
import { DisclosureTriangle } from '@/components/ui/disclosure-triangle'
import { useCurrentTime } from '@/hooks/use-current-time'
import { useStableCallback } from '@/hooks/use-latest-ref'
import { Component, createContext, memo, useContext, useId, useMemo, useState, type DragEvent, type ErrorInfo, type KeyboardEvent, type ReactNode } from 'react'
import * as Dialog from '@radix-ui/react-dialog'
import * as DropdownMenu from '@radix-ui/react-dropdown-menu'
import { ResponsiveLine, type LineCustomSvgLayerProps, type SliceTooltipProps } from '@nivo/line'
import { ArrowRight, Blocks, ChevronRight, MoreHorizontal, OctagonMinus, Plus, X, Send, MessageSquare } from 'lucide-react'
import { format, formatDistanceToNowStrict } from 'date-fns'
import { toast } from '@/lib/toast'
import { Avatar } from '@/components/issue/issue-row'
import { IssueActionGlyph } from '@/components/issue/issue-action-glyphs'
import { ProjectTeamsPicker } from '@/components/projects-page/project-teams-picker'
import { CalendarIcon, MembersIcon, PriorityIcon, ProjectIcon, ProjectStatusIcon, SlackIcon, TeamIcon } from '@/components/issue/issue-icons'
import { MilestoneProgressIcon } from '@/components/issue/milestone-progress-icon'
import { isMilestoneDateOverdue } from '@/components/issue/milestone-progress'
import { isBuiltInProjectStatus } from '@/lib/project-status'
import { projectStatusOptionColor } from '@/lib/project-status-color'
import { PropertyMenu } from '@/components/property/property-menu'
import { ProjectLeadPicker } from '@/components/projects-page/project-lead-picker'
import { ProjectDatePicker } from '@/components/projects-page/project-target-date-picker'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import type { Initiative, IntegrationConnection, Issue, IssueLabel, LabelGroup, Project, ProjectMilestone, ProjectRelation, ProjectStatus, ProjectUpdate, Team, User } from '@/types/flow'
import type { ProjectMutationInput } from '@/components/projects-page/projects-page'
import type { ProjectDetailTab, ProjectDetailProps } from './project-detail-types'
import { CheckboxMark } from '@/components/ui/checkbox-mark'
import { PRIORITY_LABELS } from './project-detail-types'
import { ProjectLabelControl } from '@/components/property/project-label-control'
import { DetailLabelControl } from '@/components/property/detail-label-control'
import { useI18n } from '@/i18n/i18n'
import { viewerCanEditInitiatives } from '@/lib/initiative-permission'
import { viewerCanInvite } from '@/lib/invite-navigation'
import { FlowTooltip, TooltipProvider } from '@/components/ui/tooltip'
import { projectShortcutLabels, useProjectPickerOpen, type ProjectPickerRequest } from './project-detail-shortcuts'
import { formatProjectPropertyDate, initiativeStatusLabel, inviteProjectMember } from './project-detail-helpers'
import { MilestoneMenuIcon, ProjectMilestoneMenu } from './project-milestone-menu'
import { buildProgressData, canShowProgressGraph, shouldShowProgressGraph, type PersistedProgressHistory, type ProgressSeries } from './project-progress-data'
import { useProjectProgressHistory } from './use-project-progress-history'
import { IntegrationBrandIcon } from '@/components/settings/integration-brand-icon'
import { useChatPlatform } from '@/lib/chat-platform'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { ProjectChatGroupDialog } from './project-chat-group-dialog'
import { useChatProjectGroups } from '@/components/settings/chat-binding-support'

// Only the chat group dialog needs the full workspace, including live issues.
const ChatWorkspace = createContext<ProjectDetailProps['issueData']>(undefined)

export function ProjectDetailsSidebar({ data, featureFlags, issueSummary, availableIssueLabels, initiatives, integrationConnections, labelGroups, labels, onCreateLabel, onConvertMilestone, onCreateMilestone, onDeleteMilestone, onMoveMilestone, onOpenIssueFilter, onOpenMilestoneIssues, onReorderMilestones, onTabChange, onUpdate, onUpdateProject, onUpdateMilestone, project, projectIssues, projectRelations, projects, projectStatuses, projectUpdates, tab, teams, users, viewer, pickerRequest, onPickerRequestHandled }: {
  pickerRequest?: ProjectPickerRequest
  onPickerRequestHandled?: () => void
  featureFlags?: Record<string, boolean>
  /** Workspace data for the Lark or Feishu group dialog. */
  data?: import('@/types/flow').BootstrapData
  issueSummary?: ProjectDetailProps['issueSummary']
  availableIssueLabels?: IssueLabel[]
  initiatives: Initiative[]
  integrationConnections: IntegrationConnection[]
  labelGroups: LabelGroup[]
  labels: IssueLabel[]
  onCreateLabel?: ProjectDetailProps['onCreateLabel']
  onConvertMilestone: ProjectDetailProps['onConvertMilestone']
  onCreateMilestone: ProjectDetailProps['onCreateMilestone']
  onDeleteMilestone: ProjectDetailProps['onDeleteMilestone']
  onMoveMilestone: ProjectDetailProps['onMoveMilestone']
  onOpenIssueFilter: (field: 'assignee'|'labels', value: string, valueLabel: string) => void
  onOpenMilestoneIssues: (milestoneId?: string) => void
  onReorderMilestones: ProjectDetailProps['onReorderMilestones']
  onTabChange: (tab: ProjectDetailTab) => void
  onUpdate: (input: ProjectMutationInput) => Promise<void>
  onUpdateProject: ProjectDetailProps['onUpdate']
  onUpdateMilestone: ProjectDetailProps['onUpdateMilestone']
  project: Project
  projectIssues: Issue[]
  projectRelations?: ProjectRelation[]
  projects: Project[]
  projectStatuses: ProjectStatus[]
  projectUpdates: ProjectUpdate[]
  tab?: ProjectDetailTab
  teams: Team[]
  users: User[]
  viewer: User
}) {
  const updateProperty = useStableCallback(onUpdate)
  const updateProject = useStableCallback(onUpdateProject)
  const createLabel = useStableCallback(onCreateLabel!)
  const [propertiesOpen, setPropertiesOpen] = useState(true)
  const [milestonesOpen, setMilestonesOpen] = useState(true)
  const [progressOpen, setProgressOpen] = useState(true)
  const [activityOpen, setActivityOpen] = useState(true)
  const [milestoneEditor, setMilestoneEditor] = useState<ProjectMilestone | 'new'>()
  const [draggingMilestoneId, setDraggingMilestoneId] = useState<string>()
  const [milestoneDrop, setMilestoneDrop] = useState<{ id: string; edge: 'before'|'after' }>()
  const [progressTab, setProgressTab] = useState<'assignees'|'labels'>('assignees')
  const { t } = useI18n()
  // A keyboard picker request (P then S, Ctrl ⌥ D, …) needs the Properties section expanded.
  const pickerRequestId = pickerRequest?.id
  const [seenPickerRequestId, setSeenPickerRequestId] = useState<typeof pickerRequestId>(undefined)
  if (seenPickerRequestId !== pickerRequestId) {
    setSeenPickerRequestId(pickerRequestId)
    if (pickerRequestId !== undefined) setPropertiesOpen(true)
  }
  const { blockedBy: blockedByProjects, blocking: blockingProjects } = useMemo(() => dependencyProjects(project, projects, projectRelations), [project, projects, projectRelations])
  const otherProjects = useMemo(() => projects.filter(item => item.id !== project.id), [projects, project.id])
  const localTotals = useMemo(() => projectIssueTotals(projectIssues), [projectIssues])
  const started = issueSummary?.started ?? localTotals.started
  const completed = issueSummary?.completed ?? localTotals.completed
  const issueLabels = useMemo(() => (availableIssueLabels ?? labels)
    .filter(label => issueSummary ? issueSummary.labels[label.id]?.total : localTotals.labels.has(label.id))
    .sort((left, right) => left.name.localeCompare(right.name)), [availableIssueLabels, labels, issueSummary, localTotals])
  const assignees = useMemo(() => users.filter(user => issueSummary ? issueSummary.assignees[user.id]?.total : localTotals.assignees.has(user.id))
    .sort((left, right) => left.displayName.localeCompare(right.displayName)), [users, issueSummary, localTotals])
  const milestoneSummary = (id = ''): MilestoneStats => {
    const totals = (issueSummary ? issueSummary.milestones[id] : localTotals.milestones.get(id)) ?? EMPTY_TOTALS
    return {
      count: totals.total,
      completed: totals.completed,
      started: issueSummary ? undefined : totals.started,
      progress: totals.total ? Math.round(totals.completed / totals.total * 100) : 0,
    }
  }
  const unassignedMilestoneStats = milestoneSummary()
  const events = useMemo(() => projectEvents(project, projectUpdates, viewer), [project, projectUpdates, viewer])
  const scopeCount = issueSummary?.total ?? projectIssues.length
  const showSummarySections = tab !== 'activity'
  const historyWorkspace = showSummarySections && progressOpen && scopeCount > 0 && canShowProgressGraph(project) ? data?.workspace.urlKey : undefined
  const lastIssueEdit = useMemo(() => projectIssues.reduce((latest, issue) => issue.updatedAt > latest ? issue.updatedAt : latest, ''), [projectIssues])
  const paged = data?.issueCollectionPaged
  const historyRevision = JSON.stringify([project.updatedAt, project.teamIds, data?.viewerRole, scopeCount,
    paged ? data.sync?.authzEpoch : [started, completed, lastIssueEdit]])
  // Status totals omit changes between unstarted and canceled and changes in point values.
  const unestimated = useMemo(() => paged && projectIssues.length ? unestimatedPageIds(viewer.id, historyWorkspace) : undefined, [historyWorkspace, paged, projectIssues, viewer.id])
  const scopeInputs = useMemo(() => paged ? projectIssues
    .filter(issue => issue.estimate != null || !unestimated?.has(issue.id) || !['started', 'completed'].includes(issue.state.type))
    .map(issue => JSON.stringify([issue.id, issue.state.type, issue.estimate, issue.pendingEstimate])).sort().join('|') : '', [paged, projectIssues, unestimated])
  const progressHistory = useProjectProgressHistory(historyWorkspace, viewer.id, project.id, project.startDate, historyRevision, paged, `${started}:${completed}:${scopeInputs}`)
  const reorderMilestone = (sourceId: string, targetId: string, edge: 'before'|'after') => {
    const ids = (project.milestones ?? []).map(item => item.id)
    const withoutSource = ids.filter(id => id !== sourceId)
    const targetIndex = withoutSource.indexOf(targetId)
    if (targetIndex < 0) return
    withoutSource.splice(targetIndex + (edge === 'after' ? 1 : 0), 0, sourceId)
    if (withoutSource.every((id, index) => id === ids[index])) return
    void onReorderMilestones(project.id, withoutSource)
  }

  return <TooltipProvider delayDuration={450} skipDelayDuration={400}><aside aria-label="Project sidebar" className="project-details-sidebar">
    <SidebarSection compact onToggle={() => setPropertiesOpen(value => !value)} open={propertiesOpen} title="Properties" action={<ProjectDependencyMenu onUpdate={updateProperty} onUpdateProject={updateProject} project={project} projectRelations={projectRelations} projects={projects} viewer={viewer}/> }>
      <SidebarPropertiesBoundary>
        <ChatWorkspace.Provider value={data}>
          <SidebarProperties canEditInitiatives={viewerCanEditInitiatives()} canInvite={viewerCanInvite()}
            onPickerRequestHandled={onPickerRequestHandled} pickerRequest={pickerRequest} featureFlags={featureFlags}
            initiatives={initiatives} integrationConnections={integrationConnections} labelGroups={labelGroups} labels={labels}
            onCreateLabel={onCreateLabel ? createLabel : undefined} onUpdate={updateProperty} project={project}
            projects={projectStatuses.length ? undefined : projects} projectStatuses={projectStatuses} teams={teams} users={users}/>
        </ChatWorkspace.Provider>
      </SidebarPropertiesBoundary>
      <ProjectDependencyRows blockedBy={blockedByProjects} blocking={blockingProjects} onUpdate={onUpdate} onUpdateProject={onUpdateProject} project={project} projectRelations={projectRelations}/>
    </SidebarSection>

    <SidebarSection className="is-milestones" onToggle={() => setMilestonesOpen(value => !value)} open={milestonesOpen} title="Milestones" action={<FlowTooltip label={t('Create new project milestone')}><button aria-label="Add milestone" data-project-milestone-add onClick={() => { setMilestonesOpen(true); setMilestoneEditor('new') }} type="button"><svg aria-hidden="true" height="16" viewBox="0 0 16 16" width="16"><use href="#plus"/></svg></button></FlowTooltip>}>
      <div className="project-details-sidebar__milestones">
        <AnimatedMilestones items={project.milestones ?? []}>{(milestone) => {
          const stats = milestoneSummary(milestone.id)
          if (milestoneEditor !== 'new' && milestoneEditor?.id === milestone.id) return <MilestoneEditor key={milestone.id} milestone={milestone} onCancel={() => setMilestoneEditor(undefined)} onSubmit={async input => { await onUpdateMilestone(project.id, milestone.id, input); setMilestoneEditor(undefined) }} progress={stats.progress}/>
          return <MilestoneRow disabled={Boolean(milestoneEditor)} dragging={draggingMilestoneId === milestone.id} dropEdge={milestoneDrop?.id === milestone.id ? milestoneDrop.edge : undefined} key={milestone.id} milestone={milestone} onConvert={async () => { await onConvertMilestone(project.id, milestone.id); toast.success('Milestone converted to project') }} onDelete={() => onDeleteMilestone(project.id, milestone.id)} onDragEnd={() => { setDraggingMilestoneId(undefined); setMilestoneDrop(undefined) }} onDragOver={(event) => { if (!draggingMilestoneId || draggingMilestoneId === milestone.id) return; event.preventDefault(); event.dataTransfer.dropEffect = 'move'; const rect = event.currentTarget.getBoundingClientRect(); setMilestoneDrop({ id: milestone.id, edge: event.clientY < rect.top + rect.height / 2 ? 'before' : 'after' }) }} onDragStart={(event) => { setDraggingMilestoneId(milestone.id); event.dataTransfer.effectAllowed = 'move'; event.dataTransfer.setData('text/plain', milestone.id) }} onDrop={(event) => { event.preventDefault(); const sourceId = draggingMilestoneId ?? event.dataTransfer.getData('text/plain'); if (sourceId && milestoneDrop) reorderMilestone(sourceId, milestone.id, milestoneDrop.edge); setDraggingMilestoneId(undefined); setMilestoneDrop(undefined) }} onEdit={() => setMilestoneEditor(milestone)} onMove={async targetProjectId => { await onMoveMilestone(project.id, milestone.id, targetProjectId); toast.success('Milestone moved') }} onOpenIssues={() => onOpenMilestoneIssues(milestone.id)} onUpdateDate={targetDate => onUpdateMilestone(project.id, milestone.id, { targetDate })} projects={otherProjects} stats={stats}/>
        }}</AnimatedMilestones>
        {milestoneEditor === 'new' && <MilestoneEditor onCancel={() => setMilestoneEditor(undefined)} onSubmit={async input => { await onCreateMilestone(project.id, input as { name: string; description?: string; targetDate?: string }); setMilestoneEditor(undefined) }} progress={0}/>}
        {(project.milestones?.length ?? 0) > 0 && <div aria-label={`No milestone ${unassignedMilestoneStats.count} issues`} className="project-details-sidebar__milestone is-unassigned" role="button" tabIndex={0} onClick={() => onOpenMilestoneIssues()} onKeyDown={event => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); onOpenMilestoneIssues() } }}><MilestoneProgressIcon className="project-details-sidebar__milestone-icon" unassigned/><strong>No milestone</strong>{unassignedMilestoneStats.count > 0 && <span>{unassignedMilestoneStats.count}</span>}</div>}
        {!project.milestones?.length && !milestoneEditor && <div className="project-details-sidebar__milestone-empty"><p>Add milestones to organize work within your project and break it into more granular stages.</p><a href="https://flow.app/docs/project-milestones" rel="noreferrer" target="_blank">Learn more</a></div>}
      </div>
    </SidebarSection>

    {showSummarySections && scopeCount > 0 && <SidebarSection onToggle={() => setProgressOpen(value => !value)} open={progressOpen} title="Progress">
      <div className="project-details-sidebar__progress">
        <div className="project-details-sidebar__stats"><span><i className="is-scope"/>Scope<strong>{scopeCount}</strong></span><span><i className="is-started"/>Started<strong>{started}</strong></span><span><i className="is-completed"/>Completed<strong>{completed}</strong></span></div>
        {progressHistory.loading && <p role="status">{t('Loading progress history…')}</p>}
        {progressHistory.error && <p role="status">{t('Could not load progress history')}</p>}
        {shouldShowProgressGraph(project, progressHistory.history) && <ProgressChart issues={projectIssues} progress={project.progress} start={project.startDate} target={project.targetDate} persistedHistory={progressHistory.history}/>}
        <div aria-label="Progress grouping" className="project-details-sidebar__segments" role="tablist"><button aria-selected={progressTab === 'assignees'} onClick={() => setProgressTab('assignees')} role="tab" type="button">Assignees</button><button aria-selected={progressTab === 'labels'} onClick={() => setProgressTab('labels')} role="tab" type="button">Labels</button></div>
        <div className="project-details-sidebar__breakdown">{progressTab === 'assignees' ? assignees.map(user =>
          <ProgressBreakdownRow totals={issueSummary?.assignees[user.id] ?? localTotals.assignees.get(user.id) ?? EMPTY_TOTALS} icon={<Avatar id={user.id} name={user.displayName}/>} key={user.id} label={user.displayName} onOpen={() => onOpenIssueFilter('assignee', user.id, user.displayName)}/>
        ) : issueLabels.map(label =>
          <ProgressBreakdownRow totals={issueSummary?.labels[label.id] ?? localTotals.labels.get(label.id) ?? EMPTY_TOTALS} icon={<i className="project-details-sidebar__label-dot" style={{ background: label.color }}/>} key={label.id} label={label.name} onOpen={() => onOpenIssueFilter('labels', label.id, label.name)}/>
        )}{progressTab === 'assignees' && !assignees.length && <p>No assigned issues</p>}{progressTab === 'labels' && !issueLabels.length && <p>No labels in scope</p>}</div>
      </div>
    </SidebarSection>}

    {showSummarySections && <SidebarSection onToggle={() => setActivityOpen(value => !value)} open={activityOpen} title="Activity" action={<button className="project-details-sidebar__see-all" onClick={() => onTabChange('activity')} type="button"><span>See all</span></button>}>
    <div className="project-details-sidebar__activity">{events.slice(0, 6).map(event => <div key={event.id}>{event.kind === 'created' ? <ProjectIcon aria-hidden="true" className="project-details-sidebar__activity-glyph" size={16} style={project.color ? { color: project.color } : undefined}/> : event.kind === 'comment' ? <MessageSquare aria-hidden="true" className="project-details-sidebar__activity-glyph" size={16} strokeWidth={1.5}/> : <Avatar id={event.actorId} name={event.actor}/>}<p><strong data-i18n-ignore>{event.actor}</strong> {event.text} <time>· {event.date}</time></p></div>)}</div>
    </SidebarSection>}
  </aside></TooltipProvider>
}

function dependencyProjects(project: Project, projects: Project[], relations: ProjectRelation[] = []) {
  const blockedByIds = new Set(project.dependencyIds ?? [])
  const blockingIds = new Set(projects.filter(item => (item.dependencyIds ?? []).includes(project.id)).map(item => item.id))
  for (const relation of relations) {
    const type = relation.type
    if (type !== 'blocked_by' && type !== 'blocks' && type !== 'dependency') continue
    if (relation.projectId === project.id) {
      if (type === 'blocks') {
        blockingIds.add(relation.relatedProjectId)
        blockedByIds.delete(relation.relatedProjectId)
      } else {
        blockedByIds.add(relation.relatedProjectId)
        blockingIds.delete(relation.relatedProjectId)
      }
      continue
    }
    if (relation.relatedProjectId !== project.id) continue
    if (type === 'blocks') {
      blockedByIds.add(relation.projectId)
      blockingIds.delete(relation.projectId)
    } else {
      blockingIds.add(relation.projectId)
      blockedByIds.delete(relation.projectId)
    }
  }
  return {
    blockedBy: projects.filter(item => blockedByIds.has(item.id)),
    blocking: projects.filter(item => blockingIds.has(item.id)),
  }
}

function ProjectDependencyRows({ blockedBy, blocking, onUpdate, onUpdateProject, project, projectRelations }: {
  blockedBy: Project[]
  blocking: Project[]
  onUpdate: (input: ProjectMutationInput) => Promise<void>
  onUpdateProject: ProjectDetailProps['onUpdate']
  project: Project
  projectRelations?: ProjectRelation[]
}) {
  if (!blockedBy.length && !blocking.length) return null
  const workspaceKey = window.location.pathname.split('/').filter(Boolean)[0] ?? ''
  const remove = async (item: Project, direction: ProjectDependencyDirection) => {
    const relation = findDependencyRelation(project.id, item.id, direction, projectRelations)
    if (relation && projectRelations) {
      const ownerRelations = ownedDependencyInputs(relation.projectId, projectRelations, relation.projectId === project.id ? project : item)
      try {
        await (relation.projectId === project.id
          ? onUpdate({ dependencyRelations: ownerRelations.filter(candidate => candidate.projectId !== relation.relatedProjectId) })
          : onUpdateProject(relation.projectId, { dependencyRelations: ownerRelations.filter(candidate => candidate.projectId !== relation.relatedProjectId) }))
      } catch (error) {
        toast.error('Could not remove project dependency', { description: error instanceof Error ? error.message : undefined })
      }
      return
    }
    if (direction === 'blockedBy') await onUpdate({ dependencyIds: (project.dependencyIds ?? []).filter(id => id !== item.id) })
    else await onUpdateProject(item.id, { dependencyIds: (item.dependencyIds ?? []).filter(id => id !== project.id) })
  }
  const changeDirection = async (item: Project, direction: ProjectDependencyDirection) => {
    try {
      const relation = findDependencyRelation(project.id, item.id, direction, projectRelations)
      if (relation && projectRelations) {
        const ownerRelations = ownedDependencyInputs(relation.projectId, projectRelations, relation.projectId === project.id ? project : item)
        const flippedType = relation.type === 'blocks' ? 'blocked_by' : 'blocks'
        const nextRelations = ownerRelations.filter(candidate => candidate.projectId !== relation.relatedProjectId)
        nextRelations.push({ projectId: relation.relatedProjectId, type: flippedType })
        await (relation.projectId === project.id
          ? onUpdate({ dependencyRelations: nextRelations })
          : onUpdateProject(relation.projectId, { dependencyRelations: nextRelations }))
        return
      }
      if (direction === 'blockedBy') {
        await onUpdateProject(item.id, { dependencyIds: [...new Set([...(item.dependencyIds ?? []), project.id])] })
        await onUpdate({ dependencyIds: (project.dependencyIds ?? []).filter(id => id !== item.id) })
      } else {
        await onUpdate({ dependencyIds: [...new Set([...(project.dependencyIds ?? []), item.id])] })
        await onUpdateProject(item.id, { dependencyIds: (item.dependencyIds ?? []).filter(id => id !== project.id) })
      }
    } catch (error) {
      toast.error('Could not update project dependency', { description: error instanceof Error ? error.message : undefined })
    }
  }
  const group = (label: 'Blocked by'|'Blocking', items: Project[], direction: ProjectDependencyDirection) => items.length ? <section className="project-dependency-group">
    <h4>{label}</h4>
    {items.map(item => <div className="project-dependency-row" key={`${direction}-${item.id}`}>
      <a aria-label={item.name} href={`/${workspaceKey}/project/${item.slugId}/overview`}><ViewGlyph color={item.color} icon={normalizeProjectIcon(item.icon)}/><span data-i18n-ignore>{item.name}</span></a>
      <DropdownMenu.Root><DropdownMenu.Trigger asChild><button aria-label="Menu" className="project-dependency-row__menu-trigger" type="button"><MoreHorizontal size={12}/></button></DropdownMenu.Trigger><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="project-detail-page__menu project-dependency-row__menu" collisionPadding={10} onCloseAutoFocus={event => event.preventDefault()} sideOffset={-2}>
        <DropdownMenu.Item onSelect={() => void changeDirection(item, direction)}><ProjectIcon size={16}/><span>{direction === 'blockedBy' ? 'Change to blocking' : 'Change to blocked by'}</span></DropdownMenu.Item>
        <DropdownMenu.Item onSelect={() => void remove(item, direction)}><X size={16}/><span>Remove dependency</span></DropdownMenu.Item>
      </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root>
    </div>)}
  </section> : null
  return <div className="project-details-sidebar__dependencies">{group('Blocked by', blockedBy, 'blockedBy')}{group('Blocking', blocking, 'blocking')}</div>
}

function ownedDependencyInputs(ownerId: string, relations: ProjectRelation[] = [], fallback?: Project) {
  const inputs = relations.filter(relation => relation.projectId === ownerId && (relation.type === 'blocked_by' || relation.type === 'blocks' || relation.type === 'dependency')).map(relation => ({ projectId: relation.relatedProjectId, type: relation.type === 'blocks' ? 'blocks' as const : 'blocked_by' as const }))
  const represented = new Set(inputs.map(item => item.projectId))
  for (const projectId of fallback?.dependencyIds ?? []) {
    if (!represented.has(projectId)) inputs.push({ projectId, type: 'blocked_by' })
  }
  return inputs
}

function findDependencyRelation(projectId: string, relatedProjectId: string, direction: ProjectDependencyDirection, relations: ProjectRelation[] = []) {
  const wanted = direction === 'blockedBy' ? 'blocked_by' : 'blocks'
  const direct = relations.find(relation => relation.projectId === projectId && relation.relatedProjectId === relatedProjectId && (relation.type === wanted || wanted === 'blocked_by' && relation.type === 'dependency'))
  if (direct) return direct
  const inverse = wanted === 'blocked_by' ? 'blocks' : 'blocked_by'
  return relations.find(relation => relation.projectId === relatedProjectId && relation.relatedProjectId === projectId && (relation.type === inverse || inverse === 'blocked_by' && relation.type === 'dependency'))
}

function findAnyDependencyRelation(projectId: string, relatedProjectId: string, relations: ProjectRelation[] = []) {
  return relations.find(relation => relation.projectId === projectId && relation.relatedProjectId === relatedProjectId && (relation.type === 'blocked_by' || relation.type === 'blocks' || relation.type === 'dependency'))
    ?? relations.find(relation => relation.projectId === relatedProjectId && relation.relatedProjectId === projectId && (relation.type === 'blocked_by' || relation.type === 'blocks' || relation.type === 'dependency'))
}

function MilestoneRow({ disabled, dragging, dropEdge, milestone, onConvert, onDelete, onDragEnd, onDragOver, onDragStart, onDrop, onEdit, onMove, onOpenIssues, onUpdateDate, projects, stats }: {
  disabled: boolean
  dragging: boolean
  dropEdge?: 'before'|'after'
  milestone: ProjectMilestone
  onConvert: () => Promise<void>
  onDelete: () => Promise<void>
  onDragEnd: () => void
  onDragOver: (event: DragEvent<HTMLDivElement>) => void
  onDragStart: (event: DragEvent<HTMLDivElement>) => void
  onDrop: (event: DragEvent<HTMLDivElement>) => void
  onEdit: () => void
  onMove: (targetProjectId: string) => Promise<void>
  onOpenIssues: () => void
  onUpdateDate: (targetDate: string) => Promise<ProjectMilestone>
  projects: Project[]
  stats: MilestoneStats
}) {
  const [dateDialogOpen, setDateDialogOpen] = useState(false)
  // The reference app explains the row's progress in a tooltip beside the sidebar.
  return <FlowTooltip contentClassName="project-milestone-stats-tip" disabled={disabled || dragging} label={<span className="project-milestone-stats-tip__lines"><strong>{`${stats.progress}% progress`}</strong><span>{`${stats.count} issues total`}</span>{stats.started !== undefined && <span>{`${stats.started} issues started`}</span>}<span>{`${stats.completed} issues completed`}</span></span>} side="left"><div aria-disabled={disabled} aria-label={`${milestone.name} ${stats.progress}% of ${stats.count}`} className="project-details-sidebar__milestone" data-disabled={disabled || undefined} data-dragging={dragging || undefined} data-drop-edge={dropEdge} draggable={!disabled} onClick={event => { if (!disabled && !(event.target as HTMLElement).closest('button,[role=menuitem]')) onOpenIssues() }} onDragEnd={onDragEnd} onDragOver={onDragOver} onDragStart={onDragStart} onDrop={onDrop} role="button" tabIndex={disabled ? -1 : 0} onKeyDown={event => { if (!disabled && (event.key === 'Enter' || event.key === ' ')) { event.preventDefault(); onOpenIssues() } }}>
    <div className="project-details-sidebar__milestone-summary"><MilestoneProgressIcon className="project-details-sidebar__milestone-icon" overdue={isMilestoneDateOverdue(milestone.targetDate)} progress={stats.progress}/><strong data-i18n-ignore>{milestone.name}</strong><span className="project-details-sidebar__milestone-stats"><span>{`${stats.progress}% of`}</span><button aria-label={`View ${stats.count} issues in ${milestone.name}`} onClick={event => { event.stopPropagation(); onOpenIssues() }} tabIndex={-1} type="button">{stats.count}</button></span><button className="project-details-sidebar__milestone-see-issues" onClick={event => { event.stopPropagation(); onOpenIssues() }} tabIndex={-1} type="button">See issues</button></div>
    {milestone.targetDate && <ProjectDatePicker buttonClassName="project-details-sidebar__milestone-date" contentClassName="project-details-sidebar__date-menu" label="Target date" onChange={targetDate => void onUpdateDate(targetDate)} side="left" value={milestone.targetDate}><span>{format(new Date(`${milestone.targetDate}T00:00:00`), 'MMM d')}</span></ProjectDatePicker>}
    <ProjectMilestoneMenu count={stats.count} milestone={milestone} onConvert={onConvert} onDelete={onDelete} onEdit={onEdit} onMove={onMove} onOpenIssues={onOpenIssues} onSetTargetDate={() => setDateDialogOpen(true)} projects={projects} trigger={<button aria-label={`${milestone.name} actions`} className="project-details-sidebar__milestone-actions" onClick={event => event.stopPropagation()} type="button"><MilestoneMenuIcon name="more-horizontal"/></button>} variant="sidebar"/>
    <MilestoneDateDialog milestone={milestone} onOpenChange={setDateDialogOpen} onSubmit={onUpdateDate} open={dateDialogOpen}/>
  </div></FlowTooltip>
}

function SidebarSection({ action, children, className = '', compact, onToggle, open, title }: { action?: ReactNode; children: ReactNode; className?: string; compact?: boolean; onToggle: () => void; open: boolean; title: string }) {
  return <section className={`project-details-sidebar__section ${compact ? 'is-compact' : ''} ${className}`.trim()}><header><button aria-expanded={open} aria-label={`${open ? 'Collapse' : 'Expand'} ${title.toLowerCase()} section`} onClick={onToggle} type="button"><span>{title}</span><DisclosureTriangle open={open}/></button>{action}</header><AnimatedCollapse open={open}>{children}</AnimatedCollapse></section>
}

type ProjectDependencyDirection = 'blockedBy' | 'blocking'

const ProjectDependencyMenu = memo(function ProjectDependencyMenu({ onUpdate, onUpdateProject, project, projectRelations, projects, viewer }: {
  onUpdate: (input: ProjectMutationInput) => Promise<void>
  onUpdateProject: ProjectDetailProps['onUpdate']
  project: Project
  projectRelations?: ProjectRelation[]
  projects: Project[]
  viewer: User
}) {
  const [open, setOpen] = useState(false)
  const [direction, setDirection] = useState<ProjectDependencyDirection>()
  const [query, setQuery] = useState('')
  const { t } = useI18n()
  const directions = [
    { id: 'blockedBy' as const, label: 'Blocked by…', icon: <IssueActionGlyph label="Blocked by…" fallback={<OctagonMinus size={16}/>} /> },
    { id: 'blocking' as const, label: 'Blocking…', icon: <IssueActionGlyph label="Blocking…" fallback={<Blocks size={16}/>} /> },
  ].filter(item => matchesSearch(query, [item.label], t))

  const reset = () => { setDirection(undefined); setQuery('') }
  // The reference app disables the Properties "+" when the workspace has no other project to depend on.
  if (!projects.some(item => !item.archivedAt && item.id !== project.id)) {
    return <FlowTooltip label={t('All projects are related to this project')}><button aria-disabled="true" aria-label="Add dependency" className="project-details-sidebar__add-dependency" data-disabled="" onClick={event => event.preventDefault()} type="button"><Plus className="project-overview__desktop-icon" size={14}/><ReferencePlus/></button></FlowTooltip>
  }
  return <DropdownMenu.Root open={open} onOpenChange={next => { setOpen(next); if (!next) reset() }}>
    <FlowTooltip disabled={open} label={t('Add dependency')}><DropdownMenu.Trigger asChild><button aria-label="Add dependency" type="button"><Plus className="project-overview__desktop-icon" size={14}/><ReferencePlus/></button></DropdownMenu.Trigger></FlowTooltip>
    <DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="end" className="project-detail-page__menu project-dependency-menu" collisionPadding={10} sideOffset={4}>
      <div className="project-dependency-menu__search"><input aria-label="Dependencies…" autoFocus onChange={event => setQuery(event.target.value)} onKeyDown={event => event.stopPropagation()} placeholder="Dependencies…" value={query}/></div>
      <div className="project-dependency-menu__directions">{directions.map(item => <DropdownMenu.Sub key={item.id} open={direction === item.id} onOpenChange={next => setDirection(current => next ? item.id : current === item.id ? undefined : current)}>
          <DropdownMenu.SubTrigger className="project-dependency-menu__direction"><span className="project-dependency-menu__item-background"/>{item.icon}<span>{item.label}</span><ChevronRight size={13}/></DropdownMenu.SubTrigger>
          <DropdownMenu.Portal><DropdownMenu.SubContent data-flow-motion="floating" alignOffset={-61} className="project-detail-page__menu project-dependency-projects" collisionPadding={10} sideOffset={3}>
          <DependencyProjectPicker direction={item.id} onUpdate={onUpdate} onUpdateProject={onUpdateProject} project={project} projectRelations={projectRelations} projects={projects} viewer={viewer}/>
          </DropdownMenu.SubContent></DropdownMenu.Portal>
        </DropdownMenu.Sub>)}
        {!directions.length && <DropdownMenu.Label>No results</DropdownMenu.Label>}
      </div>
    </DropdownMenu.Content></DropdownMenu.Portal>
  </DropdownMenu.Root>
})

export function DependencyProjectPicker({ direction, onUpdate, onUpdateProject, project, projectRelations, projects, viewer }: {
  direction: ProjectDependencyDirection
  onUpdate: (input: ProjectMutationInput) => Promise<void>
  onUpdateProject: ProjectDetailProps['onUpdate']
  project: Project
  projectRelations?: ProjectRelation[]
  projects: Project[]
  viewer: User
}) {
  const [query, setQuery] = useState('')
  const candidates = projects.filter(item => !item.archivedAt && item.id !== project.id && item.name.toLowerCase().includes(query.trim().toLowerCase()))
  const yourProjects = candidates.filter(item => item.lead?.id === viewer.id || (item.memberIds ?? []).includes(viewer.id))
  const otherProjects = candidates.filter(item => !yourProjects.includes(item))
  const checked = (candidate: Project) => Boolean(findDependencyRelation(project.id, candidate.id, direction, projectRelations)) || (direction === 'blockedBy' ? (project.dependencyIds ?? []).includes(candidate.id) : (candidate.dependencyIds ?? []).includes(project.id))
  const toggle = async (candidate: Project) => {
    const relation = findDependencyRelation(project.id, candidate.id, direction, projectRelations) ?? findAnyDependencyRelation(project.id, candidate.id, projectRelations)
    if (relation && projectRelations) {
      const desiredType = relation.projectId === project.id
        ? direction === 'blockedBy' ? 'blocked_by' : 'blocks'
        : direction === 'blockedBy' ? 'blocks' : 'blocked_by'
      const relationType = relation.type === 'blocks' ? 'blocks' : 'blocked_by'
      const ownerRelations = ownedDependencyInputs(relation.projectId, projectRelations, relation.projectId === project.id ? project : candidate)
      const nextRelations = ownerRelations.filter(item => item.projectId !== relation.relatedProjectId)
      if (relationType !== desiredType) nextRelations.push({ projectId: relation.relatedProjectId, type: desiredType })
      try {
        await (relation.projectId === project.id
          ? onUpdate({ dependencyRelations: nextRelations })
          : onUpdateProject(relation.projectId, { dependencyRelations: nextRelations }))
      } catch (error) {
        toast.error('Could not update project dependency', { description: error instanceof Error ? error.message : undefined })
      }
      return
    }
    if (!checked(candidate) && projectRelations) {
      const ownerRelations = ownedDependencyInputs(project.id, projectRelations, project)
      await onUpdate({ dependencyRelations: [...ownerRelations, { projectId: candidate.id, type: direction === 'blockedBy' ? 'blocked_by' : 'blocks' }] })
      return
    }
    if (direction === 'blockedBy') {
      await onUpdate({ dependencyIds: toggleId(project.dependencyIds ?? [], candidate.id) })
      return
    }
    try { await onUpdateProject(candidate.id, { dependencyIds: toggleId(candidate.dependencyIds ?? [], project.id) }) }
    catch (error) { toast.error('Could not update project dependency', { description: error instanceof Error ? error.message : undefined }) }
  }
  const rows = (items: Project[], label: string) => items.length ? <DropdownMenu.Group>
    <DropdownMenu.Label className="project-dependency-projects__group-label">{label}</DropdownMenu.Label>
    {items.map(candidate => <DropdownMenu.CheckboxItem checked={checked(candidate)} className="project-dependency-projects__item" key={candidate.id} onCheckedChange={() => void toggle(candidate)} onSelect={event => event.preventDefault()}>
      <span className="project-dependency-menu__item-background"/><span className="project-dependency-projects__checkbox">{checked(candidate) && <CheckboxMark/>}</span><span className="project-dependency-projects__label"><ViewGlyph color={candidate.color} icon={normalizeProjectIcon(candidate.icon)}/><span data-i18n-ignore>{candidate.name}</span></span>
    </DropdownMenu.CheckboxItem>)}
  </DropdownMenu.Group> : null

  return <>
    <div className="project-dependency-menu__search is-visible"><input aria-label={direction === 'blockedBy' ? 'Mark as blocked by…' : 'Mark as blocking…'} autoFocus onChange={event => setQuery(event.target.value)} onKeyDown={event => event.stopPropagation()} placeholder={direction === 'blockedBy' ? 'Mark as blocked by…' : 'Mark as blocking…'} value={query}/></div>
    <div className="project-dependency-projects__list">{rows(yourProjects, 'Your projects')}{rows(otherProjects, 'Other projects')}{!candidates.length && <DropdownMenu.Label>No projects found</DropdownMenu.Label>}</div>
  </>
}

function ReferencePlus({ size = 14 }: { size?: number }) {
  return <svg aria-hidden="true" className="project-overview__mobile-icon" fill="currentColor" height={size} viewBox="0 0 16 16" width={size}><use href="#plus"/></svg>
}

const SidebarProperties = memo(function SidebarProperties({ canEditInitiatives, canInvite, featureFlags, initiatives, integrationConnections, labelGroups, labels, onCreateLabel, onPickerRequestHandled, onUpdate, pickerRequest, project, projects, projectStatuses, teams, users }: { canEditInitiatives: boolean; canInvite: boolean; onPickerRequestHandled?: () => void; pickerRequest?: ProjectPickerRequest; featureFlags?: Record<string, boolean>; initiatives: Initiative[]; integrationConnections: IntegrationConnection[]; labelGroups: LabelGroup[]; labels: IssueLabel[]; onCreateLabel?: ProjectDetailProps['onCreateLabel']; onUpdate: (input: ProjectMutationInput) => Promise<void>; project: Project; projects?: Project[]; projectStatuses: ProjectStatus[]; teams: Team[]; users: User[] }) {
  const { formatDate, locale, t } = useI18n()
  const statuses = uniqueById(projectStatuses.length ? projectStatuses : (projects ?? []).map(item => item.status))
  const currentStatus = projectStatuses.find(status => status.id === project.status.id) ?? project.status
  const customStatus = !isBuiltInProjectStatus(currentStatus.name, currentStatus.type)
  const memberIds = project.memberIds ?? []
  const teamIds = project.teamIds ?? []
  const members = users.filter(user => memberIds.includes(user.id))
  const memberOption = useProjectMemberOptions(project)
  const selectedMemberIds = [...new Set([...memberIds, ...(project.lead?.id ? [project.lead.id] : [])])]
  const selectedTeams = teams.filter(team => teamIds.includes(team.id))
  const selectedInitiatives = project.initiatives ?? []
  const shortcuts = projectShortcutLabels()
  const [statusOpen, setStatusOpen] = useProjectPickerOpen('status', pickerRequest, onPickerRequestHandled)
  const [priorityOpen, setPriorityOpen] = useProjectPickerOpen('priority', pickerRequest, onPickerRequestHandled)
  const [leadOpen, setLeadOpen] = useProjectPickerOpen('lead', pickerRequest, onPickerRequestHandled)
  const [membersOpen, setMembersOpen] = useProjectPickerOpen('members', pickerRequest, onPickerRequestHandled)
  const [startDateOpen, setStartDateOpen] = useProjectPickerOpen('startDate', pickerRequest, onPickerRequestHandled)
  const [targetDateOpen, setTargetDateOpen] = useProjectPickerOpen('targetDate', pickerRequest, onPickerRequestHandled)
  const [labelsOpen, setLabelsOpen] = useProjectPickerOpen('labels', pickerRequest, onPickerRequestHandled)
  const [initiativesOpen, setInitiativesOpen] = useState(false)
  const phone = usePhoneLayout()
  const startDatePicker = <ProjectDatePicker align="start" buttonClassName={project.startDate ? '' : 'is-empty'} contentClassName="project-details-sidebar__date-menu" label="Start date" max={project.targetDate} open={startDateOpen} onOpenChange={setStartDateOpen} tooltip="Start date" tooltipShortcut={shortcuts.startDate} onChange={(startDate, startDateResolution) => void onUpdate({ startDate, startDateResolution: startDateResolution ?? '' })} resolution={project.startDateResolution} side="left" value={project.startDate}><CalendarIcon size={16} variant="start"/><span>{formatProjectDate(project.startDate, project.startDateResolution, 'Start', locale, formatDate)}</span></ProjectDatePicker>
  const targetDatePicker = <ProjectDatePicker align="start" buttonClassName={project.targetDate ? '' : 'is-empty'} contentClassName="project-details-sidebar__date-menu" label="Target date" min={project.startDate} open={targetDateOpen} onOpenChange={setTargetDateOpen} tooltip={project.targetDate ? 'Change target date' : 'Add target date'} tooltipShortcut={shortcuts.targetDate} onChange={(targetDate, targetDateResolution) => void onUpdate({ targetDate, targetDateResolution: targetDateResolution ?? '' })} resolution={project.targetDateResolution} side="left" value={project.targetDate}><CalendarIcon size={16}/><span>{formatProjectDate(project.targetDate, project.targetDateResolution, locale === 'zh-CN' ? t('Target date') : 'Target', locale, formatDate)}</span></ProjectDatePicker>
  const initiativeColor = initiatives.find(item => item.id === selectedInitiatives[0])?.color
  const initiativeTrigger = <><ViewGlyph className="project-overview__desktop-icon" color={initiativeColor} icon={initiatives.find(item => item.id === selectedInitiatives[0])?.icon || 'Initiative'}/><svg aria-hidden="true" className="project-overview__mobile-icon" fill="currentColor" height="16" style={initiativeColor ? { color: initiativeColor } : undefined} viewBox="0 0 16 16" width="16"><use href="#Initiative"/></svg><span data-i18n-ignore={selectedInitiatives.length===1||undefined}>{selectedInitiatives.length===1?initiatives.find(item=>item.id===selectedInitiatives[0])?.name??'No initiative':selectedInitiatives.length?`${selectedInitiatives.length} initiatives`:'No initiative'}</span></>
  // Without the permission the property is a value, not a button, like a one-team workspace's Teams.
  const initiativeMenu = canEditInitiatives ? <PropertyMenu hideSearch multiple label="Initiatives" emptyLabel="No matching initiatives" value={selectedInitiatives.length===1?initiatives.find(item=>item.id===selectedInitiatives[0])?.name??'No initiative':selectedInitiatives.length?`${selectedInitiatives.length} initiatives`:'No initiative'} valueIsEntityName={selectedInitiatives.length===1} selectedIds={selectedInitiatives} triggerClassName="project-details-sidebar__property-trigger" surfaceClassName="project-details-sidebar__property-menu is-members is-initiatives" side="left" alignOffset={-4} searchPlaceholder="Change initiatives…" searchShortcut="P, then N" open={initiativesOpen} onOpenChange={setInitiativesOpen} trigger={initiativeTrigger} icon={<ViewGlyph color={initiativeColor} icon={initiatives.find(item => item.id === selectedInitiatives[0])?.icon || 'Initiative'} />} options={initiatives.map(item=>({id:item.id,label:item.name,icon:<ViewGlyph color={item.color} icon={item.icon || 'Initiative'}/>,groupLabel:initiativeStatusLabel(item.status),i18nIgnore:true}))} onChange={initiativeId=>void onUpdate({initiatives:toggleId(selectedInitiatives,initiativeId)})}/> : <FlowTooltip label={initiatives.filter(item => selectedInitiatives.includes(item.id)).map(item => item.name).join(', ')}><button aria-disabled="true" className="project-details-sidebar__property-trigger" onClick={event => event.preventDefault()} type="button">{initiativeTrigger}</button></FlowTooltip>
  return <div className="project-details-sidebar__properties">
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Status</span><PropertyMenu label="Status" value={currentStatus.name} valueIsEntityName={customStatus} selectedId={currentStatus.id} triggerClassName="project-details-sidebar__property-trigger is-status" surfaceClassName="project-details-sidebar__property-menu is-standard" side="left" alignOffset={-4} searchPlaceholder="Change status…" searchShortcut="P, then S" open={statusOpen} onOpenChange={setStatusOpen} tooltip={t('Change project status')} tooltipShortcut={shortcuts.status} trigger={<><ProjectStatusIcon color={currentStatus.color} name={currentStatus.name} size={16} type={currentStatus.type}/><span data-i18n-ignore={customStatus || undefined}>{currentStatus.name}</span></>} icon={<ProjectStatusIcon color={currentStatus.color} name={currentStatus.name} size={14} type={currentStatus.type}/>} options={statuses.map((status, index) => ({ id: status.id, label: status.name, i18nIgnore: !isBuiltInProjectStatus(status.name, status.type), icon: <ProjectStatusIcon color={projectStatusOptionColor(status, currentStatus)} name={status.name} size={16} type={status.type}/>, shortcut: String(index + 1) }))} onChange={statusId => void onUpdate({ statusId })}/></div>
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Priority</span><PropertyMenu label="Priority" value={project.priorityLabel} selectedId={String(project.priority)} triggerClassName="project-details-sidebar__property-trigger" surfaceClassName="project-details-sidebar__property-menu is-standard" side="left" alignOffset={-4} searchPlaceholder="Change priority…" searchShortcut="P, then P" open={priorityOpen} onOpenChange={setPriorityOpen} tooltip={t('Change project priority')} tooltipShortcut={shortcuts.priority} trigger={<><PriorityIcon priority={project.priority} size={16}/><span>{project.priorityLabel}</span></>} icon={<PriorityIcon priority={project.priority} size={14}/>} options={[0,1,2,3,4].map(priority => ({ id: String(priority), label: PRIORITY_LABELS[priority], icon: <PriorityIcon priority={priority} size={16}/>, shortcut: String(priority) }))} onChange={priority => void onUpdate({ priority: Number(priority) })}/></div>
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Lead</span><ProjectLeadPicker emptyTriggerLabel="Add lead" value={project.lead} users={users} teamIds={project.teamIds} onChange={leadId => onUpdate({ leadId })} onInvite={inviteProjectMember} triggerClassName={`project-details-sidebar__property-trigger${project.lead ? '' : ' is-empty'}`} side="left" alignOffset={-4} open={leadOpen} onOpenChange={setLeadOpen} tooltip={t('Set project lead')} tooltipShortcut={shortcuts.lead}/></div>
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Members</span><PropertyMenu multiple label="Members" value={members.length === 1 ? members[0].displayName : members.length ? `${members.length} members` : 'Add members'} valueIsEntityName={members.length === 1} selectedIds={selectedMemberIds} triggerClassName={`project-details-sidebar__property-trigger is-members${members.length ? '' : ' is-empty'}`} surfaceClassName="project-details-sidebar__property-menu is-members" side="left" alignOffset={-4} hideSearch searchPlaceholder="Change members…" searchShortcut="P, then M" open={membersOpen} onOpenChange={setMembersOpen} tooltip={t('Change project members')} tooltipShortcut={shortcuts.members} trigger={<>{members[0] ? <Avatar id={members[0].id} name={members[0].displayName}/> : <MembersIcon size={16}/>}<span data-i18n-ignore={members.length === 1 ? true : undefined}>{members.length === 1 ? members[0].displayName : members.length ? `${members.length} members` : 'Add members'}</span></>} icon={members[0] ? <Avatar id={members[0].id} name={members[0].displayName}/> : <MembersIcon size={14}/>} options={present => present ? [...users.flatMap(memberOption), ...(canInvite ? [{ id: '__invite-project-member__', label: 'Invite and add…', icon: <Send size={14}/>, groupLabel: 'New user', action: true }] : [])] : []} onChange={memberId => { if (memberId === '__invite-project-member__') { inviteProjectMember(); return } if (memberId === project.lead?.id) return; void onUpdate({ memberIds: toggleId(memberIds, memberId) }) }}/></div>
    {phone ? <>
      <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Start date</span>{startDatePicker}</div>
      <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Target date</span>{targetDatePicker}</div>
    </> : <div className="project-details-sidebar__property-dates"><span>Dates</span><div>{startDatePicker}<span aria-hidden="true"><ArrowRight size={16} strokeWidth={1.5}/></span>{targetDatePicker}</div></div>}
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Teams</span>{teams.length===1?<FlowTooltip label={selectedTeams[0]?.name??teams[0].name}><button aria-disabled="true" className="project-details-sidebar__property-trigger" onClick={event => event.preventDefault()} type="button"><TeamIcon team={teams[0]} size={16}/><span data-i18n-ignore>{selectedTeams[0]?.name??teams[0].name}</span></button></FlowTooltip>:<ProjectTeamsPicker teams={teams.map(team => ({ id: team.id, name: team.name, key: team.key, color: team.color, icon: team.icon || 'Team' }))} teamIds={teamIds} onChange={nextTeamIds => void onUpdate({ teamIds: nextTeamIds })} triggerClassName="project-details-sidebar__property-trigger" surfaceClassName="project-details-sidebar__property-menu is-standard" side="left" alignOffset={-4} tooltip={selectedTeams.map(team => team.name).join(', ') || undefined} searchShortcut="P, then T"/>}</div>
    <ProjectChatPlatformProperty integrationConnections={integrationConnections} onUpdate={onUpdate} project={project}/>
    {featureFlags?.initiatives !== false && selectedInitiatives.length > 0 && <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Initiatives</span>{phone && canEditInitiatives ? <span className="project-details-sidebar__property-value-row">{initiativeMenu}<button aria-label="Add initiative" className="project-details-sidebar__property-add" onClick={() => setInitiativesOpen(true)} type="button"><ReferencePlus size={16}/></button></span> : initiativeMenu}</div>}
    <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Labels</span><DetailLabelControl changeLabelAction="changeLabelAction" host="project" isArchived={Boolean(project.archivedAt)} isReadOnly={Boolean(project.archivedAt)}><ProjectLabelControl sidebar addTooltip={t('Add labels')} addTooltipShortcut={shortcuts.labels} open={labelsOpen} onOpenChange={setLabelsOpen} labels={labels} labelGroups={labelGroups} selectedIds={project.labelIds ?? []} onCreateLabel={onCreateLabel} onChange={labelIds => void onUpdate({ labelIds })}/></DetailLabelControl></div>
  </div>
})

/** The project's chat property: its Slack channel, or its Lark/Feishu groups on those deployments. */
function ProjectChatPlatformProperty({ integrationConnections, onUpdate, project }: { integrationConnections: IntegrationConnection[]; onUpdate: (input: ProjectMutationInput) => Promise<void>; project: Project }) {
  const data = useContext(ChatWorkspace)
  const chat = useChatPlatform(data)
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  // The groups connected to this project, like the Slack property shows its #channel: every viewer of the project sees
  // them (the server lists active bindings only); only owners of the project's teams change them.
  const { groups = [], canManage, reload } = useChatProjectGroups(chat.provider, project.id)
  if (!chat.provider) return <ProjectSlackMenu integrationConnections={integrationConnections} onUpdate={onUpdate} project={project}/>
  const label = chat.format(t('{name} group'))
  // Nothing to show and nothing the viewer may connect: the property is a value, not a button, like a one-team workspace's Teams.
  const inert = canManage === false && !groups.length
  const value = groups.length === 1 ? groups[0].chatName || label : groups.length > 1 ? t('{count} groups').replace('{count}', () => String(groups.length)) : inert ? chat.format(t('No {name} group')) : chat.format(t('Connect {name} group'))
  return <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label" data-i18n-ignore>{chat.name}</span>
    <FlowTooltip label={inert ? t("Only owners of this project's teams can connect groups to it.") : label}><button aria-label={label} aria-disabled={inert || undefined} className={`project-details-sidebar__property-trigger${groups.length ? '' : ' is-empty'}`} type="button" onClick={event => { if (inert) event.preventDefault(); else setOpen(true) }}><IntegrationBrandIcon provider={chat.provider} size={16}/><span data-i18n-ignore={groups.length === 1 ? true : undefined}>{value}</span></button></FlowTooltip>
    <ProjectChatGroupDialog open={open} onOpenChange={next => { setOpen(next); if (!next) void reload() }} provider={chat.provider} project={project} data={data} canManage={canManage}/>
  </div>
}

const ProjectSlackMenu = memo(function ProjectSlackMenu({ integrationConnections, onUpdate, project }: { integrationConnections: IntegrationConnection[]; onUpdate: (input: ProjectMutationInput) => Promise<void>; project: Project }) {
  const channels = [...new Set(integrationConnections.filter(connection => connection.provider.toLowerCase() === 'slack' && connection.status === 'connected').flatMap(connection => connection.channels))]
  const integrationsHref = `/${location.pathname.split('/').filter(Boolean)[0]}/settings/integrations`
  const [open, setOpen] = useState(false)
  const { t } = useI18n()
  return <div className="project-details-sidebar__property"><span className="project-details-sidebar__property-label">Slack</span><DropdownMenu.Root open={open} onOpenChange={setOpen}><FlowTooltip disabled={open} label={t('Slack channel')}><DropdownMenu.Trigger asChild><button aria-label="Slack channel" className={`project-details-sidebar__property-trigger${project.slackChannelName ? '' : ' is-empty'}`} type="button"><SlackIcon size={16}/><span data-i18n-ignore={project.slackChannelName ? true : undefined}>{project.slackChannelName ? `#${project.slackChannelName}` : 'Slack channel'}</span></button></DropdownMenu.Trigger></FlowTooltip><DropdownMenu.Portal><DropdownMenu.Content data-flow-motion="floating" align="start" alignOffset={-4} className="project-detail-page__menu project-details-sidebar__slack-menu" side="left" sideOffset={4}>
    {channels.length ? channels.map(channel => <DropdownMenu.CheckboxItem checked={project.slackChannelId === channel} key={channel} onCheckedChange={() => void onUpdate({ slackChannelId: channel, slackChannelName: channel })}><SlackIcon size={16}/><span data-i18n-ignore>{channel}</span>{project.slackChannelId === channel && <CheckboxMark/>}</DropdownMenu.CheckboxItem>) : <DropdownMenu.Item asChild><AppLink href={integrationsHref}><SlackIcon size={16}/><span>Connect channel</span></AppLink></DropdownMenu.Item>}
    {project.slackChannelId && <DropdownMenu.Item onSelect={() => void onUpdate({ slackChannelId: '', slackChannelName: '' })}><X size={16}/><span>Disconnect channel</span></DropdownMenu.Item>}
    <DropdownMenu.Separator/><DropdownMenu.Item asChild><AppLink href={integrationsHref}><SlackIcon size={16}/><span>Manage Slack settings…</span></AppLink></DropdownMenu.Item>
  </DropdownMenu.Content></DropdownMenu.Portal></DropdownMenu.Root></div>
})

class SidebarPropertiesBoundary extends Component<{ children: ReactNode }, { error?: Error }> {
  state: { error?: Error } = {}
  static getDerivedStateFromError(error: Error) { return { error } }
  componentDidCatch(error: Error, info: ErrorInfo) { console.error('Project properties failed to render', error, info) }
  render() { return this.state.error ? <p className="project-details-sidebar__property-error">{this.state.error.message}</p> : this.props.children }
}

function MilestoneEditor({ milestone, onCancel, onSubmit, progress }: { milestone?: ProjectMilestone; onCancel: () => void; onSubmit: (input: { name?: string; description?: string; targetDate?: string }) => Promise<void>; progress: number }) {
  const [name, setName] = useState(milestone?.name ?? '')
  const [date, setDate] = useState(milestone?.targetDate ?? '')
  const [saving, setSaving] = useState(false)
  const submit = () => {
    if (!name.trim() || saving) return
    setSaving(true)
    void onSubmit({ name: name.trim(), targetDate: date }).finally(() => setSaving(false))
  }
  return <form className="project-details-sidebar__milestone-editor" onSubmit={event => { event.preventDefault(); submit() }}>
    <MilestoneProgressIcon className="project-details-sidebar__milestone-icon" overdue={isMilestoneDateOverdue(date)} progress={progress}/>
    <input autoFocus aria-label="Milestone name" disabled={saving} onChange={event => setName(event.target.value)} onKeyDown={event => { if (event.key === 'Escape') { event.preventDefault(); onCancel() } }} placeholder="Milestone name" value={name}/>
    <ProjectDatePicker buttonClassName="project-details-sidebar__milestone-editor-date" label="Target date" onChange={setDate} value={date}><span>{date ? format(new Date(`${date}T00:00:00`), 'MMM d') : 'No date'}</span></ProjectDatePicker>
    <button aria-label="Cancel" className="project-details-sidebar__milestone-editor-cancel" onClick={onCancel} type="button"><MilestoneMenuIcon name="close"/></button>
  </form>
}

function MilestoneDateDialog({ milestone, onOpenChange, onSubmit, open }: { milestone: ProjectMilestone; onOpenChange: (open: boolean) => void; onSubmit: (targetDate: string) => Promise<ProjectMilestone>; open: boolean }) {
  const now = useCurrentTime()
  const [initial] = useState(() => parseMilestoneDate(milestone.targetDate) ?? new Date())
  const [selected, setSelected] = useState(initial)
  const [cursor, setCursor] = useState(() => new Date(initial.getFullYear(), initial.getMonth(), 1))
  const [saving, setSaving] = useState(false)
  // Opening the dialog (or a new target date arriving while open) restarts from that date; compared during render.
  const [synced, setSynced] = useState({ targetDate: milestone.targetDate, open })
  if (synced.targetDate !== milestone.targetDate || synced.open !== open) {
    setSynced({ targetDate: milestone.targetDate, open })
    if (open) {
      const next = parseMilestoneDate(milestone.targetDate) ?? now
      setSelected(next)
      setCursor(new Date(next.getFullYear(), next.getMonth(), 1))
    }
  }
  const secondMonth = new Date(cursor.getFullYear(), cursor.getMonth() + 1, 1)
  const save = async () => {
    setSaving(true)
    try {
      await onSubmit(format(selected, 'yyyy-MM-dd'))
      onOpenChange(false)
    } finally { setSaving(false) }
  }
  return <Dialog.Root onOpenChange={onOpenChange} open={open}><Dialog.Portal>
    <Dialog.Overlay data-flow-motion="backdrop" className="project-milestone-date-dialog__overlay"/>
    <Dialog.Content data-flow-motion="dialog" aria-describedby={undefined} className="project-milestone-date-dialog" onOpenAutoFocus={event => event.preventDefault()}>
      <div className="project-milestone-date-dialog__surface"><form onSubmit={event => { event.preventDefault(); void save() }}>
        <div className="project-milestone-date-dialog__body">
          <Dialog.Title>Set {milestone.name} target date</Dialog.Title>
          <div className="project-milestone-date-dialog__calendars">
            <MilestoneCalendarMonth month={cursor} onSelect={setSelected} selected={selected}/>
            <MilestoneCalendarMonth month={secondMonth} onSelect={setSelected} selected={selected}/>
            <button aria-label="Previous month" className="project-milestone-date-dialog__previous" onClick={() => setCursor(new Date(cursor.getFullYear(), cursor.getMonth() - 1, 1))} type="button"><ChevronRight size={14}/></button>
            <button aria-label="Next month" className="project-milestone-date-dialog__next" onClick={() => setCursor(new Date(cursor.getFullYear(), cursor.getMonth() + 1, 1))} type="button"><ChevronRight size={14}/></button>
          </div>
        </div>
        <footer><Dialog.Close asChild><button type="button">Cancel</button></Dialog.Close><button className="is-primary" disabled={saving} type="submit">Set</button></footer>
      </form></div>
    </Dialog.Content>
  </Dialog.Portal></Dialog.Root>
}

function MilestoneCalendarMonth({ month, onSelect, selected }: { month: Date; onSelect: (date: Date) => void; selected: Date }) {
  const today = useCurrentTime()
  const { locale } = useI18n()
  const weekStart = firstWeekday(useUserPreferences().firstDay, locale)
  const weekdays = ['Su','Mo','Tu','We','Th','Fr','Sa']
  const days = milestoneMonthDays(month, weekStart)
  const monthLabel = format(month, 'MMMM yyyy')
  return <section className="project-milestone-date-dialog__month"><h3>{monthLabel}</h3><div aria-label={monthLabel} className="project-milestone-date-dialog__grid" role="grid">
    <div className="project-milestone-date-dialog__weekdays" role="row">{weekdays.slice(weekStart).concat(weekdays.slice(0, weekStart)).map(day => <span key={day} role="columnheader">{day}</span>)}</div>
    <div className="project-milestone-date-dialog__days">{days.map((date, index) => date ? <button aria-label={format(date, 'EEEE, MMMM do, yyyy')} aria-selected={sameMilestoneDay(date, selected)} className={sameMilestoneDay(date, selected) ? 'is-selected' : sameMilestoneDay(date, today) ? 'is-today' : ''} key={format(date, 'yyyy-MM-dd')} onClick={() => onSelect(date)} role="gridcell" type="button">{date.getDate()}</button> : <span aria-hidden="true" key={`empty-${index}`} role="gridcell"/>)}</div>
  </div></section>
}

function parseMilestoneDate(value?: string) { if (!value) return undefined; const date = new Date(`${value}T00:00:00`); return Number.isNaN(date.getTime()) ? undefined : date }
function sameMilestoneDay(left: Date, right: Date) { return left.getFullYear() === right.getFullYear() && left.getMonth() === right.getMonth() && left.getDate() === right.getDate() }
function milestoneMonthDays(month: Date, weekStart: number) {
  const first = new Date(month.getFullYear(), month.getMonth(), 1)
  const offset = (first.getDay() - weekStart + 7) % 7
  const count = new Date(month.getFullYear(), month.getMonth() + 1, 0).getDate()
  return Array.from({ length: 42 }, (_, index) => {
    const day = index - offset + 1
    return day > 0 && day <= count ? new Date(month.getFullYear(), month.getMonth(), day) : null
  })
}

function ProgressChart({ issues, persistedHistory, progress, start, target }: { issues: Issue[]; persistedHistory?: PersistedProgressHistory; progress: number; start?: string; target?: string }) {
  const chart = useMemo(() => buildProgressData(issues, start, target, persistedHistory), [issues, persistedHistory, start, target])
  const chartId = useId().replaceAll(':', '')
  const markers = [
    { axis: 'x' as const, value: chart.currentDate, lineStyle: { stroke: 'var(--progress-current-line)', strokeWidth: 1 } },
    { axis: 'x' as const, value: chart.targetDate, lineStyle: { stroke: 'var(--progress-target-line)', strokeWidth: 1 } },
  ]
  const defs = [
    { id: 'flowScopeGradient', type: 'linearGradient' as const, colors: [{ offset: 0, color: 'var(--progress-scope-fill)', opacity: .3 }, { offset: 20, color: 'var(--progress-scope-fill)', opacity: .1 }, { offset: 60, color: 'var(--progress-scope-fill)', opacity: 0 }] },
    { id: 'flowStartedGradient', type: 'linearGradient' as const, colors: [{ offset: 0, color: 'var(--progress-started)', opacity: .1 }, { offset: 28, color: 'var(--progress-started)', opacity: 0 }] },
    { id: 'flowCompletedGradient', type: 'linearGradient' as const, colors: [{ offset: 0, color: 'var(--progress-completed)', opacity: .4 }, { offset: 80, color: 'var(--progress-completed)', opacity: 0 }] },
    { id: 'flowTargetGradient', type: 'linearGradient' as const, colors: [{ offset: 0, color: 'transparent', opacity: 0 }] },
  ]
  const fill = [
    { match: { id: 'Scope' }, id: 'flowScopeGradient' },
    { match: { id: 'Started' }, id: 'flowStartedGradient' },
    { match: { id: 'Completed' }, id: 'flowCompletedGradient' },
    { match: { id: 'Target' }, id: 'flowTargetGradient' },
  ]
  const CompletionBars = (props: LineCustomSvgLayerProps<ProgressSeries>) => <ProgressCompletionBars {...props} changes={chart.completedChanges}/>
  const Forecast = (props: LineCustomSvgLayerProps<ProgressSeries>) => <ProgressForecastLayer {...props} chartId={chartId} completed={chart.forecast.completed} currentDate={chart.currentDate} endDate={chart.endDate} optimisticDate={chart.forecast.optimisticDate} pessimisticDate={chart.forecast.pessimisticDate} startDate={chart.startDate} targetDate={chart.targetDate} total={chart.forecast.total}/>

  return <div className="project-details-sidebar__chart">
    <ResponsiveLine<ProgressSeries>
      animate={false}
      ariaLabel={`${Math.round(progress * 100)}% project progress`}
      areaOpacity={1}
      axisBottom={{ tickPadding: 3, tickSize: 6, tickValues: [chart.startDate, chart.targetDate, chart.endDate].filter((date, index, dates) => dates.findIndex(item => item.getTime() === date.getTime()) === index), renderTick: tick => <ProgressAxisTick {...tick} endDate={chart.endDate}/> }}
      axisLeft={null}
      colors={['var(--progress-scope-line)', 'var(--progress-started)', 'var(--progress-completed)', 'var(--progress-completed)']}
      curve="monotoneX"
      data={chart.series}
      defs={defs}
      enableArea
      enableCrosshair={false}
      enableGridX={false}
      enableGridY={false}
      enablePoints={false}
      enableSlices="x"
      fill={fill}
      isInteractive
      layers={['markers', 'axes', 'areas', Forecast, ProgressLinesLayer, CompletionBars, ProgressActiveSliceLayer, 'slices']}
      lineWidth={1}
      margin={{ top: 38, right: 0, bottom: 30, left: 0 }}
      markers={markers}
      role="img"
      sliceTooltip={ProgressSliceTooltip}
      theme={{ axis: { ticks: { line: { stroke: 'var(--pd-label)', strokeWidth: 1 }, text: { fill: 'var(--pd-label)', fontSize: 12 } } }, tooltip: { container: { background: 'transparent', boxShadow: 'none', padding: 0 } } }}
      useMesh={false}
      xScale={{ type: 'time', format: 'native', precision: 'day', min: chart.startDate, max: chart.endDate }}
      yScale={{ type: 'linear', stacked: false, min: 0, max: chart.yMax }}
    />
  </div>
}

function ProgressLinesLayer({ lineGenerator, series }: LineCustomSvgLayerProps<ProgressSeries>) {
  return <g>{series.map(item => {
    const path = lineGenerator(item.data.map(point => point.position))
    const end = item.data[item.data.length - 1]?.position
    return <g key={item.id}><path className={`project-details-sidebar__progress-line is-${String(item.id).toLowerCase()}`} d={path ?? undefined}/>{!['Scope', 'Target'].includes(item.id) && end && <circle className={`project-details-sidebar__progress-end is-${String(item.id).toLowerCase()}`} cx={end.x} cy={end.y} r="2.5"/>}</g>
  })}</g>
}

function ProgressForecastLayer({ chartId, completed, currentDate, endDate, optimisticDate, pessimisticDate, startDate, targetDate, total, xScale, yScale, innerHeight }: LineCustomSvgLayerProps<ProgressSeries> & { chartId: string; completed: number; currentDate: Date; endDate: Date; optimisticDate?: Date; pessimisticDate?: Date; startDate: Date; targetDate: Date; total: number }) {
  const currentX = xScale(currentDate)
  const optimisticX = optimisticDate ? xScale(optimisticDate) : Number.NaN
  const pessimisticX = pessimisticDate ? xScale(pessimisticDate) : Number.NaN
  const targetX = xScale(targetDate)
  const endX = xScale(endDate)
  const hatchStart = Number.isFinite(targetX) && Number.isFinite(endX) && targetDate >= startDate ? targetX : Number.NaN
  const hatchEnd = Number.isFinite(targetX) && Number.isFinite(endX) && targetDate >= startDate ? endX : Number.NaN
  const hatchWidth = hatchEnd - hatchStart
  const hasForecast = Number.isFinite(currentX) && (Number.isFinite(optimisticX) || Number.isFinite(pessimisticX))
  const hasHatch = Number.isFinite(hatchStart) && hatchWidth > 0
  if (!hasForecast && !hasHatch) return null
  const patternId = `${chartId}-forecast-hatch`
  const maskId = `${chartId}-forecast-fade`
  const coneId = `${chartId}-prediction-cone`
  const completedY = yScale(completed)
  const totalY = yScale(total)
  return <g className="project-details-sidebar__forecast" pointerEvents="none">
    {hasHatch && <defs>
      <pattern height="5" id={patternId} patternTransform="rotate(28)" patternUnits="userSpaceOnUse" width="5">
        <line stroke="var(--progress-target-line)" strokeWidth="3" x1="0" x2="0" y1="0" y2="5"/>
      </pattern>
      <linearGradient id={maskId} x1="0" x2="1" y1="0" y2="0">
        <stop offset="0%" stopColor="white" stopOpacity=".75"/>
        <stop offset="65%" stopColor="white" stopOpacity=".34"/>
        <stop offset="100%" stopColor="white" stopOpacity="0"/>
      </linearGradient>
      <mask id={`${maskId}-mask`} maskUnits="userSpaceOnUse" x={hatchStart} y="0" width="80" height={innerHeight}>
        <rect fill={`url(#${maskId})`} height={innerHeight} width="80" x={hatchStart} y="0"/>
      </mask>
      {Number.isFinite(optimisticX) && Number.isFinite(pessimisticX) && <linearGradient id={coneId} x1="80%" x2="100%" y1="0%" y2="100%"><stop offset="5%" stopColor="var(--progress-completed)" stopOpacity="0"/><stop offset="80%" stopColor="var(--progress-completed)" stopOpacity=".2"/></linearGradient>}
    </defs>}
    {hasHatch && <rect className="project-details-sidebar__forecast-hatch" fill={`url(#${patternId})`} height={innerHeight} mask={`url(#${maskId}-mask)`} width={hatchWidth} x={hatchStart} y="0"/>}
    {Number.isFinite(optimisticX) && Number.isFinite(pessimisticX) && <polygon className="project-details-sidebar__prediction-cone" fill={`url(#${coneId})`} points={`${currentX},${completedY + 2.5} ${currentX},${completedY - 2.5} ${optimisticX},${totalY} ${pessimisticX},${totalY}`} stroke="var(--progress-completed)" strokeDasharray="2 1.5"/>}
  </g>
}

function ProgressAxisTick({ lineX, lineY, textY, tickIndex, endDate, value, x, y }: { lineX: number; lineY: number; textY: number; tickIndex: number; endDate: Date; value: Date | string | number; x: number; y: number }) {
  const date = value instanceof Date ? value : new Date(value)
  const isStart = tickIndex === 0
  const isEnd = date.getTime() === endDate.getTime()
  return <g transform={`translate(${x},${y})`}><line className="project-details-sidebar__axis-tick-line" x1="0" x2={lineX} y1="1.5" y2={lineY}/><text className="project-details-sidebar__axis-tick-label" dominantBaseline="text-before-edge" textAnchor={isStart ? 'start' : isEnd ? 'end' : 'middle'} transform={`translate(${isStart ? 2 : isEnd ? -2 : 0},${textY})`}>{format(date, 'MMM d')}</text></g>
}

function ProgressCompletionBars({ changes, innerHeight, xScale }: LineCustomSvgLayerProps<ProgressSeries> & { changes: { x: Date; y: number }[] }) {
  const maxChange = Math.max(1, ...changes.map(item => item.y))
  return <g>{changes.map(item => {
    if (!item.y) return null
    const height = Math.max(3, Math.round(innerHeight * .3 * item.y / maxChange))
    return <rect className="project-details-sidebar__completed-bar" height={height} key={item.x.toISOString()} rx="1" width="4" x={Math.round(xScale(item.x)) - 2} y={innerHeight - height}/>
  })}</g>
}

function ProgressActiveSliceLayer({ currentSlice, innerHeight }: LineCustomSvgLayerProps<ProgressSeries>) {
  if (!currentSlice) return null
  return <g className="project-details-sidebar__chart-hover" pointerEvents="none"><line x1={currentSlice.x} x2={currentSlice.x} y1="0" y2={innerHeight}/>{currentSlice.points.map(point => <circle className={`is-${String(point.seriesId).toLowerCase()}`} cx={point.x} cy={point.y} key={point.id} r="3"/>)}</g>
}

function ProgressSliceTooltip({ slice }: SliceTooltipProps<ProgressSeries>) {
  const date = slice.points[0]?.data.x as Date | undefined
  return <div className="project-details-sidebar__chart-tooltip"><time>{date ? format(date, 'MMM d, yyyy') : ''}</time>{slice.points.slice().reverse().map(point => <div key={point.id}><i className={`is-${String(point.seriesId).toLowerCase()}`}/><span>{point.seriesId}</span><strong>{point.data.y}</strong></div>)}</div>
}

function ProgressBreakdownRow({ totals, icon, label, onOpen }: { totals: BreakdownTotals; icon: ReactNode; label: string; onOpen: () => void }) {
  const { total: count, completed, started } = totals
  const percent = count ? Math.round(completed / count * 100) : 0
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => { if (event.key === 'Enter' || event.key === ' ') { event.preventDefault(); onOpen() } }
  return <div aria-label={`${label} ${percent}% of ${count}`} className="project-details-sidebar__breakdown-row" onClick={onOpen} onKeyDown={onKeyDown} role="button" tabIndex={0}>
    <div className="project-details-sidebar__breakdown-name">{icon}<span data-i18n-ignore>{label}</span><button onClick={event => { event.stopPropagation(); onOpen() }} tabIndex={-1} type="button">See issues</button></div>
    <ProgressRing completed={completed} engaged={started + completed} total={count}/><span className="project-details-sidebar__breakdown-percent">{`${percent}% of`}</span><button className="project-details-sidebar__breakdown-count" onClick={event => { event.stopPropagation(); onOpen() }} tabIndex={-1} type="button">{count}</button>
  </div>
}

function ProgressRing({ completed, engaged, total }: { completed: number; engaged: number; total: number }) {
  const circumference = 2 * Math.PI * 7
  const completeLength = total ? circumference * completed / total : 0
  const startedLength = total ? circumference * Math.max(0, engaged - completed) / total : 0
  const startedRotation = -90 + (total ? completed / total * 360 : 0)
  return <svg aria-hidden="true" className="project-details-sidebar__progress-ring" height="16" viewBox="0 0 16 16" width="16"><circle className="is-track" cx="8" cy="8" fill="none" r="7" strokeWidth="2"/><circle className="is-started" cx="8" cy="8" fill="none" r="7" strokeDasharray={`${startedLength} ${circumference}`} strokeLinecap="round" strokeWidth="2" transform={`rotate(${startedRotation} 8 8)`}/><circle className="is-completed" cx="8" cy="8" fill="none" r="7" strokeDasharray={`${completeLength} ${circumference}`} strokeLinecap="round" strokeWidth="2" transform="rotate(-90 8 8)"/></svg>
}

/** The sidebar's activity line for a project update (whole sentences, so the Chinese dictionary can translate them). */
const UPDATE_EVENT_TEXT: Record<string, string> = { onTrack: 'posted an on track update', atRisk: 'posted an at risk update', offTrack: 'posted an off track update' }
function projectEvents(project: Project, updates: ProjectUpdate[], viewer: User) {
  const events: { id: string; kind: 'update' | 'created' | 'comment'; actor: string; actorId?: string; text: string; date: string; at?: number }[] = updates.map(update => ({ id: update.id, kind: 'update' as const, at: Date.parse(update.createdAt), actor: update.user.displayName, actorId: update.user.id, text: UPDATE_EVENT_TEXT[update.health] ?? 'posted an update', date: formatDistanceToNowStrict(new Date(update.createdAt), { addSuffix: true }) }))
  // Property values supplied when the project was created are part of the creation event, not later changes,
  // and the API keeps no property history, so no "changed priority" / "assigned lead" entries are synthesized here.
  // The reference app lists top-level project comments here as: <actor> commented “<text>” · <date>.
  for (const comment of project.comments ?? []) {
    // Inline threads on the description are not activity (the reference app lists only page-level comments).
    if (comment.parentId || comment.anchorId) continue
    const plain = comment.body.replace(/!\[[^\]]*\]\([^)]*\)/g, '').replace(/[#*_`>~]/g, '').replace(/\s+/g, ' ').trim()
    const quote = plain.length > 120 ? `${plain.slice(0, 119)}…` : plain
    events.push({ id: `comment-${comment.id}`, kind: 'comment', at: Date.parse(comment.createdAt), actor: comment.user.displayName, text: `commented “${quote}”`, date: format(new Date(comment.createdAt), 'MMM d') })
  }
  events.sort((left, right) => (right.at ?? 0) - (left.at ?? 0))
  events.push({ id: 'created', kind: 'created', actor: project.creator?.displayName ?? project.lead?.displayName ?? viewer.displayName, text: 'created the project', date: format(new Date(project.createdAt), 'MMM d') })
  return events
}

const formatProjectDate = formatProjectPropertyDate
type MilestoneStats = { count: number; completed: number; progress: number; started?: number }
type BreakdownTotals = { total: number; started: number; completed: number }
const EMPTY_TOTALS: BreakdownTotals = { total: 0, started: 0, completed: 0 }

function projectIssueTotals(issues: Issue[]) {
  const milestones = new Map<string, BreakdownTotals>()
  const assignees = new Map<string, BreakdownTotals>()
  const labels = new Map<string, BreakdownTotals>()
  let started = 0
  let completed = 0
  for (const issue of issues) {
    const inProgress = Number(issue.state.type === 'started')
    const done = Number(issue.state.type === 'completed')
    started += inProgress
    completed += done
    const count = (groups: Map<string, BreakdownTotals>, id: string) => {
      let totals = groups.get(id)
      if (!totals) groups.set(id, totals = { ...EMPTY_TOTALS })
      totals.total++
      totals.started += inProgress
      totals.completed += done
    }
    count(milestones, issue.projectMilestoneId ?? '')
    if (issue.assignee) count(assignees, issue.assignee.id)
    for (const id of new Set(issue.labels?.map(label => label.id))) count(labels, id)
  }
  return { milestones, assignees, labels, started, completed }
}
function toggleId(values: string[], value: string) { return values.includes(value) ? values.filter(item => item !== value) : [...values, value] }
function uniqueById<T extends { id: string }>(values: T[]) { return [...new Map(values.map(value => [value.id, value])).values()] }
import { AnimatedCollapse, AnimatedMilestones } from '@/components/ui/motion';
