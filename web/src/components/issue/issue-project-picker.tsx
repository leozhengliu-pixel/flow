import { useEffect, useMemo, useRef, useState } from 'react'

import { ProjectIcon, NoProjectIcon } from '@/components/issue/issue-icons'
import { MilestoneProgressIcon } from '@/components/issue/milestone-progress-icon'
import { isMilestoneDateOverdue } from '@/components/issue/milestone-progress'
import { useMilestoneIssueProgress } from '@/components/issue/use-milestone-issue-progress'
import { PropertyMenu } from '@/components/property/property-menu'
import { PropertyShortcutTooltip } from '@/components/property/issue-property-hover'
import { NewProjectDialog, type NewProjectChoice, type NewProjectDraft } from '@/components/projects-page/new-project-dialog'
import { projectPeopleChoices } from '@/components/projects-page/project-people'
import { ProjectStatusGlyph } from '@/components/projects-page/project-property-picker'
import { normalizeProjectIcon } from '@/components/views/project-icon'
import { ViewGlyph } from '@/components/views/view-icon-picker'
import { labelsForResource } from '@/lib/labels'
import { projectLabelOptions } from '@/components/property/project-label-menu-model'
import { createProject as createProjectRequest, createProjectMilestone as createProjectMilestoneRequest } from '@/lib/api'
import { useI18n } from '@/i18n/i18n'
import type { BootstrapData, Issue, IssueUpdateInput, Presence, Project, ProjectMilestone } from '@/types/flow'
import type { ProjectCreateInput } from '@/components/projects-page/projects-page'
import {
  RECENT_PROJECT_MS,
  relevanceInputFromProject,
  sortProjectsByRelevance,
} from '@/components/projects-page/projects-relevance'

import { useExitPresence } from '@/components/ui/motion'
import { NestingLine } from '@/components/ui/nesting-line'
import { FlowTooltip } from '@/components/ui/tooltip'
import './issue-project-picker.css'
import { projectTemplateChoices } from '@/lib/project-template-choice'
import { usePhoneLayout } from '@/hooks/use-phone-layout'
import { projectSummaryText } from '@/lib/resource-bodies'

export function IssueProjectPicker({ data, issue, grouped = false, presence = [], onUpdate, onCreateProject, onCreateMilestone, emptyTriggerLabel = 'Add to project' }: {
  data: BootstrapData
  issue: Issue
  grouped?: boolean
  emptyTriggerLabel?: string
  presence?: Presence[]
  onUpdate: (input: IssueUpdateInput) => Promise<void>
  onCreateProject?: (draft: NewProjectDraft) => Promise<Project>
  onCreateMilestone?: (projectId: string, input: { name: string }) => Promise<ProjectMilestone>
}) {
  const { t, formatDate } = useI18n()
  const phone = usePhoneLayout()
  const onlineUserIds = new Set([data.viewer.id, ...presence.map(item => item.user.id)])
  const peopleChoices = projectPeopleChoices(data.users, data.invitations, onlineUserIds)
  const rootRef = useRef<HTMLDivElement>(null)
  const [createOpen, setCreateOpen] = useState(false)
  const [createdProjects, setCreatedProjects] = useState<Project[]>([])
  const [createdMilestones, setCreatedMilestones] = useState<Record<string, ProjectMilestone[]>>({})
  const byId = useMemo(() => {
    const map = new Map(createdProjects.map(item => [item.id, item]))
    for (const item of data.projects) if (!map.has(item.id)) map.set(item.id, item)
    return map
  }, [createdProjects, data.projects])
  const project = issue.project ? byId.get(issue.project.id) : undefined
  const [rankedAt, setRankedAt] = useState(Date.now)
  const { projects, expires } = useMemo(() => {
    const eligible = [...byId.values()].filter(item => !item.archivedAt && (!item.teamIds.length || item.teamIds.includes(issue.team.id))).map(relevanceInputFromProject)
    const ranked = sortProjectsByRelevance(eligible, { id: data.viewer.id, activeTeamIds: [issue.team.id] }, { now: rankedAt })
    const deadlines = eligible.map(item => Date.parse(item.createdAt ?? '') + RECENT_PROJECT_MS)
    return { projects: ranked.map(item => byId.get(item.id)!), expires: deadlines.reduce((next, time) => time >= rankedAt ? Math.min(next, time) : next, Infinity) }
  }, [byId, data.viewer.id, issue.team.id, rankedAt])
  useEffect(() => {
    if (!Number.isFinite(expires)) return
    const timer = setTimeout(() => setRankedAt(Date.now()), Math.min(2 ** 31 - 1, expires + 1 - Date.now()))
    return () => clearTimeout(timer)
  }, [expires, rankedAt])
  const createPresent = useExitPresence(createOpen)
  const dependencies = useMemo<NewProjectChoice[]>(() => createPresent ? data.projects.filter(item => !item.archivedAt && item.id !== issue.project?.id).map(item => ({ id: item.id, label: item.name, icon: normalizeProjectIcon(item.icon), color: item.color, group: data.viewer?.id && (item.lead?.id === data.viewer.id || (item.memberIds ?? []).includes(data.viewer.id)) ? 'your' : 'other', previewData: { summary: projectSummaryText(item), status: item.status.name, milestone: (item.milestones ?? [])[0]?.name, team: (item.teamIds ?? []).map(id => data.teams.find(team => team.id === id)?.name).filter(Boolean).join(', '), lead: item.lead?.displayName, member: (item.memberIds ?? []).map(id => data.users.find(user => user.id === id)?.displayName).find(Boolean), memberId: (item.memberIds ?? []).find(id => data.users.some(user => user.id === id)), memberAvatarUrl: (item.memberIds ?? []).map(id => data.users.find(user => user.id === id)?.avatarUrl).find(Boolean), priority: item.priorityLabel, targetDate: item.targetDate, progress: Math.round(item.progress * 100), issueCount: item.issueCount } })) : [], [createPresent, data.projects, data.teams, data.users, data.viewer.id, issue.project?.id])
  const milestones = [...(project?.milestones ?? []), ...(project ? createdMilestones[project.id] ?? [] : [])].filter((item, index, values) => values.findIndex(value => value.id === item.id) === index)
  const milestone = milestones.find(item => item.id === issue.projectMilestoneId)
  const milestoneProgress = useMilestoneIssueProgress(data, data.issues, project && milestones.length ? [project.id] : [])
  const projectLabels = labelsForResource(data.labels, 'project', data.labelGroups)
  const projectOptions = useMemo(() => [
    { id: '', label: t('No project'), shortcut: '0', icon: <NoProjectIcon size={16}/> },
    ...projects.map(item => ({ id: item.id, label: item.name, icon: <ProjectIcon size={16} style={{ color: item.color }}/>, i18nIgnore: true })),
  ], [projects, t])
  const milestoneOptions = [
    { id: '', label: t('No milestone'), shortcut: '0', icon: <MilestoneProgressIcon unassigned/> },
    ...milestones.map(item => ({ id: item.id, label: item.name, icon: <MilestoneProgressIcon overdue={isMilestoneDateOverdue(item.targetDate)} progress={milestoneProgress(project!.id, item.id)}/>, end: item.targetDate ? formatDate(item.targetDate, { month: 'short', day: 'numeric' }) : undefined, i18nIgnore: true })),
  ]
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (!event.shiftKey || event.metaKey || event.ctrlKey || event.altKey || isEditable(event.target)) return
      const key = event.key.toLowerCase()
      if (key !== 'p' && key !== 'm') return
      const selector = key === 'p' ? '.issue-project-trigger' : '.issue-milestone-trigger'
      if (!rootRef.current?.getClientRects().length) return
      const trigger = rootRef.current?.querySelector<HTMLButtonElement>(selector)
      if (!trigger) return
      event.preventDefault()
      trigger.click()
    }
    addEventListener('keydown', onKeyDown)
    return () => removeEventListener('keydown', onKeyDown)
  }, [])
  const projectMenu = <PropertyMenu
    label="Project"
    value={project?.name ?? t('Add to project')}
    valueIsEntityName={Boolean(project)}
    selectedId={project?.id ?? ''}
    options={projectOptions}
    kind="project"
    teamName={issue.team.name}
    searchPlaceholder={project ? t('Move to project…') : t('Add to project…')}
    searchShortcut="Shift P"
    hideSearch={!phone && projects.length <= 8}
    surfaceClassName={`issue-project-menu${projects.length <= 8 ? ' issue-project-menu--compact' : ''}`}
    ariaLabel={project ? `${t('Change project')}. ${project.name}` : t('Add to project')}
    triggerClassName="label-project-trigger issue-project-trigger"
    trigger={<><ProjectIcon size={16} style={{ color: project?.color }}/><span data-i18n-ignore={project ? true : undefined}>{project?.name ?? t(emptyTriggerLabel)}</span></>}
    hoverContent={<PropertyShortcutTooltip label={project ? t('Change project') : t('Add to project')} shortcut="⇧ P"/>}
    onChange={projectId => onUpdate({ projectId, projectMilestoneId: '' })}
    onCreate={() => setCreateOpen(true)}
  />
  const milestoneMenu = project ? <PropertyMenu
    label="Milestone"
    value={milestone?.name ?? t('Set milestone')}
    valueIsEntityName={Boolean(milestone)}
    selectedId={milestone?.id ?? ''}
    options={milestoneOptions}
    kind="milestone"
    searchPlaceholder={milestone ? t('Move to milestone…') : t('Add to milestone…')}
    searchShortcut="Shift M"
    ariaLabel={milestone ? `${t('Change milestone')}. ${milestone.name}` : t('Set milestone')}
    triggerClassName={milestone ? 'label-project-trigger issue-milestone-trigger' : 'label-project-trigger issue-milestone-trigger is-empty'}
    trigger={<><MilestoneProgressIcon overdue={isMilestoneDateOverdue(milestone?.targetDate)} progress={milestone ? milestoneProgress(project.id, milestone.id) : undefined} unassigned={!milestone}/><span data-i18n-ignore={milestone ? true : undefined}>{milestone?.name ?? t('Set milestone')}</span></>}
    onChange={projectMilestoneId => onUpdate({ projectMilestoneId })}
    onCreate={async name => { const created = onCreateMilestone ? await onCreateMilestone(project.id, { name }) : await createProjectMilestoneRequest(project.id, { name }); setCreatedMilestones(current => ({ ...current, [project.id]: [...(current[project.id] ?? []), created] })); await onUpdate({ projectMilestoneId: created.id }) }}
  /> : null
  const body = <><div className="issue-project-row">{projectMenu}{project && <FlowTooltip label={t('Open project')}><a className="issue-project-open" href={`/${data.workspace.urlKey}/project/${project.slugId}/overview`} aria-label={t('Open project')}><span className="issue-project-open-hit"><OpenChevron/></span></a></FlowTooltip>}</div>{milestoneMenu&&<div className="issue-milestone-row">{grouped&&<NestingLine className="issue-milestone-nesting-line" heightAbove={14}/>}{milestoneMenu}</div>}</>

  return <>
    {grouped ? <div ref={rootRef}><section className="property-group issue-project-group"><h4>{t('Project')}</h4>{body}</section></div> : <div ref={rootRef} className="issue-project-property">{body}</div>}
    <NewProjectDialog
      dependencies={dependencies}
      initiatives={data.initiatives.map(item => ({ id: item.id, label: item.name, color: item.color }))}
      labels={projectLabelOptions(projectLabels, data.labelGroups)}
      leads={peopleChoices}
      members={peopleChoices}
      statuses={data.projectStatuses.map(status => ({ id: status.name, label: status.name, color: status.color, icon: <ProjectStatusGlyph color={status.color} name={status.name} type={status.type}/> }))}
      templates={projectTemplateChoices(data.projectTemplates, { projectStatuses: data.projectStatuses, projectLabels, projects: data.projects })}
      onClose={() => setCreateOpen(false)}
      onCreate={async draft => { const created = onCreateProject ? await onCreateProject(draft) : await createDirectProject(draft, data); setCreatedProjects(current => [created, ...current.filter(item => item.id !== created.id)]); await onUpdate({ projectId: created.id, projectMilestoneId: '' }); setCreateOpen(false) }}
      open={createOpen}
      agentSkills={data.agentSkills}
      defaultTeamId={issue.team.id}
      teamLabel={issue.team.name}
      teams={data.teams.filter(team => !team.retiredAt).map(team => ({ id: team.id, label: team.name, color: team.color, icon: <ViewGlyph color={team.color} icon={team.icon || 'Team'} /> }))}
      workspaceName={issue.team.name}
    />
  </>
}

function OpenChevron() { return <svg aria-hidden="true" viewBox="0 0 9 5"><path d="M1.915.557a.667.667 0 0 0-.943.943l2.862 2.862a.942.942 0 0 0 1.333 0L8.028 1.5a.667.667 0 0 0-.943-.943L4.5 3.14 1.915.557Z" fill="currentColor"/></svg> }

async function createDirectProject(draft: NewProjectDraft, data: BootstrapData) {
  const input: ProjectCreateInput = {
    templateId: draft.templateId,
    color: draft.color,
    description: draft.description,
    icon: draft.icon,
    leadId: draft.leadId,
    memberIds: draft.memberIds,
    milestones: draft.milestones,
    milestoneDetails: draft.milestoneDetails,
    labelIds: draft.labelIds,
    dependencyIds: draft.dependencyIds,
    dependencyRelations: draft.dependencyRelations,
    initiatives: draft.initiativeIds,
    name: draft.name,
    priority: Math.max(0, ['No priority', 'Urgent', 'High', 'Medium', 'Low'].indexOf(draft.priority)),
    startDate: draft.startDate,
    startDateResolution: draft.startDateResolution,
    statusId: data.projectStatuses.find(status => status.name === draft.status)?.id ?? data.projects.find(project => project.status.name === draft.status)?.status.id,
    summary: draft.summary,
    targetDate: draft.targetDate,
    targetDateResolution: draft.targetDateResolution,
    teamIds: draft.teamIds,
  }
  return createProjectRequest(input)
}

function isEditable(target: EventTarget | null) { return target instanceof HTMLInputElement || target instanceof HTMLTextAreaElement || target instanceof HTMLElement && target.isContentEditable }
